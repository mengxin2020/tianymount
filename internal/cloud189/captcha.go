package cloud189

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// 天翼账号滑块图形验证码（gw/captcha）。
// 官方登录框在风控触发时要求先完成滑块拼图验证才允许发送短信或提交登录：
//   1. gw/captcha/get.do    下发拼图背景与缺口图（参数 AES-CBC 加密、密钥 RSA 加密）
//   2. 用户在页面拖动滑块，前端收集轨迹
//   3. gw/captcha/check.do  提交轨迹，响应同样加密，解密后得到 captchaType/token/validate
//   4. token/validate 随 sendSmsCode.do 或 loginSubmit.do 提交
// 协议依据官方登录框 web.captch 组件与 OpenList/wenxi 等参考实现还原。

const (
	captchaGetPath   = "/gw/captcha/get.do"
	captchaCheckPath = "/gw/captcha/check.do"
	captchaKeyPath   = "/gw/captcha/getr.do?x-sc-type=public"
	captchaCallback  = "asterlinkCaptcha"
	captchaVersion   = "1.0.1"

	// 公钥接口不可用时退回的历史公钥（官方长期未更换）
	fallbackCaptchaPubKey = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDky91Sokyr2UI/K87VMiZp/Pmiggg4fFKgclUZoPCoO+FvdeU/wSvv59Z6fEZi4Uvtzzv5UqCMfFRykokoiGSq8B3X1kr24RbtsWif/+pxfRDCA8tXw3V2DIZ/a03tg8BBgQLpdWuwTmM1448WFIs5O9pyFgjKDFoo5cWvs88HBQIDAQAB"
)

// CaptchaChallenge 滑块验证码挑战（下发给前端展示）
type CaptchaChallenge struct {
	Type         int    `json:"type"`        // 1=滑块拼图 2=文字点选
	Token        string `json:"token"`       // 本次挑战标识，check 时回传
	BgDataURL    string `json:"bg"`          // 背景图 data:image/png;base64,...
	PieceDataURL string `json:"piece"`       // 缺口滑块图（type=1）；type=2 时为空
	Instruction  string `json:"instruction"` // 提示语
}

// CaptchaPoint 轨迹采样点（逻辑画布坐标：x 0-310，y 0-1000）
type CaptchaPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// CaptchaRate 相邻采样点间的位移与耗时
type CaptchaRate struct {
	PointDiff float64 `json:"pointDiff"`
	TimeDiff  float64 `json:"timeDiff"`
}

// CaptchaProofInput 前端采集并回传的拖拽轨迹
type CaptchaProofInput struct {
	Points   []CaptchaPoint `json:"points"`
	Rates    []CaptchaRate  `json:"rates"`
	DragTime int            `json:"dragTime"`
}

// captchaState 客户端内的验证码会话状态
type captchaState struct {
	finger int
	// 缓存的验证公钥
	pubKey string
	// 当前挑战与其 check 对称密钥（get/check 必须同密钥）
	challenge *CaptchaChallenge
	checkKey  []byte
	// 校验通过的凭据，供 sendSmsCode.do / loginSubmit.do 消费
	proofType     int
	proofToken    string
	proofValidate string
	proofAt       time.Time
}

// errCaptchaResult 验证码服务返回失败
type errCaptchaResult struct {
	Code    string
	Message string
}

func (e *errCaptchaResult) Error() string {
	if e.Code == "50009" {
		return "验证码尝试次数过多，请稍后再试"
	}
	if e.Message != "" {
		return "验证码未通过：" + e.Message
	}
	return "验证码未通过，请刷新后重试"
}

// 文字点选提示语可能带括号引号装饰
var captchaInstructionRE = regexp.MustCompile(`[\[\]"']`)

// captchaPubKey 获取滑块验证码 RSA 公钥（带缓存与兜底）
func (c *Client) captchaPubKey() string {
	c.captchaMu.Lock()
	st := &c.captcha
	if st.pubKey != "" {
		k := st.pubKey
		c.captchaMu.Unlock()
		return k
	}
	c.captchaMu.Unlock()

	res, err := c.client.R().Get(AuthURL + captchaKeyPath)
	if err == nil {
		var resp struct {
			Data string `json:"data"`
		}
		if json.Unmarshal(trimJSONP(res.Body(), captchaCallback), &resp) == nil && resp.Data != "" {
			c.captchaMu.Lock()
			c.captcha.pubKey = resp.Data
			c.captchaMu.Unlock()
			return resp.Data
		}
	}
	return fallbackCaptchaPubKey
}

// trimJSONP 剥掉 JSONP 回调包装，返回纯 JSON 字节
func trimJSONP(body []byte, callback string) []byte {
	text := strings.TrimSpace(string(body))
	if strings.HasPrefix(text, callback+"(") {
		text = strings.TrimSuffix(text, ";")          // 可选的分号
		text = strings.TrimSuffix(text, ")")          // 回调包装的右括号
		text = strings.TrimPrefix(text, callback+"(") // 回调包装的左括号
	}
	return []byte(strings.TrimSpace(text))
}

