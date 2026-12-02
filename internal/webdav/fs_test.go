package webdav

import "testing"

func TestCleanPath(t *testing.T) {
	cases := map[string]string{
		"":                  "",
		"/":                 "",
		"/nas":              "nas",
		"/a/../b":           "b",
		"a//b/":             "a/b",
		"/../../etc/passwd": "etc/passwd",
	}
	for in, want := range cases {
		if got := cleanPath(in); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}
