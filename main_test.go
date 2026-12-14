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
