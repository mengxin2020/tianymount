package webadmin

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
)

// 短信验证码登录、滑块图形验证码与设备锁二次验证的 API。
// 所有接口都挂在 guard 之后（先登录管理台），避免未认证用户消耗短信次数。
//
// 注意：send/submit/devicelock 系列是已开启流程的"续接"操作，
// 绝不能调用 cancelQRFlow/InvalidatePendingLogins——那会清空
// 云侧在途登录状态（pending），导致设备锁与短信流程立即失效。

// loginSuccessResult 登录成功后的统一收尾：更新状态并重置派生客户端
func (a *Admin) loginSuccessResult(w http.ResponseWriter, msg string) {
	a.mu.Lock()
	a.status = "success"
	a.errMsg = ""
	a.mu.Unlock()
	a.ResetSpaceClients()
	respondOK(w, map[string]interface{}{"msg": msg})
}

// setLoginError 记录管理端登录错误状态（仅真正失败时调用）
func (a *Admin) setLoginError(err error) {
	a.mu.Lock()
	a.status = "error"
	a.errMsg = err.Error()
	a.mu.Unlock()
}

// respondLoginFinished 登录完成类接口的统一收尾：成功走成功路径，失败记录状态
func (a *Admin) respondLoginFinished(w http.ResponseWriter, err error, okMsg string) {
	if err != nil {
		a.setLoginError(err)
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.loginSuccessResult(w, okMsg)
}

// apiLoginSMSPrepare 初始化短信登录，返回是否需要图形验证码。
// 这是新流程的起点，先取消在途二维码，避免旧扫码覆盖新登录。
func (a *Admin) apiLoginSMSPrepare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.mu.Lock()
	a.cancelQRFlow()
	a.mu.Unlock()
	need, err := a.client.SMSLoginPrepare(req.Phone)
	if err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	respondOK(w, map[string]interface{}{"need_captcha": need})
}

// apiLoginSMSSend 发送短信验证码；需要图形验证码时返回 need_captcha
func (a *Admin) apiLoginSMSSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.client.SMSLoginSendCode(req.Phone); err != nil {
		if errors.Is(err, cloud189.ErrCaptchaRequired) {
			respondOK(w, map[string]interface{}{"need_captcha": true, "msg": "需要先完成图形验证码"})
			return
		}
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "验证码已发送，请查收短信（约 1 分钟内送达）"})
}

// apiLoginSMSSubmit 提交短信验证码完成登录
func (a *Admin) apiLoginSMSSubmit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Phone string `json:"phone"`
		Code  string `json:"code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.respondLoginFinished(w, a.client.SMSLoginSubmit(req.Phone, req.Code), "登录成功")
}

// apiLoginCaptcha 获取滑块图形验证码挑战
func (a *Admin) apiLoginCaptcha(w http.ResponseWriter, r *http.Request) {
	ch, err := a.client.CaptchaChallenge()
	if err != nil {
		respondErr(w, http.StatusBadGateway, err)
		return
	}
	respondOK(w, map[string]interface{}{
		"type":        ch.Type,
		"bg":          ch.BgDataURL,
		"piece":       ch.PieceDataURL,
		"instruction": ch.Instruction,
	})
}

// apiLoginCaptchaCheck 提交拖拽轨迹，验证通过后凭据由客户端暂存
func (a *Admin) apiLoginCaptchaCheck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Points   []cloud189.CaptchaPoint `json:"points"`
		Rates    []cloud189.CaptchaRate  `json:"rates"`
		DragTime int                     `json:"drag_time"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	if err := a.client.CaptchaVerify(cloud189.CaptchaProofInput{
		Points:   req.Points,
		Rates:    req.Rates,
		DragTime: req.DragTime,
	}); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "验证通过"})
}

// apiDeviceLockSMSSend 发送设备锁短信验证码
func (a *Admin) apiDeviceLockSMSSend(w http.ResponseWriter, r *http.Request) {
	if err := a.client.DeviceLockSendSMS(); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	respondOK(w, map[string]interface{}{"msg": "验证码已发送，请查收短信"})
}

// apiDeviceLockSMSSubmit 提交设备锁短信验证码完成登录
func (a *Admin) apiDeviceLockSMSSubmit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.respondLoginFinished(w, a.client.DeviceLockSubmitSMS(req.Code), "登录成功")
}

// apiDeviceLockPassword 设备锁密码二次验证
func (a *Admin) apiDeviceLockPassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		respondErr(w, http.StatusBadRequest, err)
		return
	}
	a.respondLoginFinished(w, a.client.DeviceLockSubmitPassword(req.Password), "登录成功")
}

// respondLoginPasswordResult 密码登录响应：设备锁/验证码要求返回 200 + 结构化数据
func respondLoginPasswordResult(w http.ResponseWriter, err error) {
	var lockErr *cloud189.DeviceLockError
	if errors.As(err, &lockErr) {
		info := lockErr.Info
		show := info.ShowName
		if show == "" {
			show = "绑定手机号"
		}
		lockType := info.Type()
		respondOK(w, map[string]interface{}{
			"device_lock": map[string]interface{}{"type": lockType, "show_name": show},
			"msg": fmt.Sprintf("触发设备锁二次验证，请验证%s（%s）后继续",
				map[string]string{"sms": "短信", "password": "登录密码"}[lockType], show),
		})
		return
	}
	if errors.Is(err, cloud189.ErrCaptchaRequired) {
		respondOK(w, map[string]interface{}{"need_captcha": true, "msg": "需要先完成图形验证码"})
		return
	}
	respondErr(w, http.StatusBadRequest, err)
}
