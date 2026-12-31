package cloud189

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-resty/resty/v2"
)

// 短信验证码登录与设备锁（二次）验证。
//
// 短信登录（官方登录框「短信验证登录」页签）：
//   smsNeedcaptcha.do   判断发短信前是否需要图形验证码（返回 JSON 数字 0/1，0=需要）
//   [滑块验证码]        需要时先完成 gw/captcha 验证，见 captcha.go
//   sendSmsCode.do      下发短信验证码（mobile 为 RSA 密文，必要时带 captchaType/captchaToken/validateCode）
//   loginSubmit.do      dynamicCheck=TRUE 提交：userName=手机号密文，epd=短信码密文
//
// 设备锁（账密登录触发二次验证）：
//   loginSubmit.do 返回 result=-133/-134，响应含 mobile/apToken/showName/romaSecondAuth/isSystem
//   sendSmsCodeForSecondAuth.do  向绑定手机下发验证码
//   submitForSecondAuth.do       短信码 RSA 加密后放 epd 提交，成功返回 toUrl
//   密码分支（isSystem=3）带 apToken 重新提交 loginSubmit.do
//   二次校验通过后服务端下发 DEVICEID cookie，保存复用可跳过后续二次校验
// 协议依据官方登录框 JS 与 OpenList 189pc 驱动还原。

const (
	// SecondDeviceAuthResult PC 端密码登录要求设备二次校验
	SecondDeviceAuthResult = -133
	// SecondDeviceAuthResultWeb 网页登录框的二次校验结果码
	SecondDeviceAuthResultWeb = -134
	// loginSubmit 要求验证码（图形验证码缺失或错误）
	loginNeedCaptchaResult1 = -2
	loginNeedCaptchaResult2 = -1101

	// sendSmsCodePath 官方登录框字符串表解码出的真实路径（带 web/ 前缀）
	sendSmsCodePath = "/api/logbox/oauth2/web/sendSmsCode.do"
)

// ErrCaptchaRequired 需要先完成滑块图形验证码
var ErrCaptchaRequired = errors.New("需要先完成图形验证码")

// DeviceLockInfo 设备锁二次验证信息。Mobile/ApToken 是服务端下发的凭据，
// 只保存在服务端 pending 状态里，不随接口下发到浏览器。
type DeviceLockInfo struct {
	Mobile         string // 短信目标标识（透传给 sendSmsCodeForSecondAuth）
	ApToken        string // 密码分支重提交时携带
	ShowName       string // 掩码手机号，用于展示
	RomaSecondAuth bool   // true 时 userName 直接传明文账号
	IsSystem       int    // 1/2=短信验证 3=密码验证
}

// Type 验证方式：sms / password
func (d DeviceLockInfo) Type() string {
	if d.IsSystem == 3 || d.Mobile == "" {
		return "password"
	}
	return "sms"
}

// DeviceLockError 设备锁二次验证：登录被挂起，等待用户完成短信/密码验证
type DeviceLockError struct {
	Info DeviceLockInfo
}

func (e *DeviceLockError) Error() string {
	if e.Info.Type() == "password" {
		return "需要设备锁密码二次验证（为保障账号安全，请重新输入登录密码确认）"
	}
	return fmt.Sprintf("触发设备锁二次验证，请完成绑定手机（%s）的短信验证", e.Info.ShowName)
}

// pendingLoginState 在途登录流程状态（短信登录与设备锁共用）
type pendingLoginState struct {
	epoch        uint64
	param        *BaseLoginParam
	pre          string
	pubKey       string
	lock         *DeviceLockInfo // 非 nil 表示处于设备锁二次验证阶段
	lockUsername string

	// 短信登录
	smsPhone   string
	smsNeedCap bool
	// 发短信时使用的验证码凭据，loginSubmit 时原样回带（官方 captchDs 不清空）
	smsCapType     int
	smsCapToken    string
	smsCapValidate string
}

func (c *Client) setPending(p *pendingLoginState) {
	c.mu.Lock()
	c.pending = p
	c.mu.Unlock()
}

