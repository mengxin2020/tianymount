package webdav

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"golang.org/x/net/webdav"
)

// FileSystem 实现 webdav.FileSystem，把天翼云的某个目录映射为 WebDAV 根
type FileSystem struct {
	client   *cloud189.Client
	mu       sync.RWMutex
	base     string // 云盘根路径（不带首尾斜杠），空表示整个云盘
	readOnly bool
	rootObj  cloud189.Object // 根目录对象缓存
	rootAt   time.Time
}

func NewFileSystem(c *cloud189.Client) *FileSystem {
	return &FileSystem{client: c}
}

// SetBase 设置对外暴露的云盘根目录
func (fs *FileSystem) SetBase(base string) {
	base = strings.Trim(strings.ReplaceAll(base, "\\", "/"), "/")
	fs.mu.Lock()
	fs.base = base
	fs.rootObj = nil
	fs.rootAt = time.Time{}
	fs.mu.Unlock()
	// 根目录变化后缓存失效
	invalidateWebDAVCache()
}

// invalidateWebDAVCache 清空路径与目录列表缓存（写操作后调用）
func invalidateWebDAVCache() {
	pathCache.Range(func(k, _ interface{}) bool {
		pathCache.Delete(k)
		return true
	})
	dirListCache.Range(func(k, _ interface{}) bool {
		dirListCache.Delete(k)
		return true
	})
}

// Base 当前对外暴露的云盘根目录
func (fs *FileSystem) Base() string {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return fs.base
}

// SetReadOnly 设置只读保护（禁止写入）
func (fs *FileSystem) SetReadOnly(ro bool) {
	fs.mu.Lock()
	fs.readOnly = ro
	fs.mu.Unlock()
}

// ReadOnly 当前是否只读
func (fs *FileSystem) ReadOnly() bool {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	return fs.readOnly
}

// abs 把 WebDAV 相对路径转换为云盘绝对路径
func (fs *FileSystem) abs(name string) string {
	name = cleanPath(name)
	base := fs.Base()
	if base == "" {
		return name
	}
	if name == "" || name == "." {
		return base
	}
	return base + "/" + name
}

// spaceKey 区分个人云与家庭云，避免两个空间根目录同名导致缓存串台。
func (fs *FileSystem) spaceKey() string {
	if fs.client.IsFamily() {
		return "family:" + fs.client.Config().FamilyID + "\x00"
	}
	return "personal\x00"
}

func (fs *FileSystem) cacheKey(name string) string {
	return fs.spaceKey() + fs.Base() + "\x00" + cleanPath(name)
}

// path -> 对象缓存（webdav 包会频繁调用 Stat）。
// 必须同时记住 isDir/size：只存 fileId 时命中缓存只能伪造 Folder，
// 会把文件当作目录返回，PROPFIND 里就把文件标成 <D:collection/>。
var pathCache sync.Map

type cachedObject struct {
	id         string
	isDir      bool
	size       int64
	modifyTime string
}

func cacheOf(obj cloud189.Object) cachedObject {
	return cachedObject{
		id:         obj.GetID(),
		isDir:      obj.IsDir(),
		size:       obj.GetSize(),
		modifyTime: obj.GetModifyTime(),
	}
}

func (c cachedObject) object(name string) cloud189.Object {
	if c.isDir {
		return &cloud189.Folder{ID: c.id, Name: name, ModifyTime: c.modifyTime}
	}
	return &cloud189.File{ID: c.id, Name: name, Size: c.size, ModifyTime: c.modifyTime}
}

// 目录列表缓存：GetByPath 会逐级 findChild（每级一次 API），深层路径很慢。
// 缓存目录列表后，resolve 可以逐级从缓存里找，大幅减少 API 次数。
const dirListTTL = 30 * time.Second

type dirListEntry struct {
	objs []cloud189.Object
	at   time.Time
}

var dirListCache sync.Map // key: base + "\x00" + parentID

