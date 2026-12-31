package cloud189

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// newLoginTestServer 构造覆盖 WebURL/AuthURL/APIURL 的本地登录服务。
// 返回 server；调用方自行注册 /api/logbox/... 处理器，测试结束自动还原。
func newLoginTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	origWeb, origAuth, origAPI := WebURL, AuthURL, APIURL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unexpected request: "+r.URL.Path, http.StatusBadRequest)
	}))
	WebURL, AuthURL, APIURL = srv.URL, srv.URL, srv.URL
	t.Cleanup(func() {
		WebURL, AuthURL, APIURL = origWeb, origAuth, origAPI
		srv.Close()
	})
	return srv
}

// testRSAKey 生成测试用 RSA 密钥对（登录字段加密）
func testRSAKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return key, base64.StdEncoding.EncodeToString(pubDER)
}

// handleAppConf 模拟 appConf.do（登录页参数）
func handleAppConf(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]interface{}{"result": "0", "data": map[string]string{"paramId": "PID-1", "mailSuffix": "@189.cn"}})
}

// rsaDecryptHex 解密 rsaEncrypt/rsaEncryptRaw 产出的大写十六进制密文
func rsaDecryptHex(t *testing.T, key *rsa.PrivateKey, hexStr string) string {
	t.Helper()
	raw, err := hex.DecodeString(strings.ToLower(hexStr))
	if err != nil {
		t.Fatalf("bad hex: %v", err)
	}
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, key, raw)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	return string(plain)
}

// newLoginTestClient 构造指向测试服务器的客户端
func newLoginTestClient(t *testing.T) *Client {
	t.Helper()
	cfg := &Config{UserFinger: "test-finger"}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// handleUnifyLogin 模拟 unifyLoginForPC 重定向页（lt/reqId 在跳转地址上）
func handleUnifyLogin(srvURL string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srvURL+"/api/logbox/separate/web/index.html?appId="+AppID+"&lt=LT123&reqId=REQ456", http.StatusFound)
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// TestPasswordLoginDeviceLockFlow 完整走通：密码登录 → 设备锁(-133) → 发短信 → 提交验证码 → 换取会话
func TestPasswordLoginDeviceLockFlow(t *testing.T) {
	srv := newLoginTestServer(t)
	priv, pubB64 := testRSAKey(t)

	srvURL := srv.URL
	var smsSent atomic.Bool
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/needcaptcha.do"):
			_, _ = w.Write([]byte("0"))
		case strings.HasSuffix(r.URL.Path, "/loginSubmit.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("dynamicCheck") != "FALSE" || r.Form.Get("epd") == "" {
				t.Errorf("unexpected login form: %v", r.Form)
			}
			writeJSON(w, map[string]interface{}{
				"result": -133, "msg": "需要二次验证", "mobile": "MOB-TOKEN",
				"showName": "138****0000", "romaSecondAuth": "false", "isSystem": 2,
			})
		case strings.HasSuffix(r.URL.Path, "/sendSmsCodeForSecondAuth.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("mobile") != "MOB-TOKEN" || r.Form.Get("appKey") != AppID {
				t.Errorf("unexpected second-auth sms form: %v", r.Form)
			}
			smsSent.Store(true)
			writeJSON(w, map[string]interface{}{"result": 0, "msg": "success"})
		case strings.HasSuffix(r.URL.Path, "/submitForSecondAuth.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			user := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("userName"), "{NRP}"))
			code := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("epd"), "{NRP}"))
			if user != "13800000000" || code != "654321" {
				t.Errorf("second-auth fields wrong: user=%q code=%q form=%v", user, code, r.Form)
			}
			writeJSON(w, map[string]interface{}{"result": 0, "toUrl": srvURL + "/callback?paras=abc"})
		case strings.HasSuffix(r.URL.Path, "/getSessionForPC.action"):
			if r.Method == http.MethodPost && r.URL.Query().Get("redirectURL") != "" {
				writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-1", RefreshToken: "RT-1"})
				return
			}
			writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-1",
				SessionKey: "SK", SessionSecret: "0123456789abcdef", FamilySessionKey: "FSK",
				FamilySessionSecret: "0123456789abcdef", LoginName: "13800000000", NickName: "测试"})
		case strings.HasSuffix(r.URL.Path, "/refreshToken.do"):
			writeJSON(w, RefreshTokenResp{Result: 0, AccessToken: "AT-1", RefreshToken: "RT-1"})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})

	c := newLoginTestClient(t)
	err := c.PasswordLogin("13800000000", "secret", "")
	var lockErr *DeviceLockError
	if err == nil || !errorsAs(err, &lockErr) {
		t.Fatalf("want DeviceLockError, got %v", err)
	}
	if lockErr.Info.Type() != "sms" {
		t.Errorf("lock type = %s, want sms", lockErr.Info.Type())
	}
	if err := c.DeviceLockSendSMS(); err != nil {
		t.Fatalf("DeviceLockSendSMS: %v", err)
	}
	if !smsSent.Load() {
		t.Fatal("SMS not sent")
	}
	if err := c.DeviceLockSubmitSMS("654321"); err != nil {
		t.Fatalf("DeviceLockSubmitSMS: %v", err)
	}
	if !c.IsLoggedIn() {
		t.Fatal("expected logged in after device-lock verification")
	}
	if p := c.snapshotPending(); p != nil {
		t.Errorf("pending state should be cleared, got %+v", p)
	}
}

