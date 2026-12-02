package webadmin

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

//go:embed index.html
var indexHTML []byte

//go:embed login.html
var loginHTML []byte

//go:embed favicon.png
var faviconPNG []byte

const adminCookieName = "tm_admin"
const adminCookieTTL = 30 * 24 * time.Hour

// Admin 网页管理台：扫码/密码登录、文件管理、WebDAV 设置、日志
type Admin struct {
	client       *cloud189.Client
	version      string
	started      time.Time
	logFile      string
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

// FuseMount 供启动时自动挂载调用
func (a *Admin) FuseMount(mountPoint string, allowOther bool) error {
	if a.fuse == nil {
		return errors.New("当前平台不支持 FUSE")
	}
	return a.fuse.FuseMount(mountPoint, allowOther)
}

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

func (a *Admin) checkAdmin(r *http.Request) bool {
	pass := a.client.AdminPassword()
	if pass == "" {
		return true
	}
	if a.checkAuthCookie(r, pass) {
		return true
	}
	// 兼容 curl / WebDAV 风格的 Basic 认证
	_, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
}

func (a *Admin) cookieSig(exp int64, pass string) string {
	mac := hmac.New(sha256.New, []byte(pass))
	fmt.Fprintf(mac, "tm-admin|%d", exp)
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *Admin) checkAuthCookie(r *http.Request, pass string) bool {
	c, err := r.Cookie(adminCookieName)
	if err != nil {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	want := a.cookieSig(exp, pass)
	return subtle.ConstantTimeCompare([]byte(parts[1]), []byte(want)) == 1
}

func (a *Admin) setAuthCookie(w http.ResponseWriter, r *http.Request, pass string) {
	exp := time.Now().Add(adminCookieTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    fmt.Sprintf("%d.%s", exp, a.cookieSig(exp, pass)),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Now().Add(adminCookieTTL),
		MaxAge:   int(adminCookieTTL.Seconds()),
		Secure:   r.TLS != nil,
	})
}

func (a *Admin) apiAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	pass := a.client.AdminPassword()
	if pass == "" {
		respondOK(w, map[string]interface{}{"msg": "未启用管理密码"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(pass)) != 1 {
		respondErr(w, http.StatusUnauthorized, errors.New("密码错误"))
		return
	}
	a.setAuthCookie(w, r, pass)
	respondOK(w, map[string]interface{}{"msg": "登录成功"})
}

func (a *Admin) apiAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	respondOK(w, map[string]interface{}{"msg": "已退出管理登录"})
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
	_, _ = w.Write(indexHTML)
}

// ---- 状态与登录 ----

func (a *Admin) apiStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	status, errMsg := a.status, a.errMsg
	hasQR, qrAt := len(a.qrPNG) > 0, a.qrAt
	a.mu.Unlock()

	info := a.client.SessionInfo()
	webdavUser, _ := a.client.WebDAVCredentials()
	fileRoot, fileReadOnly := a.client.FileSettings()
	respondOK(w, map[string]interface{}{
		"logged_in":           info.LoggedIn,
		"status":              status,
		"error":               errMsg,
		"has_qr":              hasQR,
		"qr_ts":               qrAt.Unix(),
		"nick_name":           info.NickName,
		"login_name":          info.LoginName,
		"user_id":             info.UserID,
		"login_type":          info.LoginType,
		"webdav_user":         webdavUser,
		"webdav_enabled":      a.client.WebDAVEnabled(),
		"family_enabled":      a.client.FamilyEnabled(),
		"file_root":           fileRoot,
		"file_root_read_only": fileReadOnly,
		"admin_locked":        a.client.AdminPassword() != "",
		"version":             a.version,
		"uptime":              int64(time.Since(a.started).Seconds()),
		"log_file":            a.logFile,
	})
}

func (a *Admin) apiLoginQR(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.status == "waiting" && time.Since(a.qrAt) < 4*time.Minute {
		a.mu.Unlock()
		respondOK(w, map[string]interface{}{"msg": "二维码已生成，请直接扫码"})
		return
	}
	a.status = "waiting"
	a.errMsg = ""
	a.qrPNG = nil
	a.qrContent = ""
	a.qrAt = time.Now()
	a.mu.Unlock()

	go func() {
		err := a.client.QRLogin(func(content string) error {
			png, e := qrcode.Encode(content, qrcode.Medium, 320)
			if e != nil {
				return e
			}
			a.mu.Lock()
			a.qrContent = content
			a.qrPNG = png
			a.qrAt = time.Now()
			a.mu.Unlock()
			return nil
		}, 4*time.Minute)

		a.mu.Lock()
		if err != nil {
			a.status = "error"
			a.errMsg = err.Error()
		} else {
			a.status = "success"
			a.errMsg = ""
		}
		a.qrPNG = nil
		a.mu.Unlock()
	}()

	respondOK(w, map[string]interface{}{"msg": "正在获取二维码"})
}

