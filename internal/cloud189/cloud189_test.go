package cloud189

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPartSize(t *testing.T) {
	cases := []struct{ size, want int64 }{
		{0, 1 << 20},
		{10 << 20, 1 << 20},
		{30 << 20, 1 << 20},
		{30<<20 + 1, 2 << 20},
		{100 << 20, 2 << 20},
		{200 << 20, 5 << 20},
		{1 << 30, 10 << 20},
	}
	for _, c := range cases {
		if got := partSize(c.size); got != c.want {
			t.Errorf("partSize(%d) = %d, want %d", c.size, got, c.want)
		}
	}
}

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
	c := &Client{listCache: map[string]listCacheEntry{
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
		listCache: map[string]listCacheEntry{"parent": {objects: []Object{}, at: time.Now()}},
		pathCache: map[string]string{"a/b": "id"},
	}
	c.invalidateListCache()
	if len(c.listCache) != 0 || len(c.pathCache) != 0 {
		t.Fatal("caches were not invalidated")
	}
}

func TestForSpaceFamily(t *testing.T) {
	c := &Client{cfg: &Config{}, pathCache: map[string]string{}, downloadCache: map[string]downloadLink{}, listCache: map[string]listCacheEntry{}}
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
		cfg:           &Config{},
		token:         &TokenInfo{AccessToken: "old"},
		pathCache:     map[string]string{},
		downloadCache: map[string]downloadLink{},
		listCache:     map[string]listCacheEntry{},
	}
	derived := base.ForSpace("personal", "")
	base.applyToken(TokenInfo{AccessToken: "new", SessionKey: "sk"})
	if derived.getTokenInfo().AccessToken != "new" || derived.getTokenInfo().SessionKey != "sk" {
		t.Fatalf("derived token not refreshed: %+v", derived.getTokenInfo())
	}
}
