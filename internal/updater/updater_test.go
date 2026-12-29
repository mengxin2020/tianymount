package updater

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func okResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}
}

func TestNormalizeGHProxy(t *testing.T) {
	cases := map[string]string{
		"":                          "",
		"off":                       "",
		"none":                      "",
		"0":                         "",
		"false":                     "",
		"direct":                    "",
		"http://gh-proxy.org/":      "", // 拒绝明文代理
		"https://gh-proxy.org":      "https://gh-proxy.org/",
		"https://gh-proxy.org/":     "https://gh-proxy.org/",
		"  https://gh-proxy.net// ": "https://gh-proxy.net/",
	}
	for in, want := range cases {
		if got := normalizeGHProxy(in); got != want {
			t.Errorf("normalizeGHProxy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProxiedURL(t *testing.T) {
	old := ghProxy
	t.Cleanup(func() { ghProxy = old })

	ghProxy = DefaultGHProxy
	cases := map[string]string{
		"https://api.github.com/repos/mengxin2020/tianymount/releases/latest":
			"https://gh-proxy.org/https://api.github.com/repos/mengxin2020/tianymount/releases/latest",
		"https://github.com/mengxin2020/tianymount/releases/download/v1.0.4/a.fpk":
			"https://gh-proxy.org/https://github.com/mengxin2020/tianymount/releases/download/v1.0.4/a.fpk",
		"https://example.com/file": "https://example.com/file",
	}
	for in, want := range cases {
		if got := proxiedURL(in); got != want {
			t.Errorf("proxiedURL(%q) = %q, want %q", in, got, want)
		}
	}
	ghProxy = ""
	if got := proxiedURL("https://github.com/a/b"); got != "https://github.com/a/b" {
		t.Errorf("disabled proxy should keep raw URL, got %q", got)
	}
}

func TestFetchWithFallback(t *testing.T) {
	proxy := "https://gh-proxy.org/https://api.github.com/x"
	direct := "https://api.github.com/x"

	t.Run("proxy success skips direct", func(t *testing.T) {
		calls := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != proxy {
				return nil, errors.New("unexpected direct call")
			}
			return okResponse("proxied"), nil
		})}
		res, err := fetchWithFallback(client, proxy, direct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if string(b) != "proxied" || calls != 1 {
			t.Fatalf("body=%q calls=%d", string(b), calls)
		}
	})
	t.Run("proxy failure falls back to direct", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == proxy {
				return nil, errors.New("proxy down")
			}
			return okResponse("direct"), nil
		})}
		res, err := fetchWithFallback(client, proxy, direct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if string(b) != "direct" {
			t.Fatalf("body=%q, want direct", string(b))
		}
	})
	t.Run("proxy non-200 falls back to direct", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == proxy {
				return &http.Response{StatusCode: 502, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			}
			return okResponse("direct"), nil
		})}
		res, err := fetchWithFallback(client, proxy, direct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if string(b) != "direct" {
			t.Fatalf("body=%q, want direct", string(b))
		}
	})
	t.Run("same URL does not retry", func(t *testing.T) {
		calls := 0
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		})}
		res, err := fetchWithFallback(client, direct, direct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if calls != 1 || res.StatusCode != 404 {
			t.Fatalf("calls=%d status=%d, want 1 call with 404", calls, res.StatusCode)
		}
	})
}

func TestCheckViaGHProxy(t *testing.T) {
	oldProxy, oldAPI, oldTransport := ghProxy, APIBase, http.DefaultTransport
	ghProxy = DefaultGHProxy
	APIBase = "https://api.github.com"
	ResetCache()
	t.Cleanup(func() {
		ghProxy, APIBase, http.DefaultTransport = oldProxy, oldAPI, oldTransport
		ResetCache()
	})
	proxied := "https://gh-proxy.org/https://api.github.com/repos/" + Repo + "/releases/latest"
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != proxied {
			return nil, errors.New("expected proxied API URL, got " + r.URL.String())
		}
		return okResponse(`{"tag_name":"v9.9.9","assets":[]}`), nil
	})
	status, err := Check("1.0.2", true)
	if err != nil {
		t.Fatal(err)
	}
	if status.LatestVersion != "9.9.9" || !status.UpdateAvailable {
		t.Fatalf("unexpected status: %+v", status)
	}
}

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
