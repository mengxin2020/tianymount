//go:build linux

package fusemount

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v3/fs"
	"github.com/hanwen/go-fuse/v3/fuse"
	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

// node 表示一个天翼云文件/目录。
// go-fuse 会并发调用 Getattr/Lookup/Readdir/Write 等回调，元数据必须加锁访问。
type node struct {
	fs.Inode
	client *cloud189.Client
	mu     sync.RWMutex
	id     string
	name   string
	isDir  bool
	size   int64
	mtime  time.Time
	path   string
	// ino 在 NewInode 时固定，之后不随 id 变化，避免 StableAttr.Ino 与
	// fillAttr 报告的 Ino 不一致（上传后 id 会变）。
	ino uint64
}

func (n *node) isDirectory() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.isDir
}

func (n *node) getPath() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.path
}

func (n *node) getID() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.id
}

func (n *node) getSize() int64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.size
}

func (n *node) setMeta(id string, size int64, isDir bool, mtime time.Time, p string) {
	n.mu.Lock()
	n.id, n.size, n.isDir, n.mtime, n.path = id, size, isDir, mtime, p
	n.mu.Unlock()
}

func (n *node) setSize(size int64) {
	n.mu.Lock()
	n.size = size
	n.mu.Unlock()
}

// 目录列表缓存：FUSE 下 lookup / readdir 极频繁，而天翼 API 每次往返 100~600ms。
// 缓存 30 秒后，打开同一个目录从多次 API 降到 0~1 次；写操作后主动失效。
type cacheKey struct {
	client *cloud189.Client
	id     string
}

type cacheEntry struct {
	objs      []cloud189.Object
	at        time.Time
	gen       uint64
	globalGen uint64
}

// 目录缓存代次：每个 Client 自己的代次避免跨空间互相失效；
// 全局代次供“清空全部缓存”使用。代次存在 Client 中，不建以指针为 key 的注册表。
var dirGlobalEpoch uint64

func dirGenOf(c *cloud189.Client) uint64 { return atomic.LoadUint64(&c.DirCacheEpoch) }
func dirGlobalOf() uint64                { return atomic.LoadUint64(&dirGlobalEpoch) }
func bumpDirGen(c *cloud189.Client)      { atomic.AddUint64(&c.DirCacheEpoch, 1) }

const dirCacheTTL = 30 * time.Second

var dirCache = struct {
	sync.Mutex
	m map[cacheKey]cacheEntry
}{m: make(map[cacheKey]cacheEntry)}

var dirCacheLocks sync.Map // singleflight：并发 miss 只打一次 API

func cachedList(c *cloud189.Client, id string) ([]cloud189.Object, error) {
	k := cacheKey{client: c, id: id}
	curGen := dirGenOf(c)
	curGlobal := dirGlobalOf()
	dirCache.Lock()
	if e, ok := dirCache.m[k]; ok && e.gen == curGen && e.globalGen == curGlobal && time.Since(e.at) < dirCacheTTL {
		objs := e.objs
		dirCache.Unlock()
		return objs, nil
	}
	dirCache.Unlock()

	lockI, _ := dirCacheLocks.LoadOrStore(k, &sync.Mutex{})
	lock := lockI.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	dirCache.Lock()
	if e, ok := dirCache.m[k]; ok && e.gen == dirGenOf(c) && e.globalGen == dirGlobalOf() && time.Since(e.at) < dirCacheTTL {
		objs := e.objs
		dirCache.Unlock()
		return objs, nil
	}
	dirCache.Unlock()

	objs, err := c.List(id)
	if err != nil {
		return nil, err
	}
	dirCache.Lock()
	// 失效后生成的旧结果不回填
	if dirGenOf(c) == curGen && dirGlobalOf() == curGlobal {
		dirCache.m[k] = cacheEntry{objs: objs, at: time.Now(), gen: curGen, globalGen: curGlobal}
	}
	dirCache.Unlock()
	return objs, nil
}

