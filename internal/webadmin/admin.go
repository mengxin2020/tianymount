package webadmin

import (
	"bytes"
	"crypto/subtle"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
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
	fuse           FuseController
	onRootChange   func(root string, readOnly bool)
	onFamilyChange func(enabled bool)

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
}

// clientFor 按请求的 space 参数返回对应云空间的客户端。
// 未指定或 personal 用主客户端派生的个人云上下文；family 用家庭云上下文。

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
}

func (a *Admin) clientFor(r *http.Request) *cloud189.Client {
	space := r.URL.Query().Get("space")
	fid := r.URL.Query().Get("family_id")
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

func New(c *cloud189.Client, version string) *Admin {
	a := &Admin{client: c, version: version, started: time.Now(), status: "idle"}
	if c.IsLoggedIn() {
		a.status = "success"
	}
	return a
}

// SetLogFile 设置日志文件路径，供“日志”页查看
func (a *Admin) SetLogFile(p string) { a.logFile = p }

// SetFuse 注入 FUSE 挂载控制器
func (a *Admin) SetFuse(f FuseController) { a.fuse = f }

// SetRootChangeHook 根目录变更后的回调（用于同步 WebDAV 与 FUSE）
func (a *Admin) SetRootChangeHook(f func(root string, readOnly bool)) { a.onRootChange = f }

// SetFamilyChangeHook 家庭云开关变化后的回调（用于同步 WebDAV 与 FUSE）
func (a *Admin) SetFamilyChangeHook(f func(enabled bool)) { a.onFamilyChange = f }

// AuthWebDAV 校验 WebDAV 基本认证；未配置用户名时 required=false（不启用认证）
func (a *Admin) AuthWebDAV(user, pass string) (ok bool, required bool) {
	wantUser, wantPass := a.client.WebDAVCredentials()
	if wantUser == "" {
		return true, false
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
	mux.HandleFunc("/_admin/api/auth", a.csrfOnly(a.apiAuth))
	mux.HandleFunc("/_admin/api/admin-logout", a.guard(a.apiAdminLogout))
	mux.HandleFunc("/_admin/api/status", a.guard(a.apiStatus))
	mux.HandleFunc("/_admin/api/login/qr", a.guard(a.apiLoginQR))
	mux.HandleFunc("/_admin/api/login/password", a.guard(a.apiLoginPassword))
	mux.HandleFunc("/_admin/api/login/token", a.guard(a.apiLoginToken))
	mux.HandleFunc("/_admin/api/logout", a.guard(a.apiLogout))
	mux.HandleFunc("/_admin/api/qr.png", a.guard(a.apiQR))
	mux.HandleFunc("/_admin/api/quota", a.guard(a.apiQuota))
	mux.HandleFunc("/_admin/api/space", a.guard(a.apiSpace))
	mux.HandleFunc("/_admin/api/list", a.guard(a.apiList))
	mux.HandleFunc("/_admin/api/mkdir", a.guard(a.apiMkdir))
	mux.HandleFunc("/_admin/api/rename", a.guard(a.apiRename))
	mux.HandleFunc("/_admin/api/delete", a.guard(a.apiDelete))
	mux.HandleFunc("/_admin/api/move", a.guard(a.apiMove))
	mux.HandleFunc("/_admin/api/copy", a.guard(a.apiCopy))
	mux.HandleFunc("/_admin/api/upload", a.guard(a.apiUpload))
	mux.HandleFunc("/_admin/api/download", a.guard(a.apiDownload))
	mux.HandleFunc("/_admin/api/settings", a.guard(a.apiSettings))
	mux.HandleFunc("/_admin/api/logs", a.guard(a.apiLogs))
	mux.HandleFunc("/_admin/api/logs/clear", a.guard(a.apiLogsClear))
	mux.HandleFunc("/_admin/api/browse", a.guard(a.apiBrowse))
	mux.HandleFunc("/_admin/api/fuse", a.guard(a.apiFuse))
	mux.HandleFunc("/_admin/api/fuse/mount", a.guard(a.apiFuseMount))
	mux.HandleFunc("/_admin/api/fuse/unmount", a.guard(a.apiFuseUnmount))
	mux.HandleFunc("/_admin/api/refresh", a.guard(a.apiRefresh))
	return mux
}

func (a *Admin) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Get("space") == "family" && !a.client.FamilyEnabled() {
			respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
			return
		}
		if !a.checkAdmin(r) {
			// 不返回 WWW-Authenticate，避免浏览器弹出带用户名的 Basic 认证框
			respondErr(w, http.StatusUnauthorized, errors.New("需要登录管理页面"))
			return
		}
		// CSRF 防护：写操作必须带自定义头，且 Origin/Referer（若存在）必须与当前 Host 一致
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Requested-With") != "tianyi-admin" {
				respondErr(w, http.StatusForbidden, errors.New("缺少 X-Requested-With 请求头"))
				return
			}
			for _, header := range []string{"Origin", "Referer"} {
				value := r.Header.Get(header)
				if value == "" {
					continue
				}
				u, err := url.Parse(value)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					respondErr(w, http.StatusForbidden, errors.New("跨站请求被拒绝"))
					return
				}
			}
		}
		h(w, r)
	}
}

// csrfOnly 只做方法与 CSRF 头校验，不校验登录（用于登录接口本身）
func (a *Admin) csrfOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Requested-With") != "tianyi-admin" {
				respondErr(w, http.StatusForbidden, errors.New("缺少 X-Requested-With 请求头"))
				return
			}
			for _, header := range []string{"Origin", "Referer"} {
				value := r.Header.Get(header)
				if value == "" {
					continue
				}
				u, err := url.Parse(value)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					respondErr(w, http.StatusForbidden, errors.New("跨站请求被拒绝"))
					return
				}
			}
		}
		h(w, r)
	}
}

func serveFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(faviconPNG)
}

func renderIndexHTML() []byte {
	return bytes.Replace(indexHTML, []byte("<!--APP_JS-->"), append([]byte("<script>\n"), append(appJS, []byte("\n</script>")...)...), 1)
}

func (a *Admin) handleIndex(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/_admin", "/_admin/", "/_admin/index.html":
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if !a.checkAdmin(r) {
		_, _ = w.Write(loginHTML)
		return
	}
	_, _ = w.Write(renderIndexHTML())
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
