package webadmin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"github.com/tianyi-mount/tianyi-mount/internal/fusemount"
	"github.com/tianyi-mount/tianyi-mount/internal/webdav"
)

//go:embed index.html
var indexHTML []byte

//go:embed login.html
var loginHTML []byte

//go:embed app.js
var appJS []byte

//go:embed favicon.png
var faviconPNG []byte

const adminCookieName = "tm_admin"
const adminCookieTTL = 30 * 24 * time.Hour

// Admin 网页管理台：扫码/密码登录、文件管理、WebDAV 设置、日志
type Admin struct {
	client         *cloud189.Client
	version        string
	started        time.Time
	logFile        string
	basePath       string // 飞牛统一网关前缀；为空表示直连端口模式
	davPort        string // WebDAV 实际监听端口，供管理页展示访问地址
	fuse           FuseController
	onRootChange   func(root string, readOnly bool)
	onFamilyChange func(enabled bool)
	onSpaceChange  func(familyID string)

	// 个人云 / 家庭云的独立文件浏览上下文（共享登录态，独立缓存）
	spaceMu     sync.Mutex
	personalCLI *cloud189.Client
	familyCLI   *cloud189.Client
	familyCLIID string

	mu        sync.Mutex
	status    string // idle / waiting / success / error
	qrPNG     []byte
	qrContent string
	qrAt      time.Time
	errMsg    string
	qrCancel  context.CancelFunc // 取消仍在轮询的二维码登录
	loginGen  uint64             // 登录代次，防止旧的扫码结果覆盖新登录态

	// 管理端会话：签名密钥与密码解耦，并保留服务端会话表以支持主动吊销
	authSecret [32]byte
	authMu     sync.Mutex
	sessions   map[string]int64 // token -> 过期时间（Unix 秒）

	// 管理端登录失败限流：同时覆盖 /api/auth 和 Basic 认证爆破
	loginMu    sync.Mutex
	loginFails map[string]*loginFailure
}

type loginFailure struct {
	count       int
	last        time.Time
	lockedUntil time.Time
}

// clientFor 按请求的 space 参数返回对应云空间的客户端。
// 未指定或 personal 用主客户端派生的个人云上下文；family 用家庭云上下文。
// FuseController 由平台相关实现提供 FUSE 挂载控制
type FuseController interface {
	FuseStatus() map[string]interface{}
	FuseMount(mountPoint string, allowOther bool) error
	FuseUnmount() error
	FuseApplyRoot() error
	// 按云空间独立挂载（个人云 / 家庭云），传 "family" 时操作家庭云挂载点
	FuseStatusFor(space string) map[string]interface{}
	FuseMountFor(space, mountPoint string, allowOther bool) error
	FuseUnmountFor(space string) error
}

// ResetSpaceClients 重新登录后清除派生客户端，避免缓存的云空间上下文沿用旧配置。
func (a *Admin) ResetSpaceClients() {
	a.spaceMu.Lock()
	a.personalCLI = nil
	a.familyCLI = nil
	a.familyCLIID = ""
	a.spaceMu.Unlock()
	// 换账号/切换空间后 WebDAV/FUSE 的家庭云上下文也必须重建
	if a.onSpaceChange != nil {
		_, fid := a.client.SpaceConfig()
		a.onSpaceChange(fid)
	}
}

// clientForSpace 按云空间返回对应客户端。
// personal 返回个人云上下文；family 返回家庭云上下文（fid 为空时依次回退：
// 全局配置的家庭 ID → 账号下第一个家庭）。
func (a *Admin) clientForSpace(space, fid string) *cloud189.Client {
	if space != "family" {
		// 显式个人云：无论当前全局配置是什么，都派生个人云上下文
		if a.client.IsFamily() {
			a.spaceMu.Lock()
			defer a.spaceMu.Unlock()
			if a.personalCLI == nil {
				a.personalCLI = a.client.ForSpace("personal", "")
			}
			return a.personalCLI
		}
		return a.client
	}
	if fid == "" {
		_, fid = a.client.SpaceConfig()
	}
	if fid == "" {
		// 家庭云栏未指定 family_id 时，自动取账号下第一个家庭
		if families, err := a.client.FamilyList(); err == nil && len(families) > 0 {
			fid = fmt.Sprint(families[0].FamilyID)
		}
	}
	if fid == "" {
		return a.client
	}
	a.spaceMu.Lock()
	defer a.spaceMu.Unlock()
	if a.familyCLI == nil || a.familyCLIID != fid {
		a.familyCLI = a.client.ForSpace("family", fid)
		a.familyCLIID = fid
	}
	return a.familyCLI
}

