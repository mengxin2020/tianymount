package webadmin

import (
	"bytes"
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

func TestGatewayBasePathEmptyKeepsOriginal(t *testing.T) {
	a := &Admin{}
	if got := string(a.withBasePath(loginHTML)); got != string(loginHTML) {
		t.Fatal("direct-port mode should keep original HTML")
	}
	if got := string(a.renderIndexHTML()); !bytes.Contains([]byte(got), []byte("'/_admin/api/status'")) {
		t.Fatal("direct-port mode should keep unprefixed API paths")
	}
}