// snapshotPending 读取在途登录状态快照（浅拷贝即可，lock 指针仅在持锁路径上写入）
func (c *Client) snapshotPending() *pendingLoginState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.pending == nil {
		return nil
	}
	cp := *c.pending
	return &cp
}

func (c *Client) clearPending() {
	c.mu.Lock()
	c.pending = nil
	c.mu.Unlock()
}

// fetchEncryptConf 获取 RSA 加密前置串与公钥。
// encryptConf.do 的 Content-Type 不稳定：resty 的 SetResult 在非 JSON 响应时
// 会静默跳过解析（client.go getUUID 处有同类坑），导致结构体保持零值——
// 这正是 NAS 上"获取登录加密配置失败"的根因。改为强制 JSON + 手动 unmarshal，
// result 兼容数字 0 与字符串 "0" 两种返回，失败时带响应片段便于远端诊断。
func (c *Client) fetchEncryptConf() (pre, pubKey string, err error) {
	var enc struct {
		Result FlexString `json:"result"`
		Msg    string     `json:"msg"`
		Data   struct {
			Pre    string `json:"pre"`
			PubKey string `json:"pubKey"`
		} `json:"data"`
	}
	res, err := c.loginClient().R().
		ForceContentType("application/json;charset=UTF-8").
		SetFormData(map[string]string{"appId": AppID}).
		Post(AuthURL + "/api/logbox/config/encryptConf.do")
	if err != nil {
		return "", "", err
	}
	if err := json.Unmarshal(trimJSONP(res.Body(), captchaCallback), &enc); err != nil {
		return "", "", fmt.Errorf("解析登录加密配置失败: %w（body=%s）", err, oneLineBody(res.Body()))
	}
	if enc.Result.String() != "0" || enc.Data.PubKey == "" {
		msg := enc.Msg
		if msg == "" {
			msg = oneLineBody(res.Body())
		}
		return "", "", fmt.Errorf("获取登录加密配置失败（result=%s）: %s", enc.Result.String(), msg)
	}
	return enc.Data.Pre, enc.Data.PubKey, nil
}

// encryptLoginField pre 前缀 + RSA 大写十六进制（与官方登录框 getRsaStr 一致）
func encryptLoginField(pre, pubKey, value string) string {
	return pre + rsaEncrypt("-----BEGIN PUBLIC KEY-----\n"+pubKey+"\n-----END PUBLIC KEY-----", value)
}

var cnPhoneRE = regexp.MustCompile(`^1[3-9]\d{9}$`)

// loginFormCommon loginSubmit/submitForSecondAuth 共用的基础表单字段
func loginFormCommon(param *BaseLoginParam) map[string]string {
	return map[string]string{
		"appKey":      AppID,
		"accountType": AccountType,
		"returnUrl":   ReturnURL,
		"mailSuffix":  param.MailSuffix,
		"isOauth2":    "false",
		"cb_SaveName": "1",
		"state":       "",
		"paramId":     param.ParamId,
	}
}

// loginSubmitResult logbox 登录类接口的统一响应。
// Result 用 FlexString：不同网络环境下服务端可能返回数字 0 或字符串 "0"。
type loginSubmitResult struct {
	Result         FlexString `json:"result"`
	Msg            string     `json:"msg"`
	ToUrl          string     `json:"toUrl"`
	Mobile         string     `json:"mobile"`
	ApToken        string     `json:"apToken"`
	ShowName       string     `json:"showName"`
	RomaSecondAuth string     `json:"romaSecondAuth"`
	IsSystem       int        `json:"isSystem"`
}

// code 归一化的业务结果码
func (r *loginSubmitResult) code() int {
	n, err := strconv.Atoi(strings.TrimSpace(r.Result.String()))
	if err != nil {
		return -99999 // 无法解析视为失败，由调用方给出通用错误
	}
	return n
}

