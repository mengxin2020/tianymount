package cloud189

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// newTransferTestClient 构造带完整会话的测试客户端（个人 + 家庭 session），
// 并把 APIURL 指向本地 mock 服务。返回主客户端（个人云上下文）与家庭云派生客户端。
func newTransferTestClient(t *testing.T, srvURL string) (*Client, *Client) {
	t.Helper()
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{})
	if err != nil {
		t.Fatal(err)
	}
	c.applyToken(TokenInfo{
		AccessToken:         "at",
		SessionKey:          "personal-key",
		SessionSecret:       "personal-secret-0123456789",
		FamilySessionKey:    "family-key",
		FamilySessionSecret: "family-secret-0123456789",
	})
	oldAPI := APIURL
	APIURL = srvURL
	t.Cleanup(func() { APIURL = oldAPI })
	return c, c.ForSpace("family", "10086")
}

// batchForm 记录一次批量任务请求的关键要素。
type batchForm struct {
	Type           string
	CopyType       string
	FamilyID       string
	TargetFolderID string
	TaskInfos      string
	SessionKey     string
}

// transferMock 记录批量任务与冲突处理接口的请求要素。
type transferMock struct {
	mu           sync.Mutex
	creates      []batchForm
	checkCalls   int
	checkBodies  []string // 依次返回的任务状态响应
	conflictBody string
	managed      map[string]string // manageBatchTask 表单
	manageCalls  int
}

