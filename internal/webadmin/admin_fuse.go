package webadmin

import (
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// FuseMount 供启动时自动挂载调用
func (a *Admin) FuseMount(mountPoint string, allowOther bool) error {
	if a.fuse == nil {
		return errors.New("当前平台不支持 FUSE")
	}
	return a.fuse.FuseMount(mountPoint, allowOther)
}

func (a *Admin) apiFuse(w http.ResponseWriter, r *http.Request) {
	space := r.URL.Query().Get("space")
	if space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	data := map[string]interface{}{}
	if a.fuse == nil {
		data["supported"] = false
		data["mounted"] = false
		data["error"] = "当前平台不支持 FUSE"
	} else if space == "family" {
		for k, v := range a.fuse.FuseStatusFor("family") {
			data[k] = v
		}
	} else {
		for k, v := range a.fuse.FuseStatus() {
			data[k] = v
		}
	}
	mp, allow, auto := a.client.FuseSettings()
	if space == "family" {
		mp, allow, auto = a.client.FamilyFuseSettings()
	}
	if space == "family" {
		data["mountpoint"] = mp // 家庭云使用自己保存的挂载点，不再提供默认位置
	} else if cur, _ := data["mountpoint"].(string); cur == "" {
		data["mountpoint"] = mp
	}
	data["allow_other_cfg"] = allow
	data["auto"] = auto
	respondOK(w, data)
}

func (a *Admin) apiFuseMount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.fuse == nil {
		respondErr(w, http.StatusBadRequest, errors.New("当前平台不支持 FUSE"))
		return
	}
	var req struct {
		MountPoint string `json:"mountpoint"`
		AllowOther bool   `json:"allow_other"`
		Auto       bool   `json:"auto"`
		Space      string `json:"space"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if req.Space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	// 手动挂载即视为用户希望下次启动自动挂载，不接受调用方覆盖。
	req.Auto = true
	req.MountPoint = strings.TrimSpace(req.MountPoint)
	if req.MountPoint == "" {
		respondErr(w, http.StatusBadRequest, errors.New("请填写挂载点目录"))
		return
	}
	if !filepath.IsAbs(req.MountPoint) {
		respondErr(w, http.StatusBadRequest, errors.New("挂载点必须是绝对路径"))
		return
	}
	clean := filepath.Clean(req.MountPoint)
	if req.Space == "family" {
		if err := a.fuse.FuseMountFor("family", clean, req.AllowOther); err != nil {
			respondErr(w, http.StatusBadRequest, err)
			return
		}
		if err := a.client.SetFamilyFuseSettings(clean, req.AllowOther, req.Auto); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save family fuse settings:", err)
		}
	} else {
		if err := a.fuse.FuseMount(clean, req.AllowOther); err != nil {
			respondErr(w, http.StatusBadRequest, err)
			return
		}
		if err := a.client.SetFuseSettings(clean, req.AllowOther, req.Auto); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save fuse settings:", err)
		}
	}
	respondOK(w, map[string]interface{}{"msg": "已挂载到 " + clean, "mountpoint": clean, "space": req.Space})
}

func (a *Admin) apiFuseUnmount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	if a.fuse == nil {
		respondErr(w, http.StatusBadRequest, errors.New("当前平台不支持 FUSE"))
		return
	}
	var req struct {
		Space string `json:"space"`
	}
	_ = decodeJSON(r, &req)
	if req.Space == "family" && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	var err error
	if req.Space == "family" {
		err = a.fuse.FuseUnmountFor("family")
	} else {
		err = a.fuse.FuseUnmount()
	}
	if err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	// 卸载后必须关闭自动挂载，避免下次启动又挂回来。
	if req.Space == "family" {
		mp, allow, _ := a.client.FamilyFuseSettings()
		if err := a.client.SetFamilyFuseSettings(mp, allow, false); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save family fuse auto:", err)
		}
	} else {
		mp, allow, _ := a.client.FuseSettings()
		if err := a.client.SetFuseSettings(mp, allow, false); err != nil {
			fmt.Fprintln(os.Stderr, "[admin] save fuse auto:", err)
		}
	}
	respondOK(w, map[string]interface{}{"msg": "已卸载", "space": req.Space})
}