// postLogboxForm 提交 logbox 表单并解析统一响应，同时保存 DEVICEID cookie。
// logbox 接口的 Content-Type 不稳定（见 QRLogin getUUID 的同类坑），
// resty 的 SetResult 可能被跳过，这里强制 JSON 并手动 unmarshal 兜底。
func (c *Client) postLogboxForm(path string, param *BaseLoginParam, form map[string]string) (*loginSubmitResult, error) {
	r, err := c.loginClient().R().
		SetHeaders(c.loginHeaders(*param)).
		ForceContentType("application/json;charset=UTF-8").
		SetFormData(form).
		Post(AuthURL + path)
	if err != nil {
		return nil, err
	}
	c.saveDeviceIDCookie(r)
	var resp loginSubmitResult
	if err := json.Unmarshal(trimJSONP(r.Body(), captchaCallback), &resp); err != nil {
		return nil, fmt.Errorf("解析登录响应失败: %w（body=%s）", err, oneLineBody(r.Body()))
	}
	return &resp, nil
}

// oneLineBody 响应体诊断片段（日志/错误信息用）
func oneLineBody(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 {
			return ' '
		}
		return r
	}, s)
}

// handleLoginResult 统一处理登录类响应：0 放行，验证码/设备锁转为特定错误
func (c *Client) handleLoginResult(p *pendingLoginState, resp *loginSubmitResult, username, ctx string) error {
	code := resp.code()
	if code == 0 {
		return nil
	}
	if code == loginNeedCaptchaResult1 || code == loginNeedCaptchaResult2 {
		return ErrCaptchaRequired
	}
	if code == SecondDeviceAuthResult || code == SecondDeviceAuthResultWeb {
		return c.enterDeviceLock(p, resp, username)
	}
	if resp.Msg != "" {
		return fmt.Errorf("%s: %s", ctx, resp.Msg)
	}
	return fmt.Errorf("%s（result=%d）", ctx, code)
}

// finishLogin 登录成功收尾：记录登录方式、清理在途状态、换取会话
func (c *Client) finishLogin(epoch uint64, toUrl, loginType string) error {
	if toUrl == "" {
		return errors.New("登录成功但未获取到跳转地址，请重试")
	}
	// 磁盘 IO 不持锁：拍快照后在锁外落盘（与 saveTokens/updateConfig 同一约定）
	c.mu.Lock()
	c.cfg.LoginType = loginType
	snapshot := *c.cfg
	c.mu.Unlock()
	_ = snapshot.Save()
	c.clearPending()
	return c.getSessionByRedirectURL(toUrl, epoch)
}

// enterDeviceLock 保存设备锁状态并返回给上层提示
func (c *Client) enterDeviceLock(p *pendingLoginState, resp *loginSubmitResult, username string) error {
	info := &DeviceLockInfo{
		Mobile:         resp.Mobile,
		ApToken:        resp.ApToken,
		ShowName:       resp.ShowName,
		RomaSecondAuth: strings.EqualFold(resp.RomaSecondAuth, "true"),
		IsSystem:       resp.IsSystem,
	}
	c.mu.Lock()
	if c.pending != nil && c.loginEpoch == p.epoch {
		c.pending.lockUsername = username
		c.pending.lock = info
	}
	c.mu.Unlock()
	return &DeviceLockError{Info: *info}
}

// requirePendingLock 校验在途设备锁状态
func requirePendingLock(p *pendingLoginState) (*DeviceLockInfo, error) {
	if p == nil || p.lock == nil {
		return nil, errors.New("没有待完成的设备锁验证，请先登录")
	}
	return p.lock, nil
}

// smsErrorText 短信发送类接口的错误码文案（官方登录框同款）
func smsErrorText(code int, msg string) error {
	switch code {
	case 20104, 51129:
		return errors.New("验证码发送次数过多，请 24 小时后再试")
	case 20107:
		return errors.New("手机号码无效，请检查后重新输入")
	case -10320:
		return errors.New("该账号暂不支持短信验证，请改用其他登录方式")
	}
	if msg != "" {
		return errors.New(msg)
	}
	return fmt.Errorf("操作失败（result=%d）", code)
}