func (m *transferMock) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/batch/createBatchTask.action"):
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			m.creates = append(m.creates, batchForm{
				Type:           r.PostForm.Get("type"),
				CopyType:       r.PostForm.Get("copyType"),
				FamilyID:       r.PostForm.Get("familyId"),
				TargetFolderID: r.PostForm.Get("targetFolderId"),
				TaskInfos:      r.PostForm.Get("taskInfos"),
				SessionKey:     r.Header.Get("SessionKey"),
			})
			_, _ = w.Write([]byte(`{"res_code":0,"taskId":"task-1"}`))
		case strings.HasSuffix(r.URL.Path, "/batch/checkBatchTask.action"):
			body := `{"res_code":0,"taskStatus":4,"failedCount":0}`
			if m.checkCalls < len(m.checkBodies) {
				body = m.checkBodies[m.checkCalls]
			}
			m.checkCalls++
			_, _ = w.Write([]byte(body))
		case strings.HasSuffix(r.URL.Path, "/batch/getConflictTaskInfo.action"):
			_, _ = w.Write([]byte(m.conflictBody))
		case strings.HasSuffix(r.URL.Path, "/batch/manageBatchTask.action"):
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse form: %v", err)
			}
			m.managed = map[string]string{}
			for k := range r.PostForm {
				m.managed[k] = r.PostForm.Get(k)
			}
			m.manageCalls++
			_, _ = w.Write([]byte(`{"res_code":0}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}
}

func (m *transferMock) createSnapshot() []batchForm {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]batchForm, len(m.creates))
	copy(out, m.creates)
	return out
}

func decodeTaskItems(t *testing.T, raw string) []crossTaskItem {
	t.Helper()
	var items []crossTaskItem
	if err := json.Unmarshal([]byte(raw), &items); err != nil {
		t.Fatalf("decode taskInfos %q: %v", raw, err)
	}
	return items
}

func TestTransferToFamilyUsesPersonalSession(t *testing.T) {
	m := &transferMock{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c, _ := newTransferTestClient(t, srv.URL)
	src := &newFile{ID: "f-1", Name: "movie.mp4", ParentID: "p-1"}
	if err := c.TransferToFamily("10086", FamilyRootFolderID, src, ConflictDealWayError, ""); err != nil {
		t.Fatalf("TransferToFamily: %v", err)
	}

	creates := m.createSnapshot()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(creates))
	}
	f := creates[0]
	if f.SessionKey != "personal-key" {
		t.Fatalf("create session key = %q, want personal-key", f.SessionKey)
	}
	if f.Type != "COPY" || f.CopyType != "1" || f.FamilyID != "10086" || f.TargetFolderID != "0" {
		t.Fatalf("create form mismatch: %+v", f)
	}
	items := decodeTaskItems(t, f.TaskInfos)
	if len(items) != 1 || items[0].FileID != "f-1" || items[0].FileName != "movie.mp4" ||
		items[0].IsFolder != 0 || items[0].SrcParentID != "" {
		t.Fatalf("taskInfos mismatch: %+v", items)
	}
}

func TestTransferToPersonalUsesFamilySession(t *testing.T) {
	m := &transferMock{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	_, fam := newTransferTestClient(t, srv.URL)
	// srcParentID 传空串：应回退为对象自带的服务端父目录 ID
	src := &newFile{ID: "f-2", Name: "photo.jpg", ParentID: "fp-9"}
	if err := fam.TransferToPersonal("10086", "", "200", src, ConflictDealWayError, ""); err != nil {
		t.Fatalf("TransferToPersonal: %v", err)
	}

	creates := m.createSnapshot()
	if len(creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(creates))
	}
	f := creates[0]
	if f.SessionKey != "family-key" {
		t.Fatalf("create session key = %q, want family-key", f.SessionKey)
	}
	if f.CopyType != "2" || f.FamilyID != "10086" || f.TargetFolderID != "200" {
		t.Fatalf("create form mismatch: %+v", f)
	}
	items := decodeTaskItems(t, f.TaskInfos)
	if len(items) != 1 || items[0].FileID != "f-2" || items[0].SrcParentID != "fp-9" {
		t.Fatalf("taskInfos mismatch: %+v", items)
	}
}

func TestTransferFolderCarriesIsFolder(t *testing.T) {
	m := &transferMock{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c, _ := newTransferTestClient(t, srv.URL)
	src := &newFolder{ID: "d-1", Name: "相册", ParentID: "p-1"}
	if err := c.TransferToFamily("10086", "300", src, ConflictDealWayError, ""); err != nil {
		t.Fatalf("TransferToFamily: %v", err)
	}
	items := decodeTaskItems(t, m.createSnapshot()[0].TaskInfos)
	if len(items) != 1 || items[0].IsFolder != 1 || items[0].FileName != "相册" {
		t.Fatalf("folder taskInfos mismatch: %+v", items)
	}
}

func TestTransferConflictReported(t *testing.T) {
	m := &transferMock{checkBodies: []string{`{"res_code":0,"taskStatus":2,"failedCount":0}`}}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c, _ := newTransferTestClient(t, srv.URL)
	err := c.TransferToFamily("10086", "0", &newFile{ID: "f-3", Name: "dup.txt"}, ConflictDealWayError, "")
	if err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatalf("conflict error = %v, want 同名 conflict", err)
	}
}

// 冲突 + 策略：getConflictTaskInfo → manageBatchTask(dealWay) → 任务继续直到完成。
func TestTransferConflictResolvedWithDealWay(t *testing.T) {
	m := &transferMock{
		checkBodies:  []string{`{"res_code":0,"taskStatus":2,"failedCount":0}`, `{"res_code":0,"taskStatus":4,"failedCount":0}`},
		conflictBody: `{"res_code":0,"taskInfos":[{"fileId":"cf-1","fileName":"dup.txt","isFolder":0}]}`,
	}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c, _ := newTransferTestClient(t, srv.URL)
	if err := c.TransferToFamily("10086", "200", &newFile{ID: "f-4", Name: "dup.txt"}, ConflictDealWayOverwrite, ""); err != nil {
		t.Fatalf("TransferToFamily with overwrite policy: %v", err)
	}
	if m.manageCalls != 1 {
		t.Fatalf("manageBatchTask calls = %d, want 1", m.manageCalls)
	}
	if m.managed["taskId"] != "task-1" || m.managed["type"] != "COPY" || m.managed["targetFolderId"] != "200" {
		t.Fatalf("manage form mismatch: %+v", m.managed)
	}
	var infos []map[string]any
	if err := json.Unmarshal([]byte(m.managed["taskInfos"]), &infos); err != nil {
		t.Fatal(err)
	}
	if len(infos) != 1 || infos[0]["fileId"] != "cf-1" || infos[0]["dealWay"] != float64(ConflictDealWayOverwrite) {
		t.Fatalf("manage taskInfos mismatch: %+v", infos)
	}
}

func TestTransferContextGuards(t *testing.T) {
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{}}
	fam := c.ForSpace("family", "10086")
	if err := fam.TransferToFamily("10086", "0", &newFile{ID: "f"}, ConflictDealWayError, ""); err == nil {
		t.Fatal("family-context client must not initiate TransferToFamily")
	}
	if err := c.TransferToPersonal("10086", "", "200", &newFile{ID: "f"}, ConflictDealWayError, ""); err == nil {
		t.Fatal("personal-context client must not initiate TransferToPersonal")
	}
}

func TestTransferRequiresFamilyID(t *testing.T) {
	m := &transferMock{}
	srv := httptest.NewServer(m.handler(t))
	defer srv.Close()

	c, _ := newTransferTestClient(t, srv.URL)
	err := c.TransferToFamily("", "0", &newFile{ID: "f-5", Name: "x"}, ConflictDealWayError, "")
	if err == nil || !strings.Contains(err.Error(), "家庭云 ID") {
		t.Fatalf("missing family id error = %v", err)
	}
}

// 中转开关生效条件：开关 + 家庭云启用 + 个人云上下文。
func TestFamilyTransferActiveGating(t *testing.T) {
	c := &Client{mu: &sync.RWMutex{}, cfg: &Config{FamilyTransfer: true}}
	if c.familyTransferActive() {
		t.Fatal("family disabled must disable relay")
	}
	c.cfg.FamilyEnabled = true
	if !c.familyTransferActive() {
		t.Fatal("transfer + family enabled should activate relay")
	}
	fam := c.ForSpace("family", "10086")
	if fam.familyTransferActive() {
		t.Fatal("family-context upload must not relay")
	}
	c.cfg.FamilyTransfer = false
	if c.familyTransferActive() {
		t.Fatal("transfer off must disable relay")
	}
}

// relayMockEnv 构建中转上传全链路的 mock 服务。
// checkBodies 依次作为 checkBatchTask 的响应（耗尽后固定返回完成 status=4）；
// personalListEmpty 控制个人云列表是否返回转存后的文件。
// 返回 mock 服务、记录的批量任务列表与 checkBatchTask 调用次数。
func relayMockEnv(t *testing.T, checkBodies []string, personalListEmpty bool) (*httptest.Server, *[]batchForm, *int) {
	var mu sync.Mutex
	creates := []batchForm{}
	checkCalls := 0
	folderCreated := false
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/family/initMultiUpload"):
			// CAS 秒传未命中 → 回退普通上传
			_, _ = w.Write([]byte(`{"data":{}}`))
		case strings.HasSuffix(p, "/family/file/listFiles.action"):
			// 家庭云目录列表：中转目录创建后可见（Mkdir 会清缓存后重新解析路径）
			if folderCreated {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":1,"fileList":[],"folderList":[{"id":"tf-1","name":"FamilyTransferFolder","parentId":""}]}}`))
			} else {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`))
			}
		case strings.HasSuffix(p, "/family/file/createFolder.action"):
			folderCreated = true
			_, _ = w.Write([]byte(`{"res_code":0,"folder":{"folderId":"tf-1","folderName":"FamilyTransferFolder"}}`))
		case strings.HasSuffix(p, "/family/file/createFamilyFile.action"):
			_, _ = w.Write([]byte(`{"res_code":0,"uploadFileId":123,"fileUploadUrl":"` + srv.URL + `/put","fileCommitUrl":"` + srv.URL + `/commit","fileDataExists":0}`))
		case strings.HasSuffix(p, "/family/file/getFamilyFileStatus.action"):
			_, _ = w.Write([]byte(`{"size":5}`))
		case strings.HasSuffix(p, "/batch/createBatchTask.action"):
			_ = r.ParseForm()
			creates = append(creates, batchForm{
				Type:           r.PostForm.Get("type"),
				CopyType:       r.PostForm.Get("copyType"),
				FamilyID:       r.PostForm.Get("familyId"),
				TargetFolderID: r.PostForm.Get("targetFolderId"),
				TaskInfos:      r.PostForm.Get("taskInfos"),
			})
			_, _ = w.Write([]byte(`{"res_code":0,"taskId":"task-1"}`))
		case strings.HasSuffix(p, "/batch/checkBatchTask.action"):
			body := `{"res_code":0,"taskStatus":4,"failedCount":0}`
			if checkCalls < len(checkBodies) {
				body = checkBodies[checkCalls]
			}
			checkCalls++
			_, _ = w.Write([]byte(body))
		case p == "/put":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
		case p == "/commit":
			w.Header().Set("Content-Type", "text/xml")
			_, _ = w.Write([]byte(`<file><id>fid-1</id><name>test.txt</name><size>5</size></file>`))
		case strings.HasSuffix(p, "/listFiles.action"):
			// 个人云目录列表：转存后的文件
			if personalListEmpty {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":0,"fileList":[],"folderList":[]}}`))
			} else {
				_, _ = w.Write([]byte(`{"res_code":0,"fileListAO":{"count":1,"fileList":[{"id":"pf-1","name":"test.txt","size":5,"parentId":"200"}],"folderList":[]}}`))
			}
		default:
			t.Errorf("unexpected path: %s", p)
			http.NotFound(w, r)
		}
	}))
	return srv, &creates, &checkCalls
}

