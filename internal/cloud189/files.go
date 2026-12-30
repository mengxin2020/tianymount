package cloud189

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

// cachePath 写入路径缓存，带 TTL 与容量上限（按写入时间淘汰最旧项）。
func (c *Client) cachePath(path, id string) {
	c.ensureCacheFresh()
	c.cacheMu.Lock()
	if len(c.pathCache) >= pathCacheMax {
		var oldest string
		var oldestAt time.Time
		found := false
		for k, e := range c.pathCache {
			if time.Since(e.at) >= pathCacheTTL {
				oldest, found = k, true
				break
			}
			if !found || e.at.Before(oldestAt) {
				oldest, oldestAt, found = k, e.at, true
			}
		}
		if found {
			delete(c.pathCache, oldest)
		}
	}
	c.pathCache[path] = pathCacheEntry{id: id, at: time.Now()}
	c.cacheMu.Unlock()
}

// cachedPath 读取路径缓存；过期条目视为未命中。
func (c *Client) cachedPath(path string) (string, bool) {
	c.ensureCacheFresh()
	c.cacheMu.RLock()
	e, ok := c.pathCache[path]
	c.cacheMu.RUnlock()
	if !ok || time.Since(e.at) >= pathCacheTTL {
		return "", false
	}
	return e.id, true
}

// PathOfID 反向查找路径缓存，返回该 ID 最近写入的路径（未命中返回空串）。
// 用于日志展示（转存目标目录名等）；调用方在空串时应回退为显示 ID。
func (c *Client) PathOfID(id string) string {
	if id == "" {
		return ""
	}
	c.ensureCacheFresh()
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()
	var bestPath string
	var bestAt time.Time
	for p, e := range c.pathCache {
		if e.id == id && (bestPath == "" || e.at.After(bestAt)) {
			bestPath, bestAt = p, e.at
		}
	}
	return bestPath
}

// List 列出目录内容。短期缓存避免 WebDAV/FUSE 重复分页拉取同一大目录。
func (c *Client) List(parentID string) ([]Object, error) {
	c.ensureCacheFresh()
	c.cacheMu.RLock()
	if e, ok := c.listCache[parentID]; ok && time.Since(e.at) < listCacheTTL {
		objects := e.objects
		c.cacheMu.RUnlock()
		// 命中时刷新时间戳，使淘汰策略接近 LRU 而非 FIFO
		c.cacheMu.Lock()
		if cur, ok := c.listCache[parentID]; ok {
			cur.at = time.Now()
			c.listCache[parentID] = cur
		}
		c.cacheMu.Unlock()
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

// ListUncached 绕过列表缓存直接查询云端。
// 用于需要强一致性的安全检查（例如 FUSE rmdir 判空），避免 30s 缓存导致误删。
func (c *Client) ListUncached(parentID string) ([]Object, error) {
	return c.listUncached(parentID)
}

// invalidateListCache 写操作后清空全部缓存，避免旧的直链/路径残留。
func (c *Client) invalidateListCache() { c.clearCaches() }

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

const (
	downloadLinkTTL = 5 * time.Minute
	downloadLinkMax = 1024 // 避免浏览海量文件后直链缓存无界增长
)

// DownloadURL 获取文件下载直链（5 分钟内复用，避免 FUSE 每次读取都打 API）
func (c *Client) DownloadURL(fileID string) (string, error) {
	c.ensureCacheFresh()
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
	c.rememberDownloadURL(fileID, u)
	return u, nil
}

// rememberDownloadURL 带容量上限地写入直链缓存
func (c *Client) rememberDownloadURL(fileID, u string) {
	c.ensureCacheFresh()
	c.cacheMu.Lock()
	if len(c.downloadCache) >= downloadLinkMax {
		oldestKey, oldestAt := "", time.Time{}
		for k, e := range c.downloadCache {
			if time.Since(e.at) >= downloadLinkTTL {
				delete(c.downloadCache, k)
				continue
			}
			if oldestKey == "" || e.at.Before(oldestAt) {
				oldestKey, oldestAt = k, e.at
			}
		}
		if len(c.downloadCache) >= downloadLinkMax && oldestKey != "" {
			delete(c.downloadCache, oldestKey)
		}
	}
	c.downloadCache[fileID] = downloadLink{url: u, at: time.Now()}
	c.cacheMu.Unlock()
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
	c.ensureCacheFresh()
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
		c.rememberDownloadURL(fileID, u)
		body, _, err = c.openDownload(u, offset)
	}
	if err != nil {
		return nil, err
	}
	// 全局下载限速：WebDAV / FUSE / 管理端下载共用同一个带宽额度
	return &throttledReader{r: body, limiter: c.downloadLimiter()}, nil
}

// safeDownloadRedirect 限制重定向次数，并拒绝指向本机/内网 IP 字面量的 Location，
// 避免云端返回的直链被劫持后借下载通道探测内网。
func safeDownloadRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 2 {
		return errors.New("download redirect limit exceeded")
	}
	if ip := net.ParseIP(req.URL.Hostname()); ip != nil &&
		(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return errors.New("download redirect to private address rejected")
	}
	return nil
}

