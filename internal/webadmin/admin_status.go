package webadmin

import (
	"context"
	_ "embed"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

func (a *Admin) apiStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	status, errMsg := a.status, a.errMsg
	hasQR, qrAt := len(a.qrPNG) > 0, a.qrAt
	a.mu.Unlock()

	info := a.client.SessionInfo()
	webdavUser, _ := a.client.WebDAVCredentials()
	fileRoot, fileReadOnly := a.client.FileSettings()
	respondOK(w, map[string]interface{}{
		"logged_in":           info.LoggedIn,
		"status":              status,
		"error":               errMsg,
		"has_qr":              hasQR,
		"qr_ts":               qrAt.Unix(),
		"nick_name":           info.NickName,
		"login_name":          info.LoginName,
		"user_id":             info.UserID,
		"login_type":          info.LoginType,
		"webdav_user":         webdavUser,
		"webdav_enabled":      a.client.WebDAVEnabled(),
		"family_enabled":      a.client.FamilyEnabled(),
		"file_root":           fileRoot,
		"file_root_read_only": fileReadOnly,
		"admin_locked":        a.client.AdminPassword() != "",
		"version":             a.version,
		"uptime":              int64(time.Since(a.started).Seconds()),
		"log_file":            a.logFile,
	})
}

// cancelQRFlow 取消进行中的扫码登录并递增代次；调用方需持有 a.mu。
func (a *Admin) cancelQRFlow() {
	if a.qrCancel != nil {
		a.qrCancel()
		a.qrCancel = nil
	}
	a.loginGen++
	// 同时废弃云侧的在途登录：QR 的 getSessionByRedirectURL 只校验 loginEpoch，
	// 只改 admin 的 loginGen 挡不住已发出网络请求的二维码重新写回 token。
	a.client.InvalidatePendingLogins()
}

func (a *Admin) apiLoginQR(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.status == "waiting" && time.Since(a.qrAt) < 4*time.Minute {
		a.mu.Unlock()
		respondOK(w, map[string]interface{}{"msg": "二维码已生成，请直接扫码"})
		return
	}
	// 超过 4 分钟重新获取时，旧 goroutine 可能仍在轮询，先取消它
	a.cancelQRFlow()
	ctx, cancel := context.WithCancel(context.Background())
	a.qrCancel = cancel
	gen := a.loginGen
	a.status = "waiting"
	a.errMsg = ""
	a.qrPNG = nil
	a.qrContent = ""
	a.qrAt = time.Now()
	a.mu.Unlock()

	go func() {
		err := a.client.QRLoginWithContext(ctx, func(content string) error {
			png, e := qrcode.Encode(content, qrcode.Medium, 320)
			if e != nil {
				return e
			}
			a.mu.Lock()
			if a.loginGen == gen {
				a.qrContent = content
				a.qrPNG = png
				a.qrAt = time.Now()
			}
			a.mu.Unlock()
			if e := ctx.Err(); e != nil {
				return e
			}
			return nil
		}, 4*time.Minute)

		a.mu.Lock()
		// 代次变化说明用户已改用其他登录方式或主动退出，旧结果一律丢弃
		if a.loginGen == gen {
			if err != nil {
				a.status = "error"
				a.errMsg = err.Error()
			} else {
				a.status = "success"
				a.errMsg = ""
				a.ResetSpaceClients()
			}
			a.qrPNG = nil
		}
		if a.loginGen == gen {
			a.qrCancel = nil
		}
		a.mu.Unlock()
		cancel()
	}()

	respondOK(w, map[string]interface{}{"msg": "正在获取二维码"})
}