func (fs *FileSystem) cachedDirList(parentID string) ([]cloud189.Object, error) {
	key := fs.spaceKey() + fs.Base() + "\x00" + parentID
	if v, ok := dirListCache.Load(key); ok {
		e, ok := v.(dirListEntry)
		if ok && time.Since(e.at) < dirListTTL {
			return e.objs, nil
		}
	}
	objs, err := fs.client.List(parentID)
	if err != nil {
		return nil, err
	}
	dirListCache.Store(key, dirListEntry{objs: objs, at: time.Now()})
	return objs, nil
}

func cleanPath(name string) string {
	name = strings.TrimPrefix(name, "/")
	if name == "" {
		return ""
	}
	// 先拼成绝对路径再 Clean，确保 ../ 无法逃出云盘根目录。
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

func (fs *FileSystem) rootObject() (cloud189.Object, error) {
	fs.mu.RLock()
	root, at := fs.rootObj, fs.rootAt
	fs.mu.RUnlock()
	if root != nil && time.Since(at) < dirListTTL {
		return root, nil
	}
	base := fs.Base()
	if base == "" {
		rootID := cloud189.RootFolderID
		if fs.client.IsFamily() {
			// 家庭云根目录 ID 是空串，个人云是 -11
			rootID = ""
		}
		return &cloud189.Folder{ID: rootID, Name: "/"}, nil
	}
	obj, err := fs.client.GetByPath(base)
	if err != nil {
		return nil, fmt.Errorf("根目录 /%s 不可用: %w", base, err)
	}
	if !obj.IsDir() {
		return nil, fmt.Errorf("/%s 不是文件夹", base)
	}
	fs.mu.Lock()
	fs.rootObj, fs.rootAt = obj, time.Now()
	fs.mu.Unlock()
	return obj, nil
}

func (fs *FileSystem) resolve(name string) (cloud189.Object, error) {
	name = cleanPath(name)
	if name == "" || name == "." {
		return fs.rootObject()
	}
	if v, ok := pathCache.Load(fs.cacheKey(name)); ok {
		return v.(cachedObject).object(path.Base(name)), nil
	}
	// 从缓存的根目录 ID 开始逐级解析；每级先查路径缓存，再查目录列表缓存，
	// 只有缓存都不命中才退化到 GetByPath（整条路径逐级打 API）。
	root, err := fs.rootObject()
	if err != nil {
		return nil, err
	}
	parentID := root.GetID()
	parts := strings.Split(name, "/")
	var obj cloud189.Object
	for i, seg := range parts {
		if v, ok := pathCache.Load(fs.cacheKey(strings.Join(parts[:i+1], "/"))); ok {
			parentID = v.(cachedObject).id
			if i == len(parts)-1 {
				return v.(cachedObject).object(path.Base(name)), nil
			}
			continue
		}
		objs, e := fs.cachedDirList(parentID)
		if e != nil {
			return fs.client.GetByPath(fs.abs(name))
		}
		var found cloud189.Object
		for _, o := range objs {
			if o.GetName() == seg {
				found = o
				break
			}
		}
		if found == nil {
			return fs.client.GetByPath(fs.abs(name))
		}
		obj = found
		parentID = found.GetID()
		pathCache.Store(fs.cacheKey(strings.Join(parts[:i+1], "/")), cacheOf(found))
	}
	if obj != nil {
		return obj, nil
	}
	return fs.client.GetByPath(fs.abs(name))
}

func (fs *FileSystem) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	if fs.ReadOnly() {
		return os.ErrPermission
	}
	name = cleanPath(name)
	if name == "" {
		return errors.New("cannot create root")
	}
	if err := fs.client.Mkdir(fs.abs(name)); err != nil {
		return err
	}
	invalidateWebDAVCache()
	obj, err := fs.client.GetByPath(fs.abs(name))
	if err != nil {
		return err
	}
	pathCache.Store(fs.cacheKey(name), cacheOf(obj))
	return nil
}

// 分片预取参数：播放器顺序读时后台拉后续块，Seek 命中窗口直接跳，
// 避免每次拖动都重新走天翼 API + CDN 首字节（实测约 240~300ms）。
const (
	prefetchChunk    = int64(2 * 1024 * 1024)  // 单块 2MB
	prefetchWindow   = int64(16 * 1024 * 1024) // 最多缓存 16MB
	prefetchAheadMax = 4                       // 后台最多预取 4 块
)