// newRelayTestClient 构建开启中转的登录态客户端，API/CAS 全部指向 mock。
func newRelayTestClient(t *testing.T, srvURL string) *Client {
	t.Helper()
	t.Setenv("TIANYI_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	c, err := New(&Config{FamilyID: "10086", FamilyEnabled: true, FamilyTransfer: true})
	if err != nil {
		t.Fatal(err)
	}
	c.applyToken(TokenInfo{
		AccessToken:         "at",
		SessionKey:          "personal-key",
		SessionSecret:       "personal-secret-0123456789",
		FamilySessionKey:    "family-key",
		FamilySessionSecret: "family-secret-0123456789",
	})
	oldAPI, oldCasP, oldCasF := APIURL, casPersonalBase, casFamilyBase
	// CAS 基地址带空间前缀（生产值为 .../person 与 .../family）
	APIURL, casPersonalBase, casFamilyBase = srvURL, srvURL+"/person", srvURL+"/family"
	t.Cleanup(func() { APIURL, casPersonalBase, casFamilyBase = oldAPI, oldCasP, oldCasF })
	return c
}

func relayTestFile(t *testing.T) string {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(tmp, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	return tmp
}

// 中转上传全链路：家庭云建中转目录 → 上传家庭云 → copyType=2 转存到个人云目标目录 → 确认后删除家庭源文件。
func TestUploadViaFamilyTransferRelay(t *testing.T) {
	srv, creates, _ := relayMockEnv(t, nil, false)
	defer srv.Close()
	c := newRelayTestClient(t, srv.URL)

	res, err := c.UploadFromPath(relayTestFile(t), "test.txt", "200", true)
	if err != nil {
		t.Fatalf("relay upload: %v", err)
	}
	// 返回的是个人云中的新文件信息（FUSE 依赖 ID/Size）
	if res.File.ID != "pf-1" || res.File.Name != "test.txt" || res.File.Size != 5 {
		t.Fatalf("relay result mismatch: %+v", res.File)
	}

	// 批量任务：第一次 COPY（转存），第二次 DELETE（清理家庭源文件）
	if len(*creates) != 2 {
		t.Fatalf("batch tasks = %d, want 2 (COPY + DELETE): %+v", len(*creates), *creates)
	}
	copyTask, delTask := (*creates)[0], (*creates)[1]
	if copyTask.Type != "COPY" || copyTask.CopyType != "2" || copyTask.FamilyID != "10086" || copyTask.TargetFolderID != "200" {
		t.Fatalf("copy task mismatch: %+v", copyTask)
	}
	items := decodeTaskItems(t, copyTask.TaskInfos)
	if len(items) != 1 || items[0].FileID != "fid-1" || items[0].SrcParentID != "tf-1" {
		t.Fatalf("copy taskInfos mismatch: %+v", items)
	}
	if delTask.Type != "DELETE" || delTask.FamilyID != "10086" {
		t.Fatalf("delete task mismatch: %+v", delTask)
	}
	delItems := decodeTaskItems(t, delTask.TaskInfos)
	if len(delItems) != 1 || delItems[0].FileID != "fid-1" {
		t.Fatalf("delete taskInfos mismatch: %+v", delItems)
	}
}

// 严格等待：转存任务 status=3（受理中）时必须继续轮询到 status=4，
// 确认复制落地后才允许删除家庭源文件（防止与在途复制竞争导致数据丢失）。
func TestRelayWaitsForTaskCompletion(t *testing.T) {
	srv, creates, checkCalls := relayMockEnv(t, []string{
		`{"res_code":0,"taskStatus":3,"failedCount":0}`, // 第一次轮询：受理中
		`{"res_code":0,"taskStatus":4,"failedCount":0}`, // 第二次轮询：完成
	}, false)
	defer srv.Close()
	c := newRelayTestClient(t, srv.URL)

	if _, err := c.UploadFromPath(relayTestFile(t), "test.txt", "200", true); err != nil {
		t.Fatalf("relay upload: %v", err)
	}
	if *checkCalls < 2 {
		t.Fatalf("checkBatchTask calls = %d, want >= 2 (status 3 must keep polling)", *checkCalls)
	}
	// 任务确认完成后才发起 DELETE
	if len(*creates) != 2 {
		t.Fatalf("batch tasks = %d, want 2 (COPY + DELETE): %+v", len(*creates), *creates)
	}
	if (*creates)[1].Type != "DELETE" {
		t.Fatalf("second task = %s, want DELETE", (*creates)[1].Type)
	}
}

// 个人云中未找到转存文件时必须报错且不删除家庭源文件（杜绝数据丢失，可重试自愈）。
func TestRelayKeepsFamilySourceWhenPersonalFileMissing(t *testing.T) {
	srv, creates, _ := relayMockEnv(t, nil, true)
	defer srv.Close()
	c := newRelayTestClient(t, srv.URL)

	_, err := c.UploadFromPath(relayTestFile(t), "test.txt", "200", true)
	if err == nil || !strings.Contains(err.Error(), "未找到") {
		t.Fatalf("relay error = %v, want 未找到 personal file", err)
	}
	for _, f := range *creates {
		if f.Type == "DELETE" {
			t.Fatal("family source must NOT be deleted when personal file is missing")
		}
	}
}
