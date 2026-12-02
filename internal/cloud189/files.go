package cloud189

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// List 列出目录内容。短期缓存避免 WebDAV/FUSE 重复分页拉取同一大目录。
func (c *Client) List(parentID string) ([]Object, error) {
	c.cacheMu.RLock()
	if e, ok := c.listCache[parentID]; ok && time.Since(e.at) < listCacheTTL {
		objects := e.objects
		c.cacheMu.RUnlock()
		return objects, nil
	}
	c.cacheMu.RUnlock()

	objects, err := c.listUncached(parentID)
	if err != nil {
		return nil, err
	}
	c.cacheMu.Lock()
	if len(c.listCache) >= listCacheMax {
		var oldestKey string
		var oldestAt time.Time
		for k, e := range c.listCache {
			if oldestKey == "" || e.at.Before(oldestAt) {
				oldestKey, oldestAt = k, e.at
			}
		}
		delete(c.listCache, oldestKey)
	}
	c.listCache[parentID] = listCacheEntry{objects: objects, at: time.Now()}
	c.cacheMu.Unlock()
	return objects, nil
}

// invalidateListCache 写操作后清空目录列表与路径缓存。
func (c *Client) invalidateListCache() {
	c.cacheMu.Lock()
	c.listCache = make(map[string]listCacheEntry)
	c.pathCache = make(map[string]string)
	c.cacheMu.Unlock()
}

func (c *Client) listUncached(parentID string) ([]Object, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	result := make([]Object, 0, 64)
	params := Params{
		"folderId":   parentID,
		"fileType":   "0",
		"mediaAttr":  "0",
		"iconOption": "5",
		"pageNum":    "1",
		"pageSize":   "1000",
	}
	if c.IsFamily() {
		// 家庭云：无 recursive，orderBy 用数字（1=文件名），descending 用 0/1
		params["orderBy"] = "1"
		params["descending"] = "0"
	} else {
		params["recursive"] = "0"
		params["orderBy"] = "filename"
		params["descending"] = "false"
	}
	for page := 1; ; page++ {
		var resp newListResp
		params["pageNum"] = fmt.Sprint(page)
		_, err := c.get(c.fileAPI("listFiles.action", true), c.withFamily(params), &resp)
		if err != nil {
			return nil, err
		}
		for i := range resp.FileListAO.FolderList {
			f := resp.FileListAO.FolderList[i]
			result = append(result, &f)
		}
		for i := range resp.FileListAO.FileList {
			f := resp.FileListAO.FileList[i]
			result = append(result, &f)
		}
		got := len(resp.FileListAO.FileList) + len(resp.FileListAO.FolderList)
		if got == 0 || int64(len(result)) >= resp.FileListAO.Count {
			break
		}
	}
	return result, nil
}

// GetByPath 通过路径获取对象
func (c *Client) GetByPath(path string) (Object, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return &Folder{ID: c.RootID(), Name: "/"}, nil
	}
	idx := strings.LastIndex(path, "/")
	var parent, name string
	if idx < 0 {
		parent, name = "", path
	} else {
		parent, name = path[:idx], path[idx+1:]
	}
	parentID, err := c.resolvePath(parent)
	if err != nil {
		return nil, err
	}
	return c.findChild(parentID, name)
}

// GetIDByPath 获取路径对应的 fileId
func (c *Client) GetIDByPath(path string) (string, error) {
	return c.resolvePath(path)
}

// ListByPath 按路径列出目录内容
func (c *Client) ListByPath(path string) ([]Object, error) {
	id, err := c.resolvePath(path)
	if err != nil {
		return nil, err
	}
	return c.List(id)
}

const downloadLinkTTL = 5 * time.Minute

// DownloadURL 获取文件下载直链（5 分钟内复用，避免 FUSE 每次读取都打 API）
func (c *Client) DownloadURL(fileID string) (string, error) {
	c.cacheMu.RLock()
	if e, ok := c.downloadCache[fileID]; ok && time.Since(e.at) < downloadLinkTTL {
		u := e.url
		c.cacheMu.RUnlock()
		return u, nil
	}
	c.cacheMu.RUnlock()
	u, err := c.fetchDownloadURL(fileID)
	if err != nil {
		return "", err
	}
	c.cacheMu.Lock()
	c.downloadCache[fileID] = downloadLink{url: u, at: time.Now()}
	c.cacheMu.Unlock()
	return u, nil
}

