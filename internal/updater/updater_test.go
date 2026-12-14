package updater

import (
	"crypto/md5"
	"errors"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestCompareVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.0.2", "1.0.1", 1},
		{"1.0.2", "v1.0.2", 0},
		{"v1.1.0", "v1.0.9", 1},
		{"dev", "v1.0.0", -1},
		{"1.0.2+dirty", "1.0.2", 0},
	}
	for _, c := range cases {
		if got := CompareVersion(c.a, c.b); (got > 0) != (c.want > 0) || (got == 0) != (c.want == 0) {
			t.Errorf("CompareVersion(%q, %q) = %d, want sign %d", c.a, c.b, got, c.want)
		}
	}
}

func TestSelectAsset(t *testing.T) {
	suffix := AssetSuffixFor(runtime.GOARCH)
	if suffix == "" {
		t.Skipf("unsupported arch %s", runtime.GOARCH)
	}
	name := "tianymount_1.0.2" + suffix
	release := Release{
		TagName: "v1.0.2",
		Assets: []Asset{
			{Name: "tianyi-mount-linux-" + runtime.GOARCH, BrowserDownloadURL: "https://example.com/raw"},
			{Name: name, BrowserDownloadURL: "https://example.com/" + name},
		},
	}
	got, err := SelectAsset(release, runtime.GOARCH)
	if err != nil || got.Name != name {
		t.Fatalf("SelectAsset = %+v, %v", got, err)
	}
	if _, err := SelectAsset(Release{}, runtime.GOARCH); err == nil {
		t.Fatal("missing asset should return error")
	}
}

func TestCheckFromReleaseAPI(t *testing.T) {
	suffix := AssetSuffixFor(runtime.GOARCH)
	if suffix == "" {
		t.Skipf("unsupported arch %s", runtime.GOARCH)
	}
	name := "tianymount_9.9.9" + suffix
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/"+Repo+"/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(Release{
			TagName:     "v9.9.9",
			PublishedAt: "2026-12-07T00:00:00Z",
			HTMLURL:     "https://example.com/release",
			Assets:      []Asset{{Name: name, Size: 1, BrowserDownloadURL: "https://example.com/" + name}},
		})
	}))
	defer server.Close()

	old := APIBase
	APIBase = server.URL
	ResetCache()
	t.Cleanup(func() { APIBase = old; ResetCache() })

	status, err := Check("1.0.2", false)
	if err != nil {
		t.Fatal(err)
	}
	if !status.UpdateAvailable || status.LatestVersion != "9.9.9" || status.Asset != name {
		t.Fatalf("unexpected status: %+v", status)
	}
	if _, err := Check("1.0.2", false); err != nil {
		t.Fatal(err)
	}
	status, err = Check("1.0.2", false)
	if err != nil || !status.Cached {
		t.Fatalf("second check should be cached: %+v, %v", status, err)
	}
}

func TestVerifyManifest(t *testing.T) {
	app := []byte("app-tgz")
	sum := md5.Sum(app)
	manifest := []byte("version=1.0.3\nchecksum=" + hex.EncodeToString(sum[:]) + "\n")
	if err := verifyManifest(manifest, app, "1.0.3"); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	if err := verifyManifest(manifest, app, "1.0.2"); err == nil {
		t.Fatal("version mismatch accepted")
	}
	if err := verifyManifest(manifest, []byte("other"), "1.0.3"); err == nil {
		t.Fatal("checksum mismatch accepted")
	}
}

func TestVerifyDigest(t *testing.T) {
	sum := sha256.Sum256([]byte("binary"))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if err := verifyDigest(digest, sum[:]); err != nil {
		t.Fatalf("valid digest rejected: %v", err)
	}
	if err := verifyDigest("sha256:deadbeef", sum[:]); err == nil {
		t.Fatal("invalid digest accepted")
	}
}

func TestFindAppCenterCLI(t *testing.T) {
	old := lookPath
	defer func() { lookPath = old }()

	lookPath = func(string) (string, error) { return "/opt/fnos/bin/appcenter-cli", nil }
	if got := findAppCenterCLI(); got != "/opt/fnos/bin/appcenter-cli" {
		t.Fatalf("PATH lookup returned %q", got)
	}

	lookPath = func(string) (string, error) { return "", errors.New("not found") }
	if got := findAppCenterCLI(); got != "" {
		t.Fatalf("unexpected CLI fallback on test host: %q", got)
	}
}

func TestReinstallFPKRequiresCLI(t *testing.T) {
	if err := reinstallFPK("", "/tmp/test.fpk"); err == nil {
		t.Fatal("expected failure without appcenter-cli")
	}
}

func TestReinstallScriptCoversUpgradeSteps(t *testing.T) {
	for _, step := range []string{"uninstall", "install-fpk", " -e ", "start", "backup", "restore"} {
		if !strings.Contains(reinstallScript, step) {
			t.Errorf("reinstall script is missing step %q", step)
		}
	}
}