// captchaUse loginSubmit 表单携带的验证码凭据（无验证码时零值即可）
type captchaUse struct {
	capType     int
	token       string
	validate    string // 写入 validateCode
	smsValidate string // 写入 smsValidateCode（密码登录时与 validate 相同）
}

// loginSubmitForm 构造 loginSubmit.do 公共表单（短信登录/密码登录/设备锁密码分支共用）。
// apToken 默认为空，设备锁密码分支由调用方覆盖。
func loginSubmitForm(param *BaseLoginParam, userName, epd, dynamicCheck string, cap captchaUse) map[string]string {
	form := loginFormCommon(param)
	form["version"] = "v2.0"
	form["apToken"] = ""
	form["pageKey"] = "normal"
	form["userName"] = userName
	form["epd"] = epd
	form["captchaType"] = captchaTypeString(cap.capType)
	form["captchaToken"] = cap.token
	form["validateCode"] = cap.validate
	form["smsValidateCode"] = cap.smsValidate
	form["dynamicCheck"] = dynamicCheck
	form["clientType"] = ClientType
	return form
}

// ---- 短信登录 ----

// SMSLoginPrepare 初始化短信登录：建立登录会话并检查发短信前是否需要图形验证码。
// 返回 needCaptcha=true 时，需先完成 CaptchaChallenge/CaptchaVerify 再调用 SMSLoginSendCode。
func (c *Client) SMSLoginPrepare(phone string) (needCaptcha bool, err error) {
	phone = strings.TrimSpace(phone)
	if !cnPhoneRE.MatchString(phone) {
		return false, errors.New("请输入正确的 11 位手机号")
	}
	epoch := c.newLoginEpoch()
	param, err := c.initBaseParams()
	if err != nil {
		return false, err
	}
	pre, pubKey, err := c.fetchEncryptConf()
	if err != nil {
		return false, err
	}
	p := &pendingLoginState{epoch: epoch, param: param, pre: pre, pubKey: pubKey, smsPhone: phone}
	c.setPending(p)

	// 响应为 JSON 数字：0 = 需要图形验证码，1 = 无需（官方登录框逻辑）
	res, err := c.loginClient().R().
		SetHeaders(c.loginHeaders(*param)).
		SetFormData(map[string]string{
			"mobile": encryptLoginField(pre, pubKey, phone),
			"appKey": AppID,
		}).
		Post(AuthURL + "/api/logbox/oauth2/smsNeedcaptcha.do")
	if err != nil {
		return false, err
	}
	need, err := parseNeedCaptcha(res.Body())
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	if c.pending != nil && c.loginEpoch == epoch {
		c.pending.smsNeedCap = need
	}
	c.mu.Unlock()
	return need, nil
}

// parseNeedCaptcha 解析 needcaptcha 类接口的 0/1 响应。
// 响应体可能是裸数字 0/1、带引号的 "0"/"1"，或风控返回的非 JSON 内容；
// 无法识别时必须报错而不是当作"无需验证码"，否则后续发送/登录会以
// 更难理解的错误失败。
func parseNeedCaptcha(body []byte) (need bool, err error) {
	s := strings.TrimSpace(string(body))
	s = strings.Trim(s, "\"") // 兼容 JSON 字符串返回
	if s == "0" {
		return true, nil
	}
	if s == "1" {
		return false, nil
	}
	return false, fmt.Errorf("验证码状态检查返回异常: %s", oneLineBody(body))
}

// pendingForSMS 取短信登录在途状态并校验手机号一致性
func (c *Client) pendingForSMS(phone string) (*pendingLoginState, error) {
	phone = strings.TrimSpace(phone)
	p := c.snapshotPending()
	if p == nil || p.param == nil || p.smsPhone == "" {
		return nil, errors.New("短信登录流程已失效，请重新获取验证码")
	}
	if phone != "" && phone != p.smsPhone {
		return nil, errors.New("手机号已变更，请重新获取验证码")
	}
	return p, nil
}

