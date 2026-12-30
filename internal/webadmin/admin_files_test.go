package webadmin

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

func TestAdminUploadLimit(t *testing.T) {
	t.Setenv("TIANYI_MAX_UPLOAD_MB", "7")
	if got, want := adminUploadLimit(), int64(7)<<20; got != want {
		t.Fatalf("limit = %d, want %d", got, want)
	}

	t.Setenv("TIANYI_MAX_UPLOAD_MB", "0")
	if got := adminUploadLimit(); got != 0 {
		t.Fatalf("disabled limit = %d, want 0", got)
	}

	t.Setenv("TIANYI_MAX_UPLOAD_MB", "invalid")
	if got := adminUploadLimit(); got != defaultAdminUploadLimit {
		t.Fatalf("invalid limit = %d, want default %d", got, defaultAdminUploadLimit)
	}
}

// 跨云转存必须以启用家庭云为前提：未启用时两个方向都返回 403。
func TestTransferRequiresFamilyEnabled(t *testing.T) {
	a := newTestAdmin(t, "strong-pass")
	mux := a.Handler()
	for _, space := range []string{"personal", "family"} {
		req := httptest.NewRequest(http.MethodPost,
			"http://nas:8055/_admin/api/transfer?space="+space,
			strings.NewReader(`{"path":"a.txt","dst":""}`))
		req.Header.Set("X-Requested-With", "tianyi-admin")
		req.SetBasicAuth("", "strong-pass")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("transfer space=%s without family enabled = %d, want 403, body=%s",
				space, rec.Code, rec.Body.String())
		}
	}
}

// 上传中转开关：开启时先在家庭云创建中转目录（走 mock 云 API），状态可读，关闭后恢复。
func TestFamilyTransferSettingRoundTrip(t *testing.T) {
	oldAPI := cloud189.APIURL
	folderCreated := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/getSessionForPC.action"):
			_, _ = w.Write([]byte(`{"res_code":0,"sessionKey":"sk","sessionSecret":"session-secret-0123456789","familySessionKey":"fk","familySessionSecret":"family-secret-0123456789","userId":"u1"}`))
		case strings.HasSuffix(p, "/family/manage/getFamilyList.action"):
			_, _ = w.Write([]byte(`{"res_code":0,"familyInfoResp":[{"familyId":10086,"remarkName":"fam"}]}`))
		case strings.HasSuffix(p, "/family/file/listFiles.action"):
			// 中转目录创建后可见（Mkdir 会清缓存后重新解析路径）
			if folderCreated {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":1,"fileList":[],"folderList":[{"id":"tf-1","name":"FamilyTransferFolder","parentId":""}]}}`))
			} else {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`))
			}
		case strings.HasSuffix(p, "/family/file/createFolder.action"):
			folderCreated = true
			_, _ = w.Write([]byte(`{"res_code":0,"folder":{"folderId":"tf-1","folderName":"FamilyTransferFolder"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cloud189.APIURL = srv.URL
	defer func() { cloud189.APIURL = oldAPI }()

	// 带登录态的客户端：ensureLogin 走 mock 的 getSessionForPC 换取会话
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := cloud189.New(&cloud189.Config{AdminPass: "strong-pass", AccessToken: "at", RefreshToken: "rt"})
	if err != nil {
		t.Fatal(err)
	}
	a := New(c, "test")
	mux := a.Handler()
	postSettings := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://nas:8055/_admin/api/settings",
			strings.NewReader(body))
		req.Header.Set("X-Requested-With", "tianyi-admin")
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth("", "strong-pass")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	if rec := postSettings(`{"scope":"family","family_transfer":true}`); rec.Code != http.StatusOK {
		t.Fatalf("enable family_transfer = %d, body=%s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin/api/settings", nil)
	req.SetBasicAuth("", "strong-pass")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"family_transfer":true`) {
		t.Fatalf("GET settings after enable = %d, body=%s", rec.Code, rec.Body.String())
	}

	if rec := postSettings(`{"scope":"family","family_transfer":false}`); rec.Code != http.StatusOK {
		t.Fatalf("disable family_transfer = %d, body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "http://nas:8055/_admin/api/settings", nil)
	req.SetBasicAuth("", "strong-pass")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"family_transfer":false`) {
		t.Fatalf("GET settings after disable = %d, body=%s", rec.Code, rec.Body.String())
	}
}