// openDownload 请求直链并跟随一次 302，返回响应体、状态码
func (c *Client) openDownload(u string, offset int64) (io.ReadCloser, int, error) {
	// 首段直链来自云端 API：只校验协议，不过滤内网 IP。
	// 局域网加速场景可能返回 192.168.x.x 直链，若在这里拒绝会导致下载永久失败
	// （DownloadFrom 只在 404 时重试，不覆盖这里的错误）。
	// 内网防护保留在第二段显式 302 上。
	firstURL, e := url.Parse(u)
	if e != nil || (firstURL.Scheme != "http" && firstURL.Scheme != "https") || firstURL.Host == "" {
		return nil, 0, errors.New("invalid download url")
	}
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
		locURL, e := url.Parse(loc)
		if e != nil || (locURL.Scheme != "http" && locURL.Scheme != "https") {
			return nil, status, errors.New("invalid redirect location")
		}
		if e := safeDownloadRedirect(&http.Request{URL: locURL}, nil); e != nil {
			return nil, status, e
		}
		req2, e := http.NewRequest(http.MethodGet, loc, nil)
		if e != nil {
			return nil, status, e
		}
		req2.Header.Set("User-Agent", UserAgent)
		if offset > 0 {
			req2.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		// 第二段使用受限的客户端：允许 CDN 的一跳重定向，但不跟随到内网地址
		redirectClient := &http.Client{
			Transport:     c.stream.Transport,
			Jar:           c.stream.Jar,
			CheckRedirect: safeDownloadRedirect,
		}
		resp, err = redirectClient.Do(req2)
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
	prefixParts := make([]string, 0, len(parts))
	for _, name := range parts {
		if name == "" {
			continue
		}
		prefixParts = append(prefixParts, name)
		prefix := strings.Join(prefixParts, "/")
		obj, err := c.findChild(parentID, name)
		if err == nil {
			if !obj.IsDir() {
				return fmt.Errorf("path component is a file: %s", name)
			}
			parentID = obj.GetID()
			continue
		}
		if !errors.Is(err, ErrChildNotFound) {
			// 网络/API 失败时不能当作“目录不存在”继续创建。
			return err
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
		c.cachePath(prefix, parentID)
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
		form["familyId"] = c.familyID()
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
	// lastStatus 记录最近一次查询到的状态，用于超时时区分"受理中"与真正卡死
	lastStatus := -1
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
		// 必须在 switch 之前检查：下面的完成/冲突/失败分支都会提前 return，
		// 放在后面会让业务错误被误判成成功。
		if resp.ResCode != 0 {
			return fmt.Errorf("查询任务 %s 失败: res_code=%d", taskID, resp.ResCode)
		}
		lastStatus = resp.TaskStatus
		switch resp.TaskStatus {
		case 4: // 完成
			if resp.FailedCount > 0 {
				return fmt.Errorf("任务有 %d 项失败", resp.FailedCount)
			}
			return nil
		case 2: // 存在冲突
			return errors.New("存在同名文件冲突")
		case 5, -1: // 取消/异常：明确失败
			return fmt.Errorf("任务 %s 异常 (status=%d)", taskID, resp.TaskStatus)
		case 3:
			// 云端用 3 表示"已受理/处理中"（res_message=成功），操作会异步生效。
			// 不能立即当作成功：受理不代表最终完成，继续轮询直到完成或超时。
			if resp.FailedCount > 0 {
				return fmt.Errorf("任务 %s 有 %d 项失败", taskID, resp.FailedCount)
			}
		}
		if time.Now().After(deadline) {
			if lastStatus == 3 {
				// 期限内一直处于受理中：操作已被云端接受且未报任何失败，
				// 判失败会让客户端误以为操作没有生效，按已受理返回成功并提示。
				fmt.Fprintf(os.Stderr, "[cloud189] 任务 %s (type=%s) 受理中未完成，云端将继续异步执行\n", taskID, opType)
				return nil
			}
			return fmt.Errorf("task %s timed out (status=%d)", taskID, lastStatus)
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

// Move 移动文件/文件夹到目标目录，保留原文件名
func (c *Client) Move(srcPath, dstDirPath string) error {
	return c.MoveTo(srcPath, dstDirPath, "")
}

// MoveTo 移动文件/文件夹到目标目录并可指定新文件名。
// 使用天翼云专用 moveFile.action / moveFolder.action：一步完成移动（可同时改名），
// 同步返回结果，不依赖批量任务的异步状态（批量 MOVE 实测会报 status=3 但未生效）。
func (c *Client) MoveTo(srcPath, dstDirPath, newName string) error {
	obj, err := c.GetByPath(srcPath)
	if err != nil {
		return err
	}
	dstID, err := c.resolvePath(dstDirPath)
	if err != nil {
		return err
	}
	name := obj.GetName()
	if newName != "" {
		name = newName
	}
	endpoint, params := "moveFile.action", Params{
		"fileId":             obj.GetID(),
		"destFileName":       name,
		"destParentFolderId": dstID,
	}
	if obj.IsDir() {
		endpoint = "moveFolder.action"
		params = Params{
			"folderId":           obj.GetID(),
			"destFolderName":     name,
			"destParentFolderId": dstID,
		}
	}
	if _, err := c.post(c.fileAPI(endpoint, true), c.withFamily(params), nil); err != nil {
		return fmt.Errorf("移动失败: %w", err)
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

// ---- 跨云转存（个人云 ⇄ 家庭云）----
//
// 官方批量任务接口用 copyType 区分转存方向，两个方向对会话签名的要求不同：
//   - copyType=1 个人云 → 家庭云：必须用个人会话签名发起（家庭会话会报 App Not Exist），
//     轮询 checkBatchTask 不带 familyId；
//   - copyType=2 家庭云 → 个人云：必须用家庭会话签名发起，
//     轮询 checkBatchTask 需带 familyId 查询参数，且 taskInfos 携带 srcParentId。

// FamilyRootFolderID 家庭云根目录在批量任务接口中的目标目录 ID。
const FamilyRootFolderID = "0"

// 跨云转存同名冲突处理策略（与官方客户端 dealWay 取值一致）。
const (
	ConflictDealWayError     = 0 // 冲突时报错（默认）
	ConflictDealWaySkip      = 1 // 冲突时跳过：保留目标已有文件
	ConflictDealWayKeepBoth  = 2 // 冲突时保留两者：服务端自动重命名
	ConflictDealWayOverwrite = 3 // 冲突时覆盖目标文件
)

// crossTaskItem 跨云转存批量任务项。
type crossTaskItem struct {
	FileID      string `json:"fileId"`
	FileName    string `json:"fileName"`
	IsFolder    int    `json:"isFolder"`
	SrcParentID string `json:"srcParentId,omitempty"`
}

// objectParentID 提取列表对象携带的服务端父目录 ID（未知类型返回空串）。
func objectParentID(o Object) string {
	switch v := o.(type) {
	case *File:
		return v.ParentID
	case *Folder:
		return v.ParentID
	case *newFile:
		return v.ParentID.String()
	case *newFolder:
		return v.ParentID.String()
	}
	return ""
}

// transferDstLabel 转存日志的目标目录显示名：根目录用可读名称，其余优先显示实际路径，最后回退为 ID。
func transferDstLabel(dstLabel, dstFolderID string) string {
	switch dstFolderID {
	case FamilyRootFolderID:
		return "家庭云根目录"
	case RootFolderID:
		return "个人云根目录"
	}
	if dstLabel != "" {
		return dstLabel
	}
	return dstFolderID
}

// TransferToFamily 把个人云文件/文件夹转存到家庭云目录（copyType=1）。
// 必须在个人云上下文客户端上调用（个人会话签名）。
// familyID 为目标家庭 ID；dstFolderID 为家庭云目标目录 ID，家庭云根目录传 FamilyRootFolderID；
// conflictDealWay 为同名冲突处理策略（见 ConflictDealWay* 常量）；
// dstLabel 为目标目录的显示名（用于日志，可传空串回退为 ID）。
func (c *Client) TransferToFamily(familyID, dstFolderID string, src Object, conflictDealWay int, dstLabel string) error {
	if c.IsFamily() {
		return errors.New("转存到家庭云必须在个人云上下文发起")
	}
	return c.createCrossTransferTask("1", familyID, dstFolderID, src, "", conflictDealWay, false, dstLabel)
}

// TransferToPersonal 把家庭云文件/文件夹转存到个人云目录（copyType=2）。
// 必须在家庭云上下文客户端上调用（家庭会话签名）。
// familyID 为所属家庭 ID；dstFolderID 为个人云目标目录 ID（个人云根目录为 -11）；
// srcParentID 为源对象父目录 ID，家庭云根目录下的对象传空串（内部会尝试从对象提取）；
// conflictDealWay 为同名冲突处理策略（见 ConflictDealWay* 常量）；
// dstLabel 为目标目录的显示名（用于日志，可传空串回退为 ID）。
func (c *Client) TransferToPersonal(familyID, srcParentID, dstFolderID string, src Object, conflictDealWay int, dstLabel string) error {
	if !c.IsFamily() {
		return errors.New("转存到个人云必须在家庭云上下文发起")
	}
	return c.createCrossTransferTask("2", familyID, dstFolderID, src, srcParentID, conflictDealWay, false, dstLabel)
}

// createCrossTransferTask 创建跨云转存批量任务并等待完成。
// requireDone=true 时严格等待任务真正完成（status=4，status=3 受理中继续轮询），
// 供中转上传使用：必须确认复制落地后才能删除家庭云源文件，否则可能与在途复制竞争导致数据丢失。
// dstLabel 为目标目录显示名（实际路径），用于日志；空串回退为 ID。
func (c *Client) createCrossTransferTask(copyType, familyID, dstFolderID string, src Object, srcParentID string, conflictDealWay int, requireDone bool, dstLabel string) (err error) {
	// copyType=1 个人会话发起（个人云→家庭云）；copyType=2 家庭会话发起（家庭云→个人云）
	direction := "个人云→家庭云"
	if copyType == "2" {
		direction = "家庭云→个人云"
	}
	// 失败也统一用 [transfer] 日志输出，与开始/完成行配对，管理端不再重复记录
	defer func() {
		if err != nil {
			if src == nil {
				fmt.Fprintf(os.Stderr, "[transfer] 转存失败: 原因=%s\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "[transfer] 转存失败(%s): %s 原因=%s\n", direction, src.GetName(), err)
			}
		}
	}()
	if src == nil || src.GetID() == "" {
		return errors.New("源对象不存在")
	}
	if familyID == "" {
		return errors.New("缺少家庭云 ID，请先在概览页启用家庭云")
	}
	if err := c.ensureLogin(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[transfer] 转存开始(%s): %s (familyId=%s, 目标目录=%s)\n",
		direction, src.GetName(), familyID, transferDstLabel(dstLabel, dstFolderID))
	item := crossTaskItem{FileID: src.GetID(), FileName: src.GetName()}
	if src.IsDir() {
		item.IsFolder = 1
	}
	if copyType == "2" {
		if srcParentID == "" {
			srcParentID = objectParentID(src)
		}
		item.SrcParentID = srcParentID
	}
	taskInfos, err := json.Marshal([]crossTaskItem{item})
	if err != nil {
		return err
	}
	form := map[string]string{
		"type":      "COPY",
		"taskInfos": string(taskInfos),
		"familyId":  familyID,
		"copyType":  copyType,
	}
	if dstFolderID != "" {
		form["targetFolderId"] = dstFolderID
	}
	var resp struct {
		ResCode int    `json:"res_code"`
		TaskID  string `json:"taskId"`
	}
	if _, err := c.postForm(APIURL+"/batch/createBatchTask.action", form, &resp); err != nil {
		return err
	}
	if resp.TaskID == "" {
		return fmt.Errorf("创建转存任务失败: res_code=%d", resp.ResCode)
	}
	if err := c.waitCrossTask(copyType, familyID, dstFolderID, resp.TaskID, conflictDealWay, requireDone, time.Second, 10*time.Minute); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "[transfer] 转存完成(%s): %s\n", direction, src.GetName())
	return nil
}

// waitCrossTask 轮询跨云转存任务状态，语义与 waitTask 一致；
// 区别在于 copyType=2（家庭会话任务）的 checkBatchTask 需带 familyId 查询参数。
// conflictDealWay > 0 时同名冲突按策略自动处理（最多 5 次，防止服务端持续报冲突时循环打 API），
// 否则冲突直接报错。requireDone=true 时 status=3（受理中）继续轮询直到真正完成。
func (c *Client) waitCrossTask(copyType, familyID, dstFolderID, taskID string, conflictDealWay int, requireDone bool, interval, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	resolves := 0
	for {
		var resp struct {
			ResCode     int    `json:"res_code"`
			TaskStatus  int    `json:"taskStatus"`
			TaskID      string `json:"taskId"`
			FailedCount int    `json:"failedCount"`
		}
		form := map[string]string{"type": "COPY", "taskId": taskID}
		var err error
		if copyType == "2" {
			_, err = c.request(APIURL+"/batch/checkBatchTask.action", http.MethodPost, Params{"familyId": familyID}, &resp, func(r *resty.Request) {
				r.SetFormData(form)
			})
		} else {
			_, err = c.postForm(APIURL+"/batch/checkBatchTask.action", form, &resp)
		}
		if err != nil {
			return err
		}
		// 必须在 switch 之前检查：下面的完成/冲突/失败分支都会提前 return，
		// 放在后面会让业务错误被误判成成功。
		if resp.ResCode != 0 {
			return fmt.Errorf("查询转存任务 %s 失败: res_code=%d", taskID, resp.ResCode)
		}
		switch resp.TaskStatus {
		case 4: // 完成
			if resp.FailedCount > 0 {
				return fmt.Errorf("转存任务有 %d 项失败", resp.FailedCount)
			}
			return nil
		case 2: // 目标目录存在同名冲突
			if conflictDealWay <= ConflictDealWayError {
				return errors.New("目标目录存在同名文件，请重命名后重试")
			}
			resolves++
			if resolves > 5 {
				return errors.New("转存冲突反复出现，已中止（请检查目标目录中的同名文件）")
			}
			// 按策略处理冲突后继续轮询任务状态
			if err := c.resolveCrossConflict(copyType, familyID, taskID, dstFolderID, conflictDealWay); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "[transfer] 转存冲突已按策略处理: dealWay=%d\n", conflictDealWay)
		case 5, -1: // 取消/异常：明确失败
			return fmt.Errorf("转存任务 %s 异常 (status=%d)", taskID, resp.TaskStatus)
		case 3: // 云端用 3 表示"已受理/处理中"（res_message=成功），操作会异步生效
			if resp.FailedCount > 0 {
				return fmt.Errorf("转存任务 %s 有 %d 项失败", taskID, resp.FailedCount)
			}
			if requireDone {
				// 严格模式（中转上传）：受理中不算完成，继续轮询直到 status=4，
				// 确保后续删除家庭源文件时复制已真正落地
				break
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("转存任务 %s 超时", taskID)
		}
		time.Sleep(interval)
	}
}

// resolveCrossConflict 按官方客户端流程处理转存同名冲突：
// getConflictTaskInfo 取冲突清单 → manageBatchTask 携带 dealWay 逐项裁决 → 任务继续执行。
func (c *Client) resolveCrossConflict(copyType, familyID, taskID, dstFolderID string, dealWay int) error {
	var conflicts struct {
		ResCode   int    `json:"res_code"`
		TaskInfos []struct {
			FileID   FlexString `json:"fileId"`
			FileName string     `json:"fileName"`
			IsFolder int        `json:"isFolder"`
		} `json:"taskInfos"`
	}
	form := map[string]string{"type": "COPY", "taskId": taskID}
	var err error
	if copyType == "2" {
		_, err = c.request(APIURL+"/batch/getConflictTaskInfo.action", http.MethodPost, Params{"familyId": familyID}, &conflicts, func(r *resty.Request) {
			r.SetFormData(form)
		})
	} else {
		_, err = c.postForm(APIURL+"/batch/getConflictTaskInfo.action", form, &conflicts)
	}
	if err != nil {
		return err
	}
	if len(conflicts.TaskInfos) == 0 {
		return errors.New("服务端未返回冲突文件信息")
	}
	payload := make([]map[string]any, 0, len(conflicts.TaskInfos))
	for _, item := range conflicts.TaskInfos {
		payload = append(payload, map[string]any{
			"fileId":   item.FileID.String(),
			"fileName": item.FileName,
			"isFolder": item.IsFolder,
			"dealWay":  dealWay,
		})
	}
	infos, merr := json.Marshal(payload)
	if merr != nil {
		return merr
	}
	manage := map[string]string{
		"taskId":         taskID,
		"type":           "COPY",
		"targetFolderId": dstFolderID,
		"taskInfos":      string(infos),
	}
	if copyType == "2" {
		_, err = c.request(APIURL+"/batch/manageBatchTask.action", http.MethodPost, Params{"familyId": familyID}, nil, func(r *resty.Request) {
			r.SetFormData(manage)
		})
	} else {
		_, err = c.postForm(APIURL+"/batch/manageBatchTask.action", manage, nil)
	}
	return err
}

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
	if err == nil && resp.ResCode != 0 {
		err = fmt.Errorf("查询容量失败: res_code=%d", resp.ResCode)
	}
	if err != nil {
		return
	}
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
	if err == nil && resp.ResCode != 0 {
		err = fmt.Errorf("查询容量失败: res_code=%d", resp.ResCode)
	}
	if err != nil {
		return
	}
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