func (c *Client) fetchDownloadURL(fileID string) (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	var resp struct {
		ResCode int    `json:"res_code"`
		URL     string `json:"fileDownloadUrl"`
	}
	_, err := c.get(c.fileAPI("getFileDownloadUrl.action", true), c.withFamily(Params{
		"fileId": fileID, "dt": "3", "flag": "1",
	}), &resp)
	if err != nil {
		return "", err
	}
	if resp.URL == "" {
		return "", errors.New("no download url returned")
	}
	resp.URL = strings.ReplaceAll(resp.URL, "&amp;", "&")
	if strings.HasPrefix(resp.URL, "http://") {
		resp.URL = "https://" + strings.TrimPrefix(resp.URL, "http://")
	}
	return resp.URL, nil
}

func (c *Client) forgetDownloadURL(fileID string) {
	c.cacheMu.Lock()
	delete(c.downloadCache, fileID)
	c.cacheMu.Unlock()
}

// Download 下载文件内容（跟随 302）
func (c *Client) Download(fileID string, w io.Writer) error {
	body, err := c.DownloadFrom(fileID, 0)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = io.Copy(w, body)
	return err
}

// DownloadFrom 从指定偏移量开始流式下载。
// 按 OpenList 189pc 驱动的做法：拿到直链后显式处理 302 取真实 CDN 地址；
// 直链失效（404）时强制刷新一次再重试，避免 FUSE 读取偶发失败。
func (c *Client) DownloadFrom(fileID string, offset int64) (io.ReadCloser, error) {
	u, err := c.DownloadURL(fileID)
	if err != nil {
		return nil, err
	}
	body, status, err := c.openDownload(u, offset)
	if status == http.StatusNotFound {
		c.forgetDownloadURL(fileID)
		u, e := c.fetchDownloadURL(fileID)
		if e != nil {
			return nil, e
		}
		c.cacheMu.Lock()
		c.downloadCache[fileID] = downloadLink{url: u, at: time.Now()}
		c.cacheMu.Unlock()
		body, status, err = c.openDownload(u, offset)
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

// openDownload 请求直链并跟随一次 302，返回响应体、状态码
func (c *Client) openDownload(u string, offset int64) (io.ReadCloser, int, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", UserAgent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	// 不自动跟随重定向，显式取 location（OpenList 的 Link 就是这么做的）
	nr := &http.Client{
		Transport: c.stream.Transport,
		Jar:       c.stream.Jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := nr.Do(req)
	if err != nil {
		return nil, 0, err
	}
	status := resp.StatusCode
	if status == http.StatusFound || status == http.StatusMovedPermanently ||
		status == http.StatusTemporaryRedirect || status == http.StatusPermanentRedirect {
		loc := resp.Header.Get("location")
		_ = resp.Body.Close()
		if loc == "" {
			return nil, status, fmt.Errorf("redirect without location: HTTP %d", status)
		}
		req2, e := http.NewRequest(http.MethodGet, loc, nil)
		if e != nil {
			return nil, status, e
		}
		req2.Header.Set("User-Agent", UserAgent)
		if offset > 0 {
			req2.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		resp, err = c.stream.Do(req2)
		if err != nil {
			return nil, status, err
		}
		status = resp.StatusCode
	}
	if status != http.StatusOK && status != http.StatusPartialContent {
		resp.Body.Close()
		return nil, status, fmt.Errorf("download failed: HTTP %d", status)
	}
	// 服务端不支持 Range 时，丢弃前面的字节（OpenList 同样降级）
	if offset > 0 && status == http.StatusOK {
		if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
			resp.Body.Close()
			return nil, status, err
		}
	}
	return resp.Body, status, nil
}

// Mkdir 新建文件夹（支持多级）
func (c *Client) Mkdir(path string) error {
	if err := c.ensureLogin(); err != nil {
		return err
	}
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	parentID := c.RootID()
	for _, name := range parts {
		if name == "" {
			continue
		}
		obj, err := c.findChild(parentID, name)
		if err == nil {
			if !obj.IsDir() {
				return fmt.Errorf("path component is a file: %s", name)
			}
			parentID = obj.GetID()
			continue
		}
		var resp struct {
			ResCode int        `json:"res_code"`
			Folder  Folder     `json:"folder"`
			ID      FlexString `json:"id"`
			Name    string     `json:"name"`
		}
		_, err = c.post(c.fileAPI("createFolder.action", true), c.withFamily(Params{
			"parentFolderId": parentID,
			"folderName":     name,
			"relativePath":   "",
		}), &resp)
		if err != nil {
			return err
		}
		newID := resp.ID.String()
		if newID == "" {
			newID = resp.Folder.ID
		}
		if resp.ResCode != 0 && newID == "" {
			return fmt.Errorf("create folder %s failed: res_code=%d", name, resp.ResCode)
		}
		parentID = newID
		c.cacheMu.Lock()
		c.pathCache[path] = parentID
		c.cacheMu.Unlock()
	}
	c.invalidateListCache()
	return nil
}

type batchTaskItem struct {
	FileID   string `json:"fileId"`
	FileName string `json:"fileName"`
	IsFolder int    `json:"isFolder"`
}

// batchTask 创建批量操作任务（新版接口使用表单提交 taskInfos）
func (c *Client) batchTask(opType string, items []batchTaskItem, targetFolderID string) (string, error) {
	if err := c.ensureLogin(); err != nil {
		return "", err
	}
	taskInfos, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	form := map[string]string{
		"type":      opType,
		"taskInfos": string(taskInfos),
	}
	if targetFolderID != "" {
		form["targetFolderId"] = targetFolderID
	}
	if c.IsFamily() {
		form["familyId"] = c.cfg.FamilyID
	}
	var resp struct {
		ResCode int    `json:"res_code"`
		TaskID  string `json:"taskId"`
	}
	if _, err := c.postForm(APIURL+"/batch/createBatchTask.action", form, &resp); err != nil {
		return "", err
	}
	if resp.TaskID == "" {
		return "", fmt.Errorf("create batch task failed: res_code=%d", resp.ResCode)
	}
	return resp.TaskID, nil
}

func (c *Client) waitTask(opType, taskID string, interval, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for {
		var resp struct {
			ResCode     int    `json:"res_code"`
			TaskStatus  int    `json:"taskStatus"`
			TaskID      string `json:"taskId"`
			FailedCount int    `json:"failedCount"`
		}
		if _, err := c.postForm(APIURL+"/batch/checkBatchTask.action", map[string]string{
			"type":   opType,
			"taskId": taskID,
		}, &resp); err != nil {
			return err
		}
		switch resp.TaskStatus {
		case 4: // 完成
			if resp.FailedCount > 0 {
				return fmt.Errorf("任务有 %d 项失败", resp.FailedCount)
			}
			return nil
		case 2: // 存在冲突
			return errors.New("存在同名文件冲突")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("task %s timed out", taskID)
		}
		time.Sleep(interval)
	}
}

// Remove 删除文件或文件夹
func (c *Client) Remove(path string) error {
	obj, err := c.GetByPath(path)
	if err != nil {
		return err
	}
	item := batchTaskItem{FileID: obj.GetID(), FileName: obj.GetName()}
	if obj.IsDir() {
		item.IsFolder = 1
	}
	taskID, err := c.batchTask("DELETE", []batchTaskItem{item}, "")
	if err != nil {
		return err
	}
	if err := c.waitTask("DELETE", taskID, 400*time.Millisecond, 5*time.Minute); err != nil {
		return err
	}
	c.invalidateListCache()
	return nil
}

// Rename 重命名
func (c *Client) Rename(path, newName string) error {
	if err := c.ensureLogin(); err != nil {
		return err
	}
	obj, err := c.GetByPath(path)
	if err != nil {
		return err
	}
	endpoint, params := "renameFile.action", Params{"fileId": obj.GetID(), "destFileName": newName}
	if obj.IsDir() {
		endpoint = "renameFolder.action"
		params = Params{"folderId": obj.GetID(), "destFolderName": newName}
	}
	_, err = c.post(c.fileAPI(endpoint, true), c.withFamily(params), nil)
	if err == nil {
		c.invalidateListCache()
	}
	return err
}

// Move 移动文件/文件夹到目标目录
func (c *Client) Move(srcPath, dstDirPath string) error {
	obj, err := c.GetByPath(srcPath)
	if err != nil {
		return err
	}
	dstID, err := c.resolvePath(dstDirPath)
	if err != nil {
		return err
	}
	item := batchTaskItem{FileID: obj.GetID(), FileName: obj.GetName()}
	if obj.IsDir() {
		item.IsFolder = 1
	}
	taskID, err := c.batchTask("MOVE", []batchTaskItem{item}, dstID)
	if err != nil {
		return err
	}
	if err := c.waitTask("MOVE", taskID, 400*time.Millisecond, 5*time.Minute); err != nil {
		return err
	}
	c.invalidateListCache()
	return nil
}

// Copy 复制文件/文件夹
func (c *Client) Copy(srcPath, dstDirPath string) error {
	obj, err := c.GetByPath(srcPath)
	if err != nil {
		return err
	}
	dstID, err := c.resolvePath(dstDirPath)
	if err != nil {
		return err
	}
	item := batchTaskItem{FileID: obj.GetID(), FileName: obj.GetName()}
	if obj.IsDir() {
		item.IsFolder = 1
	}
	taskID, err := c.batchTask("COPY", []batchTaskItem{item}, dstID)
	if err != nil {
		return err
	}
	if err := c.waitTask("COPY", taskID, time.Second, 10*time.Minute); err != nil {
		return err
	}
	c.invalidateListCache()
	return nil
}

func jsonString(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Stat 获取存储容量
// SpaceUsage 一个云空间的使用量
type SpaceUsage struct {
	Total int64 `json:"total"`
	Used  int64 `json:"used"`
	Free  int64 `json:"free"`
}

// CapacityAll 一次读取个人云与家庭云的容量（同一接口的两个字段）
func (c *Client) CapacityAll() (personal, family SpaceUsage, err error) {
	if err = c.ensureLogin(); err != nil {
		return
	}
	var resp struct {
		ResCode           int `json:"res_code"`
		CloudCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
			FreeSize  int64 `json:"freeSize"`
		} `json:"cloudCapacityInfo"`
		FamilyCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
			FreeSize  int64 `json:"freeSize"`
		} `json:"familyCapacityInfo"`
	}
	_, err = c.get(APIURL+"/portal/getUserSizeInfo.action", nil, &resp)
	personal = SpaceUsage{Total: resp.CloudCapacityInfo.TotalSize, Used: resp.CloudCapacityInfo.UsedSize, Free: resp.CloudCapacityInfo.FreeSize}
	family = SpaceUsage{Total: resp.FamilyCapacityInfo.TotalSize, Used: resp.FamilyCapacityInfo.UsedSize, Free: resp.FamilyCapacityInfo.FreeSize}
	return
}

// CapacityPersonal 只读取个人云容量；家庭云关闭时使用，避免解析家庭云信息。
func (c *Client) CapacityPersonal() (personal SpaceUsage, err error) {
	if err = c.ensureLogin(); err != nil {
		return
	}
	var resp struct {
		ResCode           int `json:"res_code"`
		CloudCapacityInfo struct {
			TotalSize int64 `json:"totalSize"`
			UsedSize  int64 `json:"usedSize"`
			FreeSize  int64 `json:"freeSize"`
		} `json:"cloudCapacityInfo"`
	}
	_, err = c.get(APIURL+"/portal/getUserSizeInfo.action", nil, &resp)
	personal = SpaceUsage{Total: resp.CloudCapacityInfo.TotalSize, Used: resp.CloudCapacityInfo.UsedSize, Free: resp.CloudCapacityInfo.FreeSize}
	return
}

func (c *Client) Capacity() (total, used int64, err error) {
	p, f, err := c.CapacityAll()
	if c.IsFamily() {
		return f.Total, f.Used, err
	}
	return p.Total, p.Used, err
}

// escapePath 转义路径中的特殊字符
func escapePath(p string) string {
	return url.PathEscape(p)
}