func (a *Admin) apiQR(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	png := a.qrPNG
	a.mu.Unlock()
	if len(png) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (a *Admin) apiLoginPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		VCode    string `json:"vcode"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		respondErr(w, http.StatusBadRequest, errors.New("请填写账号和密码"))
		return
	}
	if err := a.client.PasswordLogin(req.Username, req.Password, strings.TrimSpace(req.VCode)); err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	respondOK(w, map[string]interface{}{"msg": "登录成功"})
}

func (a *Admin) apiLoginToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.client.SetTokens(req.AccessToken, req.RefreshToken); err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	respondOK(w, map[string]interface{}{"msg": "Token 导入成功"})
}

func (a *Admin) apiLogout(w http.ResponseWriter, r *http.Request) {
	if err := a.client.Logout(); err != nil {
		respondErr(w, http.StatusInternalServerError, err)
		return
	}
	a.mu.Lock()
	a.status = "idle"
	a.errMsg = ""
	a.qrPNG = nil
	a.qrContent = ""
	a.mu.Unlock()
	respondOK(w, map[string]interface{}{"msg": "已退出登录"})
}

func (a *Admin) apiRefresh(w http.ResponseWriter, r *http.Request) {
	if a.client.IsLoggedIn() {
		respondOK(w, map[string]interface{}{"msg": "登录状态正常"})
		return
	}
	err := a.client.RefreshSession()
	if err != nil {
		err = a.client.RefreshToken()
	}
	if err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	respondOK(w, map[string]interface{}{"msg": "登录状态已恢复"})
}

// ---- 文件管理 ----

type listItem struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime string `json:"mtime"`
	ID    string `json:"id"`
}

type opResult struct {
	Name  string `json:"name,omitempty"`
	Path  string `json:"path,omitempty"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Rapid bool   `json:"rapid,omitempty"`
	Msg   string `json:"msg,omitempty"`
}

func (a *Admin) apiQuota(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	var personal, family cloud189.SpaceUsage
	var err error
	if a.client.FamilyEnabled() {
		personal, family, err = cl.CapacityAll()
	} else {
		personal, err = cl.CapacityPersonal()
	}
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	total, used := personal.Total, personal.Used
	if cl.IsFamily() {
		total, used = family.Total, family.Used
	}
	respondOK(w, map[string]interface{}{
		"total": total, "used": used, "free": total - used,
		"personal": personal, "family": family,
	})
}

