package webadmin

import (
	_ "embed"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

// defaultAdminUploadLimit 是管理端单次上传的总量上限，防止认证用户把临时盘写满。
// 可通过 TIANYI_MAX_UPLOAD_MB 调整；设为 0 表示显式关闭限制。
const defaultAdminUploadLimit = int64(10) << 30 // 10 GiB

// adminUploadLimit 读取上传上限配置（单位 MB）。无效值回退到默认值。
func adminUploadLimit() int64 {
	v := strings.TrimSpace(os.Getenv("TIANYI_MAX_UPLOAD_MB"))
	if v == "" {
		return defaultAdminUploadLimit
	}
	mb, err := strconv.ParseInt(v, 10, 64)
	if err != nil || mb < 0 {
		return defaultAdminUploadLimit
	}
	if mb == 0 {
		return 0
	}
	// 避免移位溢出，最高按 1 TiB 处理。
	if mb > 1<<20 {
		mb = 1 << 20
	}
	return mb << 20
}

type listItem struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime string `json:"mtime"`
	ID    string `json:"id"`
}

type opResult struct {
	Name  string `json:"name,omitempty"`
	Path  string `json:"path,omitempty"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Rapid bool   `json:"rapid,omitempty"`
	Msg   string `json:"msg,omitempty"`
}

func (a *Admin) apiList(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	p := normPath(r.URL.Query().Get("path"))
	root, _ := cl.FileSettings()
	root = normPath(root)
	if root != "" {
		if p == "" {
			p = root
		}
		if !underCloudRoot(p, root) {
			respondErr(w, http.StatusForbidden, fmt.Errorf("已限制在 /%s 目录内", root))
			return
		}
	}
	objs, err := cl.ListByPath(p)
	if err != nil && p != "" && (root == "" || p == root) {
		// GET 请求不能有副作用：只告知前端根目录已失效，由前端显式切换到空间根目录。
		respondOK(w, map[string]interface{}{"path": "", "items": []listItem{}, "root_invalid": true})
		return
	}
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	items := make([]listItem, 0, len(objs))
	for _, o := range objs {
		items = append(items, listItem{
			Name:  o.GetName(),
			Dir:   o.IsDir(),
			Size:  o.GetSize(),
			MTime: modTimeOf(o),
			ID:    o.GetID(),
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Dir != items[j].Dir {
			return items[i].Dir
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})
	respondOK(w, map[string]interface{}{"path": p, "items": items})
}

func (a *Admin) apiMkdir(w http.ResponseWriter, r *http.Request) {
	cl, ok := a.writableClient(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		respondErr(w, http.StatusBadRequest, errors.New("文件夹名称不合法"))
		return
	}
	if err := a.checkFilePath(cl, joinPath(normPath(req.Path), name)); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	if err := cl.Mkdir(joinPath(normPath(req.Path), name)); err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "已创建文件夹"})
}

func (a *Admin) apiRename(w http.ResponseWriter, r *http.Request) {
	cl, ok := a.writableClient(w, r)
	if !ok {
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	p := normPath(req.Path)
	name := strings.TrimSpace(req.Name)
	if p == "" {
		respondErr(w, http.StatusBadRequest, errors.New("不能重命名根目录"))
		return
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		respondErr(w, http.StatusBadRequest, errors.New("名称不合法"))
		return
	}
	if err := a.checkFilePath(cl, p); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	if err := cl.Rename(p, name); err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "已重命名"})
}

func (a *Admin) apiDelete(w http.ResponseWriter, r *http.Request) {
	cl, ok := a.writableClient(w, r)
	if !ok {
		return
	}
	var req struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	if len(paths) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("未指定要删除的文件"))
		return
	}
	results := make([]opResult, 0, len(paths))
	for _, p := range paths {
		p = normPath(p)
		if p == "" {
			results = append(results, opResult{Path: p, Error: "不能删除根目录"})
			continue
		}
		if err := a.checkFilePath(cl, p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		if err := cl.Remove(p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
		} else {
			results = append(results, opResult{Path: p, OK: true})
		}
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiMove(w http.ResponseWriter, r *http.Request) {
	a.batchTransfer(w, r, false)
}

func (a *Admin) apiCopy(w http.ResponseWriter, r *http.Request) {
	a.batchTransfer(w, r, true)
}

func (a *Admin) batchTransfer(w http.ResponseWriter, r *http.Request, copyOp bool) {
	cl, ok := a.writableClient(w, r)
	if !ok {
		return
	}
	var req struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
		Dst   string   `json:"dst"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	dst := normPath(req.Dst)
	if len(paths) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("未指定文件"))
		return
	}
	results := make([]opResult, 0, len(paths))
	for _, p := range paths {
		p = normPath(p)
		if err := a.checkFilePath(cl, p); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		if err := a.checkFilePath(cl, dst); err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		var err error
		if copyOp {
			err = cl.Copy(p, dst)
		} else {
			err = cl.Move(p, dst)
		}
		if err != nil {
			results = append(results, opResult{Path: p, Error: err.Error()})
		} else {
			results = append(results, opResult{Path: p, OK: true})
		}
	}
	respondOK(w, map[string]interface{}{"results": results})
}