type prefetchChunkData struct {
	start int64
	end   int64
	data  []byte
}

// webdav.File 实现：带分片预取的流式读取，支持 Range 定位
type file struct {
	fs   *FileSystem
	name string
	obj  cloud189.Object
	body io.ReadCloser
	pos  int64
	size int64
	mu   sync.Mutex

	// 预取窗口
	chunks   []prefetchChunkData
	chunkMu  sync.RWMutex
	pfCancel context.CancelFunc
	pfWG     sync.WaitGroup
	pfGen    uint64 // 代次：Seek 后旧 goroutine 的结果自动作废
}

func (f *file) Close() error {
	f.mu.Lock()
	if f.pfCancel != nil {
		f.pfCancel()
		f.pfCancel = nil
	}
	body := f.body
	f.body = nil
	f.mu.Unlock()
	f.pfWG.Wait()
	f.chunkMu.Lock()
	f.chunks = nil
	f.chunkMu.Unlock()
	if body != nil {
		return body.Close()
	}
	return nil
}

// chunkStart 把偏移对齐到 2MB 块起点
func chunkStart(off int64) int64 { return off / prefetchChunk * prefetchChunk }

// serveFromCache 从预取窗口拷贝数据；命中返回字节数
func (f *file) serveFromCache(p []byte, off int64) int {
	f.chunkMu.RLock()
	defer f.chunkMu.RUnlock()
	for _, c := range f.chunks {
		if off >= c.start && off < c.end {
			n := copy(p, c.data[off-c.start:])
			return n
		}
	}
	return 0
}

// startPrefetch 后台预取从 off 开始的连续块
func (f *file) startPrefetch(off int64) {
	f.mu.Lock()
	if f.pfCancel != nil {
		f.pfCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.pfCancel = cancel
	f.pfGen++
	gen := f.pfGen
	fileID := f.obj.GetID()
	size := f.size
	client := f.fs.client
	f.mu.Unlock()

	f.chunkMu.Lock()
	f.chunks = nil
	f.chunkMu.Unlock()

	f.pfWG.Add(1)
	go func() {
		defer f.pfWG.Done()
		// f.body 负责当前块；预取从下一块开始，避免两段同时读同一区域导致数据回退
		start := chunkStart(off) + prefetchChunk
		for i := 0; i < prefetchAheadMax; i++ {
			if ctx.Err() != nil {
				return
			}
			end := start + prefetchChunk
			if end > size {
				end = size
			}
			if start >= end {
				return
			}
			body, err := client.DownloadFrom(fileID, start)
			if err != nil {
				return
			}
			buf := make([]byte, end-start)
			n, err := io.ReadFull(body, buf)
			_ = body.Close()
			if n > 0 {
				f.chunkMu.Lock()
				// 代次校验：Seek 后旧结果丢弃
				f.mu.Lock()
				alive := ctx.Err() == nil && f.pfGen == gen
				f.mu.Unlock()
				if alive {
					f.chunks = append(f.chunks, prefetchChunkData{start: start, end: start + int64(n), data: buf[:n]})
					// 控制窗口大小
					total := int64(0)
					for _, c := range f.chunks {
						total += int64(len(c.data))
					}
					for total > prefetchWindow && len(f.chunks) > 1 {
						total -= int64(len(f.chunks[0].data))
						f.chunks = f.chunks[1:]
					}
				}
				f.chunkMu.Unlock()
			}
			if err != nil || int64(n) < end-start {
				return
			}
			start = end
		}
	}()
}

func (f *file) Read(p []byte) (int, error) {
	f.mu.Lock()
	off := f.pos
	size := f.size
	f.mu.Unlock()

	// 优先从预取窗口读
	if n := f.serveFromCache(p, off); n > 0 {
		f.mu.Lock()
		f.pos += int64(n)
		f.mu.Unlock()
		return n, nil
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.body == nil {
		if off >= size {
			return 0, io.EOF
		}
		body, err := f.fs.client.DownloadFrom(f.obj.GetID(), off)
		if err != nil {
			return 0, err
		}
		f.body = body
		startPrefetch := off
		f.mu.Unlock()
		f.startPrefetch(startPrefetch)
		f.mu.Lock()
	}
	n, err := f.body.Read(p)
	f.pos += int64(n)
	return n, err
}

func (f *file) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = f.pos + offset
	case io.SeekEnd:
		target = f.size + offset
	default:
		f.mu.Unlock()
		return 0, errors.New("invalid whence")
	}
	if target < 0 {
		f.mu.Unlock()
		return 0, errors.New("negative position")
	}
	if target == f.pos && f.body != nil {
		f.mu.Unlock()
		return target, nil
	}
	// 先看目标是否已在预取窗口里：命中则直接移动位置，不清缓存、不重新下载
	f.chunkMu.RLock()
	hit := false
	for _, c := range f.chunks {
		if target >= c.start && target < c.end {
			hit = true
			break
		}
	}
	f.chunkMu.RUnlock()
	if hit {
		if f.body != nil {
			_ = f.body.Close()
			f.body = nil
		}
		f.pos = target
		f.mu.Unlock()
		return target, nil
	}
	if f.body != nil {
		_ = f.body.Close()
		f.body = nil
	}
	if target >= f.size {
		f.pos = target
		f.mu.Unlock()
		return target, nil
	}
	f.pos = target
	f.mu.Unlock()

	// 未命中窗口才重启预取
	f.startPrefetch(target)
	return target, nil
}

