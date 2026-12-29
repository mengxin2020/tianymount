package cloud189

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

// UploadResult 上传结果
type UploadResult struct {
	File     File
	Rapid    bool // 是否秒传
	Uploaded int64
}

// casSliceSize 天翼 CAS 分片大小规则（对齐 OpenList/pkg/torrent.CASSliceSize）
func casSliceSize(size int64) int64 {
	const def = int64(10 * 1024 * 1024)
	if size > def*2*999 {
		n := int64(float64(size)/float64(def)/1999 + 0.999999)
		if n < 5 {
			n = 5
		}
		return n * def
	}
	if size > def*999 {
		return def * 2
	}
	return def
}

func md5Upper(sum [md5.Size]byte) string { return strings.ToUpper(hex.EncodeToString(sum[:])) }

// fileDigests 一次读取同时计算整文件 MD5 与 CAS 分片摘要。
// 云端判重规则：逐片 MD5 大写后用换行拼接再取 MD5；只有一片时等于整文件 MD5
// （对齐 OpenList 的 SliceMD5FromPieces）。
func fileDigests(localPath string, size int64) (fileMD5, sliceMD5 string, err error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	sliceSize := casSliceSize(size)
	count := int64(1)
	if size > sliceSize {
		count = (size + sliceSize - 1) / sliceSize
	}
	whole := md5.New()
	r := io.TeeReader(f, whole)
	var pieces []string
	if count <= 1 {
		// 单片分支必须走 TeeReader，保证 whole 与后续追加检测读同一个文件句柄
		if _, err := io.CopyN(whole, f, size); err != nil {
			return "", "", fmt.Errorf("读取文件失败: %w", err)
		}
	} else {
		pieces = make([]string, 0, count)
		remaining := size
		for remaining > 0 {
			want := sliceSize
			if remaining < want {
				want = remaining
			}
			part := md5.New()
			if _, err := io.CopyN(part, r, want); err != nil {
				return "", "", fmt.Errorf("读取文件失败: %w", err)
			}
			pieces = append(pieces, md5Upper(md5SumFromHash(part)))
			remaining -= want
		}
	}
	// 两个分支统一检测文件在 stat 之后是否被追加，避免摘要与实际内容不一致
	var extra [1]byte
	if n, e := f.Read(extra[:]); n > 0 || (e != nil && e != io.EOF) {
		return "", "", errors.New("文件在上传过程中发生变化，请重试")
	}
	v := md5Upper(md5SumFromHash(whole))
	if len(pieces) <= 1 {
		return v, v, nil
	}
	sum := md5.Sum([]byte(strings.Join(pieces, "\n")))
	return v, md5Upper(sum), nil
}

