package webadmin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

func TestSetAuthCookieIsSessionCookie(t *testing.T) {
	a := &Admin{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin", nil)

	a.setAuthCookie(rec, req, "test-pass")

	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %d, want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != adminCookieName {
		t.Fatalf("cookie name = %s", c.Name)
	}
	if c.MaxAge != 0 {
		t.Fatalf("MaxAge = %d, want session cookie", c.MaxAge)
	}
	if !c.Expires.IsZero() {
		t.Fatalf("Expires = %s, want session cookie", c.Expires)
	}
	if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags = HttpOnly:%v SameSite:%v", c.HttpOnly, c.SameSite)
	}
	setCookie := rec.Header().Get("Set-Cookie")
	if strings.Contains(setCookie, "Expires=") || strings.Contains(setCookie, "Max-Age=") {
		t.Fatalf("session cookie has persistent attributes: %s", setCookie)
	}
}

func newTestAdmin(t *testing.T, pass string) *Admin {
	t.Helper()
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := cloud189.New(&cloud189.Config{AdminPass: pass})
	if err != nil {
		t.Fatal(err)
	}
	return New(c, "test")
}

func TestAdminLoginAndLogoutRevokesSession(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	mux := a.Handler()

	body, _ := json.Marshal(map[string]string{"password": "strong-pass"})
	req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/auth", bytes.NewReader(body))
	req.Header.Set("X-Requested-With", "tianyi-admin")
	req.Header.Set("Origin", "http://nas:8055")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body = %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]

	authed := httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin/api/status", nil)
	authed.AddCookie(cookie)
	if !a.checkAdmin(authed) {
		t.Fatal("valid session cookie was rejected")
	}

	logout := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/admin-logout", nil)
	logout.AddCookie(cookie)
	logout.Header.Set("X-Requested-With", "tianyi-admin")
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, logout)
	if rec2.Code != http.StatusOK {
		t.Fatalf("logout status = %d", rec2.Code)
	}
	if a.checkAdmin(authed) {
		t.Fatal("session still valid after logout")
	}
}

func TestAdminWithoutPasswordDeniesAccess(t *testing.T) {
	a := newTestAdmin(t, "")
	req := httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin/api/status", nil)
	if a.checkAdmin(req) {
		t.Fatal("empty admin password must not grant access")
	}
}

func TestAdminPasswordCannotBeCleared(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	body, _ := json.Marshal(map[string]interface{}{"scope": "admin", "clear_admin_pass": true})
	req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/settings", bytes.NewReader(body))
	req.Header.Set("X-Requested-With", "tianyi-admin")
	req.SetBasicAuth("", "strong-pass")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("clear admin password status = %d, want 400", rec.Code)
	}
	if a.client.AdminPassword() != "strong-pass" {
		t.Fatal("admin password was cleared")
	}
}

func TestAdminRejectsMissingCSRFFromCrossOrigin(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	body, _ := json.Marshal(map[string]string{"password": "strong-pass"})
	req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/auth", bytes.NewReader(body))
	req.Header.Set("X-Requested-With", "tianyi-admin")
	req.Header.Set("Origin", "http://evil.example")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want 403", rec.Code)
	}
}

func TestAdminAllowsLocalReverseProxyOrigin(t *testing.T) {
	// 飞牛 App 在本机反向代理管理页：请求来自 loopback，
	// Host 被改写、Origin 是代理入口域名，应允许（仍要求 X-Requested-With）。
	a := newTestAdmin(t, "strong-pass")
	body, _ := json.Marshal(map[string]string{"password": "strong-pass"})
	req := httptest.NewRequest(http.MethodPost, "http://tianymount-main.mengxin20.fnos.net/_admin/api/auth", bytes.NewReader(body))
	req.Header.Set("X-Requested-With", "tianyi-admin")
	req.Header.Set("Origin", "https://office.app.5ddd.com:35421")
	req.Header.Set("Referer", "https://office.app.5ddd.com:35421/_admin")
	req.RemoteAddr = "[::1]:37566"
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("local reverse proxy status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminRejectsRemoteCrossOriginEvenWithHeader(t *testing.T) {
	// 非本机请求即使带了 X-Requested-With，跨域 Origin 仍须拒绝
	a := newTestAdmin(t, "strong-pass")
	body, _ := json.Marshal(map[string]string{"password": "strong-pass"})
	req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/auth", bytes.NewReader(body))
	req.Header.Set("X-Requested-With", "tianyi-admin")
	req.Header.Set("Origin", "https://evil.example")
	req.RemoteAddr = "203.0.113.9:12345"
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote cross-origin status = %d, want 403", rec.Code)
	}
}
