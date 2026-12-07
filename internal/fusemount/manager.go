//go:build linux

package fusemount

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

// Manager 管理进程内的 FUSE 挂载，供网页端启停
type Manager struct {
	client *cloud189.Client

	mu         sync.Mutex
	server     *fuse.Server
	mountPoint string
	initial    string
	since      time.Time
	allowOther bool
	lastErr    string
	mounting   bool // 仅用于阻止并发挂载，不阻塞状态查询
}

func (m *Manager) setLastErr(err error) {
	m.mu.Lock()
	m.lastErr = err.Error()
	m.mu.Unlock()
}

func NewManager(c *cloud189.Client, initialMountPoint string) *Manager {
	return &Manager{client: c, initial: initialMountPoint}
}

// FuseStatus 返回给网页端的状态
func (m *Manager) FuseStatus() map[string]interface{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, statErr := os.Stat("/dev/fuse")
	mp := m.mountPoint
	if mp == "" {
		mp = m.initial
	}
	active := mp != "" && isMountPoint(mp)
	st := map[string]interface{}{
		"supported": statErr == nil,
		// 以内核 mountinfo 为准，外部卸载后不再误报“已挂载”
		"mounted":     active,
		"active":      active,
		"mountpoint":  mp,
		"allow_other": m.allowOther,
		"error":       m.lastErr,
	}
	if !m.since.IsZero() {
		st["since"] = m.since.Unix()
	}
	return st
}

// fuseMountSource / fuseFSType 与 go-fuse 的 MountOptions{FsName, Name} 对应，
// 用于识别“本应用自己的”遗留挂载，避免误卸载其他文件系统。
const (
	fuseMountSource = "tianyi-mount"
	fuseFSType      = "fuse." + fuseMountSource
)

// FuseMount 挂载到指定目录（非阻塞，后台运行）。
// allowOther 按调用方配置生效；未开启时不会添加 allow_other 挂载选项。
func (m *Manager) FuseMount(mountPoint string, allowOther bool) error {
	mp := filepath.Clean(strings.TrimSpace(mountPoint))
	if mp == "" || mp == "/" || mp == "." {
		return errors.New("请填写有效的挂载点目录")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return errors.New("系统未提供 /dev/fuse，无法使用 FUSE 挂载")
	}

	// 只用一个短临界区阻止并发挂载；网络调用与实际 mount 不持锁，
	// 避免管理页 FuseStatus 在挂载期间被阻塞数秒。
	m.mu.Lock()
	if m.server != nil || m.mounting {
		m.mu.Unlock()
		return errors.New("已经挂载，请先卸载")
	}
	m.mounting = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.mounting = false
		m.mu.Unlock()
	}()

	// 只清理上次异常退出留下的“本应用”挂载。目标路径若被 bind mount、
	// 其他 FUSE 文件系统占用，必须报错让用户处理，绝不能替用户卸载。
	if isMountPoint(mp) && !isTianyiMount(mp) {
		err := fmt.Errorf("挂载点 %s 已被其他文件系统占用，请先卸载", mp)
		m.setLastErr(err)
		return err
	}
	if isTianyiMount(mp) {
		_ = syscall.Unmount(mp, syscall.MNT_DETACH)
		for i := 0; i < 20 && isTianyiMount(mp); i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if isTianyiMount(mp) {
			err := fmt.Errorf("挂载点 %s 仍被占用，无法重新挂载", mp)
			m.setLastErr(err)
			return err
		}
	}
	if err := os.MkdirAll(mp, 0755); err != nil {
		if st, serr := os.Stat(mp); serr != nil || !st.IsDir() {
			return fmt.Errorf("创建挂载点失败: %w", err)
		}
	}

	// 统一根目录：与 WebDAV/文件管理共用云盘路径。
	// 个人云根目录 ID 是 -11，家庭云根目录 ID 是空串，必须按当前空间取。
	rootID := m.client.RootID()
	rootPath := ""
	if cr, _ := m.client.FileSettings(); strings.Trim(cr, "/") != "" {
		rootPath = strings.Trim(cr, "/")
		obj, err := m.client.GetByPath(rootPath)
		if err != nil {
			return fmt.Errorf("云盘根目录 /%s 不可用: %w", rootPath, err)
		}
		if !obj.IsDir() {
			return fmt.Errorf("/%s 不是文件夹", rootPath)
		}
		rootID = obj.GetID()
	}
	root := &node{client: m.client, id: rootID, name: "/", isDir: true, path: rootPath, ino: inoOf(rootID)}
	ttl := 30 * time.Second
	opts := &fs.Options{
		AttrTimeout:  &ttl,
		EntryTimeout: &ttl,
		MountOptions: fuse.MountOptions{
			// 只有用户显式开启时才允许其他用户访问；默认不修改系统 user_allow_other 策略。
			AllowOther: allowOther,
			FsName:     fuseMountSource,
			Name:       fuseMountSource,
		},
	}
	server, err := fs.Mount(mp, root, opts)
	if err != nil {
		m.setLastErr(err)
		return fmt.Errorf("挂载失败: %w", err)
	}

	m.mu.Lock()
	m.server = server
	m.mountPoint = mp
	m.since = time.Now()
	m.allowOther = allowOther
	m.lastErr = ""
	m.mu.Unlock()

	go func(s *fuse.Server) {
		s.Wait()
		m.mu.Lock()
		if m.server == s {
			m.server = nil
		}
		m.mu.Unlock()
	}(server)
	return nil
}