func errorsAs(err error, target interface{}) bool { return errors.As(err, target) }

// TestSMSLoginFullFlow 完整短信登录：prepare（无需验证码）→ 发送 → 提交 → 会话
func TestSMSLoginFullFlow(t *testing.T) {
	srv := newLoginTestServer(t)
	priv, pubB64 := testRSAKey(t)
	srvURL := srv.URL

	var gotDynamicCheck, gotSubmitCaptcha string
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if phone := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("mobile"), "{NRP}")); phone != "13911112222" {
				t.Errorf("smsNeedcaptcha mobile = %q", phone)
			}
			_, _ = w.Write([]byte("1")) // 1 = 无需图形验证码
		case strings.HasSuffix(r.URL.Path, "/web/sendSmsCode.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if phone := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("mobile"), "{NRP}")); phone != "13911112222" {
				t.Errorf("sendSmsCode mobile = %q", phone)
			}
			if r.Form.Get("version") != "v2.0" {
				t.Errorf("sendSmsCode version = %q", r.Form.Get("version"))
			}
			writeJSON(w, map[string]interface{}{"result": 0, "msg": "success"})
		case strings.HasSuffix(r.URL.Path, "/loginSubmit.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			gotDynamicCheck = r.Form.Get("dynamicCheck")
			gotSubmitCaptcha = r.Form.Get("captchaToken")
			if phone := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("userName"), "{NRP}")); phone != "13911112222" {
				t.Errorf("submit userName = %q", phone)
			}
			if code := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("epd"), "{NRP}")); code != "8848" {
				t.Errorf("submit epd = %q", code)
			}
			writeJSON(w, map[string]interface{}{"result": 0, "toUrl": srvURL + "/callback?paras=xyz"})
		case strings.HasSuffix(r.URL.Path, "/getSessionForPC.action"):
			if r.Method == http.MethodPost && r.URL.Query().Get("redirectURL") != "" {
				writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-SMS", RefreshToken: "RT-SMS"})
				return
			}
			writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-SMS",
				SessionKey: "SK", SessionSecret: "0123456789abcdef", FamilySessionKey: "FSK",
				FamilySessionSecret: "0123456789abcdef", LoginName: "13911112222"})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})

	c := newLoginTestClient(t)
	need, err := c.SMSLoginPrepare("13911112222")
	if err != nil || need {
		t.Fatalf("SMSLoginPrepare = (%v, %v), want (false, nil)", need, err)
	}
	if err := c.SMSLoginSendCode("13911112222"); err != nil {
		t.Fatalf("SMSLoginSendCode: %v", err)
	}
	if err := c.SMSLoginSubmit("13911112222", "8848"); err != nil {
		t.Fatalf("SMSLoginSubmit: %v", err)
	}
	if gotDynamicCheck != "TRUE" {
		t.Errorf("sms loginSubmit dynamicCheck = %q, want TRUE", gotDynamicCheck)
	}
	if !c.IsLoggedIn() {
		t.Fatal("expected logged in")
	}
	if info := c.SessionInfo(); info.LoginType != "sms" {
		t.Errorf("login type = %q, want sms", info.LoginType)
	}
	_ = gotSubmitCaptcha
}