// InvalidateCaches 清空本包全部目录列表缓存，供管理端写操作后调用
func InvalidateCaches() {
	atomic.AddUint64(&dirGlobalEpoch, 1)
	dirCache.Lock()
	dirCache.m = make(map[cacheKey]cacheEntry)
	dirCache.Unlock()
}

func invalidateDirCache(c *cloud189.Client, ids ...string) {
	bumpDirGen(c)
	dirCache.Lock()
	if len(ids) == 0 {
		for k := range dirCache.m {
			if k.client == c {
				delete(dirCache.m, k)
			}
		}
		dirCache.Unlock()
		return
	}
	for _, id := range ids {
		delete(dirCache.m, cacheKey{client: c, id: id})
	}
	dirCache.Unlock()
	// 不删除 dirCacheLocks：锁对象可能被其他 goroutine 持有，
	// 删除后新请求会创建新锁，singleflight 语义失效。
}

func childPathOf(n *node, name string) string {
	p := n.getPath()
	if p == "" {
		return name
	}
	return p + "/" + name
}

func errnoFromErr(err error) syscall.Errno {
	if err == nil {
		return fs.OK
	}
	msg := err.Error()
	if errors.Is(err, os.ErrPermission) || strings.Contains(msg, "permission") {
		return syscall.EACCES
	}
	if errors.Is(err, os.ErrNotExist) || strings.Contains(msg, "not found") || strings.Contains(msg, "不存在") {
		return syscall.ENOENT
	}
	if strings.Contains(msg, "只读") {
		return syscall.EROFS
	}
	return syscall.EIO
}

// inoOf 由文件 ID 派生稳定的 inode 号（否则内核会复用同一 inode）
func inoOf(id string) uint64 {
	if id == "" {
		return 1
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	v := h.Sum64()
	if v == 0 {
		v = 1
	}
	return v
}

func (n *node) fillAttr(a *fuse.Attr) {
	n.mu.RLock()
	mode, size, mtime, id, ino := n.modeLocked(), n.size, n.mtime, n.id, n.ino
	n.mu.RUnlock()
	a.Mode = mode
	a.Size = uint64(size)
	if mtime.IsZero() {
		mtime = time.Now()
	}
	a.Mtime = uint64(mtime.Unix())
	if ino == 0 {
		ino = inoOf(id)
	}
	a.Ino = ino
}

func (n *node) attr(out *fuse.AttrOut) { n.fillAttr(&out.Attr) }

func (n *node) modeLocked() uint32 {
	// 挂载允许其他用户访问，目录/文件权限需同步放开，否则飞牛文件管理器只能读不能写。
	if n.isDir {
		return fuse.S_IFDIR | 0777
	}
	return fuse.S_IFREG | 0666
}

func (n *node) mode() uint32 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.modeLocked()
}

func (n *node) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	n.attr(out)
	return fs.OK
}

// Setattr 支持 truncate 与 touch（utimes）。云端 lastOpTime 由服务端决定，
// 时间属性只更新本地 inode 缓存，避免 PROPFIND 反复回退到旧时间。
func (n *node) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if _, ok := in.GetSize(); ok && n.client.FileReadOnly() {
		return syscall.EROFS
	}
	if size, ok := in.GetSize(); ok {
		wf, isWrite := f.(*createFile)
		if isWrite {
			wf.mu.Lock()
			if err := wf.tmp.Truncate(int64(size)); err == nil {
				wf.size = int64(size)
				n.setSize(int64(size))
			}
			wf.mu.Unlock()
		} else if int64(size) != n.getSize() {
			// 无写句柄（如 truncate -s 命令）：真正执行下载→截断→回传，
			// 不能只改本地 size 谎报成功，也不能直接返回 ENOSYS 打断常见操作。
			if errno := n.truncateCloud(int64(size)); errno != fs.OK {
				return errno
			}
		}
	}
	if mt, ok := in.GetMTime(); ok && !mt.IsZero() {
		n.mu.Lock()
		n.mtime = mt
		n.mu.Unlock()
	}
	n.attr(out)
	return fs.OK
}