// apiSpace 云空间（个人云 / 家庭云）查询与切换
func (a *Admin) apiSpace(w http.ResponseWriter, r *http.Request) {
	space, familyID := a.client.SpaceConfig()
	if !a.client.FamilyEnabled() {
		respondOK(w, map[string]interface{}{
			"space": space, "family_id": familyID,
			"families": []interface{}{}, "family_enabled": false,
		})
		return
	}
	if r.Method == http.MethodGet {
		families, err := a.client.FamilyList()
		if err != nil {
			respondOK(w, map[string]interface{}{
				"space": space, "family_id": familyID,
				"families": []interface{}{}, "family_error": err.Error(),
			})
			return
		}
		respondOK(w, map[string]interface{}{
			"space": space, "family_id": familyID, "families": families, "family_enabled": true,
		})
		return
	}
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req struct {
		Space    string `json:"space"`
		FamilyID string `json:"family_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.EqualFold(req.Space, "family") && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	if err := a.client.SetSpace(req.Space, req.FamilyID); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	// 原根目录（如个人云的 nas）在新空间通常不存在，自动清空以免整个空间无法浏览
	root, readOnly := a.client.FileSettings()
	rootCleared := false
	if root != "" {
		if _, err := a.client.GetByPath(root); err != nil {
			_ = a.client.SetPathSettings("", readOnly)
			rootCleared = true
			if a.onRootChange != nil {
				a.onRootChange("", readOnly)
			}
		}
	}
	msg := "已切换云空间"
	if rootCleared {
		msg = "已切换云空间，原根目录在新空间不存在，已重置为整个云盘"
	}
	respondOK(w, map[string]interface{}{"space": req.Space, "family_id": req.FamilyID, "msg": msg, "root_cleared": rootCleared})
}

func (a *Admin) apiList(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	p := normPath(r.URL.Query().Get("path"))
	root, _ := cl.FileSettings()
	root = normPath(root)
	if root != "" {
		if p == "" {
			p = root
		}
		if !underCloudRoot(p, root) {
			respondErr(w, http.StatusForbidden, fmt.Errorf("已限制在 /%s 目录内", root))
			return
		}
	}
	objs, err := cl.ListByPath(p)
	if err != nil && p != "" && (root == "" || p == root) {
		// 路径在当前云空间不存在（例如刚从个人云切到家庭云，nas 不适用）：
		// 自动回退到当前空间根目录，避免文件页残留旧路径时报 not found。
		_, readOnly := cl.FileSettings()
		_ = cl.SetPathSettings("", readOnly)
		if a.onRootChange != nil {
			a.onRootChange("", readOnly)
		}
		p = ""
		objs, err = cl.ListByPath("")
	}
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	items := make([]listItem, 0, len(objs))
	for _, o := range objs {
		items = append(items, listItem{
			Name:  o.GetName(),
			Dir:   o.IsDir(),
			Size:  o.GetSize(),
			MTime: modTimeOf(o),
			ID:    o.GetID(),
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Dir != items[j].Dir {
			return items[i].Dir
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	respondOK(w, map[string]interface{}{"path": p, "items": items})
}

func (a *Admin) apiMkdir(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		respondErr(w, http.StatusBadRequest, errors.New("文件夹名称不合法"))
		return
	}
	if err := a.checkFilePath(cl, joinPath(normPath(req.Path), name)); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	if err := cl.Mkdir(joinPath(normPath(req.Path), name)); err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "已创建文件夹"})
}

func (a *Admin) apiRename(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	p := normPath(req.Path)
	name := strings.TrimSpace(req.Name)
	if p == "" {
		respondErr(w, http.StatusBadRequest, errors.New("不能重命名根目录"))
		return
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		respondErr(w, http.StatusBadRequest, errors.New("名称不合法"))
		return
	}
	if err := a.checkFilePath(cl, p); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	if err := cl.Rename(p, name); err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "已重命名"})
}

func (a *Admin) apiDelete(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	var req struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	if len(paths) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("未指定要删除的文件"))
		return
	}
	results := make([]opResult, 0, len(paths))
	for _, p := range paths {
		p = normPath(p)
		if p == "" {
			results = append(results, opResult{Path: p, Error: "不能删除根目录"})
			continue
		}
		if err := a.checkFilePath(cl, p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		if err := cl.Remove(p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
		} else {
			results = append(results, opResult{Path: p, OK: true})
		}
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiMove(w http.ResponseWriter, r *http.Request) {
	a.batchTransfer(w, r, false)
}

func (a *Admin) apiCopy(w http.ResponseWriter, r *http.Request) {
	a.batchTransfer(w, r, true)
}

func (a *Admin) batchTransfer(w http.ResponseWriter, r *http.Request, copyOp bool) {
	cl := a.clientFor(r)
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	var req struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
		Dst   string   `json:"dst"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	dst := normPath(req.Dst)
	if len(paths) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("未指定文件"))
		return
	}
	results := make([]opResult, 0, len(paths))
	for _, p := range paths {
		p = normPath(p)
		if err := a.checkFilePath(cl, p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		if err := a.checkFilePath(cl, dst); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		var err error
		if copyOp {
			err = cl.Copy(p, dst)
		} else {
			err = cl.Move(p, dst)
		}
		if err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
		} else {
			results = append(results, opResult{Path: p, OK: true})
		}
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiUpload(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	if !cl.IsLoggedIn() {
		respondErr(w, http.StatusUnauthorized, errors.New("尚未登录，请先扫码登录"))
		return
	}
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	dir := normPath(r.URL.Query().Get("path"))
	if err := a.checkFilePath(cl, dir); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	overwrite := r.URL.Query().Get("overwrite") != "0"
	dirID, err := cl.GetIDByPath(dir)
	if err != nil {
		respondErr(w, http.StatusBadGateway, fmt.Errorf("目标目录不可用: %w", err))
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		respondErr(w, http.StatusBadRequest, fmt.Errorf("请使用 multipart/form-data 上传: %w", err))
		return
	}
	tmpDir := os.TempDir()
	if v := os.Getenv("TIANYI_TMPDIR"); v != "" {
		tmpDir = v
	}
	results := make([]opResult, 0, 4)
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			respondErr(w, http.StatusBadRequest, perr)
			return
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			continue
		}
		name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		if name == "." || name == ".." || name == "/" {
			_ = part.Close()
			continue
		}
		tmp, terr := os.CreateTemp(tmpDir, "tianyi-admin-*")
		if terr != nil {
			_ = part.Close()
			respondErr(w, http.StatusInternalServerError, terr)
			return
		}
		tmpName := tmp.Name()
		_, cerr := io.Copy(tmp, part)
		_ = tmp.Close()
		_ = part.Close()
		if cerr != nil {
			_ = os.Remove(tmpName)
			results = append(results, opResult{Name: name, Error: cerr.Error()})
			continue
		}
		res, uerr := cl.UploadFromPath(tmpName, name, dirID, overwrite)
		_ = os.Remove(tmpName)
		if uerr != nil {
			results = append(results, opResult{Name: name, Error: uerr.Error()})
			continue
		}
		results = append(results, opResult{Name: name, OK: true, Rapid: res.Rapid, Msg: "上传完成"})
	}
	if len(results) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("没有收到文件"))
		return
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiDownload(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	p := normPath(r.URL.Query().Get("path"))
	if p == "" {
		respondErr(w, http.StatusBadRequest, errors.New("不能下载根目录"))
		return
	}
	if err := a.checkFilePath(cl, p); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	obj, err := cl.GetByPath(p)
	if err != nil {
		respondErr(w, http.StatusNotFound, err)
		return
	}
	if obj.IsDir() {
		respondErr(w, http.StatusBadRequest, errors.New("暂不支持下载文件夹"))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": obj.GetName()}))
	if size := obj.GetSize(); size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if err := cl.Download(obj.GetID(), w); err != nil {
		fmt.Fprintln(os.Stderr, "[admin] download", p, "failed:", err)
	}
}

// ---- 设置与日志 ----

func (a *Admin) apiSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		user, pass := a.client.WebDAVCredentials()
		fileRoot, fileReadOnly := a.client.FileSettings()
		respondOK(w, map[string]interface{}{
			"webdav_user":         user,
			"webdav_pass_set":     pass != "",
			"webdav_enabled":      a.client.WebDAVEnabled(),
			"family_enabled":      a.client.FamilyEnabled(),
			"file_root":           fileRoot,
			"file_root_read_only": fileReadOnly,
			"admin_locked":        a.client.AdminPassword() != "",
			"config_path":         cloud189.ConfigPath(),
			"log_file":            a.logFile,
		})
		return
	}
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req struct {
		Scope           string `json:"scope"`
		WebDAVUser      string `json:"webdav_user"`
		WebDAVPass      string `json:"webdav_pass"`
		ClearWebDAVPass bool   `json:"clear_webdav_pass"`
		WebDAVEnabled   *bool  `json:"webdav_enabled"`
		FamilyEnabled   *bool  `json:"family_enabled"`
		AdminPass       string `json:"admin_pass"`
		ClearAdminPass  bool   `json:"clear_admin_pass"`
		FileRoot        string `json:"file_root"`
		FileReadOnly    bool   `json:"file_root_read_only"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Scope == "" {
		req.Scope = "webdav"
	}
	adminChanged := false
	switch req.Scope {
	case "webdav":
		_, currentPass := a.client.WebDAVCredentials()
		newUser := strings.TrimSpace(req.WebDAVUser)
		newPass := currentPass
		if req.ClearWebDAVPass {
			newPass = ""
		} else if req.WebDAVPass != "" {
			newPass = req.WebDAVPass
		}
		if err := a.client.SetWebDAVCredentials(newUser, newPass); err != nil {
			respondErr(w, http.StatusInternalServerError, err)
			return
		}
		if req.WebDAVEnabled != nil {
			if err := a.client.SetWebDAVEnabled(*req.WebDAVEnabled); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
		}
	case "paths":
		fileRoot := normPath(req.FileRoot)
		if err := a.client.SetPathSettings(fileRoot, req.FileReadOnly); err != nil {
			respondErr(w, http.StatusInternalServerError, err)
			return
		}
		if a.onRootChange != nil {
			a.onRootChange(fileRoot, req.FileReadOnly)
		}
	case "family":
		if req.FamilyEnabled != nil {
			old := a.client.FamilyEnabled()
			if err := a.client.SetFamilyEnabled(*req.FamilyEnabled); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
			if a.onFamilyChange != nil && old != *req.FamilyEnabled {
				a.onFamilyChange(*req.FamilyEnabled)
			}
		}
	case "admin":
		if req.ClearAdminPass {
			if err := a.client.SetAdminPassword(""); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
			adminChanged = true
		} else if req.AdminPass != "" {
			if err := a.client.SetAdminPassword(req.AdminPass); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
			adminChanged = true
		}
	default:
		respondErr(w, http.StatusBadRequest, errors.New("未知的设置类型"))
		return
	}
	webdavUser, _ := a.client.WebDAVCredentials()
	fileRoot, fileReadOnly := a.client.FileSettings()
	respondOK(w, map[string]interface{}{
		"msg":                 "设置已保存，立即生效",
		"admin_changed":       adminChanged,
		"admin_locked":        a.client.AdminPassword() != "",
		"webdav_user":         webdavUser,
		"webdav_protect":      webdavUser != "",
		"webdav_enabled":      a.client.WebDAVEnabled(),
		"family_enabled":      a.client.FamilyEnabled(),
		"file_root":           fileRoot,
		"file_root_read_only": fileReadOnly,
	})
}

// apiBrowse 列出服务器目录（仅目录），供选择挂载点
func (a *Admin) apiBrowse(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		for _, cand := range []string{"/vol1", "/vol2", "/vol3", "/vol4"} {
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				p = cand
				break
			}
		}
		if p == "" {
			p = "/"
		}
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		respondErr(w, http.StatusBadRequest, errors.New("路径必须是绝对路径"))
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		respondErr(w, http.StatusBadRequest, fmt.Errorf("无法读取目录: %w", err))
		return
	}
	type dirItem struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := make([]dirItem, 0, 64)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs = append(dirs, dirItem{Name: e.Name(), Path: filepath.Join(p, e.Name())})
		if len(dirs) >= 500 {
			break
		}
	}
	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	respondOK(w, map[string]interface{}{
		"path":     p,
		"parent":   parent,
		"dirs":     dirs,
		"writable": isWritableDir(p),
	})
}

func isWritableDir(p string) bool {
	f, err := os.CreateTemp(p, ".tianyi-w-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func (a *Admin) apiFuse(w http.ResponseWriter, r *http.Request) {
	space := r.URL.Query().Get("space")
	if space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	data := map[string]interface{}{}
	if a.fuse == nil {
		data["supported"] = false
		data["mounted"] = false
		data["error"] = "当前平台不支持 FUSE"
	} else if space == "family" {
		for k, v := range a.fuse.FuseStatusFor("family") {
			data[k] = v
		}
	} else {
		for k, v := range a.fuse.FuseStatus() {
			data[k] = v
		}
	}
	mp, allow, auto := a.client.FuseSettings()
	if space == "family" {
		fmp, fallow := a.client.FamilyFuseSettings()
		if fmp == "" {
			fmp = "/vol1/1000/家庭云"
		}
		mp = fmp
		allow = fallow
		auto = false
	}
	if space == "family" {
		data["mountpoint"] = mp // 家庭云用独立默认位置，不受 Manager 初始 personal 路径影响
	} else if cur, _ := data["mountpoint"].(string); cur == "" {
		data["mountpoint"] = mp
	}
	data["allow_other_cfg"] = allow
	data["auto"] = auto
	respondOK(w, data)
}

func (a *Admin) apiFuseMount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.fuse == nil {
		respondErr(w, http.StatusBadRequest, errors.New("当前平台不支持 FUSE"))
		return
	}
	var req struct {
		MountPoint string `json:"mountpoint"`
		AllowOther bool   `json:"allow_other"`
		Auto       bool   `json:"auto"`
		Space      string `json:"space"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	req.MountPoint = strings.TrimSpace(req.MountPoint)
	if req.MountPoint == "" {
		respondErr(w, http.StatusBadRequest, errors.New("请填写挂载点目录"))
		return
	}
	clean := filepath.Clean(req.MountPoint)
	if req.Space == "family" {
		if err := a.fuse.FuseMountFor("family", clean, req.AllowOther); err != nil {
			respondErr(w, http.StatusBadRequest, err)
			return
		}
		if err := a.client.SetFamilyFuseSettings(clean, req.AllowOther); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save family fuse settings:", err)
		}
	} else {
		if err := a.fuse.FuseMount(clean, req.AllowOther); err != nil {
			respondErr(w, http.StatusBadRequest, err)
			return
		}
		if err := a.client.SetFuseSettings(clean, req.AllowOther, req.Auto); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save fuse settings:", err)
		}
	}
	respondOK(w, map[string]interface{}{"msg": "已挂载到 " + clean, "mountpoint": clean, "space": req.Space})
}

