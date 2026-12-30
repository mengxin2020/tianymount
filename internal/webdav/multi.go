package webdav

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"golang.org/x/net/webdav"
)

// familyPrefix 是 WebDAV 根目录下暴露家庭云的虚拟目录名。
// 例如：http://<NAS>:5255/家庭云/
const familyPrefix = "家庭云"

// shadowRecheckInterval 是「个人云根目录已有同名真实目录」检测的刷新周期。
// 用户可能在进程运行期间通过天翼 App 新建真实的「家庭云」文件夹，
// 检测结果不能终生有效，否则写入会被永久路由到虚拟家庭云目录。
const shadowRecheckInterval = 5 * time.Minute

// MultiFileSystem 把个人云作为 WebDAV 根，并挂载一个虚拟的「家庭云」子目录。
// 个人云与家庭云使用独立的云盘客户端，文件树和缓存互不污染。
type MultiFileSystem struct {
	personal      *FileSystem
	family        *FileSystem
	familyMu      sync.Mutex
	familyTried   bool
	familyEpoch   uint64 // 每次重置递增，丢弃网络调用期间的旧派生结果
	familyProvide func() *cloud189.Client
	shadowChecked    bool
	shadowed         bool // 个人云根目录已有同名「家庭云」真实目录
	shadowCheckedAt  time.Time
}

// NewMultiFileSystem 个人云作为根；familyProvider 按需返回家庭云客户端。
func NewMultiFileSystem(personal *cloud189.Client, familyProvider func() *cloud189.Client) *MultiFileSystem {
	return &MultiFileSystem{personal: NewFileSystem(personal), familyProvide: familyProvider}
}

// SetFamilyEnabled 在家庭云开关变化时重置缓存，使下次访问按最新状态重新派生。
func (m *MultiFileSystem) SetFamilyEnabled(enabled bool) {
	m.ResetFamily()
}

// ResetFamily 清除家庭云上下文，下次访问重新派生
// （换账号/换家庭/网络抖动后必须调用，否则会一直使用旧 familyID）。
func (m *MultiFileSystem) ResetFamily() {
	m.familyMu.Lock()
	m.familyTried = false
	m.family = nil
	m.familyEpoch++
	m.shadowChecked = false
	m.shadowed = false
	m.shadowCheckedAt = time.Time{}
	m.familyMu.Unlock()
}

func (m *MultiFileSystem) familyFS() *FileSystem {
	for {
		m.familyMu.Lock()
		if m.familyTried || m.family != nil {
			f := m.family
			m.familyMu.Unlock()
			return f
		}
		epoch := m.familyEpoch
		m.familyMu.Unlock()

		// provider 可能做 FamilyList 网络调用，必须在锁外执行，
		// 否则慢响应会让所有需要 familyMu 的 WebDAV 请求排队。
		if m.familyProvide == nil {
			return nil
		}
		c := m.familyProvide()
		if c == nil {
			return nil // 网络抖动时下次请求重试
		}
		fs := NewFileSystem(c)
		fs.SetReadOnly(m.personal.ReadOnly())

		m.familyMu.Lock()
		if m.familyEpoch != epoch {
			// 派生期间开关/账号已变化，丢弃旧客户端并按最新状态重试。
			m.familyMu.Unlock()
			continue
		}
		if m.family == nil {
			m.family = fs
			m.familyTried = true
		}
		result := m.family
		m.familyMu.Unlock()
		return result
	}
}

// SetBase / SetReadOnly 保持与原 FileSystem 一致的管理端接口。
// 根目录限制只作用于个人云；家庭云始终是整个云盘。
func (m *MultiFileSystem) SetBase(base string) { m.personal.SetBase(base) }
func (m *MultiFileSystem) Base() string        { return m.personal.Base() }
func (m *MultiFileSystem) SetReadOnly(ro bool) {
	m.personal.SetReadOnly(ro)
	if f := m.familyFS(); f != nil {
		f.SetReadOnly(ro)
	}
}

// familyVirtualEnabled 判断虚拟「家庭云」目录是否应该暴露。
// 若个人云根目录已有同名真实目录，则真实目录优先，不启用虚拟目录，
// 保证列表展示与 splitName 路由使用同一判定。
func (m *MultiFileSystem) familyVirtualEnabled() bool {
	if m.familyFS() == nil {
		return false
	}
	m.familyMu.Lock()
	checked, shadowed, epoch, at := m.shadowChecked, m.shadowed, m.familyEpoch, m.shadowCheckedAt
	m.familyMu.Unlock()
	if checked && time.Since(at) < shadowRecheckInterval {
		return !shadowed
	}

	// rootObject/cachedDirList 可能走云 API，必须在 familyMu 外执行。
	root, err := m.personal.rootObject()
	if err != nil {
		return !shadowed
	}
	objs, err := m.personal.cachedDirList(root.GetID())
	if err != nil {
		return !shadowed // 网络失败时下次请求重试，不改变现有可见性
	}
	shadow := false
	for _, o := range objs {
		if o.GetName() == familyPrefix {
			shadow = true
			break
		}
	}
	m.familyMu.Lock()
	// 检查期间若账号/开关变化或家庭云被关闭，丢弃旧结果。
	if m.familyEpoch != epoch || m.family == nil {
		m.familyMu.Unlock()
		return false
	}
	m.shadowed = shadow
	m.shadowChecked = true
	m.shadowCheckedAt = time.Now()
	shadowed = m.shadowed
	m.familyMu.Unlock()
	return !shadowed
}

