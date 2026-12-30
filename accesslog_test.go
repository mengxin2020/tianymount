package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type failAfterReader struct {
	data []byte
	done bool
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, errors.New("broken body")
	}
	r.done = true
	return copy(p, r.data), errors.New("broken body")
}

func (r *failAfterReader) Close() error { return nil }

func TestCaptureParamsRestoresBodyOnReadError(t *testing.T) {
	want := `{"path":"abc"}`
	r := &http.Request{
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		ContentLength: int64(len(want)),
		Body:          &failAfterReader{data: []byte(want)},
	}
	captureParams(r)
	got, err := io.ReadAll(r.Body)
	if err != nil || string(got) != want {
		t.Fatalf("restored body = %q, err = %v, want %q", got, err, want)
	}
}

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

func TestAdminPathStripsGatewayPrefix(t *testing.T) {
	cases := map[string]string{
		"/_admin/api/status":                    "/_admin/api/status",
		"/app/tianymount/_admin/api/status":     "/_admin/api/status",
		"/app/custom/_admin/api/status":         "/_admin/api/status",
		"/app/tianymount/_admin/":               "/_admin/",
		"/app/tianymount/favicon.ico":           "/app/tianymount/favicon.ico",
		"/_admin":                               "/_admin",
	}
	for in, want := range cases {
		if got := adminPath(in); got != want {
			t.Errorf("adminPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// 飞牛统一网关模式下 accessLog 看到的路径带 /app/<应用名> 前缀，
// 高频轮询（status/logs/qr.png/auth）同样必须跳过，否则每 10 秒刷一条日志。
func TestClassifyOpSkipsPollingUnderGatewayPrefix(t *testing.T) {
	for _, path := range []string{
		"/_admin/api/status",
		"/app/tianymount/_admin/api/status",
	} {
		op, record := classifyOp(logKindAdmin, httptest.NewRequest(http.MethodGet, path, nil))
		if record {
			t.Errorf("classifyOp(%q) record = true, want false (应跳过轮询日志)", path)
		}
		if op != "查询运行状态" {
			t.Errorf("classifyOp(%q) op = %q, want 查询运行状态", path, op)
		}
	}
}