func (f *file) Write(p []byte) (int, error) { return 0, errors.New("not writable") }

func (f *file) Readdir(count int) ([]os.FileInfo, error) {
	return nil, errors.New("not a directory")
}

func (f *file) Stat() (os.FileInfo, error) { return &fileInfo{obj: f.obj, name: f.name}, nil }

// writeFile 可写文件（WebDAV PUT）：先落临时文件，关闭时再上传
type writeFile struct {
	fs     *FileSystem
	name   string
	tmp    *os.File
	size   int64
	closed bool
	mu     sync.Mutex
}

func newWriteFile(fs *FileSystem, name string) (*writeFile, error) {
	dir := os.Getenv("TIANYI_TMPDIR")
	if dir == "" {
		dir = os.TempDir()
	}
	tf, err := os.CreateTemp(dir, "tianyi-dav-*")
	if err != nil {
		return nil, err
	}
	return &writeFile{fs: fs, name: name, tmp: tf}, nil
}

func (w *writeFile) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	tmpName := w.tmp.Name()
	_ = w.tmp.Close()
	defer os.Remove(tmpName)

	dir := path.Dir(w.name)
	if dir == "." {
		dir = ""
	}
	dirID, err := w.fs.client.GetIDByPath(w.fs.abs(dir))
	if err != nil {
		return err
	}
	if _, err := w.fs.client.UploadFromPath(tmpName, path.Base(w.name), dirID, true); err != nil {
		return err
	}
	invalidateWebDAVCache()
	return nil
}

func (w *writeFile) Read(p []byte) (int, error) { return 0, io.EOF }

func (w *writeFile) Seek(offset int64, whence int) (int64, error) { return offset, nil }

func (w *writeFile) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.tmp.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *writeFile) Readdir(count int) ([]os.FileInfo, error) {
	return nil, errors.New("not a directory")
}

func (w *writeFile) Stat() (os.FileInfo, error) {
	return &fileInfo{obj: &cloud189.File{ID: "", Name: path.Base(w.name), Size: w.size}, name: w.name}, nil
}

// fileInfo 实现 os.FileInfo
type fileInfo struct {
	obj  cloud189.Object
	name string
}

func (fi *fileInfo) Name() string { return fi.obj.GetName() }
func (fi *fileInfo) Size() int64  { return fi.obj.GetSize() }
func (fi *fileInfo) Mode() os.FileMode {
	if fi.obj.IsDir() {
		return os.ModeDir | 0755
	}
	return 0644
}
func (fi *fileInfo) ModTime() time.Time { return cloud189.ParseModifyTime(fi.obj.GetModifyTime()) }
func (fi *fileInfo) IsDir() bool        { return fi.obj.IsDir() }
func (fi *fileInfo) Sys() interface{}   { return nil }