// clientFor 按请求的 space 参数返回对应云空间的客户端。
// 未指定或 personal 用主客户端派生的个人云上下文；family 用家庭云上下文。
func (a *Admin) clientFor(r *http.Request) *cloud189.Client {
	return a.clientForSpace(r.URL.Query().Get("space"), r.URL.Query().Get("family_id"))
}

func New(c *cloud189.Client, version string) *Admin {
	a := &Admin{client: c, version: version, started: time.Now(), status: "idle", davPort: "5255", sessions: make(map[string]int64), loginFails: make(map[string]*loginFailure)}
	if _, err := rand.Read(a.authSecret[:]); err != nil {
		// 极少数环境下系统随机数不可用；退化为时间+进程号，仍避免把密码本身用作密钥
		binary.LittleEndian.PutUint64(a.authSecret[:8], uint64(time.Now().UnixNano()))
		binary.LittleEndian.PutUint64(a.authSecret[8:16], uint64(os.Getpid()))
	}
	if c.IsLoggedIn() {
		a.status = "success"
	}
	return a
}

// SetLogFile 设置日志文件路径，供“日志”页查看
func (a *Admin) SetLogFile(p string) { a.logFile = p }

// SetBasePath 设置飞牛统一网关前缀（如 /app/tianymount）。
// 网关模式下浏览器看到的是 /app/<应用名>/...，页面里的 /_admin 请求必须带前缀。
func (a *Admin) SetBasePath(p string) { a.basePath = strings.TrimRight(p, "/") }

// SetDAVPort 设置 WebDAV 实际监听端口，供管理页展示与复制访问地址。
func (a *Admin) SetDAVPort(p string) {
	p = strings.TrimSpace(p)
	if p == "" {
		p = "5255"
	}
	a.davPort = p
}

func (a *Admin) webDAVPort() string {
	if a.davPort == "" {
		return "5255"
	}
	return a.davPort
}

// SetFuse 注入 FUSE 挂载控制器
func (a *Admin) SetFuse(f FuseController) { a.fuse = f }

// SetRootChangeHook 根目录变更后的回调（用于同步 WebDAV 与 FUSE）
func (a *Admin) SetRootChangeHook(f func(root string, readOnly bool)) { a.onRootChange = f }

// SetFamilyChangeHook 家庭云开关变化后的回调（用于同步 WebDAV 与 FUSE）
func (a *Admin) SetFamilyChangeHook(f func(enabled bool)) { a.onFamilyChange = f }

// SetSpaceChangeHook 云空间/家庭 ID 切换后的回调（重置 WebDAV/FUSE 的家庭云上下文）
func (a *Admin) SetSpaceChangeHook(f func(familyID string)) { a.onSpaceChange = f }

// AuthWebDAV 校验 WebDAV 基本认证；未配置用户名时 required=false（不启用认证）
func (a *Admin) AuthWebDAV(user, pass string) (ok bool, required bool) {
	wantUser, wantPass := a.client.WebDAVCredentials()
	if wantUser == "" {
		return true, false
	}
	// 历史配置若出现“有用户名、空密码”，拒绝所有请求而不是放行。
	if wantPass == "" {
		return false, true
	}
	uOK := subtle.ConstantTimeCompare([]byte(user), []byte(wantUser)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(pass), []byte(wantPass)) == 1
	return uOK && pOK, true
}