func (a *Admin) apiFuseUnmount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.fuse == nil {
		respondErr(w, http.StatusBadRequest, errors.New("当前平台不支持 FUSE"))
		return
	}
	// 可选：同时更新“开机自动挂载”配置
	var req struct {
		Auto  *bool  `json:"auto"`
		Space string `json:"space"`
	}
	if err := decodeJSON(r, &req); err == nil && req.Auto != nil && req.Space != "family" {
		mp, allow, _ := a.client.FuseSettings()
		if err := a.client.SetFuseSettings(mp, allow, *req.Auto); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save fuse auto:", err)
		}
	}
	if req.Space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	var err error
	if req.Space == "family" {
		err = a.fuse.FuseUnmountFor("family")
	} else {
		err = a.fuse.FuseUnmount()
	}
	if err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "已卸载", "space": req.Space})
}

func (a *Admin) apiLogs(w http.ResponseWriter, r *http.Request) {
	n := 200
	if v := r.URL.Query().Get("lines"); v != "" {
		if x, err := strconv.Atoi(v); err == nil && x > 0 && x <= 2000 {
			n = x
		}
	}
	lines, err := tailFile(a.logFile, n)
	if err != nil {
		respondErr(w, http.StatusNotFound, fmt.Errorf("读取日志失败: %w", err))
		return
	}
	respondOK(w, map[string]interface{}{"file": a.logFile, "lines": lines})
}

