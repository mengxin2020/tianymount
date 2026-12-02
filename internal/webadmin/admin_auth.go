package webadmin

import (
	"crypto/hmac"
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
