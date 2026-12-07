package main

import (
	"strings"
	"testing"
)

func TestOneLineSanitizesLogInjection(t *testing.T) {
	in := "/_admin/api/\n[fake] success HTTP 200\r\nnext\tline"
	out := oneLine(in, 512)
	if out != "/_admin/api/ [fake] success HTTP 200  next line" {
		t.Fatalf("oneLine output = %q", out)
	}
}

func TestOneLineTruncatesRunes(t *testing.T) {
	out := oneLine("中文路径"+strings.Repeat("x", 600), 10)
	if len([]rune(out)) > 11 { // 10 字符 + 省略号
		t.Fatalf("not truncated: %d runes", len([]rune(out)))
	}
}

func TestRedactQueryHidesSecrets(t *testing.T) {
	raw := "path=%E5%AE%B6%E5%BA%AD%E4%BA%91&access_token=secret123&pass=abc&x=1"
	got := redactQuery(raw)
	want := "path=家庭云&access_token=***&pass=***&x=1"
	if got != want {
		t.Fatalf("redactQuery = %q, want %q", got, want)
	}
}