// TestSMSLoginRequiresCaptcha smsNeedcaptcha 返回 0 时发送前必须完成验证码
func TestSMSLoginRequiresCaptcha(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			_, _ = w.Write([]byte("0")) // 0 = 需要图形验证码
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	need, err := c.SMSLoginPrepare("13911112222")
	if err != nil || !need {
		t.Fatalf("SMSLoginPrepare = (%v, %v), want (true, nil)", need, err)
	}
	if err := c.SMSLoginSendCode("13911112222"); err == nil || !strings.Contains(err.Error(), "图形验证码") {
		t.Fatalf("send without captcha should fail with captcha error, got %v", err)
	}
}

// TestCaptchaChallengeAndVerify 滑块验证码 get/check 加解密往返
func TestCaptchaChallengeAndVerify(t *testing.T) {
	srv := newLoginTestServer(t)
	priv, pubB64 := testRSAKey(t)

	// 服务端：解 pb/cp → 校验 → 按协议返回（与真实 gw/captcha 行为一致）
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getr.do"):
			writeJSON(w, map[string]string{"data": pubB64})
		case strings.HasSuffix(r.URL.Path, "/get.do"):
			key := decryptCaptchaKey(t, priv, r.URL.Query().Get("cp"))
			plain := captchaAesDecrypt(t, key, r.URL.Query().Get("pb"))
			if !strings.Contains(string(plain), `"captchaType":1`) {
				t.Errorf("get.do payload missing captchaType: %s", plain)
			}
			writeJSON(w, map[string]interface{}{"result": "0", "data": map[string]interface{}{
				"captchaType": 1, "token": "CT-1",
				"bg":    "data:image/png;base64,AAAA",
				"front": "data:image/png;base64,BBBB",
			}})
		case strings.HasSuffix(r.URL.Path, "/check.do"):
			// check 响应 data 用本次请求的 AES 密钥加密
			key := decryptCaptchaKey(t, priv, r.URL.Query().Get("cp"))
			plain := captchaAesDecrypt(t, key, r.URL.Query().Get("pb"))
			if !strings.Contains(string(plain), `"token":"CT-1"`) {
				t.Errorf("check.do payload missing token: %s", plain)
			}
			body := []byte(`{"captchaType":1,"token":"ck-token","validate":"CK-VALIDATE"}`)
			// aesCBCEncryptHex 内部已做 PKCS#7 填充，不要再手动补块
			enc, err := aesCBCEncryptHex(body, key, key)
			if err != nil {
				t.Fatal(err)
			}
			writeJSON(w, map[string]string{"result": "0", "data": enc})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})

	c := newLoginTestClient(t)
	c.setPending(&pendingLoginState{param: &BaseLoginParam{Referer: srv.URL + "/login"}})
	ch, err := c.CaptchaChallenge()
	if err != nil {
		t.Fatalf("CaptchaChallenge: %v", err)
	}
	if ch.Type != 1 || ch.Token == "" || ch.BgDataURL == "" || ch.PieceDataURL == "" {
		t.Fatalf("unexpected challenge: %+v", ch)
	}
	err = c.CaptchaVerify(CaptchaProofInput{
		Points:   []CaptchaPoint{{X: 120, Y: 77}},
		Rates:    []CaptchaRate{{PointDiff: 10, TimeDiff: 60}, {PointDiff: 8, TimeDiff: 55}},
		DragTime: 950,
	})
	if err != nil {
		t.Fatalf("CaptchaVerify: %v", err)
	}
	typ, token, validate, err := c.takeCaptchaProof()
	if err != nil || typ != 1 || token != "ck-token" || validate != "CK-VALIDATE" {
		t.Fatalf("proof = (%d,%q,%q,%v)", typ, token, validate, err)
	}
	// 凭据一次性：再取应失败
	if _, _, _, err := c.takeCaptchaProof(); err == nil {
		t.Fatal("proof should be consumed once")
	}
}

