package cloud189

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMD5File(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "test.bin")
	data := []byte(strings.Repeat("hello tianyi ", 1000))
	if err := os.WriteFile(file, data, 0644); err != nil {
		t.Fatal(err)
	}
	got, err := md5File(file)
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum(data)
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if got != want {
		t.Errorf("md5File = %s, want %s", got, want)
	}
}

func TestSignatureAndEncrypt(t *testing.T) {
	sig := signatureOfHmac("secret", "key", "GET", "https://api.cloud.189.cn/listFiles.action", "Mon, 01 Jan 2024 00:00:00 GMT", "abc")
	if len(sig) != 40 {
		t.Errorf("signature length = %d, want 40", len(sig))
	}
	enc := aesECBEncrypt("name=test&size=1", "0123456789abcdef")
	if len(enc) == 0 || enc != strings.ToUpper(enc) {
		t.Errorf("invalid AES encryption: %s", enc)
	}
}

func TestConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	t.Setenv("TIANYI_CONFIG", p)
	c := &Config{AccessToken: "at", RefreshToken: "rt", UserFinger: "finger", LoginType: "qrcode"}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got.AccessToken != "at" || got.RefreshToken != "rt" || got.UserFinger != "finger" || got.LoginType != "qrcode" {
		t.Fatalf("config mismatch: %+v", got)
	}
}

func TestRespErr(t *testing.T) {
	var e RespErr
	if e.HasError() {
		t.Fatal("empty error should not report error")
	}
	e.ResCode = "UserInvalidOpenToken"
	e.ResMessage = "token invalid"
	if !e.HasError() || e.ErrorText() != "token invalid" {
		t.Fatalf("unexpected error: %+v", e)
	}
}

func TestParseModifyTime(t *testing.T) {
	got := ParseModifyTime("2026-12-01 18:30:00 +08")
	want := time.Date(2026, 12, 1, 18, 30, 0, 0, time.FixedZone("", 8*60*60))
	if !got.Equal(want) {
		t.Fatalf("ParseModifyTime = %s, want %s", got, want)
	}
	if got := ParseModifyTime("1764580200"); got.Unix() != 1764580200 {
		t.Fatalf("unix timestamp parse = %d", got.Unix())
	}
	if got := ParseModifyTime(""); got.IsZero() {
		t.Fatal("empty time should fall back to now")
	}
}

func TestLoadConfigStripsPlainPassword(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	t.Setenv("TIANYI_CONFIG", p)
	data := `{"username":"13800000000","password":"secret","access_token":"at"}`
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Username != "" || c.Password != "" {
		t.Fatalf("plain credentials were not stripped: %+v", c)
	}
	if c.AccessToken != "at" {
		t.Fatal("access token lost during migration")
	}
}

func TestListCacheHit(t *testing.T) {
	obj := &Folder{ID: "cached", Name: "cached"}
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{}, listCache: map[string]listCacheEntry{
		"parent": {objects: []Object{obj}, at: time.Now()},
	}}
	got, err := c.List("parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].GetID() != "cached" {
		t.Fatalf("cached list = %+v", got)
	}
}

func TestInvalidateListCache(t *testing.T) {
	c := &Client{
		mu:            &sync.RWMutex{},
		cfg:           &Config{},
		listCache:     map[string]listCacheEntry{"parent": {objects: []Object{}, at: time.Now()}},
		pathCache:     map[string]pathCacheEntry{"a/b": {id: "id", at: time.Now()}},
		downloadCache: map[string]downloadLink{"f": {url: "u", at: time.Now()}},
	}
	c.invalidateListCache()
	if len(c.listCache) != 0 || len(c.pathCache) != 0 || len(c.downloadCache) != 0 {
		t.Fatal("caches were not invalidated")
	}
}

func TestForSpaceFamily(t *testing.T) {
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{}, pathCache: map[string]pathCacheEntry{}, downloadCache: map[string]downloadLink{}, listCache: map[string]listCacheEntry{}}
	family := c.ForSpace("family", "123")
	if !family.IsFamily() {
		t.Fatal("derived client is not in family mode")
	}
	if family.Config().FamilyID != "123" || family.Config().CloudSpace != "family" {
		t.Fatalf("family config mismatch: %+v", family.Config())
	}
	if family.RootID() != "" {
		t.Fatalf("family root id = %q, want empty", family.RootID())
	}
}

