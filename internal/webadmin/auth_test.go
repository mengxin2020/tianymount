package webadmin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
