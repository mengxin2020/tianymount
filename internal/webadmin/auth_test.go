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

func TestAdminLoginRateLimit(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	mux := a.Handler()
	post := func(pass string) int {
		body, _ := json.Marshal(map[string]string{"password": pass})
		req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/auth", bytes.NewReader(body))
		req.Header.Set("X-Requested-With", "tianyi-admin")
		req.RemoteAddr = "203.0.113.20:12345"
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < maxLoginFailures; i++ {
		if code := post("wrong"); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, code)
		}
	}
	if code := post("strong-pass"); code != http.StatusTooManyRequests {
		t.Fatalf("correct password after lockout status = %d, want 429", code)
	}
}

func TestWebDAVRejectsEmptyPasswordWhenUserSet(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	if err := a.client.SetWebDAVCredentials("dav", ""); err == nil {
		t.Fatal("setting a username with empty password must fail")
	}
	// 历史配置即使绕过 setter，也不能用空密码通过认证。
	a.client.SetWebDAVCredentials("dav", "real-pass")
	_ = a.client.SetWebDAVCredentials("dav", "")
	// 上面的调用已被拒绝，这里直接验证配置仍为安全值。
	ok, required := a.AuthWebDAV("dav", "real-pass")
	if !ok || !required {
		t.Fatalf("valid WebDAV credentials rejected: ok=%v required=%v", ok, required)
	}
	ok, required = a.AuthWebDAV("dav", "")
	if ok || !required {
		t.Fatalf("empty WebDAV password accepted: ok=%v required=%v", ok, required)
	}
}

func TestAdminAllowsGatewaySocketOrigin(t *testing.T) {
	// 飞牛统一网关经 Unix Socket 转发，Origin 是 NAS 域名而非 r.Host。
	a := newTestAdmin(t, "strong-pass")
	body, _ := json.Marshal(map[string]string{"password": "strong-pass"})
	for _, remote := range []string{"@", "@fnos-gateway", "/var/apps/tianymount/target/app.sock"} {
		req := httptest.NewRequest(http.MethodPost, "http://unix/_admin/api/auth", bytes.NewReader(body))
		req.Header.Set("X-Requested-With", "tianyi-admin")
		req.Header.Set("Origin", "https://nas.example.com")
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		a.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("remote %q status = %d, want 200; body=%s", remote, rec.Code, rec.Body.String())
		}
	}
}

func TestAdminClientIPPrefersSocketForwardedHeader(t *testing.T) {
	cases := []struct {
		remote string
		xff    string
		real   string
		want   string
	}{
		{"203.0.113.9:1234", "9.9.9.9", "", "203.0.113.9"}, // TCP 不信任转发头
		{"@", "9.9.9.9, 10.0.0.1", "", "9.9.9.9"},
		{"@", "", "10.0.0.2", "10.0.0.2"},
		{"@", "not-an-ip", "", "@"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/_admin/api/status", nil)
		req.RemoteAddr = tc.remote
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		if tc.real != "" {
			req.Header.Set("X-Real-IP", tc.real)
		}
		if got := adminClientIP(req); got != tc.want {
			t.Errorf("remote=%q xff=%q => %q, want %q", tc.remote, tc.xff, got, tc.want)
		}
	}
}
