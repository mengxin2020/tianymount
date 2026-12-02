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
	"net/http"
	"strconv"
	"strings"
	"time"
)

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
	// 兼容 curl / WebDAV 风格的 Basic 认证
	_, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(p), []byte(pass)) == 1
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