func decryptCaptchaKey(t *testing.T, priv *rsa.PrivateKey, cpHex string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(strings.ToLower(cpHex))
	if err != nil {
		t.Fatalf("bad cp hex: %v", err)
	}
	plain, err := rsa.DecryptPKCS1v15(rand.Reader, priv, raw)
	if err != nil {
		t.Fatalf("decrypt cp: %v", err)
	}
	key, err := base64.StdEncoding.DecodeString(string(plain))
	if err != nil || len(key) != 16 {
		t.Fatalf("bad aes key from cp: %v len=%d", err, len(key))
	}
	return key
}

func captchaAesDecrypt(t *testing.T, key []byte, pbHex string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(strings.ToLower(pbHex))
	if err != nil {
		t.Fatalf("bad pb hex: %v", err)
	}
	plain, err := aesCBCDecryptHex(strings.ToUpper(hex.EncodeToString(raw)), key, key)
	if err != nil {
		t.Fatalf("decrypt pb: %v", err)
	}
	return plain
}

// TestAesCBCRoundTrip AES-CBC 加解密往返
func TestAesCBCRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef")
	for _, plain := range []string{"a", "hello world", strings.Repeat("x", 64)} {
		enc, err := aesCBCEncryptHex([]byte(plain), key, key)
		if err != nil {
			t.Fatal(err)
		}
		dec, err := aesCBCDecryptHex(enc, key, key)
		if err != nil {
			t.Fatal(err)
		}
		if string(dec) != plain {
			t.Fatalf("roundtrip %q -> %q", plain, dec)
		}
	}
	// 非法填充应报错
	if _, err := aesCBCDecryptHex("00000000000000000000000000000000", key, key); err == nil {
		t.Fatal("zero padding should fail")
	}
}

// TestSMSErrorText 短信错误码文案
func TestSMSErrorText(t *testing.T) {
	cases := map[int]string{
		20104:  "验证码发送次数过多",
		20107:  "手机号码无效",
		-10320: "暂不支持短信验证",
	}
	for code, want := range cases {
		msg := smsErrorText(code, "server msg").Error()
		if !strings.Contains(msg, want) {
			t.Errorf("code %d: got %q, want contains %q", code, msg, want)
		}
	}
	if msg := smsErrorText(1, "定制消息").Error(); msg != "定制消息" {
		t.Errorf("fallback msg = %q", msg)
	}
}

// TestPasswordLoginCaptchaRequired needcaptcha=1 时密码登录要求先过验证码
func TestPasswordLoginCaptchaRequired(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	var needCaptchaCalls int32
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/needcaptcha.do"):
			atomic.AddInt32(&needCaptchaCalls, 1)
			_, _ = w.Write([]byte("1"))
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	err := c.PasswordLogin("13800000000", "pw", "")
	if err == nil || !strings.Contains(err.Error(), "图形验证码") {
		t.Fatalf("want captcha required error, got %v", err)
	}
	if needCaptchaCalls != 1 {
		t.Errorf("needcaptcha calls = %d, want 1", needCaptchaCalls)
	}
}

