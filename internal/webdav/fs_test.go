package webdav

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

func TestCreateOnResolveError(t *testing.T) {
	notFound := fmt.Errorf("wrapped: %w", cloud189.ErrChildNotFound)
	if !createOnResolveError(os.O_CREATE, notFound) {
		t.Fatal("child-not-found should allow create")
	}
	if !createOnResolveError(os.O_CREATE, os.ErrNotExist) {
		t.Fatal("os.ErrNotExist should allow create")
	}
	if createOnResolveError(os.O_CREATE, errors.New("network timeout")) {
		t.Fatal("network error must not be treated as missing file")
	}
	if createOnResolveError(os.O_RDONLY, notFound) {
		t.Fatal("create should require O_CREATE")
	}
}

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

// 顺序读跨越整个预取窗口时返回的数据必须与源文件逐字节一致。
// 早期实现只推进 pos 不推进 body，窗口耗尽后会从旧偏移继续读，导致文件损坏。
func TestPrefetchSequentialReadMatchesSource(t *testing.T) {
	data := make([]byte, 12*1024*1024+123) // 超过 4×2MB 的预取窗口
	for i := range data {
		data[i] = byte((i*31 + 7) % 251)
	}
	var opens int64
	f := &file{obj: &cloud189.File{ID: "f", Size: int64(len(data))}, size: int64(len(data))}
	f.download = func(_ string, off int64) (io.ReadCloser, error) {
		if off < 0 || off > int64(len(data)) {
			return nil, fmt.Errorf("invalid offset %d", off)
		}
		atomic.AddInt64(&opens, 1)
		return io.NopCloser(bytes.NewReader(data[off:])), nil
	}
	defer f.Close()

	buf := make([]byte, 32*1024)
	n, err := f.Read(buf[:1024])
	if err != nil || n != 1024 {
		t.Fatalf("first read = %d, %v", n, err)
	}
	// 等预取块全部就绪，保证测试稳定覆盖“缓存命中后 body 未推进”的路径
	deadline := time.Now().Add(3 * time.Second)
	for {
		f.chunkMu.RLock()
		count := len(f.chunks)
		f.chunkMu.RUnlock()
		if count == prefetchAheadMax || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	got := make([]byte, 0, len(data))
	got = append(got, buf[:n]...)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			got = append(got, buf[:n]...)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read failed at %d: %v", len(got), err)
		}
		if n == 0 {
			t.Fatal("read made no progress")
		}
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("sequential read corrupted: got %d bytes, want %d bytes", len(got), len(data))
	}
	if opens < 2 {
		t.Fatalf("expected a fresh stream after cache window was exhausted, opens=%d", opens)
	}
}

// Seek 与预取 goroutine 曾因锁顺序相反（mu→chunkMu vs chunkMu→mu）死锁。
// 并发压测应在限定时间内完成，否则视为死锁。
func TestConcurrentSeekAndPrefetchNoDeadlock(t *testing.T) {
	data := make([]byte, 12*1024*1024)
	f := &file{obj: &cloud189.File{ID: "f", Size: int64(len(data))}, size: int64(len(data))}
	f.download = func(_ string, off int64) (io.ReadCloser, error) {
		if off > int64(len(data)) {
			off = int64(len(data))
		}
		return io.NopCloser(bytes.NewReader(data[off:])), nil
	}
	defer f.Close()

	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for j := 0; j < 100; j++ {
					_, _ = f.Seek(int64((j*4097+g*12345)%len(data)), io.SeekStart)
				}
			}(g)
		}
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for j := 0; j < 40; j++ {
					f.startPrefetch(int64((j*1024*1024 + g) % len(data)))
					time.Sleep(time.Millisecond)
				}
			}(g)
		}
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Seek/prefetch deadlock detected")
	}
}

func TestPrefetchStopsAfterClose(t *testing.T) {
	f := &file{obj: &cloud189.File{ID: "f"}, size: 1 << 24}
	f.download = func(_ string, off int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(make([]byte, 2<<20))), nil
	}
	f.startPrefetch(0)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	// Close 之后再次调用不应启动新的 goroutine 或写入已清空的 chunks
	f.startPrefetch(0)
	f.chunkMu.RLock()
	defer f.chunkMu.RUnlock()
	if len(f.chunks) != 0 {
		t.Fatalf("chunks populated after close: %d", len(f.chunks))
	}
}

func TestPathCachePrefixAndGeneration(t *testing.T) {
	personal := "personal\x00"
	family := "family:123\x00"
	cases := []struct {
		key    string
		prefix string
	}{
		{personal + "\x00" + "nas/视频/a.mp4", personal + "\x00"},
		{family + "\x00" + "a.mp4", family + "\x00"},
		{personal + "\x00" + "a.mp4", personal + "\x00"},
	}
	for _, c := range cases {
		if got := prefixOfKey(c.key); got != c.prefix {
			t.Fatalf("prefixOfKey(%q) = %q, want %q", c.key, got, c.prefix)
		}
	}
	// 不同空间的代次互不影响
	p1, p2 := personal+"\x00", family+"\x00"
	g1, g2 := genOf(p1), genOf(p2)
	bumpGen(p1)
	if genOf(p1) != g1+1 || genOf(p2) != g2 {
		t.Fatal("generation should be per-prefix")
	}
}

func TestStorePathCacheAtRespectsGeneration(t *testing.T) {
	key := "personal\x00\x00test.txt"
	gen := genOf(prefixOfKey(key))
	storePathCacheAt(key, cachedObject{id: "old"}, gen)
	if _, ok := loadPathCache(key); !ok {
		t.Fatal("fresh entry should be readable")
	}
	bumpGen(prefixOfKey(key))
	storePathCacheAt(key, cachedObject{id: "stale"}, gen)
	v, ok := loadPathCache(key)
	if ok && v.id == "stale" {
		t.Fatal("stale in-flight result must not be stored after invalidation")
	}
}