// apiLogsClear 清空日志文件（应用以 O_APPEND 方式写日志，截断是安全的）
func (a *Admin) apiLogsClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.logFile == "" {
		respondErr(w, http.StatusBadRequest, errors.New("未配置日志文件"))
		return
	}
	f, err := os.OpenFile(a.logFile, os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		respondErr(w, http.StatusInternalServerError, fmt.Errorf("清空日志失败: %w", err))
		return
	}
	_ = f.Close()
	fmt.Fprintln(os.Stderr, "[admin] 日志已清空")
	respondOK(w, map[string]interface{}{"msg": "日志已清空"})
}

func tailFile(p string, n int) ([]string, error) {
	if p == "" {
		return []string{}, nil
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	const maxRead = 512 * 1024
	start := st.Size() - maxRead
	if start < 0 {
		start = 0
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	text := string(data)
	if start > 0 {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return []string{}, nil
	}
	all := strings.Split(text, "\n")
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, nil
}

// ---- 工具函数 ----

func modTimeOf(o cloud189.Object) string {
	return o.GetModifyTime()
}

// underCloudRoot 判断云盘路径是否在限制目录内
func underCloudRoot(p, root string) bool {
	if root == "" {
		return true
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

// checkWritable 只读保护开启时禁止一切写操作
func (a *Admin) checkWritable() error {
	if a.client.FileReadOnly() {
		return errors.New("目录为只读，已禁止写入操作")
	}
	return nil
}

// checkFilePath 锁定模式下限制所有文件操作都在指定目录内
func (a *Admin) checkFilePath(cl *cloud189.Client, p string) error {
	root, _ := cl.FileSettings()
	root = normPath(root)
	if root == "" {
		return nil
	}
	if !underCloudRoot(normPath(p), root) {
		return fmt.Errorf("已限制在 /%s 目录内", root)
	}
	return nil
}

func normPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	clean := path.Clean("/" + p)
	return strings.TrimPrefix(clean, "/")
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func decodeJSON(r *http.Request, v interface{}) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("请求格式错误: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

func respondOK(w http.ResponseWriter, data interface{}) {
	writeJSON(w, map[string]interface{}{"ok": true, "data": data})
}

func respondErr(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "error": err.Error()})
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