// TestDeviceLockPasswordBranch isSystem=3 时走密码二次验证
func TestDeviceLockPasswordBranch(t *testing.T) {
	srv := newLoginTestServer(t)
	priv, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	var apTokenSeen atomic.Value
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/needcaptcha.do"):
			_, _ = w.Write([]byte("0"))
		case strings.HasSuffix(r.URL.Path, "/loginSubmit.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if at := r.Form.Get("apToken"); at != "" {
				apTokenSeen.Store(at)
			}
			if apTokenSeen.Load() != nil {
				// 二次验证重提交：验证密码并放行
				pw := rsaDecryptHex(t, priv, strings.TrimPrefix(r.Form.Get("epd"), "{NRP}"))
				if pw != "secret2" {
					t.Errorf("second password = %q", pw)
				}
				writeJSON(w, map[string]interface{}{"result": 0, "toUrl": srvURL + "/cb"})
				return
			}
			writeJSON(w, map[string]interface{}{
				"result": -134, "mobile": "", "apToken": "APT-1", "showName": "138****0000", "isSystem": 3,
			})
		case strings.HasSuffix(r.URL.Path, "/getSessionForPC.action"):
			if r.Method == http.MethodPost && r.URL.Query().Get("redirectURL") != "" {
				writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-PW", RefreshToken: "RT-PW"})
				return
			}
			writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-PW",
				SessionKey: "SK", SessionSecret: "0123456789abcdef"})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	err := c.PasswordLogin("13800000000", "secret", "")
	var lockErr *DeviceLockError
	if err == nil || !errorsAs(err, &lockErr) {
		t.Fatalf("want DeviceLockError, got %v", err)
	}
	if lockErr.Info.Type() != "password" {
		t.Errorf("lock type = %s, want password (no mobile returned)", lockErr.Info.Type())
	}
	if err := c.DeviceLockSubmitPassword("secret2"); err != nil {
		t.Fatalf("DeviceLockSubmitPassword: %v", err)
	}
	if got := apTokenSeen.Load(); got != "APT-1" {
		t.Errorf("apToken on resubmit = %v, want APT-1", got)
	}
	if !c.IsLoggedIn() {
		t.Fatal("expected logged in")
	}
}

// TestSendSmsCodeErrorMapping 发送短信的业务错误向上透传
func TestSendSmsCodeErrorMapping(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			_, _ = w.Write([]byte("1"))
		case strings.HasSuffix(r.URL.Path, "/web/sendSmsCode.do"):
			writeJSON(w, map[string]interface{}{"result": 20104, "msg": "too many"})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	if _, err := c.SMSLoginPrepare("13911112222"); err != nil {
		t.Fatal(err)
	}
	err := c.SMSLoginSendCode("13911112222")
	if err == nil || !strings.Contains(err.Error(), "验证码发送次数过多") {
		t.Fatalf("want rate-limit message, got %v", err)
	}
}

// TestPendingEpochGuardsQR 短信流程进行中再发起密码登录不会混淆状态
func TestPendingEpochGuardsQR(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			_, _ = w.Write([]byte("1"))
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	if _, err := c.SMSLoginPrepare("13911112222"); err != nil {
		t.Fatal(err)
	}
	// 新登录代次会使旧的在途短信流程失效
	c.InvalidatePendingLogins()
	if err := c.SMSLoginSendCode("13911112222"); err == nil {
		t.Fatal("send after invalidation should fail")
	}
}

// TestTrimJSONP JSONP 包装剥离（含无分号变体，回归双重剥括号缺陷）
func TestTrimJSONP(t *testing.T) {
	cases := []string{
		`asterlinkCaptcha({"a":1});`,
		`asterlinkCaptcha({"a":1})`,
		`asterlinkCaptcha({"a":1})  `,
		`{"a":1}`,
		`  {"a":1}`,
	}
	for _, in := range cases {
		if got := string(trimJSONP([]byte(in), "asterlinkCaptcha")); got != `{"a":1}` {
			t.Errorf("trimJSONP(%q) = %q", in, got)
		}
	}
}

// TestSMSErrorText2 手机号一致性校验：号码变更后禁止沿用旧会话发送
func TestSMSLoginPhoneMismatch(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			_, _ = w.Write([]byte("1"))
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	if _, err := c.SMSLoginPrepare("13911112222"); err != nil {
		t.Fatal(err)
	}
	if err := c.SMSLoginSendCode("13900009999"); err == nil || !strings.Contains(err.Error(), "重新获取") {
		t.Fatalf("phone mismatch should fail, got %v", err)
	}
}

// TestEncryptConfUnstableContentType NAS 实测故障回归：
// encryptConf.do 返回字符串 result 且 Content-Type 非 JSON 时，
// resty 的 SetResult 会静默跳过解析导致"获取登录加密配置失败"。
func TestEncryptConfUnstableContentType(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			// 字符串 result + 非 JSON Content-Type（旧实现的致命组合）
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`{"result":"0","msg":"成功","data":{"pre":"{NRP}","pubKey":"` + pubB64 + `"}}`))
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`"1"`)) // 带引号的 JSON 字符串
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	need, err := c.SMSLoginPrepare("13911112222")
	if err != nil {
		t.Fatalf("SMSLoginPrepare should tolerate string result + html content-type: %v", err)
	}
	if need {
		t.Fatalf("quoted \"1\" should mean no captcha, got need=%v", need)
	}
}

