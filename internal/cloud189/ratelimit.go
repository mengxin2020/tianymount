package cloud189

import (
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"golang.org/x/time/rate"
)

// ParseSpeed 解析限速字符串为每秒字节数（0 表示不限速）。
// 支持格式："" / "0"（不限速）、"10MB/s"、"10 MB/s"、"512KB/s"、"2M"、"1.5M"、纯数字（字节/秒）。
// 返回的值经过上溢保护，异常巨大的输入不会造成溢出。
func ParseSpeed(s string) (int64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, "/s")
	s = strings.TrimSuffix(s, "/S")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ToLower(s)
	if s == "" || s == "0" || s == "off" || s == "关闭" {
		return 0, nil
	}
	unit := int64(1)
	num := s
	switch {
	case strings.HasSuffix(s, "tb"):
		unit, num = 1<<40, s[:len(s)-2]
	case strings.HasSuffix(s, "gb"):
		unit, num = 1<<30, s[:len(s)-2]
	case strings.HasSuffix(s, "mb"):
		unit, num = 1<<20, s[:len(s)-2]
	case strings.HasSuffix(s, "m"):
		unit, num = 1<<20, s[:len(s)-1]
	case strings.HasSuffix(s, "kb"):
		unit, num = 1<<10, s[:len(s)-2]
	case strings.HasSuffix(s, "k"):
		unit, num = 1<<10, s[:len(s)-1]
	case strings.HasSuffix(s, "b"):
		num = s[:len(s)-1]
	}
	num = strings.TrimSpace(num)
	f, err := strconv.ParseFloat(num, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("无法解析限速值 %q（示例：10MB/s、512KB/s、0）", s)
	}
	v := f * float64(unit)
	if v > math.MaxInt64 {
		return math.MaxInt64, nil
	}
	return int64(v), nil
}

// newSpeedLimiter 按每秒字节数创建令牌桶；bps<=0 返回 nil（不限速）。
// 桶容量等于速率，保证整秒粒度内平滑发送，且任意单次等待不超过 1 秒。
func newSpeedLimiter(bps int64) *rate.Limiter {
	if bps <= 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(bps), int(bps))
}

// throttledReader 用令牌桶限制读取速度；limiter 为 nil 时原样透传。
// 单次 Read 拆分为不超过桶容量的分片，逐片等待令牌，避免大缓冲请求被拒。
type throttledReader struct {
	r       io.Reader
	limiter *rate.Limiter
}

func (t *throttledReader) Read(p []byte) (int, error) {
	if t.limiter == nil {
		return t.r.Read(p)
	}
	// 先读后按实际交付字节数等待令牌：
	// CDN/TCP 的单次 Read 返回字节数远小于请求长度（可能只有几十 KB），
	// 若按请求长度预扣令牌会造成大量浪费，等效速度远低于限速值。
	n, err := t.r.Read(p)
	if n > 0 {
		// WaitN 要求 n 不超过桶容量：超出时按桶容量分片逐段等待。
		// 绝不能因此修改返回值 n——底层 reader 已前进 n 字节，
		// 调用方（io.Copy/http transport）若按更小的 n 推进，
		// p 中多出的字节会被当作未消费而丢弃，造成静默数据丢失。
		burst := t.limiter.Burst()
		if burst <= 0 {
			return n, err // 无有效桶容量，无法限速，透传
		}
		for remaining := n; remaining > 0; remaining -= burst {
			wait := remaining
			if wait > burst {
				wait = burst
			}
			if werr := t.limiter.WaitN(context.Background(), wait); werr != nil {
				if err == nil {
					return n, werr
				}
				break // 底层已有错误，如实返回底层错误
			}
		}
	}
	return n, err
}

func (t *throttledReader) Close() error {
	if c, ok := t.r.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// mustParseSpeed 配置值解析失败按不限速处理：配置来自已校验的保存流程或
// 配置文件，坏值不至于让下载/上传瘫痪。
func mustParseSpeed(s string) int64 {
	bps, err := ParseSpeed(s)
	if err != nil {
		return 0
	}
	return bps
}

// downloadLimiter 返回全局下载限速器（未配置时为 nil）。
// 限速器在 New 时按配置急切初始化、仅由 SetRateLimits 原子替换，
// 所有空间上下文共享同一指针，不做懒加载。
func (c *Client) downloadLimiter() *rate.Limiter {
	return c.dlLimiter.Load()
}

// uploadLimiter 返回全局上传限速器（未配置时为 nil）。
func (c *Client) uploadLimiter() *rate.Limiter {
	return c.ulLimiter.Load()
}

// SetRateLimits 保存全局上传/下载限速（空串或 0 表示不限速），保存后立即生效。
func (c *Client) SetRateLimits(dl, ul string) error {
	dl, ul = strings.TrimSpace(dl), strings.TrimSpace(ul)
	if _, err := ParseSpeed(dl); err != nil {
		return fmt.Errorf("下载限速格式错误: %w", err)
	}
	if _, err := ParseSpeed(ul); err != nil {
		return fmt.Errorf("上传限速格式错误: %w", err)
	}
	if err := c.updateConfig(func(cfg *Config) {
		cfg.RateLimitDownload, cfg.RateLimitUpload = dl, ul
	}); err != nil {
		return err
	}
	c.dlLimiter.Store(newSpeedLimiter(mustParseSpeed(dl)))
	c.ulLimiter.Store(newSpeedLimiter(mustParseSpeed(ul)))
	return nil
}

// RateLimits 读取当前限速设置（原始字符串）。
func (c *Client) RateLimits() (dl, ul string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.RateLimitDownload, c.cfg.RateLimitUpload
}
