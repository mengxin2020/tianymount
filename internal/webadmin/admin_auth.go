package webadmin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxLoginFailures   = 5
	loginLockDuration  = time.Minute
	loginFailureTTL    = 24 * time.Hour
	loginFailureMaxIPs = 1000
)

// adminClientIP 取 RemoteAddr。TCP 部署下不使用可伪造的 X-Forwarded-For；
// Unix Socket（飞牛统一网关）下所有请求 RemoteAddr 都是 "@"，此时才信任
// 本机网关注入的转发头，避免所有用户共用一个登录失败限流桶。
func adminClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		for _, header := range []string{"X-Forwarded-For", "X-Real-IP"} {
			value := strings.TrimSpace(r.Header.Get(header))
			if value == "" {
				continue
			}
			if i := strings.IndexByte(value, ','); i >= 0 {
				value = strings.TrimSpace(value[:i])
			}
			if net.ParseIP(value) != nil {
				return value
			}
		}
		host = r.RemoteAddr
	}
	return strings.Trim(host, "[]")
}

// loginAllowed 检查该来源是否因连续失败被临时锁定；返回剩余锁定时间。
func (a *Admin) loginAllowed(key string) (bool, time.Duration) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	f := a.loginFails[key]
	if f == nil {
		return true, 0
	}
	now := time.Now()
	if !f.lockedUntil.IsZero() {
		if now.Before(f.lockedUntil) {
			return false, f.lockedUntil.Sub(now)
		}
		delete(a.loginFails, key)
		return true, 0
	}
	if now.Sub(f.last) > loginFailureTTL {
		delete(a.loginFails, key)
	}
	return true, 0
}

func (a *Admin) recordLoginFailure(key string) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if a.loginFails == nil {
		a.loginFails = make(map[string]*loginFailure)
	}
	now := time.Now()
	f := a.loginFails[key]
	if f == nil || now.Sub(f.last) > loginFailureTTL {
		f = &loginFailure{}
		a.loginFails[key] = f
	}
	f.count++
	f.last = now
	if f.count >= maxLoginFailures {
		f.lockedUntil = now.Add(loginLockDuration)
		f.count = 0
	}
	// 防止长期运行下被大量来源撑爆内存。
	if len(a.loginFails) > loginFailureMaxIPs {
		for k, v := range a.loginFails {
			if now.Sub(v.last) > loginFailureTTL {
				delete(a.loginFails, k)
			}
		}
		// 突发大量新来源时旧条目都还在 TTL 内，整体丢弃避免无界增长。
		if len(a.loginFails) > loginFailureMaxIPs*4 {
			a.loginFails = make(map[string]*loginFailure)
		}
	}
}

func (a *Admin) clearLoginFailures(key string) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	delete(a.loginFails, key)
}

// checkAdmin 校验管理端身份。
// 密码为空时不再直接放行：启动网页服务时由 main.ensureAdminPassword 生成管理密码。
func (a *Admin) checkAdmin(r *http.Request) bool {
	pass := a.client.AdminPassword()
	if pass == "" {
		return false
	}
	if a.checkAuthCookie(r, pass) {
		return true
	}
	// 兼容 curl / WebDAV 风格的 Basic 认证；同样纳入失败限流。
	_, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	key := adminClientIP(r)
	if allowed, _ := a.loginAllowed(key); !allowed {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1 {
		a.clearLoginFailures(key)
		return true
	}
	a.recordLoginFailure(key)
	return false
}

// passwordFingerprint 用于把 Cookie 与当前密码绑定；改密码后旧 Cookie 立即失效。
func passwordFingerprint(pass string) string {
	sum := sha256.Sum256([]byte(pass))
	return hex.EncodeToString(sum[:])
}

// cookieSig 使用进程随机密钥而非密码本身做 HMAC，避免弱密码被离线爆破。
func (a *Admin) cookieSig(exp int64, token, pass string) string {
	mac := hmac.New(sha256.New, a.authSecret[:])
	fmt.Fprintf(mac, "tm-admin|%d|%s|%s", exp, token, passwordFingerprint(pass))
	return hex.EncodeToString(mac.Sum(nil))
}

func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// 退化路径仅影响会话不可预测性，不让登录流程完全不可用
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func (a *Admin) checkAuthCookie(r *http.Request, pass string) bool {
	c, err := r.Cookie(adminCookieName)
	if err != nil {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 3)
	if len(parts) != 3 {
		return false
	}
	exp, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	token, sig := parts[1], parts[2]
	want := a.cookieSig(exp, token, pass)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return false
	}
	// 服务端会话表：退出登录后同一 Cookie 立即失效（浏览器会话 Cookie 本身也可能被复制）
	a.authMu.Lock()
	sessionExp, ok := a.sessions[token]
	if ok && sessionExp < time.Now().Unix() {
		delete(a.sessions, token)
		ok = false
	}
	a.authMu.Unlock()
	return ok
}

func (a *Admin) setAuthCookie(w http.ResponseWriter, r *http.Request, pass string) {
	exp := time.Now().Add(adminCookieTTL).Unix()
	token := randomToken()
	a.authMu.Lock()
	if a.sessions == nil {
		a.sessions = make(map[string]int64)
	}
	// 顺带清理过期会话，避免长期运行无界增长
	now := time.Now().Unix()
	for t, e := range a.sessions {
		if e < now {
			delete(a.sessions, t)
		}
	}
	a.sessions[token] = exp
	a.authMu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    fmt.Sprintf("%d.%s.%s", exp, token, a.cookieSig(exp, token, pass)),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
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
		respondErr(w, http.StatusServiceUnavailable, errors.New("管理密码未初始化，请重启服务"))
		return
	}
	key := adminClientIP(r)
	if allowed, retry := a.loginAllowed(key); !allowed {
		secs := int(retry.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		respondErr(w, http.StatusTooManyRequests, fmt.Errorf("密码尝试次数过多，请 %d 秒后重试", secs))
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Password), []byte(pass)) != 1 {
		a.recordLoginFailure(key)
		respondErr(w, http.StatusUnauthorized, errors.New("密码错误"))
		return
	}
	a.clearLoginFailures(key)
	a.setAuthCookie(w, r, pass)
	respondOK(w, map[string]interface{}{"msg": "登录成功"})
}

func (a *Admin) apiAdminLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	// 在删除客户端 Cookie 的同时吊销服务端会话
	if c, err := r.Cookie(adminCookieName); err == nil {
		parts := strings.SplitN(c.Value, ".", 3)
		if len(parts) == 3 {
			a.authMu.Lock()
			delete(a.sessions, parts[1])
			a.authMu.Unlock()
		}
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