// SMSLoginSendCode 发送短信验证码。若 Prepare 返回需要图形验证码，
// 必须先通过 CaptchaVerify 才能发送。phone 传空串沿用 Prepare 时的号码。
func (c *Client) SMSLoginSendCode(phone string) error {
	p, err := c.pendingForSMS(phone)
	if err != nil {
		return err
	}
	if p.smsNeedCap && !c.captchaValidProof() {
		return ErrCaptchaRequired
	}
	capType, capToken, capValidate, _ := c.takeCaptchaProof()
	resp, err := c.postLogboxForm(sendSmsCodePath, p.param, map[string]string{
		"version":      "v2.0",
		"mobile":       encryptLoginField(p.pre, p.pubKey, p.smsPhone),
		"appKey":       AppID,
		"captchaType":  captchaTypeString(capType),
		"captchaToken": capToken,
		"validateCode": capValidate,
	})
	if err != nil {
		return err
	}
	if resp.code() != 0 {
		return smsErrorText(resp.code(), resp.Msg)
	}
	// 记录本次使用的验证码凭据，loginSubmit 时回带（官方 captchDs 不清空）
	c.mu.Lock()
	if c.pending != nil && c.loginEpoch == p.epoch {
		c.pending.smsCapType, c.pending.smsCapToken, c.pending.smsCapValidate = capType, capToken, capValidate
	}
	c.mu.Unlock()
	return nil
}

// SMSLoginSubmit 提交短信验证码完成登录。phone 传空串沿用 Prepare 时的号码。
func (c *Client) SMSLoginSubmit(phone, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return errors.New("请输入短信验证码")
	}
	p, err := c.pendingForSMS(phone)
	if err != nil {
		return err
	}
	form := loginSubmitForm(p.param,
		encryptLoginField(p.pre, p.pubKey, p.smsPhone),
		encryptLoginField(p.pre, p.pubKey, code), "TRUE",
		captchaUse{capType: p.smsCapType, token: p.smsCapToken, validate: p.smsCapValidate})

	resp, err := c.postLogboxForm("/api/logbox/oauth2/loginSubmit.do", p.param, form)
	if err != nil {
		return err
	}
	if err := c.handleLoginResult(p, resp, p.smsPhone, "短信登录失败"); err != nil {
		return err
	}
	return c.finishLogin(p.epoch, resp.ToUrl, "sms")
}

// ---- 设备锁（二次验证）----

// DeviceLockSendSMS 发送设备锁短信验证码
func (c *Client) DeviceLockSendSMS() error {
	p := c.snapshotPending()
	lock, err := requirePendingLock(p)
	if err != nil {
		return err
	}
	if lock.Mobile == "" {
		return errors.New("服务端未返回短信验证目标，请改用密码二次验证或其他登录方式")
	}
	resp, err := c.postLogboxForm("/api/logbox/oauth2/sendSmsCodeForSecondAuth.do", p.param, map[string]string{
		"mobile": lock.Mobile,
		"appKey": AppID,
	})
	if err != nil {
		return err
	}
	if resp.code() != 0 {
		return smsErrorText(resp.code(), resp.Msg)
	}
	return nil
}

// DeviceLockSubmitSMS 提交设备锁短信验证码完成登录
func (c *Client) DeviceLockSubmitSMS(code string) error {
	code = strings.TrimSpace(code)
	p := c.snapshotPending()
	lock, err := requirePendingLock(p)
	if err != nil {
		return err
	}
	if code == "" {
		return errors.New("请输入短信验证码")
	}
	if lock.Mobile == "" {
		return errors.New("服务端未返回短信验证目标，无法完成短信验证")
	}
	// 注意：该接口没有独立的短信码字段，短信码 RSA 加密后放 epd（登录时 epd 装密码）
	userName := p.lockUsername
	if !lock.RomaSecondAuth {
		userName = encryptLoginField(p.pre, p.pubKey, p.lockUsername)
	}
	form := loginFormCommon(p.param)
	form["mobile"] = lock.Mobile
	form["userName"] = userName
	form["epd"] = encryptLoginField(p.pre, p.pubKey, code)

	resp, err := c.postLogboxForm("/api/logbox/oauth2/submitForSecondAuth.do", p.param, form)
	if err != nil {
		return err
	}
	if code := resp.code(); code != 0 {
		if resp.Msg != "" {
			return fmt.Errorf("设备锁验证失败: %s", resp.Msg)
		}
		return fmt.Errorf("设备锁验证失败（result=%d）", code)
	}
	return c.finishLogin(p.epoch, resp.ToUrl, "password")
}