func md5SumFromHash(h hash.Hash) [md5.Size]byte {
	var out [md5.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// casSliceMD5 兼容已有调用与测试：单独计算分片摘要。
func casSliceMD5(localPath string, size int64, _ string) (string, error) {
	_, slice, err := fileDigests(localPath, size)
	return slice, err
}

// tryCASRapidUpload 按 OpenList 189pc 的 CAS 流程尝试秒传：
// initMultiUpload → checkTransSecond → commitMultiUploadFile。
// 失败时返回 error，由调用方回退到旧的 createUploadFile 上传流程。
func (c *Client) tryCASRapidUpload(name, dstDirID string, size int64, fileMD5, sliceMD5 string, overwrite bool) (*UploadResult, error) {
	fileMD5 = strings.ToUpper(fileMD5)
	base := "https://upload.cloud.189.cn/person"
	if c.IsFamily() {
		base = "https://upload.cloud.189.cn/family"
	}
	opType := "1"
	if overwrite {
		opType = "3"
	}

	var init struct {
		Data struct {
			UploadFileID string `json:"uploadFileId"`
		} `json:"data"`
	}
	var err error
	initParams := Params{
		"parentFolderId": dstDirID,
		"fileName":       name,
		"fileSize":       fmt.Sprint(size),
		"sliceSize":      fmt.Sprint(casSliceSize(size)),
		"lazyCheck":      "1",
	}
	if c.IsFamily() {
		initParams["familyId"] = c.familyID()
	}
	_, err = c.getEncrypted(base+"/initMultiUpload", initParams, &init)
	if err != nil {
		return nil, fmt.Errorf("CAS initMultiUpload: %w", err)
	}
	if init.Data.UploadFileID == "" {
		return nil, errors.New("CAS initMultiUpload: no uploadFileId")
	}

	var check struct {
		Data struct {
			FileDataExists int `json:"fileDataExists"`
		} `json:"data"`
	}
	checkParams := Params{
		"fileMd5":      fileMD5,
		"sliceMd5":     sliceMD5,
		"uploadFileId": init.Data.UploadFileID,
	}
	if c.IsFamily() {
		checkParams["familyId"] = c.familyID()
	}
	_, err = c.getEncrypted(base+"/checkTransSecond", checkParams, &check)
	if err != nil {
		return nil, fmt.Errorf("CAS checkTransSecond: %w", err)
	}
	if check.Data.FileDataExists != 1 {
		return nil, fmt.Errorf("CAS: 云端无此文件数据")
	}

	var commit struct {
		File struct {
			ID   string `json:"userFileId"`
			Name string `json:"fileName"`
			Size int64  `json:"fileSize"`
			Md5  string `json:"fileMd5"`
		} `json:"file"`
	}
	commitParams := Params{
		"uploadFileId": init.Data.UploadFileID,
		"fileMd5":      fileMD5,
		"sliceMd5":     sliceMD5,
		"lazyCheck":    "1",
		"opertype":     opType,
	}
	if c.IsFamily() {
		commitParams["familyId"] = c.familyID()
	}
	_, err = c.getEncrypted(base+"/commitMultiUploadFile", commitParams, &commit)
	if err != nil {
		return nil, fmt.Errorf("CAS commitMultiUploadFile: %w", err)
	}
	f := commit.File
	if f.Name == "" {
		f.Name = name
	}
	if f.Size == 0 {
		f.Size = size
	}
	if f.ID == "" {
		return nil, errors.New("CAS commit: empty file id")
	}
	return &UploadResult{File: File{ID: f.ID, Name: f.Name, Size: f.Size, MD5: f.Md5}, Rapid: true, Uploaded: size}, nil
}

// UploadFromPath 上传本地文件（已在磁盘上，无需再次落盘）
func (c *Client) UploadFromPath(localPath, name, dstDirID string, overwrite bool) (*UploadResult, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	st, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	if name == "" {
		name = filepath.Base(localPath)
	}
	size := st.Size()
	// 一次读取同时算出整文件与分片摘要，避免大文件重复 I/O
	fileMD5, sliceMD5, err := fileDigests(localPath, size)
	if err != nil {
		return nil, err
	}

	// 按 OpenList 的方式优先尝试 CAS 秒传（整文件 MD5 + 分片 MD5 判重）；
	// 失败不影响原有上传流程。
	if res, e := c.tryCASRapidUpload(name, dstDirID, size, fileMD5, sliceMD5, overwrite); e == nil {
		fmt.Fprintf(os.Stderr, "[upload] CAS 秒传成功: %s (%d 字节)\n", name, size)
		c.invalidateListCache()
		return res, nil
	} else {
		// 网络层超时/断连时，服务端可能已提交成功，回退普通上传会重复创建任务。
		// 这类错误必须向上抛出，由调用方决定是否重试。
		msg := strings.ToLower(e.Error())
		if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") ||
			strings.Contains(msg, "connection reset") || strings.Contains(msg, "unexpected eof") {
			return nil, fmt.Errorf("CAS 秒传结果未知，取消回退以避免重复提交: %w", e)
		}
		fmt.Fprintf(os.Stderr, "[upload] CAS 秒传未命中，回退普通上传: %s (%v)\n", name, e)
	}

	opType := "1"
	if overwrite {
		opType = "3"
	}

	// 1) 创建上传任务：带上 md5，服务端若已有相同数据会直接返回 fileDataExists=1（秒传）
	var create struct {
		ResCode        int    `json:"res_code"`
		ResMessage     string `json:"res_message"`
		UploadFileID   int64  `json:"uploadFileId"`
		FileUploadURL  string `json:"fileUploadUrl"`
		FileCommitURL  string `json:"fileCommitUrl"`
		FileDataExists int    `json:"fileDataExists"`
	}
	if c.IsFamily() {
		// 家庭云创建上传任务走专用接口，参数在 query 中，并用 family session 签名。
		// 天翼家庭云网关偶发 504，重试几次。
		createParams := Params{
			"familyId":     c.familyID(),
			"parentId":     dstDirID,
			"fileMd5":      fileMD5,
			"fileName":     name,
			"fileSize":     fmt.Sprint(size),
			"opertype":     opType, // 家庭云也必须传覆盖语义，否则 overwrite 被忽略
			"resumePolicy": "1",
		}
		for attempt := 0; ; attempt++ {
			_, err = c.request(APIURL+"/family/file/createFamilyFile.action", http.MethodPost, createParams, &create, nil)
			if err == nil {
				break
			}
			if attempt >= 3 || (!strings.Contains(err.Error(), "Gateway Timeout") && !strings.Contains(err.Error(), "504")) {
				break
			}
			time.Sleep(2 * time.Second)
		}
	} else {
		createForm := map[string]string{
			"parentFolderId": dstDirID,
			"fileName":       name,
			"size":           fmt.Sprint(size),
			"md5":            fileMD5,
			"opertype":       opType,
			"flag":           "1",
			"resumePolicy":   "1",
			"isLog":          "0",
		}
		_, err = c.postForm(APIURL+"/createUploadFile.action", createForm, &create)
	}
	if err != nil {
		return nil, fmt.Errorf("创建上传任务失败: %w", err)
	}
	if create.UploadFileID == 0 || create.FileCommitURL == "" {
		return nil, fmt.Errorf("创建上传任务失败: %s", create.ResMessage)
	}

	rapid := create.FileDataExists == 1
	if !rapid {
		// 2) 上传文件数据
		if err := c.putFileData(create.FileUploadURL, localPath, size, create.UploadFileID); err != nil {
			return nil, err
		}
		// 3) 等待服务端确认数据完整。
		// 家庭云状态接口经常 504 或返回非 JSON，不能因其不可用就中断上传：
		// 数据 PUT 已成功，此时继续提交由服务端校验，完整性由 commit 结果保证。
		if c.IsFamily() {
			statusURL := APIURL + "/family/file/getFamilyFileStatus.action"
			deadline := time.Now().Add(2 * time.Minute)
			confirmed := false
			for attempt := 0; attempt < 20 && time.Now().Before(deadline); attempt++ {
				var status struct {
					Size int64 `json:"size"`
				}
				_, e := c.get(statusURL, Params{
					"uploadFileId": fmt.Sprint(create.UploadFileID),
					"resumePolicy": "1",
					"familyId":     c.familyID(),
				}, &status)
				if e == nil && status.Size >= size {
					confirmed = true
					break
				}
				time.Sleep(2 * time.Second)
			}
			if !confirmed {
				fmt.Fprintf(os.Stderr, "[upload] 家庭云状态确认不可用，继续提交由服务端校验: %s\n", name)
			}
		} else {
			deadline := time.Now().Add(15 * time.Minute)
			for {
				var status struct {
					Size int64 `json:"size"`
				}
				_, err := c.get(APIURL+"/getUploadFileStatus.action", Params{
					"uploadFileId": fmt.Sprint(create.UploadFileID),
					"resumePolicy": "1",
				}, &status)
				if err != nil {
					return nil, fmt.Errorf("查询上传状态失败: %w", err)
				}
				if status.Size >= size {
					break
				}
				if time.Now().After(deadline) {
					return nil, fmt.Errorf("上传超时：已上传 %d / %d 字节", status.Size, size)
				}
				time.Sleep(500 * time.Millisecond)
			}
		}
	}

	// 4) 提交，返回文件信息
	file, err := c.commitUpload(create.FileCommitURL, create.UploadFileID, opType)
	if err != nil {
		return nil, err
	}
	c.invalidateListCache()
	return &UploadResult{File: *file, Rapid: rapid, Uploaded: size}, nil
}

func md5File(path string) (string, error) {
	st, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	v, _, err := fileDigests(path, st.Size())
	return v, err
}

// putFileData 把整个文件 PUT 到上传地址（服务端支持断点续传）
func (c *Client) putFileData(rawURL, localPath string, size int64, uploadFileID int64) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	q := u.Query()
	for k, v := range clientSuffix() {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequest(http.MethodPut, u.String(), f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("ResumePolicy", "1")
	if c.IsFamily() {
		req.Header.Set("FamilyId", c.familyID())
		req.Header.Set("UploadFileId", fmt.Sprint(uploadFileID))
	} else {
		req.Header.Set("Edrive-UploadFileId", fmt.Sprint(uploadFileID))
	}
	for k, v := range c.signatureHeader(u.String(), http.MethodPut, "") {
		req.Header.Set(k, v)
	}

	resp, err := c.stream.Do(req)
	if err != nil {
		return fmt.Errorf("上传数据失败: %w", err)
	}
	defer resp.Body.Close()
	// 错误响应可能异常巨大，限制读取量避免撑爆内存
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("上传数据失败: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// commitUpload 提交上传，响应为 XML
func (c *Client) commitUpload(commitURL string, uploadFileID int64, opType string) (*File, error) {
	var body []byte
	if c.IsFamily() {
		// 家庭云用专用请求头提交，表单无效（否则文件会落到个人云）
		var err error
		body, err = c.request(commitURL, http.MethodPost, Params{"familyId": c.familyID()}, nil,
			func(r *resty.Request) {
				r.SetHeader("ResumePolicy", "1")
				r.SetHeader("UploadFileId", fmt.Sprint(uploadFileID))
				r.SetHeader("FamilyId", c.familyID())
				r.SetHeader("OperationType", opType)
				r.SetHeader("opertype", opType)
			})
		if err != nil {
			return nil, fmt.Errorf("提交上传失败: %w", err)
		}
	} else {
		res, err := c.client.R().
			SetQueryParams(clientSuffix()).
			SetHeaders(c.signatureHeader(commitURL, http.MethodPost, "")).
			SetFormData(map[string]string{
				"opertype":     opType,
				"resumePolicy": "1",
				"uploadFileId": fmt.Sprint(uploadFileID),
				"isLog":        "0",
			}).
			Post(commitURL)
		if err != nil {
			return nil, fmt.Errorf("提交上传失败: %w", err)
		}
		body = res.Body()
	}
	var out struct {
		XMLName    xml.Name `xml:"file"`
		ID         string   `xml:"id"`
		Name       string   `xml:"name"`
		Size       int64    `xml:"size"`
		MD5        string   `xml:"md5"`
		CreateDate string   `xml:"createDate"`
	}
	if err := xml.Unmarshal(body, &out); err != nil || out.ID == "" {
		return nil, fmt.Errorf("提交上传失败: %s", strings.TrimSpace(string(body)))
	}
	return &File{ID: out.ID, Name: out.Name, Size: out.Size, MD5: out.MD5, CreateTime: out.CreateDate}, nil
}

// UploadPath 按路径上传的便捷方法
func (c *Client) UploadPath(localPath, remoteDir string, overwrite bool) (*UploadResult, error) {
	dirID, err := c.resolvePath(remoteDir)
	if err != nil {
		return nil, err
	}
	return c.UploadFromPath(localPath, filepath.Base(localPath), dirID, overwrite)
}