// TestEncryptConfErrorDiagnosable 加密配置失败时错误信息必须带响应片段
func TestEncryptConfErrorDiagnosable(t *testing.T) {
	srv := newLoginTestServer(t)
	srvURL := srv.URL
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			handleUnifyLogin(srvURL)(w, r)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("blocked by risk control"))
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	_, err := c.SMSLoginPrepare("13911112222")
	if err == nil || !strings.Contains(err.Error(), "blocked by risk control") {
		t.Fatalf("error should carry response body for remote diagnosis, got %v", err)
	}
}

// TestParseNeedCaptcha 0/1/带引号/异常内容 四种响应
func TestParseNeedCaptcha(t *testing.T) {
	cases := []struct {
		in   string
		need bool
		ok   bool
	}{
		{"0", true, true}, {"1", false, true},
		{`"0"`, true, true}, {`"1"`, false, true},
		{" <html>err</html> ", false, false}, {"", false, false},
	}
	for _, c := range cases {
		need, err := parseNeedCaptcha([]byte(c.in))
		if c.ok && (err != nil || need != c.need) {
			t.Errorf("parseNeedCaptcha(%q) = (%v,%v), want (%v,nil)", c.in, need, err, c.need)
		}
		if !c.ok && err == nil {
			t.Errorf("parseNeedCaptcha(%q) should fail", c.in)
		}
	}
}

// TestInitBaseParamsFallbackEntry NAS 实测故障回归：
// 主入口（unifyLoginForPC）落在无 lt/reqId 的中间页时，
// 自动换 loginUrl.action 备用入口重试。
func TestInitBaseParamsFallbackEntry(t *testing.T) {
	srv := newLoginTestServer(t)
	srvURL := srv.URL
	var usedFallback bool
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			// 主入口直接落在无参数中间页（模拟 NAS 上的风控/异常跳转）
			_, _ = w.Write([]byte("<html>verify page</html>"))
		case strings.HasSuffix(r.URL.Path, "/loginUrl.action"):
			usedFallback = true
			http.Redirect(w, r, srvURL+"/api/logbox/separate/web/index.html?appId="+AppID+"&lt=LT-FB&reqId=REQ-FB", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})
	c := newLoginTestClient(t)
	param, err := c.initBaseParams()
	if err != nil {
		t.Fatalf("initBaseParams should succeed via fallback entry: %v", err)
	}
	if !usedFallback {
		t.Fatal("fallback entry was not used")
	}
	if param.Lt != "LT-FB" || param.ReqId != "REQ-FB" {
		t.Fatalf("param = %+v", param)
	}
}

// TestExtractLoginParamsFromHTML lt/reqId 缺失于 URL 时从页面 HTML 提取
func TestExtractLoginParamsFromHTML(t *testing.T) {
	u, _ := url.Parse("https://open.e.189.cn/api/logbox/separate/web/index.html?appId=" + AppID)
	body := []byte(`var lt = "LT123"; var reqId = "REQ789";`)
	lt, reqID := extractLoginParams(u, body)
	if lt != "LT123" || reqID != "REQ789" {
		t.Fatalf("extractLoginParams = (%q, %q)", lt, reqID)
	}
	// URL 优先于 HTML
	u2, _ := url.Parse("https://open.e.189.cn/x?lt=URLLT&reqId=URLREQ")
	if lt, reqID := extractLoginParams(u2, body); lt != "URLLT" || reqID != "URLREQ" {
		t.Fatalf("URL query should take precedence: (%q, %q)", lt, reqID)
	}
}