// Handler 返回 /_admin 路径的处理函数
func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_admin", a.handleIndex)
	mux.HandleFunc("/_admin/", a.handleIndex)
	mux.HandleFunc("/_admin/api/auth", a.csrfOnly(postOnly(a.apiAuth)))
	mux.HandleFunc("/_admin/api/admin-logout", a.guard(postOnly(a.apiAdminLogout)))
	mux.HandleFunc("/_admin/api/status", a.guard(a.apiStatus))
	mux.HandleFunc("/_admin/api/login/qr", a.guard(postOnly(a.apiLoginQR)))
	mux.HandleFunc("/_admin/api/login/password", a.guard(postOnly(a.apiLoginPassword)))
	mux.HandleFunc("/_admin/api/login/sms/prepare", a.guard(postOnly(a.apiLoginSMSPrepare)))
	mux.HandleFunc("/_admin/api/login/sms/send", a.guard(postOnly(a.apiLoginSMSSend)))
	mux.HandleFunc("/_admin/api/login/sms/submit", a.guard(postOnly(a.apiLoginSMSSubmit)))
	mux.HandleFunc("/_admin/api/login/captcha", a.guard(a.apiLoginCaptcha))
	mux.HandleFunc("/_admin/api/login/captcha/check", a.guard(postOnly(a.apiLoginCaptchaCheck)))
	mux.HandleFunc("/_admin/api/devicelock/sms/send", a.guard(postOnly(a.apiDeviceLockSMSSend)))
	mux.HandleFunc("/_admin/api/devicelock/sms/submit", a.guard(postOnly(a.apiDeviceLockSMSSubmit)))
	mux.HandleFunc("/_admin/api/devicelock/password", a.guard(postOnly(a.apiDeviceLockPassword)))
	mux.HandleFunc("/_admin/api/logout", a.guard(postOnly(a.apiLogout)))
	mux.HandleFunc("/_admin/api/qr.png", a.guard(a.apiQR))
	mux.HandleFunc("/_admin/api/quota", a.guard(a.apiQuota))
	mux.HandleFunc("/_admin/api/space", a.guard(a.apiSpace))
	mux.HandleFunc("/_admin/api/list", a.guard(a.apiList))
	mux.HandleFunc("/_admin/api/mkdir", a.guard(postOnly(a.apiMkdir)))
	mux.HandleFunc("/_admin/api/rename", a.guard(postOnly(a.apiRename)))
	mux.HandleFunc("/_admin/api/delete", a.guard(postOnly(a.apiDelete)))
	mux.HandleFunc("/_admin/api/move", a.guard(postOnly(a.apiMove)))
	mux.HandleFunc("/_admin/api/copy", a.guard(postOnly(a.apiCopy)))
	mux.HandleFunc("/_admin/api/transfer", a.guard(postOnly(a.apiTransfer)))
	mux.HandleFunc("/_admin/api/upload", a.guard(postOnly(a.apiUpload)))
	mux.HandleFunc("/_admin/api/download", a.guard(a.apiDownload))
	mux.HandleFunc("/_admin/api/settings", a.guard(a.apiSettings))
	mux.HandleFunc("/_admin/api/logs", a.guard(a.apiLogs))
	mux.HandleFunc("/_admin/api/logs/clear", a.guard(postOnly(a.apiLogsClear)))
	mux.HandleFunc("/_admin/api/browse", a.guard(a.apiBrowse))
	mux.HandleFunc("/_admin/api/fuse", a.guard(a.apiFuse))
	mux.HandleFunc("/_admin/api/fuse/mount", a.guard(postOnly(a.apiFuseMount)))
	mux.HandleFunc("/_admin/api/fuse/unmount", a.guard(postOnly(a.apiFuseUnmount)))
	mux.HandleFunc("/_admin/api/refresh", a.guard(postOnly(a.apiRefresh)))
	mux.HandleFunc("/_admin/api/update/check", a.guard(a.apiUpdateCheck))
	mux.HandleFunc("/_admin/api/update", a.guard(postOnly(a.apiUpdate)))
	return mux
}