func (a *Admin) apiQR(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	png := a.qrPNG
	a.mu.Unlock()
	if len(png) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

func (a *Admin) apiLoginPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
		VCode    string `json:"vcode"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		respondErr(w, http.StatusBadRequest, errors.New("请填写账号和密码"))
		return
	}
	// 先取消仍在轮询的二维码，再发起密码登录，缩小旧扫码覆盖新账号的窗口
	a.mu.Lock()
	a.cancelQRFlow()
	a.mu.Unlock()
	if err := a.client.PasswordLogin(req.Username, req.Password, strings.TrimSpace(req.VCode)); err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	a.ResetSpaceClients()
	respondOK(w, map[string]interface{}{"msg": "登录成功"})
}

func (a *Admin) apiLoginToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.cancelQRFlow()
	a.mu.Unlock()
	if err := a.client.SetTokens(req.AccessToken, req.RefreshToken); err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	a.ResetSpaceClients()
	respondOK(w, map[string]interface{}{"msg": "Token 导入成功"})
}

func (a *Admin) apiLogout(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.cancelQRFlow()
	a.mu.Unlock()
	if err := a.client.Logout(); err != nil {
		respondErr(w, http.StatusInternalServerError, err)
		return
	}
	a.mu.Lock()
	a.status = "idle"
	a.errMsg = ""
	a.qrPNG = nil
	a.qrContent = ""
	a.mu.Unlock()
	a.ResetSpaceClients()
	respondOK(w, map[string]interface{}{"msg": "已退出登录"})
}

func (a *Admin) apiRefresh(w http.ResponseWriter, r *http.Request) {
	if a.client.IsLoggedIn() {
		// 已登录时也要取消仍在轮询的二维码，避免旧扫码覆盖当前账号
		a.mu.Lock()
		a.cancelQRFlow()
		a.mu.Unlock()
		respondOK(w, map[string]interface{}{"msg": "登录状态正常"})
		return
	}
	err := a.client.RefreshSession()
	if err != nil {
		err = a.client.RefreshToken()
	}
	if err != nil {
		a.mu.Lock()
		a.status = "error"
		a.errMsg = err.Error()
		a.mu.Unlock()
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.cancelQRFlow()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	respondOK(w, map[string]interface{}{"msg": "登录状态已恢复"})
}

func (a *Admin) apiQuota(w http.ResponseWriter, r *http.Request) {
	cl := a.clientFor(r)
	var personal, family cloud189.SpaceUsage
	var err error
	if a.client.FamilyEnabled() {
		personal, family, err = cl.CapacityAll()
	} else {
		personal, err = cl.CapacityPersonal()
	}
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	total, used := personal.Total, personal.Used
	if cl.IsFamily() {
		total, used = family.Total, family.Used
	}
	respondOK(w, map[string]interface{}{
		"total": total, "used": used, "free": total - used,
		"personal": personal, "family": family,
	})
}

// apiSpace 云空间（个人云 / 家庭云）查询与切换
func (a *Admin) apiSpace(w http.ResponseWriter, r *http.Request) {
	space, familyID := a.client.SpaceConfig()
	if !a.client.FamilyEnabled() {
		respondOK(w, map[string]interface{}{
			"space": space, "family_id": familyID,
			"families": []interface{}{}, "family_enabled": false,
		})
		return
	}
	if r.Method == http.MethodGet {
		families, err := a.client.FamilyList()
		if err != nil {
			respondOK(w, map[string]interface{}{
				"space": space, "family_id": familyID,
				"families": []interface{}{}, "family_error": "获取家庭列表失败",
			})
			return
		}
		respondOK(w, map[string]interface{}{
			"space": space, "family_id": familyID, "families": families, "family_enabled": true,
		})
		return
	}
	if r.Method != http.MethodPost {
		respondErr(w, http.StatusMethodNotAllowed, errors.New("method not allowed"))
		return
	}
	var req struct {
		Space    string `json:"space"`
		FamilyID string `json:"family_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if strings.EqualFold(req.Space, "family") && !a.client.FamilyEnabled() {
		respondErr(w, http.StatusForbidden, errors.New("家庭云未启用"))
		return
	}
	if err := a.client.SetSpace(req.Space, req.FamilyID); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	// 家庭 ID 变了必须重置 WebDAV/FUSE 的家庭云上下文，否则仍服务旧家庭的数据
	a.ResetSpaceClients()
	// 原根目录（如个人云的 nas）在新空间通常不存在，自动清空以免整个空间无法浏览
	root, readOnly := a.client.FileSettings()
	rootCleared := false
	if root != "" {
		if _, err := a.client.GetByPath(root); err != nil {
			_ = a.client.SetPathSettings("", readOnly)
			rootCleared = true
			if a.onRootChange != nil {
				a.onRootChange("", readOnly)
			}
		}
	}
	msg := "已切换云空间"
	if rootCleared {
		msg = "已切换云空间，原根目录在新空间不存在，已重置为整个云盘"
	}
	respondOK(w, map[string]interface{}{"space": req.Space, "family_id": req.FamilyID, "msg": msg, "root_cleared": rootCleared})
}
