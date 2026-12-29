package webadmin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGatewayBasePathRewritesFrontend(t *testing.T) {
	a := &Admin{}
	a.SetBasePath("/app/tianymount/")

	login := a.withBasePath(loginHTML)
	if !bytes.Contains(login, []byte("fetch('/app/tianymount/_admin/api/auth'")) {
		t.Fatal("login page should call the prefixed auth endpoint")
	}
	if bytes.Contains(login, []byte("href=\"/favicon.ico\"")) {
		t.Fatal("login page favicon should be prefixed")
	}

	index := a.renderIndexHTML()
	if bytes.Contains(index, []byte("<!--APP_JS-->")) {
		t.Fatal("inline script placeholder should be replaced")
	}
	if !bytes.Contains(index, []byte("api('/app/tianymount/_admin/api/status')")) {
		t.Fatal("admin script should call prefixed API paths")
	}
	if !bytes.Contains(index, []byte("/app/tianymount/favicon.ico")) {
		t.Fatal("admin page favicon should be prefixed")
	}
	if bytes.Contains(index, []byte("api('/_admin/api/status')")) {
		t.Fatal("unprefixed API path should not remain")
	}
}

func TestDAVPortExposedToFrontend(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	a.SetDAVPort("5256")
	mux := a.Handler()
	for _, path := range []string{"/_admin/api/status", "/_admin/api/settings"} {
		req := httptest.NewRequest(http.MethodGet, "http://nas:8055"+path, nil)
		req.SetBasicAuth("", "strong-pass")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, body = %s", path, rec.Code, rec.Body.String())
		}
		var resp struct {
			Data map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if got := resp.Data["dav_port"]; got != "5256" {
			t.Errorf("GET %s dav_port = %v, want 5256", path, got)
		}
	}
	a.SetDAVPort("")
	if got := a.webDAVPort(); got != "5255" {
		t.Errorf("empty port should fall back to 5255, got %q", got)
	}
}

func TestGatewayBasePathEmptyKeepsOriginal(t *testing.T) {
	a := &Admin{}
	if got := string(a.withBasePath(loginHTML)); got != string(loginHTML) {
		t.Fatal("direct-port mode should keep original HTML")
	}
	if got := string(a.renderIndexHTML()); !bytes.Contains([]byte(got), []byte("'/_admin/api/status'")) {
		t.Fatal("direct-port mode should keep unprefixed API paths")
	}
}