// packCaptchaPayload 构造 gw/captcha 请求参数：业务 JSON 用随机 AES 密钥加密为 pb，
// AES 密钥用 RSA 公钥加密为 cp，check 时用同一密钥解密响应。
// finger 是页面环境指纹，必须随业务数据一起放进 pb（官方行为）。
func (c *Client) packCaptchaPayload(extra map[string]interface{}) (query map[string]string, key []byte, err error) {
	key = make([]byte, 16)
	if _, err = rand.Read(key); err != nil {
		return nil, nil, err
	}
	plain, err := json.Marshal(extra)
	if err != nil {
		return nil, nil, err
	}
	pb, err := aesCBCEncryptHex(plain, key, key)
	if err != nil {
		return nil, nil, err
	}
	cp := rsaEncryptRaw(c.captchaPubKey(), base64.StdEncoding.EncodeToString(key))
	if cp == "" {
		return nil, nil, fmt.Errorf("验证码公钥加密失败")
	}
	query = map[string]string{
		"pb":      pb,
		"cp":      cp,
		"appId":   AppID,
		"version": captchaVersion,
		"reqId":   randomAlnum(32),
	}
	return query, key, nil
}

// captchaFinger 页面环境指纹（进程内稳定）
func (c *Client) captchaFinger() int {
	c.captchaMu.Lock()
	defer c.captchaMu.Unlock()
	if c.captcha.finger == 0 {
		c.captcha.finger = randomInt(0x7fffffff)
	}
	return c.captcha.finger
}

// captchaGet 加密业务数据并请求 gw/captcha 接口，返回响应体与本次对称密钥
// （check.do 的响应要用同一密钥解密）。公共字段 referer/time/finger 在此统一注入。
func (c *Client) captchaGet(path string, payload map[string]interface{}) ([]byte, []byte, error) {
	referer := c.captchaReferer()
	payload["referer"] = referer
	payload["time"] = timestamp()
	payload["finger"] = c.captchaFinger()
	query, key, err := c.packCaptchaPayload(payload)
	if err != nil {
		return nil, nil, err
	}
	res, err := c.loginClient().R().
		SetQueryParams(query).
		SetQueryParam("callback", captchaCallback).
		SetHeader("Referer", referer).
		Get(AuthURL + path)
	if err != nil {
		return nil, nil, err
	}
	return res.Body(), key, nil
}

