package webadmin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/tianyi-mount/tianyi-mount/internal/updater"
)

func TestUpdateCheckEndpoint(t *testing.T) {
	suffix := updater.AssetSuffixFor(runtime.GOARCH)
	if suffix == "" {
		t.Skipf("unsupported arch %s", runtime.GOARCH)
	}
	asset := "tianymount_9.9.9" + suffix
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"tag_name":     "v9.9.9",
			"published_at": "2026-12-07T00:00:00Z",
			"html_url":     "https://example.com/release",
			"assets": []map[string]interface{}{{
				"name":                 asset,
				"size":                 1,
				"browser_download_url": "https://example.com/" + asset,
			}},
		})
	}))
	defer server.Close()

	old := updater.APIBase
	updater.APIBase = server.URL
	updater.ResetCache()
	t.Cleanup(func() { updater.APIBase = old; updater.ResetCache() })

	a := newTestAdmin(t, "strong-pass")
	req := httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin/api/update/check", nil)
	req.SetBasicAuth("", "strong-pass")
	rec := httptest.NewRecorder()
	a.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update check status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK   bool `json:"ok"`
		Data struct {
			UpdateAvailable bool   `json:"update_available"`
			LatestVersion   string `json:"latest_version"`
			Asset           string `json:"asset"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.OK || !resp.Data.UpdateAvailable || resp.Data.LatestVersion != "9.9.9" || resp.Data.Asset != asset {
		t.Fatalf("unexpected response: %+v", resp)
	}
}
