package webadmin

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFavicon(t *testing.T) {
	a := &Admin{}
	h := a.Wrap(http.NotFoundHandler())

	for _, path := range []string{"/favicon.ico", "/_admin/favicon.ico"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
				t.Fatalf("Content-Type = %q, want image/png", ct)
			}
			if !bytes.Equal(rec.Body.Bytes(), faviconPNG) {
				t.Fatal("favicon body does not match embedded PNG")
			}
		})
	}
}