// CaptchaChallenge 获取新的滑块验证码挑战（内部保存会话，供 check 消费）
func (c *Client) CaptchaChallenge() (*CaptchaChallenge, error) {
	body, key, err := c.captchaGet(captchaGetPath, map[string]interface{}{
		"appId":       AppID,
		"captchaType": 1,
		"width":       "310",
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result FlexString `json:"result"`
		Msg    string     `json:"msg"`
		Data   struct {
			CaptchaType int    `json:"captchaType"`
			Token       string `json:"token"`
			Bg          string `json:"bg"`
			Front       string `json:"front"`
		} `json:"data"`
	}
	if err := json.Unmarshal(trimJSONP(body, captchaCallback), &resp); err != nil {
		return nil, fmt.Errorf("解析验证码响应失败: %w", err)
	}
	if resp.Result.String() != "0" {
		return nil, &errCaptchaResult{Code: resp.Result.String(), Message: resp.Msg}
	}
	if resp.Data.Token == "" || resp.Data.Bg == "" {
		return nil, fmt.Errorf("验证码服务未返回拼图数据")
	}
	if resp.Data.CaptchaType != 1 && resp.Data.CaptchaType != 2 {
		return nil, fmt.Errorf("暂不支持该验证方式（type=%d）", resp.Data.CaptchaType)
	}
	ch := &CaptchaChallenge{
		Type:      resp.Data.CaptchaType,
		Token:     resp.Data.Token,
		BgDataURL: resp.Data.Bg,
	}
	if resp.Data.CaptchaType == 1 {
		ch.PieceDataURL = resp.Data.Front
		ch.Instruction = "向右拖动滑块，完成拼图"
	} else {
		// 文字点选：front 是提示文字（可能带括号引号装饰）
		inst := captchaInstructionRE.ReplaceAllString(resp.Data.Front, "")
		inst = strings.ReplaceAll(inst, ",", "、")
		ch.Instruction = inst
	}
	c.captchaMu.Lock()
	c.captcha.challenge = ch
	c.captcha.checkKey = key
	c.captchaMu.Unlock()
	return ch, nil
}

// CaptchaVerify 提交拖拽轨迹完成验证，验证通过后凭据保存在客户端内，
// 供随后的 sendSmsCode.do / loginSubmit.do 自动携带。
func (c *Client) CaptchaVerify(proof CaptchaProofInput) error {
	c.captchaMu.Lock()
	ch := c.captcha.challenge
	key := c.captcha.checkKey
	c.captchaMu.Unlock()
	if ch == nil || key == nil {
		return fmt.Errorf("请先获取图形验证码")
	}
	if ch.Type == 1 && len(proof.Points) != 1 {
		return fmt.Errorf("请完成滑块拖动")
	}
	if ch.Type == 2 && len(proof.Points) != 3 {
		return fmt.Errorf("请按提示顺序点击文字")
	}
	if len(proof.Rates) > 50 {
		return fmt.Errorf("轨迹数据无效")
	}
	if proof.DragTime < 0 || proof.DragTime > 180000 {
		return fmt.Errorf("轨迹数据无效")
	}
	for _, p := range proof.Points {
		if p.X < 0 || p.X > 310 || p.Y < 0 || p.Y > 1000 {
			return fmt.Errorf("轨迹坐标无效")
		}
	}

	body, newKey, err := c.captchaGet(captchaCheckPath, map[string]interface{}{
		"token":       ch.Token,
		"captchaType": ch.Type,
		"points":      proof.Points,
		"rates":       proof.Rates,
		"dragTime":    proof.DragTime,
	})
	if err != nil {
		return err
	}
	var resp struct {
		Result FlexString `json:"result"`
		Msg    string     `json:"msg"`
		Data   string     `json:"data"`
	}
	if err := json.Unmarshal(trimJSONP(body, captchaCallback), &resp); err != nil {
		return fmt.Errorf("解析验证码校验响应失败: %w", err)
	}
	if resp.Result.String() != "0" {
		c.captchaMu.Lock()
		c.captcha.challenge = nil
		c.captcha.checkKey = nil
		c.captchaMu.Unlock()
		return &errCaptchaResult{Code: resp.Result.String(), Message: resp.Msg}
	}
	// 响应 data 为 AES-CBC 密文（十六进制），密钥与本请求 cp 中的 AES 密钥一致
	plain, err := aesCBCDecryptHex(resp.Data, newKey, newKey)
	if err != nil {
		return fmt.Errorf("验证码校验响应解密失败: %w", err)
	}
	var proofResp struct {
		CaptchaType int        `json:"captchaType"`
		Token       string     `json:"token"`
		Validate    FlexString `json:"validate"`
	}
	if err := json.Unmarshal(plain, &proofResp); err != nil {
		return fmt.Errorf("验证码校验响应解析失败: %w", err)
	}
	if proofResp.Token == "" || proofResp.Validate.String() == "" {
		return fmt.Errorf("验证码校验尚未完成，请重新验证")
	}
	c.captchaMu.Lock()
	c.captcha.challenge = nil
	c.captcha.checkKey = nil
	c.captcha.proofType = proofResp.CaptchaType
	c.captcha.proofToken = proofResp.Token
	c.captcha.proofValidate = proofResp.Validate.String()
	c.captcha.proofAt = time.Now()
	c.captchaMu.Unlock()
	return nil
}

// takeCaptchaProof 消费已通过的验证码凭据（一次性）
func (c *Client) takeCaptchaProof() (captchaType int, token, validate string, err error) {
	c.captchaMu.Lock()
	defer c.captchaMu.Unlock()
	if c.captcha.proofToken == "" || c.captcha.proofValidate == "" {
		return 0, "", "", ErrCaptchaRequired
	}
	// 凭据有时效（约 3 分钟），过期视为失效
	if time.Since(c.captcha.proofAt) > 3*time.Minute {
		c.captcha.proofToken, c.captcha.proofValidate = "", ""
		return 0, "", "", fmt.Errorf("图形验证码已过期，请重新验证")
	}
	t, tok, val := c.captcha.proofType, c.captcha.proofToken, c.captcha.proofValidate
	c.captcha.proofToken, c.captcha.proofValidate = "", ""
	return t, tok, val, nil
}

// captchaValidProof 在不消费的前提下判断是否存在可用凭据
func (c *Client) captchaValidProof() bool {
	c.captchaMu.Lock()
	defer c.captchaMu.Unlock()
	return c.captcha.proofToken != "" && c.captcha.proofValidate != "" &&
		time.Since(c.captcha.proofAt) <= 3*time.Minute
}

// captchaReferer 登录框页面地址，作为验证码 referer 上报
func (c *Client) captchaReferer() string {
	c.mu.RLock()
	p := c.pending
	c.mu.RUnlock()
	if p != nil && p.param != nil && p.param.Referer != "" {
		return p.param.Referer
	}
	return AuthURL + "/api/logbox/separate/web/index.html?appId=" + AppID
}

// captchaTypeString 登录接口要求 captchaType 为字符串
func captchaTypeString(t int) string {
	if t <= 0 {
		return ""
	}
	return fmt.Sprint(t)
}