// truncateCloud 在无写句柄时执行云端截断：下载原文件到临时文件，截断后回传覆盖。
func (n *node) truncateCloud(size int64) syscall.Errno {
	id, name, path := n.getID(), n.name, n.getPath()
	if id == "" {
		return syscall.ENOENT
	}
	wf, err := newCreateFile(n.client, name, "", path)
	if err != nil {
		return syscall.EIO
	}
	defer wf.cleanup()
	if err := n.client.Download(id, wf.tmp); err != nil {
		return errnoFromErr(err)
	}
	if err := wf.tmp.Truncate(size); err != nil {
		return syscall.EIO
	}
	if st, err := wf.tmp.Stat(); err == nil {
		wf.size = st.Size()
	}
	wf.owner = n
	return wf.doUploadLocked()
}

// Lookup 查找子节点：先用已缓存 inode，再查目录列表缓存，最后才落 API
func (n *node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if !n.isDirectory() {
		return nil, syscall.ENOTDIR
	}
	if inode := n.GetChild(name); inode != nil {
		if ch, ok := inode.Operations().(*node); ok {
			ch.fillAttr(&out.Attr)
			return inode, fs.OK
		}
	}
	objs, err := cachedList(n.client, n.getID())
	if err != nil {
		// 目录列表失败是网络/API 错误，不能吞掉后报 ENOENT：
		// 内核会把短暂抖动当成"文件已被删除"，正在播放/同步的文件会中断。
		return nil, syscall.EIO
	}
	var found cloud189.Object
	for _, obj := range objs {
		if obj.GetName() == name {
			found = obj
			break
		}
	}
	if found == nil {
		obj, e := n.client.GetByPath(childPathOf(n, name))
		if e != nil {
			if errors.Is(e, cloud189.ErrChildNotFound) {
				return nil, syscall.ENOENT
			}
			return nil, syscall.EIO
		}
		found = obj
	}
	child := &node{
		client: n.client, id: found.GetID(), name: name,
		isDir: found.IsDir(), size: found.GetSize(),
		mtime: cloud189.ParseModifyTime(found.GetModifyTime()), path: childPathOf(n, name),
		ino: inoOf(found.GetID()),
	}
	child.fillAttr(&out.Attr)
	return n.NewInode(ctx, child, fs.StableAttr{Mode: child.mode(), Ino: child.ino}), fs.OK
}

// Readdir 列出目录：一次 API（或命中缓存），并把子项预建进 inode，
// 这样随后 ls -la 的逐项 stat 不会再逐个触发 Lookup → 天翼 API。
func (n *node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	if !n.isDirectory() {
		return nil, syscall.ENOTDIR
	}
	objs, err := cachedList(n.client, n.getID())
	if err != nil {
		return nil, syscall.EIO
	}
	entries := make([]fuse.DirEntry, 0, len(objs))
	seen := make(map[string]bool, len(objs))
	for _, obj := range objs {
		name := obj.GetName()
		seen[name] = true
		mode := uint32(fuse.S_IFREG)
		if obj.IsDir() {
			mode = uint32(fuse.S_IFDIR)
		}
		child := &node{
			client: n.client, id: obj.GetID(), name: name,
			isDir: obj.IsDir(), size: obj.GetSize(),
			mtime: cloud189.ParseModifyTime(obj.GetModifyTime()), path: childPathOf(n, name),
			ino: inoOf(obj.GetID()),
		}
		inode := n.GetChild(name)
		entryIno := child.ino
		if inode != nil {
			if old, ok := inode.Operations().(*node); ok {
				old.setMeta(child.id, child.size, child.isDir, child.mtime, child.path)
				// DirEntry.Ino 必须与该 inode 已固定的 ino 一致，否则内核会
				// 把同一文件当成两个 inode（ls -li 与 stat 不一致）。
				entryIno = old.ino
			}
		} else {
			inode = n.NewInode(ctx, child, fs.StableAttr{Mode: child.mode(), Ino: child.ino})
		}
		_ = n.AddChild(name, inode, true)
		entries = append(entries, fuse.DirEntry{Name: name, Mode: mode, Ino: entryIno})
	}
	for name := range n.Children() {
		if !seen[name] {
			n.RmChild(name)
		}
	}
	return fs.NewListDirStream(entries), fs.OK
}