// splitName 判断路径属于家庭云还是个人云，并返回去掉虚拟前缀后的子路径。
// 只有家庭云真的可用时才把同名前缀当成虚拟目录，
// 避免个人云根目录下真实存在的「家庭云」文件夹被遮蔽。
func (m *MultiFileSystem) splitName(name string) (bool, string) {
	name = strings.Trim(cleanPath(name), "/")
	if !m.familyVirtualEnabled() {
		return false, name
	}
	if name == familyPrefix {
		return true, ""
	}
	if strings.HasPrefix(name, familyPrefix+"/") {
		return true, strings.TrimPrefix(name, familyPrefix+"/")
	}
	return false, name
}

func (m *MultiFileSystem) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	family, sub := m.splitName(name)
	if !family {
		return m.personal.Mkdir(ctx, name, perm)
	}
	f := m.familyFS()
	if f == nil {
		return os.ErrNotExist
	}
	if sub == "" {
		return errors.New("cannot create family root")
	}
	return f.Mkdir(ctx, sub, perm)
}

func (m *MultiFileSystem) RemoveAll(ctx context.Context, name string) error {
	family, sub := m.splitName(name)
	if !family {
		return m.personal.RemoveAll(ctx, name)
	}
	f := m.familyFS()
	if f == nil {
		return os.ErrNotExist
	}
	if sub == "" {
		return errors.New("cannot remove family root")
	}
	return f.RemoveAll(ctx, sub)
}

func (m *MultiFileSystem) Rename(ctx context.Context, oldName, newName string) error {
	oldFamily, oldSub := m.splitName(oldName)
	newFamily, newSub := m.splitName(newName)
	if oldFamily != newFamily {
		return errors.New("不能跨空间移动或重命名")
	}
	if !oldFamily {
		return m.personal.Rename(ctx, oldName, newName)
	}
	f := m.familyFS()
	if f == nil {
		return os.ErrNotExist
	}
	if oldSub == "" || newSub == "" {
		return errors.New("cannot rename family root")
	}
	return f.Rename(ctx, oldSub, newSub)
}

func (m *MultiFileSystem) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	family, sub := m.splitName(name)
	if !family {
		return m.personal.Stat(ctx, name)
	}
	f := m.familyFS()
	if f == nil {
		return nil, os.ErrNotExist
	}
	fi, err := f.Stat(ctx, sub)
	if err != nil {
		return nil, err
	}
	if sub == "" {
		return &renamedInfo{FileInfo: fi, name: familyPrefix}, nil
	}
	return fi, nil
}

func (m *MultiFileSystem) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	family, sub := m.splitName(name)
	if family {
		f := m.familyFS()
		if f == nil {
			return nil, os.ErrNotExist
		}
		if sub == "" && flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
			return nil, errors.New("家庭云根目录不可写")
		}
		file, err := f.OpenFile(ctx, sub, flag, perm)
		if err != nil {
			return nil, err
		}
		if sub == "" {
			return &namedFile{File: file, name: familyPrefix}, nil
		}
		return file, nil
	}
	file, err := m.personal.OpenFile(ctx, name, flag, perm)
	if err != nil {
		return nil, err
	}
	// 根目录列表额外附加「家庭云」虚拟目录
	if cleanPath(name) == "" && flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) == 0 {
		return &multiRootDir{File: file, fs: m}, nil
	}
	return file, nil
}

// multiRootDir 在个人云根目录列表后追加家庭云虚拟目录。
type multiRootDir struct {
	webdav.File
	fs   *MultiFileSystem
	ents []os.FileInfo
	read int
}

func (d *multiRootDir) Readdir(count int) ([]os.FileInfo, error) {
	if d.ents == nil {
		ents, err := d.File.Readdir(-1)
		if err != nil {
			return nil, err
		}
		if d.fs.familyVirtualEnabled() {
			// familyVirtualEnabled 已排除同名真实目录，这里可安全追加虚拟目录
			ents = append(ents, virtualDirInfo{name: familyPrefix})
		}
		d.ents = ents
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

// namedFile 覆盖目录自身的显示名称，供 /家庭云/ 的 PROPFIND 使用。
type namedFile struct {
	webdav.File
	name string
}

func (f *namedFile) Stat() (os.FileInfo, error) {
	fi, err := f.File.Stat()
	if err != nil {
		return nil, err
	}
	return &renamedInfo{FileInfo: fi, name: f.name}, nil
}

func (f *namedFile) Readdir(count int) ([]os.FileInfo, error) {
	return f.File.Readdir(count)
}

type renamedInfo struct {
	os.FileInfo
	name string
}

func (i *renamedInfo) Name() string { return i.name }

type virtualDirInfo struct{ name string }

// 虚拟目录的 mtime 必须稳定，否则每次 PROPFIND 都让客户端缓存失效
var virtualDirModTime = time.Now()

func (v virtualDirInfo) Name() string       { return v.name }
func (v virtualDirInfo) Size() int64        { return 0 }
func (v virtualDirInfo) Mode() os.FileMode  { return os.ModeDir | 0555 }
func (v virtualDirInfo) ModTime() time.Time { return virtualDirModTime }
func (v virtualDirInfo) IsDir() bool        { return true }
func (v virtualDirInfo) Sys() interface{}   { return nil }

// 确保 MultiFileSystem 满足 webdav.FileSystem 接口。
var _ webdav.FileSystem = (*MultiFileSystem)(nil)