func TestCASSliceSize(t *testing.T) {
	cases := []struct{ size, want int64 }{
		{1, 10 << 20},
		{999 << 20, 10 << 20},
		{10000 << 20, 20 << 20},
		{20000 << 20, 50 << 20},
	}
	for _, c := range cases {
		if got := casSliceSize(c.size); got != c.want {
			t.Errorf("casSliceSize(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

func TestCASSliceMD5SingleSlice(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "single.bin")
	data := []byte("tianyi cas single slice")
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	fileMD5, err := md5File(p)
	if err != nil {
		t.Fatal(err)
	}
	sliceMD5, err := casSliceMD5(p, int64(len(data)), fileMD5)
	if err != nil {
		t.Fatal(err)
	}
	if sliceMD5 != fileMD5 {
		t.Fatalf("sliceMD5 = %s, want %s", sliceMD5, fileMD5)
	}
}

func TestApplyTokenKeepsDerivedClientInSync(t *testing.T) {
	base := &Client{
		mu:            &sync.RWMutex{},
		cfg:           &Config{},
		token:         &TokenInfo{AccessToken: "old"},
		pathCache:     map[string]pathCacheEntry{},
		downloadCache: map[string]downloadLink{},
		listCache:     map[string]listCacheEntry{},
	}
	derived := base.ForSpace("personal", "")
	base.applyToken(TokenInfo{AccessToken: "new", SessionKey: "sk"})
	if derived.getTokenInfo().AccessToken != "new" || derived.getTokenInfo().SessionKey != "sk" {
		t.Fatalf("derived token not refreshed: %+v", derived.getTokenInfo())
	}
}

func TestNewWithCorruptConfigReturnsError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(p, []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIANYI_CONFIG", p)
	c, err := New(nil)
	if err == nil || c != nil {
		t.Fatalf("New(nil) with corrupt config = (%v, %v), want error", c, err)
	}
}

func TestGetEncryptedShortSessionSecret(t *testing.T) {
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{}, token: &TokenInfo{SessionSecret: "short"}}
	if _, err := c.getEncrypted("https://example.com", nil, nil); err == nil || !strings.Contains(err.Error(), "长度不足") {
		t.Fatalf("short session secret error = %v", err)
	}
}

func TestTokenSnapshotConcurrentWithApplyToken(t *testing.T) {
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{}, token: &TokenInfo{}}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				c.applyToken(TokenInfo{AccessToken: "at", SessionKey: "sk", SessionSecret: strings.Repeat("s", 16)})
				_ = c.tokenSnapshot()
				_ = c.Config()
			}
		}(i)
	}
	wg.Wait()
}

func TestPathCacheTTLAndCapacity(t *testing.T) {
	c := &Client{pathCache: map[string]pathCacheEntry{}}
	c.cachePath("a/b", "id")
	if got, ok := c.cachedPath("a/b"); !ok || got != "id" {
		t.Fatalf("cachedPath = %q, %v", got, ok)
	}
	c.pathCache["a/b"] = pathCacheEntry{id: "stale", at: time.Now().Add(-pathCacheTTL - time.Second)}
	if _, ok := c.cachedPath("a/b"); ok {
		t.Fatal("expired path cache entry still hit")
	}
	c.pathCache = map[string]pathCacheEntry{}
	for i := 0; i < pathCacheMax+10; i++ {
		c.cachePath(filepath.Join("p", string(rune('a'+i%26)), string(rune('a'+i/26))), "id")
	}
	if len(c.pathCache) > pathCacheMax {
		t.Fatalf("pathCache size = %d, want <= %d", len(c.pathCache), pathCacheMax)
	}
}

func TestFileDigestsSinglePass(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "multi.bin")
	// 12MB 跨过 10MB 分片边界，覆盖多片摘要计算
	data := []byte(strings.Repeat("0123456789abcdef", 12*1024*1024/16))
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
	fileMD5, sliceMD5, err := fileDigests(p, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum(data)
	if want := strings.ToUpper(hex.EncodeToString(sum[:])); fileMD5 != want {
		t.Fatalf("fileMD5 = %s, want %s", fileMD5, want)
	}
	slice := casSliceSize(int64(len(data)))
	partHash := md5.Sum(data[:slice])
	part2Hash := md5.Sum(data[slice:])
	joined := strings.ToUpper(hex.EncodeToString(partHash[:])) + "\n" + strings.ToUpper(hex.EncodeToString(part2Hash[:]))
	final := md5.Sum([]byte(joined))
	if want := strings.ToUpper(hex.EncodeToString(final[:])); sliceMD5 != want {
		t.Fatalf("sliceMD5 = %s, want %s", sliceMD5, want)
	}
}

