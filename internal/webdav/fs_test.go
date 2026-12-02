package webdav

import (
	"testing"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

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

func TestCachedObjectPreservesModifyTime(t *testing.T) {
	original := &cloud189.File{ID: "id", Name: "a.bin", Size: 12, ModifyTime: "2026-10-24 11:48:06"}
	obj := cacheOf(original).object("a.bin")
	if got := obj.GetModifyTime(); got != "2026-10-24 11:48:06" {
		t.Fatalf("cached modify time = %q", got)
	}
	if got := obj.GetSize(); got != 12 {
		t.Fatalf("cached size = %d", got)
	}
}