// OpenFile 打开文件/目录
func (fs *FileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	name = cleanPath(name)
	if fs.ReadOnly() && flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		return nil, os.ErrPermission
	}
	obj, err := fs.resolve(name)
	if err != nil {
		if flag&os.O_CREATE != 0 {
			return newWriteFile(fs, name)
		}
		return nil, err
	}
	if obj.IsDir() {
		return &dirFile{fs: fs, name: name, obj: obj}, nil
	}
	if flag&os.O_WRONLY != 0 || flag&os.O_RDWR != 0 {
		return newWriteFile(fs, name)
	}
	return &file{fs: fs, name: name, obj: obj, size: obj.GetSize()}, nil
}

// dirFile 目录
type dirFile struct {
	fs   *FileSystem
	name string
	obj  cloud189.Object
	read int
	ents []os.FileInfo
}

func (d *dirFile) Close() error                                 { return nil }
func (d *dirFile) Read(p []byte) (int, error)                   { return 0, io.EOF }
func (d *dirFile) Seek(offset int64, whence int) (int64, error) { return 0, nil }
func (d *dirFile) Write(p []byte) (int, error)                  { return 0, errors.New("is a directory") }
func (d *dirFile) Stat() (os.FileInfo, error)                   { return &fileInfo{obj: d.obj, name: d.name}, nil }

func (d *dirFile) Readdir(count int) ([]os.FileInfo, error) {
	if d.ents == nil {
		objs, err := d.fs.cachedDirList(d.obj.GetID())
		if err != nil {
			return nil, err
		}
		d.ents = make([]os.FileInfo, 0, len(objs))
		for _, o := range objs {
			d.ents = append(d.ents, &fileInfo{obj: o, name: o.GetName()})
			childName := o.GetName()
			if d.name != "" && d.name != "." {
				childName = path.Join(d.name, childName)
			}
			pathCache.Store(d.fs.cacheKey(childName), cacheOf(o))
		}
	}
	if count <= 0 {
		res := d.ents[d.read:]
		d.read = len(d.ents)
		return res, nil
	}
	if d.read >= len(d.ents) {
		return nil, io.EOF
	}
	end := d.read + count
	if end > len(d.ents) {
		end = len(d.ents)
	}
	res := d.ents[d.read:end]
	d.read = end
	return res, nil
}

// RemoveAll 删除文件或目录
func (fs *FileSystem) RemoveAll(ctx context.Context, name string) error {
	if fs.ReadOnly() {
		return os.ErrPermission
	}
	name = cleanPath(name)
	if name == "" {
		return errors.New("cannot remove root")
	}
	invalidateWebDAVCache()
	return fs.client.Remove(fs.abs(name))
}

// Rename 重命名/移动
func (fs *FileSystem) Rename(ctx context.Context, oldName, newName string) error {
	if fs.ReadOnly() {
		return os.ErrPermission
	}
	oldName, newName = cleanPath(oldName), cleanPath(newName)
	if oldName == "" || newName == "" {
		return errors.New("cannot rename root")
	}
	invalidateWebDAVCache()
	if path.Dir(oldName) == path.Dir(newName) {
		return fs.client.Rename(fs.abs(oldName), path.Base(newName))
	}
	return fs.client.Move(fs.abs(oldName), fs.abs(path.Dir(newName)))
}

// Stat 获取文件信息
func (fs *FileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	obj, err := fs.resolve(name)
	if err != nil {
		return nil, err
	}
	return &fileInfo{obj: obj, name: cleanPath(name)}, nil
}

// AuthFunc 校验 WebDAV 基本认证；required=false 表示当前未启用认证
type AuthFunc func(user, pass string) (ok bool, required bool)

// NewHandler 创建 WebDAV handler；auth 为 nil 表示不校验
func NewHandler(fs webdav.FileSystem, auth AuthFunc) http.Handler {
	h := &webdav.Handler{
		FileSystem: fs,
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if err != nil {
				fmt.Fprintf(os.Stderr, "[webdav] %s %s: %v\n", r.Method, r.URL.Path, err)
			}
		},
	}
	if auth == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, _ := r.BasicAuth()
		ok, required := auth(u, p)
		if required && !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="tianyi-mount"`)
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