// FuseUnmount 卸载。
// 若正在挂载中则短暂等待其结束，避免退出时忽略卸载、遗留失效挂载；
// 管理端交互仍可快速拿到“正在挂载中”提示（等待上限 5 秒）。
func (m *Manager) FuseUnmount() error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		if !m.mounting {
			break
		}
		m.mu.Unlock()
		if time.Now().After(deadline) {
			return errors.New("正在挂载中，请稍后再试")
		}
		time.Sleep(100 * time.Millisecond)
	}
	server := m.server
	mp := m.mountPoint
	m.mu.Unlock()

	if server == nil {
		if mp == "" {
			mp = m.initial
		}
		if mp != "" && isMountPoint(mp) {
			if !isTianyiMount(mp) {
				return fmt.Errorf("挂载点 %s 已挂载其他文件系统，未执行卸载", mp)
			}
			if err := syscall.Unmount(mp, syscall.MNT_DETACH); err != nil {
				return fmt.Errorf("卸载失败: %w", err)
			}
			m.mu.Lock()
			m.mountPoint = ""
			m.since = time.Time{}
			m.mu.Unlock()
			return nil
		}
		return errors.New("当前未挂载")
	}
	if err := server.Unmount(); err != nil {
		m.mu.Lock()
		m.lastErr = err.Error()
		m.mu.Unlock()
		return fmt.Errorf("卸载失败: %w", err)
	}
	m.mu.Lock()
	if m.server == server {
		m.server = nil
	}
	m.mountPoint = ""
	m.since = time.Time{}
	m.mu.Unlock()
	return nil
}

// FuseApplyRoot 根目录变化后按原挂载点重新挂载
func (m *Manager) FuseApplyRoot() error {
	m.mu.Lock()
	if m.mounting {
		m.mu.Unlock()
		return errors.New("正在挂载中，请稍后再试")
	}
	mp := m.mountPoint
	allow := m.allowOther
	m.mu.Unlock()
	if mp == "" || !isMountPoint(mp) {
		return nil
	}
	if err := m.FuseUnmount(); err != nil {
		return err
	}
	return m.FuseMount(mp, allow)
}

// CleanStale 清理上次进程遗留的挂载（应用重启后旧挂载已失效）
func (m *Manager) CleanStale() {
	m.mu.Lock()
	mp := m.mountPoint
	if mp == "" {
		mp = m.initial
	}
	active := m.server != nil
	m.mu.Unlock()
	if mp == "" || active {
		return
	}
	if isTianyiMount(mp) {
		_ = syscall.Unmount(mp, syscall.MNT_DETACH)
	}
}

// Wait 阻塞直到卸载（CLI 用）
func (m *Manager) Wait() {
	m.mu.Lock()
	server := m.server
	m.mu.Unlock()
	if server != nil {
		server.Wait()
	}
}

// Mount 阻塞式挂载，供命令行使用
func Mount(c *cloud189.Client, mountPoint string, allowOther bool) error {
	m := NewManager(c, mountPoint)
	if err := m.FuseMount(mountPoint, allowOther); err != nil {
		return err
	}
	m.Wait()
	return nil
}

var octalEscapeRE = regexp.MustCompile(`\\([0-7]{3})`)

func octalUnescape(s string) string {
	// mountinfo 的八进制转义是按字节的：多字节 UTF-8 路径（如中文）
	// 必须先把所有字节收集到 []byte，再一次解码为字符串，
	// 逐个 string(rune(byte)) 会把每个字节当码点，产生乱码。
	var out []byte
	last := 0
	for _, loc := range octalEscapeRE.FindAllStringIndex(s, -1) {
		out = append(out, s[last:loc[0]]...)
		v, err := strconv.ParseUint(s[loc[0]+1:loc[1]], 8, 8)
		if err != nil {
			out = append(out, s[loc[0]:loc[1]]...)
		} else {
			out = append(out, byte(v))
		}
		last = loc[1]
	}
	if last == 0 {
		return s
	}
	out = append(out, s[last:]...)
	return string(out)
}

// mountInfoFor 在 mountinfo 中查找路径对应的挂载类型与来源。
// mountinfo 格式：... 挂载点 ... - fstype source superoptions
func mountInfoFor(data, p string) (fstype, source string, found bool) {
	p = strings.TrimRight(p, "/")
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		// mountinfo 用八进制转义特殊字符（\040=空格、\011=Tab、\134=反斜杠等）
		mp := octalUnescape(fields[4])
		if strings.TrimRight(mp, "/") != p {
			continue
		}
		sep := -1
		for i, f := range fields {
			if f == "-" {
				sep = i
				break
			}
		}
		if sep < 0 || sep+2 >= len(fields) {
			return "", "", false
		}
		return octalUnescape(fields[sep+1]), octalUnescape(fields[sep+2]), true
	}
	return "", "", false
}

func isTianyiMountEntry(fstype, source string) bool {
	return fstype == fuseFSType && source == fuseMountSource
}

// isMountPoint 判断目录是否已经是一个挂载点
func isMountPoint(p string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	_, _, found := mountInfoFor(string(data), p)
	return found
}

// isTianyiMount 判断挂载点是否是本应用创建的 FUSE 挂载。
// 只有这种情况才允许在挂载前或清理时自动卸载。
func isTianyiMount(p string) bool {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	fstype, source, found := mountInfoFor(string(data), p)
	return found && isTianyiMountEntry(fstype, source)
}