// DeviceLockSubmitPassword 设备锁密码分支（isSystem=3）：携带 apToken 重新提交密码
func (c *Client) DeviceLockSubmitPassword(password string) error {
	p := c.snapshotPending()
	if _, err := requirePendingLock(p); err != nil {
		return err
	}
	if password == "" {
		return errors.New("请输入登录密码")
	}
	form := loginSubmitForm(p.param,
		encryptLoginField(p.pre, p.pubKey, p.lockUsername),
		encryptLoginField(p.pre, p.pubKey, password), "FALSE", captchaUse{})
	form["apToken"] = p.lock.ApToken // 设备锁密码分支须携带服务端下发的 apToken

	resp, err := c.postLogboxForm("/api/logbox/oauth2/loginSubmit.do", p.param, form)
	if err != nil {
		return err
	}
	if err := c.handleLoginResult(p, resp, p.lockUsername, "二次验证失败"); err != nil {
		return err
	}
	return c.finishLogin(p.epoch, resp.ToUrl, "password")
}

// ---- 密码登录扩展：验证码与设备锁 ----

// loginSubmitPassword 执行一次密码登录提交（含验证码判断），返回解析结果
func (c *Client) loginSubmitPassword(p *pendingLoginState, encUser, encPass, vcode string) (*loginSubmitResult, error) {
	// 官方登录框提交前先用 needcaptcha.do 探测；返回 1 表示必须带图形验证码。
	// 提前拦截避免一次必然失败的提交消耗登录错误次数。
	if !c.captchaValidProof() && vcode == "" {
		res, err := c.loginClient().R().
			SetHeaders(c.loginHeaders(*p.param)).
			SetFormData(map[string]string{
				"accountType": AccountType,
				"userName":    encUser,
				"appKey":      AppID,
			}).
			Post(AuthURL + "/api/logbox/oauth2/needcaptcha.do")
		if err == nil {
			// 密码登录的 needcaptcha 语义与短信相反：1 = 需要验证码
			need, perr := parseNeedCaptcha(res.Body())
			if perr == nil && !need {
				return nil, ErrCaptchaRequired
			}
		}
	}
	capType, capToken, capValidate, _ := c.takeCaptchaProof()
	cap := captchaUse{capType: capType, token: capToken, validate: vcode}
	if capValidate != "" {
		// 滑块验证码凭据同时写入 validateCode 与 smsValidateCode（官方行为），
		// 优先于旧版字符验证码 vcode
		cap.validate, cap.smsValidate = capValidate, capValidate
	}
	form := loginSubmitForm(p.param, encUser, encPass, "FALSE", cap)
	return c.postLogboxForm("/api/logbox/oauth2/loginSubmit.do", p.param, form)
}

// saveDeviceIDCookie 保存服务端下发的 DEVICEID cookie；下次登录带上它可跳过设备二次校验
func (c *Client) saveDeviceIDCookie(res *resty.Response) {
	if res == nil {
		return
	}
	for _, cookie := range res.Cookies() {
		if cookie.Name == "DEVICEID" && cookie.Value != "" {
			c.updateConfigDeviceID(cookie.Value)
			return
		}
	}
}

// updateConfigDeviceID 保存 DEVICEID 到配置
func (c *Client) updateConfigDeviceID(deviceID string) {
	c.mu.Lock()
	changed := c.cfg.DeviceID != deviceID
	if changed {
		c.cfg.DeviceID = deviceID
		snapshot := *c.cfg
		c.mu.Unlock()
		_ = snapshot.Save()
		return
	}
	c.mu.Unlock()
}