// Open 打开文件：目录直接返回；文件返回流式读取句柄
func (n *node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if n.isDirectory() {
		return nil, 0, fs.OK
	}
	id, name, p, size := n.getID(), n.name, n.getPath(), n.getSize()
	// 以写方式打开：支持覆盖（O_TRUNC）与追加
	if flags&uint32(os.O_WRONLY|os.O_RDWR) != 0 {
		if n.client.FileReadOnly() {
			return nil, 0, syscall.EROFS
		}
		wf, err := newCreateFile(n.client, name, "", p)
		if err != nil {
			return nil, 0, syscall.EIO
		}
		if flags&uint32(os.O_TRUNC) == 0 && id != "" {
			if err := n.client.Download(id, wf.tmp); err != nil {
				wf.cleanup()
				return nil, 0, errnoFromErr(err)
			}
			if st, err := wf.tmp.Stat(); err == nil {
				wf.size = st.Size()
			}
		}
		return wf, 0, fs.OK
	}
	return &openFile{client: n.client, fileID: id, size: size}, 0, fs.OK
}

// Create 新建文件
func (n *node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	if n.client.FileReadOnly() {
		return nil, nil, 0, syscall.EROFS
	}
	if !n.isDirectory() {
		return nil, nil, 0, syscall.ENOTDIR
	}
	parentPath, parentID := n.getPath(), n.getID()
	childPath := name
	if parentPath != "" {
		childPath = parentPath + "/" + name
	}
	wf, err := newCreateFile(n.client, name, parentID, childPath)
	if err != nil {
		return nil, nil, 0, syscall.EIO
	}
	wf.parent = n
	invalidateDirCache(n.client, parentID)
	// 新文件还没有云端 id，临时用路径派生 inode；上传成功后 id 变化但 ino 保持不变，
	// fillAttr/StableAttr 始终一致。
	child := &node{client: n.client, name: name, path: childPath, ino: inoOf(childPath)}
	wf.owner = child
	inode := n.NewInode(ctx, child, fs.StableAttr{Mode: child.mode(), Ino: child.ino})
	return inode, wf, 0, fs.OK
}

// Mkdir 新建目录
func (n *node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if n.client.FileReadOnly() {
		return nil, syscall.EROFS
	}
	if !n.isDirectory() {
		return nil, syscall.ENOTDIR
	}
	parentPath, parentID := n.getPath(), n.getID()
	childPath := name
	if parentPath != "" {
		childPath = parentPath + "/" + name
	}
	if err := n.client.Mkdir(childPath); err != nil {
		return nil, errnoFromErr(err)
	}
	invalidateDirCache(n.client, parentID)
	obj, err := n.client.GetByPath(childPath)
	if err != nil {
		return nil, syscall.EIO
	}
	child := &node{client: n.client, id: obj.GetID(), name: name, isDir: true, mtime: cloud189.ParseModifyTime(obj.GetModifyTime()), path: childPath, ino: inoOf(obj.GetID())}
	return n.NewInode(ctx, child, fs.StableAttr{Mode: child.mode(), Ino: child.ino}), fs.OK
}

