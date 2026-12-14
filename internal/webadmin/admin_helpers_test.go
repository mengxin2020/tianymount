package webadmin

import (
	"strings"
	"testing"
)

func TestNormPath(t *testing.T) {
	cases := map[string]string{
		"":                 "",
		"/":                "",
		"a/b":              "a/b",
		"/a//b/":           "a/b",
		"a/../b":           "b",
		"../../etc/passwd": "etc/passwd",
		`a\\b\\c`:          "a/b/c",
		"  /nas/媒体/  ":     "nas/媒体",
	}
	for in, want := range cases {
		if got := normPath(in); got != want {
			t.Errorf("normPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderIndexHTML(t *testing.T) {
	html := string((&Admin{}).renderIndexHTML())
	if strings.Contains(html, "<!--APP_JS-->") {
		t.Fatal("app.js placeholder was not replaced")
	}
	if !strings.Contains(html, "<script>") || !strings.Contains(html, "function applyStatus") {
		t.Fatal("app.js was not injected into index HTML")
	}
}