// TestPasswordLoginAfterSMSLogin NAS 实测故障回归：
// 短信登录成功后服务端会话 Cookie（SSON）残留在共享 jar 中，再次密码登录时
// 统一登录入口直接 SSO 短路跳回 returnUrl，不下发 lt/reqId。
// 修复后每次登录尝试使用全新 CookieJar，互不污染。
func TestPasswordLoginAfterSMSLogin(t *testing.T) {
	srv := newLoginTestServer(t)
	_, pubB64 := testRSAKey(t)
	srvURL := srv.URL
	var sawSSOnEntry int32
	var smsSucceeded int32

	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 模拟服务端：登录链路完成后下发 SSON 会话 Cookie
		if _, err := r.Cookie("SSON"); err == nil {
			// 统一登录入口收到 SSON → SSO 短路跳回 returnUrl（无 lt/reqId）
			if strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action") ||
				strings.HasSuffix(r.URL.Path, "/loginUrl.action") {
				atomic.AddInt32(&sawSSOnEntry, 1)
				http.Redirect(w, r, srvURL+"/zhuanti/2020/loginErrorPc/index.html?appId="+AppID+"&paras=abc", http.StatusFound)
				return
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/unifyLoginForPC.action"):
			http.Redirect(w, r, srvURL+"/api/logbox/separate/web/index.html?appId="+AppID+"&lt=LT-A&reqId=REQ-A", http.StatusFound)
		case strings.HasSuffix(r.URL.Path, "/appConf.do"):
			handleAppConf(w, r)
		case strings.HasSuffix(r.URL.Path, "/encryptConf.do"):
			writeJSON(w, map[string]interface{}{"result": 0, "data": map[string]string{"pre": "{NRP}", "pubKey": pubB64}})
		case strings.HasSuffix(r.URL.Path, "/smsNeedcaptcha.do"):
			_, _ = w.Write([]byte("1"))
		case strings.HasSuffix(r.URL.Path, "/web/sendSmsCode.do"):
			// 短信发送成功 = 登录链路建立服务端会话，下发 SSON
			http.SetCookie(w, &http.Cookie{Name: "SSON", Value: "session123", Path: "/"})
			writeJSON(w, map[string]interface{}{"result": 0})
		case strings.HasSuffix(r.URL.Path, "/needcaptcha.do"):
			_, _ = w.Write([]byte("0"))
		case strings.HasSuffix(r.URL.Path, "/loginSubmit.do"):
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("dynamicCheck") == "TRUE" {
				atomic.StoreInt32(&smsSucceeded, 1)
			}
			writeJSON(w, map[string]interface{}{"result": 0, "toUrl": srvURL + "/callback?paras=ok"})
		case strings.HasSuffix(r.URL.Path, "/getSessionForPC.action"):
			if r.Method == http.MethodPost && r.URL.Query().Get("redirectURL") != "" {
				writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT-" + r.URL.Query().Get("redirectURL")[len(srvURL)+len("/callback?paras="):], RefreshToken: "RT"})
				return
			}
			writeJSON(w, TokenInfo{ResCode: 0, AccessToken: "AT", SessionKey: "SK", SessionSecret: "0123456789abcdef"})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusBadRequest)
		}
	})

	c := newLoginTestClient(t)
	// 第一步：短信登录成功（此后服务端会话 Cookie 残留在登录链路 jar 中）
	if need, err := c.SMSLoginPrepare("13911112222"); err != nil || need {
		t.Fatalf("prepare = (%v,%v)", need, err)
	}
	if err := c.SMSLoginSendCode("13911112222"); err != nil {
		t.Fatalf("send code: %v", err)
	}
	if err := c.SMSLoginSubmit("13911112222", "2468"); err != nil {
		t.Fatalf("sms submit: %v", err)
	}
	if atomic.LoadInt32(&smsSucceeded) != 1 {
		t.Fatal("SMS login did not complete")
	}
	// 第二步：不重启进程，直接密码登录——必须不受残留会话影响
	if err := c.PasswordLogin("13800000000", "secret", ""); err != nil {
		t.Fatalf("password login after SMS login should not hit SSO short-circuit: %v", err)
	}
	if n := atomic.LoadInt32(&sawSSOnEntry); n != 0 {
		t.Fatalf("entry request carried residual SSON cookie %d time(s); login jar is not isolated", n)
	}
}