// transferFailLog 输出 [transfer] 格式的转存失败日志。
// 转存请求（无论成败）不再记录管理端日志行，统一由 [transfer] 日志承载。
func transferFailLog(dir, name, reason string) {
	if name != "" {
		fmt.Fprintf(os.Stderr, "[transfer] 转存失败(%s): %s 原因=%s\n", dir, name, reason)
	} else {
		fmt.Fprintf(os.Stderr, "[transfer] 转存失败: 原因=%s\n", reason)
	}
}

// apiTransfer 跨云转存：space=personal 把个人云文件转存到家庭云（copyType=1），
// space=family 把家庭云文件转存到个人云（copyType=2）。
// 两个方向都要求已启用家庭云；dst 留空表示对方空间根目录。
// 转存请求由源空间客户端发起（copyType=1 用个人会话、copyType=2 用家庭会话签名），
// 目标目录 ID 由对方空间的客户端解析。
func (a *Admin) apiTransfer(w http.ResponseWriter, r *http.Request) {
	space := r.URL.Query().Get("space")
	fid := r.URL.Query().Get("family_id")
	transferDir := "个人云→家庭云"
	if space == "family" {
		transferDir = "家庭云→个人云"
	}
	if !a.client.FamilyEnabled() {
		err := errors.New("家庭云未启用，请先在概览页启用家庭云")
		transferFailLog("", "", err.Error())
		respondErr(w, http.StatusForbidden, err)
		return
	}
	if err := a.checkWritable(); err != nil {
		transferFailLog("", "", err.Error())
		respondErr(w, http.StatusForbidden, err)
		return
	}
	var req struct {
		Path  string   `json:"path"`
		Paths []string `json:"paths"`
		Dst   string   `json:"dst"`
	}
	if err := decodeJSON(r, &req); err != nil {
		transferFailLog("", "", err.Error())
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	paths := req.Paths
	if len(paths) == 0 && req.Path != "" {
		paths = []string{req.Path}
	}
	if len(paths) == 0 {
		err := errors.New("未指定要转存的文件")
		transferFailLog("", "", err.Error())
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	dst := normPath(req.Dst)

	srcCl := a.clientForSpace(space, fid)
	var dstCl *cloud189.Client
	if space == "family" {
		dstCl = a.clientForSpace("personal", "")
	} else {
		dstCl = a.clientForSpace("family", fid)
	}
	if srcCl == nil || dstCl == nil || srcCl == dstCl {
		err := errors.New("跨云转存上下文不可用，请确认已启用家庭云")
		transferFailLog("", "", err.Error())
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	_, familyID := srcCl.SpaceConfig()
	if familyID == "" {
		_, familyID = dstCl.SpaceConfig()
	}

	results := make([]opResult, 0, len(paths))
	for _, p := range paths {
		p = normPath(p)
		if p == "" {
			transferFailLog(transferDir, "", "不能转存根目录")
			results = append(results, opResult{Path: p, Error: "不能转存根目录"})
			continue
		}
		// 日志里显示文件名而不是完整路径
		name := p
		if idx := strings.LastIndex(p, "/"); idx >= 0 {
			name = p[idx+1:]
		}
		if err := a.checkFilePath(srcCl, p); err != nil {
			transferFailLog(transferDir, name, err.Error())
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		if err := a.checkFilePath(dstCl, dst); err != nil {
			transferFailLog(transferDir, name, err.Error())
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		srcObj, err := srcCl.GetByPath(p)
		if err != nil {
			transferFailLog(transferDir, name, err.Error())
			results = append(results, opResult{Path: p, Error: err.Error()})
			continue
		}
		dstID, err := dstCl.GetIDByPath(dst)
		if err != nil {
			transferFailLog(transferDir, name, fmt.Sprintf("目标目录不可用: %v", err))
			results = append(results, opResult{Path: p, Error: fmt.Sprintf("目标目录不可用: %v", err)})
			continue
		}
		if space == "family" {
			// 家庭云 → 个人云：家庭会话发起；家庭根目录下的对象父 ID 允许为空
			parentPath := ""
			if idx := strings.LastIndex(p, "/"); idx >= 0 {
				parentPath = p[:idx]
			}
			srcParentID, perr := srcCl.GetIDByPath(parentPath)
			if perr != nil {
				transferFailLog(transferDir, name, perr.Error())
				results = append(results, opResult{Path: p, Error: perr.Error()})
				continue
			}
			// 目标目录显示名：优先从目标客户端路径缓存反查实际路径，便于日志阅读
			err = srcCl.TransferToPersonal(familyID, srcParentID, dstID, srcObj, cloud189.ConflictDealWayError, dstCl.PathOfID(dstID))
		} else {
			// 个人云 → 家庭云：个人会话发起；家庭云根目录目标 ID 用 "0"
			if dstID == "" {
				dstID = cloud189.FamilyRootFolderID
			}
			err = srcCl.TransferToFamily(familyID, dstID, srcObj, cloud189.ConflictDealWayError, dstCl.PathOfID(dstID))
		}
		if err != nil {
			// 失败详情已由 cloud189 内部输出 [transfer] 转存失败日志，这里不重复
			results = append(results, opResult{Path: p, Error: err.Error()})
		} else {
			results = append(results, opResult{Path: p, OK: true, Msg: "已转存"})
		}
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiUpload(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	if !cl.IsLoggedIn() {
		respondErr(w, http.StatusUnauthorized, errors.New("尚未登录，请先扫码登录"))
		return
	}
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	dir := normPath(r.URL.Query().Get("path"))
	if err := a.checkFilePath(cl, dir); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	overwrite := r.URL.Query().Get("overwrite") != "0"
	dirID, err := cl.GetIDByPath(dir)
	if err != nil {
		respondErr(w, http.StatusBadGateway, fmt.Errorf("目标目录不可用: %w", err))
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		respondErr(w, http.StatusBadRequest, fmt.Errorf("请使用 multipart/form-data 上传: %w", err))
		return
	}
	tmpDir := os.TempDir()
	if v := os.Getenv("TIANYI_TMPDIR"); v != "" {
		tmpDir = v
	}
	results := make([]opResult, 0, 4)
	limit := adminUploadLimit()
	var uploaded int64
	for {
		part, perr := mr.NextPart()
		if perr == io.EOF {
			break
		}
		if perr != nil {
			respondErr(w, http.StatusBadRequest, perr)
			return
		}
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			continue
		}
		name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		if name == "." || name == ".." || name == "/" {
			_ = part.Close()
			continue
		}
		tmp, terr := os.CreateTemp(tmpDir, "tianyi-admin-*")
		if terr != nil {
			_ = part.Close()
			respondErr(w, http.StatusInternalServerError, terr)
			return
		}
		tmpName := tmp.Name()
		if limit > 0 && uploaded >= limit {
			_ = tmp.Close()
			_ = part.Close()
			_ = os.Remove(tmpName)
			results = append(results, opResult{Name: name, Error: "单次上传总量超过限制"})
			continue
		}
		var copied int64
		var cerr error
		if limit > 0 {
			remaining := limit - uploaded
			copied, cerr = io.CopyN(tmp, part, remaining+1)
			if cerr == nil && copied > remaining {
				cerr = errors.New("文件超过单次上传总量限制")
			}
		} else {
			copied, cerr = io.Copy(tmp, part)
		}
		_ = tmp.Close()
		_ = part.Close()
		if cerr != nil && !errors.Is(cerr, io.EOF) {
			_ = os.Remove(tmpName)
			results = append(results, opResult{Name: name, Error: cerr.Error()})
			continue
		}
		uploaded += copied
		res, uerr := cl.UploadFromPath(tmpName, name, dirID, overwrite)
		_ = os.Remove(tmpName)
		if uerr != nil {
			results = append(results, opResult{Name: name, Error: uerr.Error()})
			continue
		}
		results = append(results, opResult{Name: name, OK: true, Rapid: res.Rapid, Msg: "上传完成"})
	}
	if len(results) == 0 {
		respondErr(w, http.StatusBadRequest, errors.New("没有收到文件"))
		return
	}
	respondOK(w, map[string]interface{}{"results": results})
}

func (a *Admin) apiDownload(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	p := normPath(r.URL.Query().Get("path"))
	if p == "" {
		respondErr(w, http.StatusBadRequest, errors.New("不能下载根目录"))
		return
	}
	if err := a.checkFilePath(cl, p); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return
	}
	obj, err := cl.GetByPath(p)
	if err != nil {
		respondErr(w, http.StatusNotFound, err)
		return
	}
	if obj.IsDir() {
		respondErr(w, http.StatusBadRequest, errors.New("暂不支持下载文件夹"))
		return
	}
	// 先建立下载流（获取直链 + 打开 CDN 响应体），所有可能失败的操作
	// 都必须在写响应头之前完成；否则失败时无法再改状态码，
	// 客户端只能收到空文件或截断文件。
	body, err := cl.DownloadFrom(obj.GetID(), 0)
	if err != nil {
		respondErr(w, http.StatusBadGateway, fmt.Errorf("获取下载直链失败: %w", err))
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": obj.GetName()}))
	if size := obj.GetSize(); size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	if _, err := io.Copy(w, body); err != nil {
		// 流式中途失败：已声明的 Content-Length 未写满，HTTP 客户端可据此感知截断
		fmt.Fprintln(os.Stderr, "[admin] download", p, "failed:", err)
	}
}

func modTimeOf(o cloud189.Object) string {
	return o.GetModifyTime()
}

// underCloudRoot 判断云盘路径是否在限制目录内
func underCloudRoot(p, root string) bool {
	if root == "" {
		return true
	}
	return p == root || strings.HasPrefix(p, root+"/")
}

// checkWritable 只读保护开启时禁止一切写操作
func (a *Admin) checkWritable() error {
	if a.client.FileReadOnly() {
		return errors.New("目录为只读，已禁止写入操作")
	}
	return nil
}

// writableClient 返回请求对应云空间的客户端；只读保护命中时直接回 403 并返回 false
func (a *Admin) writableClient(w http.ResponseWriter, r *http.Request) (*cloud189.Client, bool) {
	cl := a.clientFor(r)
	if err := a.checkWritable(); err != nil {
		respondErr(w, http.StatusForbidden, err)
		return nil, false
	}
	return cl, true
}

// checkFilePath 锁定模式下限制所有文件操作都在指定目录内
func (a *Admin) checkFilePath(cl *cloud189.Client, p string) error {
	root, _ := cl.FileSettings()
	root = normPath(root)
	if root == "" {
		return nil
	}
	if !underCloudRoot(normPath(p), root) {
		return fmt.Errorf("已限制在 /%s 目录内", root)
	}
	return nil
}