// checkCSRF 校验写请求的自定义头与 Origin/Referer。
// 有副作用的接口统一要求 POST，GET/HEAD 保持幂等，避免绕过校验。
func checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	if r.Header.Get("X-Requested-With") != "tianyi-admin" {
		respondErr(w, http.StatusForbidden, errors.New("缺少 X-Requested-With 请求头"))
		return false
	}
	// 飞牛 App 在 NAS 本机反向代理管理页：请求来自 loopback，但 Host 被改写，
	// 浏览器 Origin/Referer 是代理入口域名，与 r.Host 不一致。
	// 外部跨站攻击不可能让请求从服务器本机发出，因此仅对 loopback 放宽 Host 匹配，
	// 同时仍要求 X-Requested-With 自定义头（跨站表单/脚本无法设置）。
	remoteIsLocal := false
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			remoteIsLocal = true
		}
	} else {
		// 飞牛统一网关通过 Unix Socket 转发，RemoteAddr 可能是 "@"、
		// "@abstract" 或 socket 文件路径；不是 host:port 即视为本机网关。
		// Host 由网关改写，按本机代理处理，但仍要求 X-Requested-With。
		remoteIsLocal = true
	}
	for _, header := range []string{"Origin", "Referer"} {
		value := r.Header.Get(header)
		if value == "" {
			continue
		}
		u, err := url.Parse(value)
		if err != nil {
			respondErr(w, http.StatusForbidden, errors.New("跨站请求被拒绝"))
			return false
		}
		if remoteIsLocal {
			// 本机代理：只要求来源确实是 http(s) URL，不校验 Host 是否一致
			if u.Scheme != "http" && u.Scheme != "https" {
				respondErr(w, http.StatusForbidden, errors.New("跨站请求被拒绝"))
				return false
			}
			continue
		}
		if !strings.EqualFold(u.Host, r.Host) {
			respondErr(w, http.StatusForbidden, errors.New("跨站请求被拒绝"))
			return false
		}
	}
	return true
}

func (a *Admin) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !a.checkAdmin(r) {
			// 不返回 WWW-Authenticate，避免浏览器弹出带用户名的 Basic 认证框
			respondErr(w, http.StatusUnauthorized, errors.New("需要登录管理页面"))
			return
		}
		// 家庭云开关属于内部状态，放在鉴权之后，避免未认证探测
		if r.URL.Query().Get("space") == "family" && !a.client.FamilyEnabled() {
			respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
			return
		}
		if !checkCSRF(w, r) {
			return
		}
		h(w, r)
		// 管理端写操作后清全部缓存：云 API 缓存（含所有派生客户端）、
		// WebDAV 路径/目录缓存、FUSE 目录缓存各自独立，缺一层都会在 TTL 内返回旧数据。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			cloud189.InvalidateAllClients()
			webdav.InvalidateCaches()
			fusemount.InvalidateCaches()
		}
	}
}

// csrfOnly 只做 CSRF 校验，不校验登录（用于登录接口本身）
func (a *Admin) csrfOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !checkCSRF(w, r) {
			return
		}
		h(w, r)
	}
}

// postOnly 限制有副作用的接口只接受 POST。
func postOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
			return
		}
		h(w, r)
	}
}

func serveFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(faviconPNG)
}

// withBasePath 给页面与脚本里的绝对路径补上网关前缀。
// 前端所有请求都走 /_admin/...，统一在这里改写，避免散落在几百行 JS 里。
func (a *Admin) withBasePath(data []byte) []byte {
	if a.basePath == "" {
		return data
	}
	out := bytes.ReplaceAll(data, []byte("/_admin"), []byte(a.basePath+"/_admin"))
	return bytes.ReplaceAll(out, []byte("/favicon.ico"), []byte(a.basePath+"/favicon.ico"))
}

func (a *Admin) renderIndexHTML() []byte {
	js := a.withBasePath(appJS)
	html := a.withBasePath(indexHTML)
	return bytes.Replace(html, []byte("<!--APP_JS-->"), append([]byte("<script>\n"), append(js, []byte("\n</script>")...)...), 1)
}

func (a *Admin) handleIndex(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_admin", "/_admin/", "/_admin/index.html":
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if !a.checkAdmin(r) {
		_, _ = w.Write(a.withBasePath(loginHTML))
		return
	}
	_, _ = w.Write(a.renderIndexHTML())
}

// Wrap 把管理界面挂载到现有 handler 前面
func (a *Admin) Wrap(next http.Handler) http.Handler {
	admin := a.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" || r.URL.Path == "/_admin/favicon.ico" {
			serveFavicon(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/_admin") {
			admin.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
