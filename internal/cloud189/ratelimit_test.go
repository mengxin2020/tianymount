package cloud189

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSpeed(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0},
		{"0", 0},
		{"  0 ", 0},
		{"10MB/s", 10 << 20},
		{"10 MB/s", 10 << 20},
		{"10mb/s", 10 << 20},
		{"512KB/s", 512 << 10},
		{"512kb", 512 << 10},
		{"2M", 2 << 20},
		{"1.5M", 1572864},
		{"10", 10},
		{"10B/s", 10},
	}
	for _, c := range cases {
		got, err := ParseSpeed(c.in)
		if err != nil {
			t.Errorf("ParseSpeed(%q) 意外报错: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("ParseSpeed(%q) = %d, 期望 %d", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"abc", "10XB", "-5M", "NaN", "Inf", "1.2.3M"} {
		if _, err := ParseSpeed(bad); err == nil {
			t.Errorf("ParseSpeed(%q) 应当报错", bad)
		}
	}
}

func TestThrottledReader(t *testing.T) {
	// 2MB/s：读 6MB 应耗时约 2 秒（首桶自带 2MB 免费额度，其余 4MB 按速率等待）
	const total = 6 << 20
	lim := newSpeedLimiter(2 << 20)
	tr := &throttledReader{r: bytes.NewReader(make([]byte, total)), limiter: lim}
	start := time.Now()
	n, err := io.Copy(io.Discard, tr)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("io.Copy 报错: %v", err)
	}
	if n != total {
		t.Fatalf("读取字节数 %d, 期望 %d", n, total)
	}
	if elapsed < 1500*time.Millisecond {
		t.Fatalf("限速未生效: 6MB @2MB/s 只耗时 %v", elapsed)
	}
	if elapsed > 6*time.Second {
		t.Fatalf("限速过度: 6MB @2MB/s 耗时 %v", elapsed)
	}
}

// 回归测试：单次 Read 交付字节数超过桶容量时，返回值绝不能被钳制。
// 旧实现把 n 压到 burst，调用方会把 p 中多出的字节当作未消费而丢弃，
// 造成静默数据丢失。
func TestThrottledReaderNoClamp(t *testing.T) {
	// 1KB/s（桶容量 1000）：一次 Read 交付 2000 字节——
	// 前 1000 用首桶免费额度，后 1000 按速率等待约 1 秒
	const total = 2000
	lim := newSpeedLimiter(1000)
	tr := &throttledReader{r: bytes.NewReader(make([]byte, total)), limiter: lim}
	buf := make([]byte, 4096)
	start := time.Now()
	n, err := tr.Read(buf)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Read 报错: %v", err)
	}
	if n != total {
		t.Fatalf("Read 返回 %d 字节, 期望 %d（返回值被钳制会导致数据丢失）", n, total)
	}
	if elapsed < 800*time.Millisecond {
		t.Fatalf("超出桶容量的部分未参与限速: %d 字节 @1KB/s 只耗时 %v", n, elapsed)
	}
}

func TestThrottledReaderPassthrough(t *testing.T) {
	want := "hello"
	tr := &throttledReader{r: strings.NewReader(want)}
	got, err := io.ReadAll(tr)
	if err != nil || string(got) != want {
		t.Fatalf("透传读取 = %q, %v", got, err)
	}
}

// newRateTestClient 构造带独立临时配置目录的测试客户端。
func newRateTestClient(t *testing.T) (*Client, func()) {
	t.Helper()
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() {}
}

func TestSetRateLimits(t *testing.T) {
	c, cleanup := newRateTestClient(t)
	defer cleanup()
	if err := c.SetRateLimits("10MB/s", "5MB/s"); err != nil {
		t.Fatalf("SetRateLimits 报错: %v", err)
	}
	dl, ul := c.RateLimits()
	if dl != "10MB/s" || ul != "5MB/s" {
		t.Fatalf("RateLimits = (%q, %q)", dl, ul)
	}
	if c.downloadLimiter() == nil || c.uploadLimiter() == nil {
		t.Fatal("设置限速后应存在限速器")
	}
	if err := c.SetRateLimits("0", ""); err != nil {
		t.Fatalf("清除限速报错: %v", err)
	}
	if c.downloadLimiter() != nil || c.uploadLimiter() != nil {
		t.Fatal("清除限速后限速器应为 nil")
	}
	if err := c.SetRateLimits("abc", ""); err == nil {
		t.Fatal("非法限速值应当报错")
	}
}

func TestSetRateLimitsPersistence(t *testing.T) {
	c, cleanup := newRateTestClient(t)
	defer cleanup()
	if err := c.SetRateLimits("1MB/s", "2MB/s"); err != nil {
		t.Fatalf("SetRateLimits 报错: %v", err)
	}
	snap := c.Config()
	if snap.RateLimitDownload != "1MB/s" || snap.RateLimitUpload != "2MB/s" {
		t.Fatalf("配置快照未保存: (%q, %q)", snap.RateLimitDownload, snap.RateLimitUpload)
	}
}
