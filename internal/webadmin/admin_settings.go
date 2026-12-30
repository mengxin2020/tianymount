package webadmin

import (
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

func (a *Admin) apiSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		user, pass := a.client.WebDAVCredentials()
		fileRoot, fileReadOnly := a.client.FileSettings()
		dl, ul := a.client.RateLimits()
		respondOK(w, map[string]interface{}{
			"webdav_user":         user,
			"webdav_pass_set":     pass != "",
			"webdav_enabled":      a.client.WebDAVEnabled(),
			"dav_port":            a.webDAVPort(),
			"family_enabled":      a.client.FamilyEnabled(),
			"family_transfer":     a.client.FamilyTransfer(),
			"file_root":           fileRoot,
			"file_root_read_only": fileReadOnly,
			"admin_locked":        a.client.AdminPassword() != "",
			"rate_limit_download": dl,
			"rate_limit_upload":   ul,
			"config_path":         cloud189.ConfigPath(),
			"log_file":            a.logFile,
		})
		return
	}
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req struct {
		Scope           string `json:"scope"`
		WebDAVUser      string `json:"webdav_user"`
		WebDAVPass      string `json:"webdav_pass"`
		ClearWebDAVPass bool   `json:"clear_webdav_pass"`
		WebDAVEnabled   *bool  `json:"webdav_enabled"`
		FamilyEnabled   *bool  `json:"family_enabled"`
		FamilyTransfer  *bool  `json:"family_transfer"`
		AdminPass       string `json:"admin_pass"`
		ClearAdminPass  bool   `json:"clear_admin_pass"`
		FileRoot        string `json:"file_root"`
		FileReadOnly    bool   `json:"file_root_read_only"`
		RateLimitDL     string `json:"rate_limit_download"`
		RateLimitUL     string `json:"rate_limit_upload"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Scope == "" {
		req.Scope = "webdav"
	}
	adminChanged := false
	switch req.Scope {
	case "webdav":
		_, currentPass := a.client.WebDAVCredentials()
		newUser := strings.TrimSpace(req.WebDAVUser)
		newPass := currentPass
		if req.ClearWebDAVPass {
			newPass = ""
		} else if req.WebDAVPass != "" {
			newPass = req.WebDAVPass
		}
		if newUser != "" && newPass == "" {
			respondErr(w, http.StatusBadRequest, errors.New("WebDAV 用户名非空时密码不能为空；如需关闭认证请清空用户名"))
			return
		}
		if err := a.client.SetWebDAVCredentials(newUser, newPass); err != nil {
			respondErr(w, http.StatusInternalServerError, err)
			return
		}
		if req.WebDAVEnabled != nil {
			if err := a.client.SetWebDAVEnabled(*req.WebDAVEnabled); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
		}
	case "paths":
		fileRoot := normPath(req.FileRoot)
		if err := a.client.SetPathSettings(fileRoot, req.FileReadOnly); err != nil {
			respondErr(w, http.StatusInternalServerError, err)
			return
		}
		if a.onRootChange != nil {
			a.onRootChange(fileRoot, req.FileReadOnly)
		}
	case "family":
		if req.FamilyEnabled != nil {
			old := a.client.FamilyEnabled()
			if err := a.client.SetFamilyEnabled(*req.FamilyEnabled); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
			if a.onFamilyChange != nil && old != *req.FamilyEnabled {
				a.onFamilyChange(*req.FamilyEnabled)
			}
		}
		if req.FamilyTransfer != nil {
			if *req.FamilyTransfer {
				// 开启中转：先在家庭云根目录创建中转目录，失败则不保存开关，让问题立即暴露
				if err := a.client.EnsureFamilyTransferFolder(); err != nil {
					respondErr(w, http.StatusBadGateway, fmt.Errorf("创建家庭云中转目录失败: %w", err))
					return
				}
			}
			if err := a.client.SetFamilyTransfer(*req.FamilyTransfer); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
		}
	case "limits":
		if err := a.client.SetRateLimits(req.RateLimitDL, req.RateLimitUL); err != nil {
			respondErr(w, http.StatusBadRequest, err)
			return
		}
	case "admin":
		// 管理端不允许无密码访问：清空密码会把自己锁在门外，直接拒绝。
		if req.ClearAdminPass {
			respondErr(w, http.StatusBadRequest, errors.New("不能关闭管理密码保护"))
			return
		}
		if req.AdminPass != "" {
			if err := a.client.SetAdminPassword(req.AdminPass); err != nil {
				respondErr(w, http.StatusInternalServerError, err)
				return
			}
			adminChanged = true
		}
	default:
		respondErr(w, http.StatusBadRequest, errors.New("未知的设置类型"))
		return
	}
	webdavUser, _ := a.client.WebDAVCredentials()
	fileRoot, fileReadOnly := a.client.FileSettings()
	respondOK(w, map[string]interface{}{
		"msg":                 "设置已保存，立即生效",
		"admin_changed":       adminChanged,
		"admin_locked":        a.client.AdminPassword() != "",
		"webdav_user":         webdavUser,
		"webdav_protect":      webdavUser != "",
		"webdav_enabled":      a.client.WebDAVEnabled(),
		"dav_port":            a.webDAVPort(),
		"family_enabled":      a.client.FamilyEnabled(),
		"family_transfer":     a.client.FamilyTransfer(),
		"file_root":           fileRoot,
		"file_root_read_only": fileReadOnly,
	})
}

// apiBrowse 列出服务器目录（仅目录），供选择挂载点
func (a *Admin) apiBrowse(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		for _, cand := range []string{"/vol1", "/vol2", "/vol3", "/vol4"} {
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				p = cand
				break
			}
		}
		if p == "" {
			p = "/"
		}
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		respondErr(w, http.StatusBadRequest, errors.New("路径必须是绝对路径"))
		return
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		respondErr(w, http.StatusBadRequest, fmt.Errorf("无法读取目录: %w", err))
		return
	}
	type dirItem struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	dirs := make([]dirItem, 0, 64)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirs = append(dirs, dirItem{Name: e.Name(), Path: filepath.Join(p, e.Name())})
		if len(dirs) >= 500 {
			break
		}
	}
	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	// GET 接口不做写测试：创建临时文件会让跨站 GET 产生副作用。
	// 实际可写性由挂载/上传时的错误反馈体现。
	respondOK(w, map[string]interface{}{
		"path":   p,
		"parent": parent,
		"dirs":   dirs,
	})
}