// Unlink 删除文件或空目录（底层批量删除接口对目录会递归删除）
func (n *node) Unlink(ctx context.Context, name string) syscall.Errno {
	if n.client.FileReadOnly() {
		return syscall.EROFS
	}
	parentPath, parentID := n.getPath(), n.getID()
	childPath := name
	if parentPath != "" {
		childPath = parentPath + "/" + name
	}
	if err := n.client.Remove(childPath); err != nil {
		return errnoFromErr(err)
	}
	invalidateDirCache(n.client, parentID)
	return fs.OK
}

// Rmdir 只删除空目录。底层 Remove 对目录是递归删除，直接委派会误删整棵子树。
func (n *node) Rmdir(ctx context.Context, name string) syscall.Errno {
	if n.client.FileReadOnly() {
		return syscall.EROFS
	}
	parentPath, parentID := n.getPath(), n.getID()
	childPath := name
	if parentPath != "" {
		childPath = parentPath + "/" + name
	}
	// 判空必须绕过 pathCache/listCache：底层 Remove 对目录是递归删除，
	// 若命中 30s 前的空目录缓存，会把外部设备刚写入的文件一起删掉。
	parentObjs, err := n.client.ListUncached(parentID)
	if err != nil {
		return errnoFromErr(err)
	}
	var child cloud189.Object
	for _, o := range parentObjs {
		if o.GetName() == name {
			child = o
			break
		}
	}
	if child == nil {
		return syscall.ENOENT
	}
	if !child.IsDir() {
		return syscall.ENOTDIR
	}
	children, err := n.client.ListUncached(child.GetID())
	if err != nil {
		return errnoFromErr(err)
	}
	if len(children) > 0 {
		return syscall.ENOTEMPTY
	}
	if err := n.client.Remove(childPath); err != nil {
		return errnoFromErr(err)
	}
	invalidateDirCache(n.client, parentID, child.GetID())
	return fs.OK
}

// Rename 重命名/移动
func (n *node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	if n.client.FileReadOnly() {
		return syscall.EROFS
	}
	parentPath, parentID := n.getPath(), n.getID()
	oldPath := name
	if parentPath != "" {
		oldPath = parentPath + "/" + name
	}
	newParentNode, ok := newParent.(*node)
	if !ok {
		return syscall.EINVAL
	}
	newPath, newID := newParentNode.getPath(), newParentNode.getID()
	var err error
	if newPath == parentPath {
		err = n.client.Rename(oldPath, newName)
	} else {
		err = n.client.MoveTo(oldPath, newPath, newName)
	}
	if err != nil {
		return errnoFromErr(err)
	}
	invalidateDirCache(n.client, parentID)
	if newID != parentID {
		invalidateDirCache(n.client, newID)
	}
	return fs.OK
}

// openFile 流式读取句柄（按偏移量复用连接，支持随机读）
type openFile struct {
	client *cloud189.Client
	fileID string
	size   int64

	mu   sync.Mutex
	body io.ReadCloser
	off  int64
}

func (f *openFile) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off != f.off || f.body == nil {
		if f.body != nil {
			_ = f.body.Close()
			f.body = nil
		}
		body, err := f.client.DownloadFrom(f.fileID, off)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[fuse] 读取 %s 失败: %v\n", f.fileID, err)
			return nil, syscall.EIO
		}
		f.body = body
		f.off = off
	}
	n, err := io.ReadFull(f.body, dest)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, syscall.EIO
	}
	f.off += int64(n)
	return fuse.ReadResultData(dest[:n]), fs.OK
}

func (f *openFile) Release(ctx context.Context) syscall.Errno {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.body != nil {
		_ = f.body.Close()
		f.body = nil
	}
	return fs.OK
}

// createFile 写入句柄：先写临时文件，Release 时上传
type createFile struct {
	client *cloud189.Client
	owner  *node
	parent *node // Create 场景记录父节点，上传失败时用于清理残留的空 inode
	name   string
	dirID  string
	path   string

	mu       sync.Mutex
	tmp      *os.File
	size     int64
	closed   bool
	uploaded bool
	dirty    bool
}

