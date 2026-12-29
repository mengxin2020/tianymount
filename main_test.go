package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebDAVWriteMethodCoversStateChangingMethods(t *testing.T) {
	writes := []string{"PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "POST", "PATCH", "LOCK", "UNLOCK", "MKCALENDAR", "ACL"}
	for _, m := range writes {
		if !webdavWriteMethod(m) {
			t.Errorf("%s should be treated as write method", m)
		}
	}
	reads := []string{"GET", "HEAD", "OPTIONS", "PROPFIND", "REPORT"}
	for _, m := range reads {
		if webdavWriteMethod(m) {
			t.Errorf("%s should not be treated as write method", m)
		}
	}
}

func TestNormalizeGatewayPrefix(t *testing.T) {
	cases := map[string]string{
		"/app/tianymount":  "/app/tianymount",
		"/app/tianymount/": "/app/tianymount",
		"app/tianymount//": "/app/tianymount",
		"":                 "/app/tianymount",
		"  /app/custom/  ": "/app/custom",
	}
	for in, want := range cases {
		if got := normalizeGatewayPrefix(in); got != want {
			t.Errorf("normalizeGatewayPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDAVPortFromAddr(t *testing.T) {
	cases := map[string]string{
		":5255":          "5255",
		":5256":          "5256",
		"0.0.0.0:8080":   "8080",
		"127.0.0.1:5257": "5257",
		"[::]:5258":      "5258",
		"5259":           "5259",
		":05260":         "5260",
		":+5261":         "5261",
		":0":             "5255",
		":65536":         "5255",
		":abc":           "5255",
		"":               "5255",
	}
	for in, want := range cases {
		if got := davPortFromAddr(in); got != want {
			t.Errorf("davPortFromAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDefaultDAVAddr(t *testing.T) {
	t.Setenv("TIANYI_DAV_ADDR", "")
	t.Setenv("TIANYI_DAV_PORT", "")
	if got := defaultDAVAddr(); got != ":5255" {
		t.Errorf("defaultDAVAddr() = %q, want :5255", got)
	}
	t.Setenv("TIANYI_DAV_PORT", "5256")
	if got := defaultDAVAddr(); got != ":5256" {
		t.Errorf("defaultDAVAddr() with port = %q, want :5256", got)
	}
	t.Setenv("TIANYI_DAV_ADDR", "0.0.0.0:5257")
	if got := defaultDAVAddr(); got != "0.0.0.0:5257" {
		t.Errorf("defaultDAVAddr() with addr = %q, want 0.0.0.0:5257", got)
	}
}

func TestGatewayPrefixHandlerStripsPrefix(t *testing.T) {
	var gotPath string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
	})
	h := gatewayPrefixHandler("/app/tianymount", next)

	cases := []struct{ path, want string }{
		{"/app/tianymount", "/_admin/"},
		{"/app/tianymount/", "/_admin/"},
		{"/app/tianymount/_admin/api/status", "/_admin/api/status"},
		{"/app/tianymount/favicon.ico", "/favicon.ico"},
		{"/_admin/api/status", "/_admin/api/status"},
		{"/", "/_admin/"},
	}
	for _, tc := range cases {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tc.path, nil))
		if gotPath != tc.want {
			t.Errorf("path %q -> %q, want %q", tc.path, gotPath, tc.want)
		}
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unexpected path status = %d, want 404", rec.Code)
	}
}