func TestLoginEpochInvalidatesStaleLogin(t *testing.T) {
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	e1 := c.newLoginEpoch()
	if !c.validLoginEpoch(e1) {
		t.Fatal("current epoch should be valid")
	}
	c.newLoginEpoch()
	if c.validLoginEpoch(e1) {
		t.Fatal("stale epoch must be invalidated by a new login")
	}
}

func TestQRLoginWithCanceledContext(t *testing.T) {
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.QRLoginWithContext(ctx, nil, time.Second); err != context.Canceled {
		t.Fatalf("QRLoginWithContext err = %v, want context.Canceled", err)
	}
}

func TestSafeDownloadRedirectRejectsPrivateAddress(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"https://cdn.189.cn/file", false},
		{"http://127.0.0.1:8080/x", true},
		{"http://192.168.1.1/x", true},
		{"http://10.0.0.1/x", true},
	}
	for _, c := range cases {
		u, err := url.Parse(c.raw)
		if err != nil {
			t.Fatal(err)
		}
		got := safeDownloadRedirect(&http.Request{URL: u}, nil) != nil
		if got != c.want {
			t.Errorf("safeDownloadRedirect(%s) rejected=%v, want %v", c.raw, got, c.want)
		}
	}
}

func TestRequestSessionRefreshIsBounded(t *testing.T) {
	// New(&Config{...}) 会写 UserFinger 并落盘；必须隔离到临时配置，
	// 否则会覆盖用户真实的 ~/.tianyi-mount.json（丢失登录态）。
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	oldAPI := APIURL
	defer func() { APIURL = oldAPI }()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/getSessionForPC.action") || strings.HasSuffix(r.URL.Path, "/refreshToken.do") {
			_, _ = w.Write([]byte(`{"res_code":"UserInvalidOpenToken"}`))
			return
		}
		_, _ = w.Write([]byte(`{"userSessionBO is null"}`))
	}))
	defer srv.Close()
	APIURL = srv.URL

	c, err := New(&Config{AccessToken: "at", RefreshToken: "rt"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.requestWithRetry(srv.URL+"/listFiles.action", http.MethodGet, nil, nil, nil, 0); err == nil {
		t.Fatal("request should fail after bounded retries")
	}
	if calls > 20 {
		t.Fatalf("too many refresh attempts: %d", calls)
	}
}

func TestRefreshSessionRejectsStaleLogin(t *testing.T) {
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	oldAPI := APIURL
	defer func() { APIURL = oldAPI }()
	// 请求进入后、返回响应前切换账号（epoch 变化），旧响应不得写回 token。
	switched := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/getSessionForPC.action") {
			close(switched)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"res_code":0,"sessionKey":"new-key","sessionSecret":"new-secret0123456789","userId":"old-user"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":0,"accessToken":"new-at"}`))
	}))
	defer srv.Close()
	APIURL = srv.URL

	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	c.applyToken(TokenInfo{AccessToken: "at", RefreshToken: "rt"})
	done := make(chan error, 1)
	go func() { done <- c.RefreshSession() }()
	<-switched
	// 请求在途期间退出登录（递增 epoch 并清空 token）
	c.newLoginEpoch()
	c.applyToken(TokenInfo{})
	close(release)
	if err := <-done; err == nil {
		t.Fatal("stale refresh should be rejected")
	}
	snap := c.tokenSnapshot()
	if snap.SessionKey != "" || snap.UserID != "" {
		t.Fatalf("stale session written back: %+v", snap)
	}
}

func TestSaveTokensUsesRootConfig(t *testing.T) {
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	derived := c.ForSpace("family", "family-1")
	if derived.rootCfg != c.rootCfg {
		t.Fatal("derived client must share root config")
	}
	c.applyToken(TokenInfo{AccessToken: "at-new", RefreshToken: "rt-new"})
	derived.saveTokens()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccessToken != "at-new" || cfg.CloudSpace == "family" {
		t.Fatalf("root config polluted: %+v", cfg)
	}
}