func newCreateFile(c *cloud189.Client, name, dirID, path string) (*createFile, error) {
	dir := os.Getenv("TIANYI_TMPDIR")
	if dir == "" {
		dir = os.TempDir()
	}
	tf, err := os.CreateTemp(dir, "tianyi-fuse-*")
	if err != nil {
		return nil, err
	}
	return &createFile{client: c, name: name, dirID: dirID, path: path, tmp: tf}, nil
}

func (w *createFile) cleanup() {
	name := w.tmp.Name()
	_ = w.tmp.Close()
	_ = os.Remove(name)
}

func (w *createFile) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.tmp.WriteAt(data, off)
	if err != nil {
		return 0, syscall.EIO
	}
	w.dirty = true
	if end := off + int64(n); end > w.size {
		w.size = end
		if w.owner != nil {
			w.owner.setSize(end)
		}
	}
	return uint32(n), fs.OK
}

// Flush 在 close() 时被内核同步等待，在这里完成上传，保证 close 返回后文件已可读
func (w *createFile) Flush(ctx context.Context) syscall.Errno {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.doUploadLocked()
}

func (w *createFile) Release(ctx context.Context) syscall.Errno {
	w.mu.Lock()
	defer w.mu.Unlock()
	errno := w.doUploadLocked()
	if !w.closed {
		w.closed = true
		_ = w.tmp.Close()
		_ = os.Remove(w.tmp.Name())
	}
	return errno
}

func (w *createFile) doUploadLocked() syscall.Errno {
	// 内核可能在写入前先发一次 FLUSH（此时文件还是空的），因此只有内容变化时才重新上传
	if w.uploaded && !w.dirty {
		return fs.OK
	}
	_ = w.tmp.Sync()

	dirID := w.dirID
	if dirID == "" {
		dir := filepath.Dir(w.path)
		if dir == "." || dir == "/" {
			dir = ""
		}
		id, err := w.client.GetIDByPath(dir)
		if err != nil {
			return syscall.EIO
		}
		dirID = id
	}
	res, err := w.client.UploadFromPath(w.tmp.Name(), w.name, dirID, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[fuse] 上传 %s 失败: %v\n", w.name, err)
		// 新建文件的首次上传失败：云端不存在该文件，
		// 把残留的空 inode（id=""）从父目录移除，避免后续读取
		// 以空 fileID 调 DownloadFrom 必然 EIO。
		if w.owner != nil && w.parent != nil {
			w.owner.mu.Lock()
			fresh := w.owner.id == ""
			w.owner.mu.Unlock()
			if fresh {
				w.parent.RmChild(w.name)
			}
		}
		return syscall.EIO
	}
	w.uploaded = true
	w.dirty = false
	if w.owner != nil {
		w.owner.mu.Lock()
		w.owner.id = res.File.ID
		w.owner.size = res.File.Size
		w.owner.mu.Unlock()
	}
	return fs.OK
}

var _ fs.NodeGetattrer = (*node)(nil)
var _ fs.NodeSetattrer = (*node)(nil)
var _ fs.NodeLookuper = (*node)(nil)
var _ fs.NodeReaddirer = (*node)(nil)
var _ fs.NodeOpener = (*node)(nil)
var _ fs.NodeCreater = (*node)(nil)
var _ fs.NodeMkdirer = (*node)(nil)
var _ fs.NodeUnlinker = (*node)(nil)
var _ fs.NodeRmdirer = (*node)(nil)
var _ fs.NodeRenamer = (*node)(nil)
var _ fs.FileReader = (*openFile)(nil)
var _ fs.FileWriter = (*createFile)(nil)
var _ fs.FileReleaser = (*openFile)(nil)
var _ fs.FileReleaser = (*createFile)(nil)
var _ fs.FileFlusher = (*createFile)(nil)
