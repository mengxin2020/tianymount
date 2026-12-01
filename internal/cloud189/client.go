package cloud189

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-resty/resty/v2"
)

// Client 天翼云 API 客户端
type Client struct {
	mu         sync.RWMutex
	cfg        *Config
	token      *TokenInfo
	client     *resty.Client
	http       *http.Client
	stream     *http.Client // 无总超时，用于大文件上传/下载
	baseParams *BaseLoginParam
	// PathCache 路径→fileId 缓存
	pathCache map[string]string
	// DownloadCache fileId→下载直链缓存（FUSE 顺序读/随机 seek 避免每次打 API）
	downloadCache map[string]downloadLink
	cacheMu       sync.RWMutex
}

type downloadLink struct {
	url string
	at  time.Time
}

type BaseLoginParam struct {
	Lt      string
	ReqId   string
	Referer string
	ParamId string
}

func New(cfg *Config) (*Client, error) {
	if cfg == nil {
		cfg, _ = LoadConfig()
	}
	if cfg.UserFinger == "" {
		cfg.UserFinger = fmt.Sprint(time.Now().UnixNano() % 10000000000)
		_ = cfg.Save()
	}
	jar, _ := cookiejar.New(nil)
	restyClient := resty.New().
		SetCookieJar(jar).
		SetHeader("User-Agent", UserAgent).
		SetHeader("Accept", "application/json;charset=UTF-8").
		SetHeader("Referer", WebURL).
		SetTimeout(60 * time.Second)

	c := &Client{
		cfg:           cfg,
		client:        restyClient,
		http:          &http.Client{Jar: jar, Timeout: 60 * time.Second},
		stream:        &http.Client{Jar: jar},
		pathCache:     make(map[string]string),
		downloadCache: make(map[string]downloadLink),
	}
	if cfg.AccessToken != "" {
		c.token = &TokenInfo{AccessToken: cfg.AccessToken, RefreshToken: cfg.RefreshToken}
		if err := c.RefreshSession(); err != nil {
			// token 无效时尝试 refreshToken
			if e := c.RefreshToken(); e != nil {
				return c, nil // 返回客户端，由调用方触发登录
			}
		}
	} else if cfg.RefreshToken != "" {
		_ = c.RefreshToken()
	}
	return c, nil
}

func (c *Client) Config() *Config { return c.cfg }

// ForSpace 派生一个指定云空间的客户端上下文。
// 共享 token/HTTP 客户端与登录态（token 指针共享，刷新对两个上下文同时生效），
// 但使用独立的 cfg 与缓存，使个人云与家庭云可以同时浏览、互不污染。
func (c *Client) ForSpace(space, familyID string) *Client {
	cc := &Client{
		client:        c.client,
		http:          c.http,
		stream:        c.stream,
		baseParams:    c.baseParams,
		pathCache:     make(map[string]string),
		downloadCache: make(map[string]downloadLink),
	}
	// 复制配置，避免 SetSpace 写回主配置；只调整云空间字段
	cfg := *c.cfg
	cfg.CloudSpace = space
	cfg.FamilyID = familyID
	// 家庭云与个人云文件树不同，个人云的根目录（如 nas）不适用于家庭云
	if space == "family" {
		cfg.FileRootPath = ""
	}
	cc.cfg = &cfg
	c.mu.RLock()
	cc.token = c.token // 共享 token 指针：任一方刷新 session，另一方立即生效
	c.mu.RUnlock()
	return cc
}

// ---- 家庭云支持 ----
// 家庭云与个人云是不同的文件树：API 路径加 /family/file 前缀，
// 所有请求带 familyId，根目录 ID 为空串（个人云是 -11）。

func (c *Client) IsFamily() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.EqualFold(c.cfg.CloudSpace, "family") && c.cfg.FamilyID != ""
}

// RootID 当前云空间的根目录 ID
func (c *Client) RootID() string {
	if c.IsFamily() {
		return "" // 家庭云根目录 id 为空串
	}
	return RootFolderID
}

// fileAPI 返回当前云空间下文件操作的 API 路径
func (c *Client) fileAPI(action string, absolute bool) string {
	if absolute {
		if c.IsFamily() {
			return APIURL + "/family/file/" + action
		}
		return APIURL + "/" + action
	}
	if c.IsFamily() {
		return "/family/file/" + action
	}
	return action
}

// withFamily 给参数加上 familyId（家庭云模式）
func (c *Client) withFamily(p Params) Params {
	if !c.IsFamily() {
		return p
	}
	if p == nil {
		p = Params{}
	}
	p["familyId"] = c.cfg.FamilyID
	return p
}

// SpaceConfig 返回当前云空间配置，供管理页展示
func (c *Client) SpaceConfig() (space, familyID string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.CloudSpace, c.cfg.FamilyID
}

// FamilyInfo 家庭云信息
type FamilyInfo struct {
	FamilyID   int64  `json:"familyId"`
	RemarkName string `json:"remarkName"`
	Name       string `json:"name"`
}

type familyListResp struct {
	ResCode        int          `json:"res_code"`
	FamilyInfoResp []FamilyInfo `json:"familyInfoResp"`
}

// familyRequest 用家庭云 session 签名发请求（获取家庭列表时还没切到家庭云模式，
// 但接口本身要求 family session，故显式指定）
func (c *Client) familyRequest(rawURL, method string, params Params, result interface{}) ([]byte, error) {
	t := c.getTokenInfo()
	if t == nil {
		return nil, errors.New("not logged in")
	}
	sk, ss := t.FamilySessionKey, t.FamilySessionSecret
	if sk == "" || ss == "" {
		if err := c.RefreshSession(); err != nil {
			return nil, err
		}
		t = c.getTokenInfo()
		sk, ss = t.FamilySessionKey, t.FamilySessionSecret
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	req := c.client.R().SetQueryParams(clientSuffix())
	if len(params) > 0 {
		req.SetQueryParams(map[string]string(params))
	}
	req.SetHeader("Date", date)
	req.SetHeader("SessionKey", sk)
	req.SetHeader("X-Request-ID", fmt.Sprint(time.Now().UnixNano()))
	req.SetHeader("Signature", signatureOfHmac(ss, sk, method, rawURL, date, ""))
	var erron RespErr
	req.SetError(&erron)
	if result != nil {
		req.SetResult(result)
	}
	res, err := req.Execute(method, rawURL)
	if err != nil {
		return nil, err
	}
	if erron.HasError() {
		return nil, errors.New(erron.ErrorText())
	}
	return res.Body(), nil
}

// FamilyList 获取当前账号加入的家庭云列表
func (c *Client) FamilyList() ([]FamilyInfo, error) {
	if err := c.ensureLogin(); err != nil {
		return nil, err
	}
	var resp familyListResp
	_, err := c.familyRequest(APIURL+"/family/manage/getFamilyList.action", http.MethodGet, nil, &resp)
	if err != nil {
		return nil, err
	}
	return resp.FamilyInfoResp, nil
}

// SetSpace 切换云空间（personal / family:familyId）
func (c *Client) SetSpace(space, familyID string) error {
	if space == "" {
		space = "personal"
	}
	if !strings.EqualFold(space, "family") {
		space = "personal"
		familyID = ""
	}
	c.mu.Lock()
	c.cfg.CloudSpace = space
	c.cfg.FamilyID = familyID
	c.mu.Unlock()
	// 切换空间后清掉路径/直链缓存，避免混入另一个空间的数据
	c.clearCaches()
	return c.cfg.Save()
}

func (c *Client) clearCaches() {
	c.cacheMu.Lock()
	c.pathCache = make(map[string]string)
	c.downloadCache = make(map[string]downloadLink)
	c.cacheMu.Unlock()
}

func (c *Client) IsLoggedIn() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token != nil && c.token.AccessToken != "" && c.token.SessionKey != ""
}

// SessionInfo 当前登录信息，供管理页面展示
type SessionInfo struct {
	LoggedIn  bool   `json:"logged_in"`
	NickName  string `json:"nick_name"`
	LoginName string `json:"login_name"`
	UserID    string `json:"user_id"`
	LoginType string `json:"login_type"`
}

func (c *Client) SessionInfo() SessionInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	info := SessionInfo{LoginType: c.cfg.LoginType}
	if c.token != nil {
		info.NickName = c.token.NickName
		info.LoginName = c.token.LoginName
		info.UserID = c.token.UserID
		info.LoggedIn = c.token.AccessToken != "" && c.token.SessionKey != ""
	}
	return info
}

// SetTokens 手动导入 accessToken / refreshToken
func (c *Client) SetTokens(accessToken, refreshToken string) error {
	accessToken = strings.TrimSpace(accessToken)
	refreshToken = strings.TrimSpace(refreshToken)
	if accessToken == "" && refreshToken == "" {
		return errors.New("请填写 accessToken 或 refreshToken")
	}
	c.mu.Lock()
	c.token = &TokenInfo{AccessToken: accessToken, RefreshToken: refreshToken}
	c.cfg.AccessToken, c.cfg.RefreshToken = accessToken, refreshToken
	c.mu.Unlock()
	if err := c.cfg.Save(); err != nil {
		return err
	}
	if accessToken != "" {
		if err := c.RefreshSession(); err == nil {
			return nil
		}
	}
	if refreshToken != "" {
		return c.RefreshToken()
	}
	return errors.New("accessToken 无效")
}

// Logout 清除本地登录态（不影响云端其他设备）
func (c *Client) Logout() error {
	c.mu.Lock()
	c.token = nil
	c.cfg.AccessToken, c.cfg.RefreshToken = "", ""
	c.mu.Unlock()
	return c.cfg.Save()
}

// SetWebDAVCredentials 更新 WebDAV 访问凭据
func (c *Client) SetWebDAVCredentials(user, pass string) error {
	c.mu.Lock()
	c.cfg.WebDAVUser, c.cfg.WebDAVPass = user, pass
	c.mu.Unlock()
	return c.cfg.Save()
}

// WebDAVCredentials 读取当前 WebDAV 访问凭据
func (c *Client) WebDAVCredentials() (user, pass string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.WebDAVUser, c.cfg.WebDAVPass
}

// SetAdminPassword 设置管理页面访问密码（空字符串表示不校验）
func (c *Client) SetAdminPassword(pass string) error {
	c.mu.Lock()
	c.cfg.AdminPass = pass
	c.mu.Unlock()
	return c.cfg.Save()
}

// AdminPassword 读取管理页面访问密码
func (c *Client) AdminPassword() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.AdminPass
}

// WebDAVEnabled WebDAV 服务是否启用
func (c *Client) WebDAVEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return !c.cfg.WebDAVDisabled
}

// SetWebDAVEnabled 启用/关闭 WebDAV 服务
func (c *Client) SetWebDAVEnabled(enabled bool) error {
	c.mu.Lock()
	c.cfg.WebDAVDisabled = !enabled
	c.mu.Unlock()
	return c.cfg.Save()
}

// FamilyEnabled 当前是否启用家庭云
func (c *Client) FamilyEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyEnabled
}

// SetFamilyEnabled 启用/关闭家庭云。关闭时同时回到个人云上下文。
func (c *Client) SetFamilyEnabled(enabled bool) error {
	c.mu.Lock()
	c.cfg.FamilyEnabled = enabled
	if !enabled {
		c.cfg.CloudSpace = ""
	}
	c.mu.Unlock()
	return c.cfg.Save()
}

// FileSettings 读取统一根目录与只读设置
func (c *Client) FileSettings() (root string, readOnly bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FileRootPath, c.cfg.FileRootReadOnly
}

// FileReadOnly 当前是否启用只读保护
func (c *Client) FileReadOnly() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FileRootReadOnly
}

// SetPathSettings 保存目录相关设置
func (c *Client) SetPathSettings(fileRoot string, readOnly bool) error {
	c.mu.Lock()
	c.cfg.FileRootPath, c.cfg.FileRootReadOnly = fileRoot, readOnly
	c.mu.Unlock()
	return c.cfg.Save()
}

// StorageConfigs 读取第三方网盘配置
func (c *Client) StorageConfigs() []StorageConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]StorageConfig, len(c.cfg.Stores))
	copy(out, c.cfg.Stores)
	return out
}

// SaveStorageConfigs 保存第三方网盘配置
func (c *Client) SaveStorageConfigs(list []StorageConfig) error {
	c.mu.Lock()
	c.cfg.Stores = list
	c.mu.Unlock()
	return c.cfg.Save()
}

// SetStoreReadOnly 设置某个第三方网盘的只读保护
func (c *Client) SetStoreReadOnly(id string, ro bool) error {
	c.mu.Lock()
	for i := range c.cfg.Stores {
		if c.cfg.Stores[i].ID == id {
			c.cfg.Stores[i].ReadOnly = ro
		}
	}
	c.mu.Unlock()
	return c.cfg.Save()
}

// SetStoreFuse 保存某个第三方网盘的 FUSE 挂载设置
func (c *Client) SetStoreFuse(id, mountPoint string, allowOther, auto bool) error {
	c.mu.Lock()
	for i := range c.cfg.Stores {
		if c.cfg.Stores[i].ID == id {
			c.cfg.Stores[i].FuseMountPoint = mountPoint
			c.cfg.Stores[i].FuseAllowOther = allowOther
			c.cfg.Stores[i].FuseAuto = auto
		}
	}
	c.mu.Unlock()
	return c.cfg.Save()
}

// FuseSettings 读取 FUSE 挂载配置
func (c *Client) FuseSettings() (mountPoint string, allowOther, auto bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FuseMountPoint, c.cfg.FuseAllowOther, c.cfg.FuseAuto
}

// SetFuseSettings 保存 FUSE 挂载配置
func (c *Client) SetFuseSettings(mountPoint string, allowOther, auto bool) error {
	c.mu.Lock()
	c.cfg.FuseMountPoint, c.cfg.FuseAllowOther, c.cfg.FuseAuto = mountPoint, allowOther, auto
	c.mu.Unlock()
	return c.cfg.Save()
}

// FamilyFuseSettings 家庭云独立挂载配置
func (c *Client) FamilyFuseSettings() (mountPoint string, allowOther bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyFuseMountPoint, c.cfg.FamilyFuseAllowOther
}

func (c *Client) SetFamilyFuseSettings(mountPoint string, allowOther bool) error {
	c.mu.Lock()
	c.cfg.FamilyFuseMountPoint, c.cfg.FamilyFuseAllowOther = mountPoint, allowOther
	c.mu.Unlock()
	return c.cfg.Save()
}

func (c *Client) saveTokens() {
	c.mu.Lock()
	if c.token != nil {
		c.cfg.AccessToken = c.token.AccessToken
		c.cfg.RefreshToken = c.token.RefreshToken
	}
	c.mu.Unlock()
	_ = c.cfg.Save()
}

// RefreshSession 用 accessToken 换取 sessionKey/sessionSecret
func (c *Client) RefreshSession() error {
	c.mu.RLock()
	at := ""
	if c.token != nil {
		at = c.token.AccessToken
	}
	c.mu.RUnlock()
	if at == "" {
		return errors.New("no access token")
	}
	var resp TokenInfo
	var erron RespErr
	var err error
	_, err = c.client.R().
		SetResult(&resp).SetError(&erron).
		SetQueryParams(clientSuffix()).
		SetQueryParams(map[string]string{
			"appId":       AppID,
			"accessToken": at,
		}).
		SetHeader("X-Request-ID", fmt.Sprint(time.Now().UnixNano())).
		Get(APIURL + "/getSessionForPC.action")
	if err != nil {
		return err
	}
	if erron.HasError() {
		if strings.Contains(erron.ErrorText(), "InvalidOpenToken") || strings.Contains(erron.ResCode, "UserInvalidOpenToken") {
			return c.RefreshToken()
		}
		return errors.New(erron.ErrorText())
	}
	if resp.ResCode != 0 {
		return errors.New(resp.ResMessage)
	}
	c.mu.Lock()
	if c.token == nil {
		c.token = &resp
	} else {
		c.token.SessionKey = resp.SessionKey
		c.token.SessionSecret = resp.SessionSecret
		c.token.FamilySessionKey = resp.FamilySessionKey
		c.token.FamilySessionSecret = resp.FamilySessionSecret
		c.token.UserID = resp.UserID
		c.token.LoginName = resp.LoginName
		c.token.NickName = resp.NickName
	}
	c.mu.Unlock()
	return nil
}

// RefreshToken 用 refreshToken 换取新的 accessToken
func (c *Client) RefreshToken() error {
	c.mu.RLock()
	rt := ""
	if c.token != nil {
		rt = c.token.RefreshToken
	}
	c.mu.RUnlock()
	if rt == "" {
		rt = c.cfg.RefreshToken
	}
	if rt == "" {
		return errors.New("no refresh token")
	}
	var resp RefreshTokenResp
	var erron RespErr
	_, err := c.client.R().
		SetResult(&resp).SetError(&erron).
		SetQueryParams(clientSuffix()).
		SetQueryParams(map[string]string{
			"appId":        AppID,
			"refreshToken": rt,
		}).
		SetHeader("X-Request-ID", fmt.Sprint(time.Now().UnixNano())).
		Post(APIURL + "/refreshToken.do")
	if err != nil {
		return err
	}
	if resp.Result != 0 || resp.AccessToken == "" {
		if erron.HasError() {
			return errors.New(erron.ErrorText())
		}
		return fmt.Errorf("refresh token failed: %s", resp.Msg)
	}
	c.mu.Lock()
	if c.token == nil {
		c.token = &TokenInfo{}
	}
	c.token.AccessToken = resp.AccessToken
	c.token.RefreshToken = resp.RefreshToken
	c.mu.Unlock()
	c.saveTokens()
	return c.RefreshSession()
}

func (c *Client) getTokenInfo() *TokenInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

func (c *Client) signatureHeader(fullURL, method, params string) map[string]string {
	t := c.getTokenInfo()
	if t == nil {
		return nil
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	sessionKey, sessionSecret := t.SessionKey, t.SessionSecret
	if c.IsFamily() {
		// 家庭云必须用独立的 family session 签名，用个人 session 会报 App Not Exist
		sessionKey, sessionSecret = t.FamilySessionKey, t.FamilySessionSecret
		if sessionKey == "" || sessionSecret == "" {
			// 缓存的 token 里没有 family session（旧版登录时未保存），需重新获取 session
			if err := c.RefreshSession(); err == nil {
				t = c.getTokenInfo()
				if t != nil {
					sessionKey, sessionSecret = t.FamilySessionKey, t.FamilySessionSecret
				}
			}
		}
	}
	return map[string]string{
		"Date":         date,
		"SessionKey":   sessionKey,
		"X-Request-ID": fmt.Sprint(time.Now().UnixNano()),
		"Signature":    signatureOfHmac(sessionSecret, sessionKey, method, fullURL, date, params),
	}
}

// request 带签名、会话自动刷新的请求
func (c *Client) request(rawURL, method string, params Params, result interface{}, callback func(*resty.Request)) ([]byte, error) {
	t := c.getTokenInfo()
	if t == nil || t.SessionSecret == "" {
		return nil, errors.New("not logged in")
	}
	req := c.client.R().SetQueryParams(clientSuffix())
	if len(params) > 0 {
		req.SetQueryParams(map[string]string(params))
	}
	// 新版接口不再使用 AES 加密的 params 参数，签名只覆盖 会话/方法/路径/时间
	for k, v := range c.signatureHeader(rawURL, method, "") {
		req.SetHeader(k, v)
	}
	var erron RespErr
	req.SetError(&erron)
	if callback != nil {
		callback(req)
	}
	if result != nil {
		req.SetResult(result)
	}
	res, err := req.Execute(method, rawURL)
	if err != nil {
		return nil, err
	}
	body := res.Body()
	if strings.Contains(string(body), "userSessionBO is null") || strings.Contains(string(body), "InvalidSessionKey") {
		if err := c.RefreshSession(); err != nil {
			return nil, err
		}
		return c.request(rawURL, method, params, result, callback)
	}
	if erron.HasError() {
		return nil, errors.New(erron.ErrorText())
	}
	return body, nil
}

func (c *Client) get(rawURL string, params Params, result interface{}) ([]byte, error) {
	return c.request(rawURL, http.MethodGet, params, result, nil)
}

// getEncrypted 按 OpenList 189pc 的方式请求：参数 AES-ECB 加密成 params 查询串，
// 并把加密串纳入签名。upload.cloud.189.cn 的 CAS 秒传接口要求这种方式，
// 明文 query + 签名会返回 signature check false。
func (c *Client) getEncrypted(rawURL string, params Params, result interface{}) ([]byte, error) {
	t := c.getTokenInfo()
	if t == nil || t.SessionSecret == "" {
		return nil, errors.New("not logged in")
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var plain strings.Builder
	for i, k := range keys {
		if i > 0 {
			plain.WriteByte('&')
		}
		plain.WriteString(k)
		plain.WriteByte('=')
		plain.WriteString(params[k])
	}
	paramsData := aesECBEncrypt(plain.String(), t.SessionSecret[:16])
	if paramsData == "" {
		return nil, errors.New("encrypt params failed")
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	req := c.client.R().SetQueryParams(clientSuffix()).SetQueryParam("params", paramsData)
	req.SetHeader("Date", date)
	req.SetHeader("SessionKey", t.SessionKey)
	req.SetHeader("X-Request-ID", fmt.Sprint(time.Now().UnixNano()))
	req.SetHeader("Signature", signatureOfHmac(t.SessionSecret, t.SessionKey, http.MethodGet, rawURL, date, paramsData))
	var erron RespErr
	req.SetError(&erron)
	if result != nil {
		req.SetResult(result)
	}
	res, err := req.Execute(http.MethodGet, rawURL)
	if err != nil {
		return nil, err
	}
	if erron.HasError() {
		return nil, errors.New(erron.ErrorText())
	}
	return res.Body(), nil
}

func (c *Client) post(rawURL string, params Params, result interface{}) ([]byte, error) {
	return c.request(rawURL, http.MethodPost, params, result, nil)
}

// postForm 以 application/x-www-form-urlencoded 提交
func (c *Client) postForm(rawURL string, form map[string]string, result interface{}) ([]byte, error) {
	return c.request(rawURL, http.MethodPost, nil, result, func(r *resty.Request) {
		r.SetFormData(form)
	})
}

// getRedirectURL 换取最终 session（扫码/密码登录成功后的 redirectUrl）
func (c *Client) getSessionByRedirectURL(redirectURL string) error {
	var token TokenInfo
	var erron RespErr
	_, err := c.client.R().
		SetResult(&token).SetError(&erron).
		SetQueryParams(clientSuffix()).
		SetQueryParams(map[string]string{"returnType": "JSON"}).
		SetQueryParam("redirectURL", redirectURL).
		SetHeader("X-Request-ID", fmt.Sprint(time.Now().UnixNano())).
		Post(APIURL + "/getSessionForPC.action")
	if err != nil {
		return err
	}
	if erron.HasError() {
		return errors.New(erron.ErrorText())
	}
	if token.ResCode != 0 {
		return errors.New(token.ResMessage)
	}
	c.mu.Lock()
	c.token = &token
	c.mu.Unlock()
	c.saveTokens()
	return c.RefreshSession()
}

// ---- 初始化登录参数 ----

func (c *Client) initBaseParams() (*BaseLoginParam, error) {
	jar, _ := cookiejar.New(nil)
	if c.cfg.DeviceID != "" {
		u, _ := url.Parse(AuthURL)
		jar.SetCookies(u, []*http.Cookie{{Name: "DEVICEID", Value: c.cfg.DeviceID, Domain: "e.189.cn", Path: "/"}})
	}
	c.client.SetCookieJar(jar)

	res, err := c.client.R().
		SetQueryParams(map[string]string{
			"appId":      AppID,
			"clientType": ClientType,
			"returnURL":  ReturnURL,
			"timeStamp":  fmt.Sprint(timestamp()),
		}).
		Get(WebURL + "/api/portal/unifyLoginForPC.action")
	if err != nil {
		return nil, err
	}
	finalURL := res.RawResponse.Request.URL
	q := finalURL.Query()
	lt, reqID := q.Get("lt"), q.Get("reqId")
	if lt == "" || reqID == "" {
		return nil, errors.New("login page does not contain lt/reqId; the 189 login page may have changed")
	}
	param := &BaseLoginParam{Lt: lt, ReqId: reqID, Referer: finalURL.String()}

	var appConf struct {
		Result interface{} `json:"result"`
		Msg    string      `json:"msg"`
		Data   struct {
			ParamId string `json:"paramId"`
		} `json:"data"`
	}
	_, err = c.client.R().
		SetHeaders(c.loginHeaders(*param)).
		SetFormData(map[string]string{"version": "2.0", "appKey": AppID}).
		SetResult(&appConf).
		Post(AuthURL + "/api/logbox/oauth2/appConf.do")
	if err != nil {
		return nil, err
	}
	if appConf.Data.ParamId == "" {
		return nil, fmt.Errorf("failed to get paramId: %s", appConf.Msg)
	}
	param.ParamId = appConf.Data.ParamId
	return param, nil
}

func (c *Client) loginHeaders(p BaseLoginParam) map[string]string {
	return map[string]string{
		"REQID":       p.ReqId,
		"lt":          p.Lt,
		"user-finger": c.cfg.UserFinger,
		"Referer":     p.Referer,
	}
}

// QRLogin 扫码登录，onQRCode 回调用于展示二维码内容
func (c *Client) QRLogin(onQRCode func(qrContent string) error, timeout time.Duration) error {
	param, err := c.initBaseParams()
	if err != nil {
		return err
	}
	c.baseParams = param
	var qr qrParam
	// 官方登录页与参考实现都用 GET + query 传 appId，并带 lt/reqId 请求头；
	// 之前用 POST FormData 在部分网络环境下服务端不返回 uuid。
	res, err := c.client.R().
		SetHeaders(c.loginHeaders(*param)).
		SetQueryParam("appId", AppID).
		Get(AuthURL + "/api/logbox/oauth2/getUUID.do")
	if err != nil {
		return err
	}
	// 该接口返回的 Content-Type 不稳定，resty 的 SetResult 可能跳过解析，这里手动 unmarshal
	if err := json.Unmarshal(res.Body(), &qr); err != nil {
		return fmt.Errorf("parse getUUID response: %w (body=%s)", err, res.String())
	}
	if qr.UUID == "" {
		return fmt.Errorf("failed to get QR uuid (result=%d, msg=%s, http=%d, body=%s)", qr.Result, qr.Msg, res.StatusCode(), res.String())
	}
	if onQRCode != nil {
		if err := onQRCode(qr.UUID); err != nil {
			return err
		}
	}

	deadline := time.Now().Add(timeout)
	last := -106
	for {
		state, err := c.checkQRCodeState(param, qr)
		if err != nil {
			return err
		}
		last = state.Status
		switch state.Status {
		case 0:
			c.cfg.LoginType = "qrcode"
			_ = c.cfg.Save()
			return c.getSessionByRedirectURL(state.RedirectURL)
		case -106, -11002: // 等待扫描 / 等待确认
		case -134:
			return errors.New("QR login requires a secondary password check; use password login instead")
		case -11001, -20099:
			return errors.New("QR code expired, please retry")
		default:
			return fmt.Errorf("QR login failed with status %d: %s", state.Status, state.Msg)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("QR login timed out (last status %d)", last)
}

type qrState struct {
	Result      int    `json:"result"`
	Status      int    `json:"status"`
	RedirectURL string `json:"redirectUrl"`
	Msg         string `json:"msg"`
}

// qrParam getUUID.do 返回的二维码参数
type qrParam struct {
	Result     int    `json:"result"`
	Msg        string `json:"msg"`
	UUID       string `json:"uuid"`
	EncryUUID  string `json:"encryuuid"`
	EncodeUUID string `json:"encodeuuid"`
}

func (c *Client) checkQRCodeState(param *BaseLoginParam, qr qrParam) (*qrState, error) {
	now := time.Now()
	var state qrState
	res, err := c.client.R().
		SetHeaders(c.loginHeaders(*param)).
		ForceContentType("application/json;charset=UTF-8").
		SetFormData(map[string]string{
			"appId":       AppID,
			"clientType":  "1",
			"returnUrl":   ReturnURL,
			"paramId":     param.ParamId,
			"uuid":        qr.UUID,
			"encryuuid":   qr.EncryUUID,
			"cb_SaveName": "3",
			"isOauth2":    "false",
			"state":       "",
			"date":        formatDate(now),
			"timeStamp":   fmt.Sprint(now.UTC().UnixNano() / 1e6),
		}).
		Post(AuthURL + "/api/logbox/oauth2/qrcodeLoginState.do")
	if err != nil {
		return nil, err
	}
	// 手动解析，避免 Content-Type 不稳定导致 SetResult 跳过
	if err := json.Unmarshal(res.Body(), &state); err != nil {
		return nil, fmt.Errorf("parse QR state: %w (body=%s)", err, res.String())
	}
	if state.Result == -20099 {
		state.Status = -20099
	}
	if state.Msg == "params is null" || state.Result != 0 && state.Status == 0 {
		return nil, fmt.Errorf("QR state error: %s (result=%d, paramId=%s, body=%s)", state.Msg, state.Result, param.ParamId, res.String())
	}
	return &state, nil
}

// PasswordLogin 账号密码登录
func (c *Client) PasswordLogin(username, password, vcode string) error {
	param, err := c.initBaseParams()
	if err != nil {
		return err
	}
	var enc struct {
		Result int `json:"result"`
		Data   struct {
			Pre    string `json:"pre"`
			PubKey string `json:"pubKey"`
		} `json:"data"`
	}
	_, err = c.client.R().SetResult(&enc).
		SetFormData(map[string]string{"appId": AppID}).
		Post(AuthURL + "/api/logbox/config/encryptConf.do")
	if err != nil {
		return err
	}
	if enc.Result != 0 || enc.Data.PubKey == "" {
		return errors.New("failed to get encryption config")
	}
	pubKey := "-----BEGIN PUBLIC KEY-----\n" + enc.Data.PubKey + "\n-----END PUBLIC KEY-----"
	encUser := enc.Data.Pre + rsaEncrypt(pubKey, username)
	encPass := enc.Data.Pre + rsaEncrypt(pubKey, password)

	var loginResp struct {
		Result int    `json:"result"`
		Msg    string `json:"msg"`
		ToUrl  string `json:"toUrl"`
	}
	_, err = c.client.R().SetResult(&loginResp).
		SetHeaders(c.loginHeaders(*param)).
		SetFormData(map[string]string{
			"version": "v2.0", "apToken": "", "appKey": AppID, "pageKey": "normal",
			"accountType": AccountType, "userName": encUser, "epd": encPass,
			"validateCode": vcode, "returnUrl": ReturnURL, "dynamicCheck": "FALSE",
			"clientType": ClientType, "cb_SaveName": "1", "isOauth2": "false",
			"state": "", "paramId": param.ParamId,
		}).
		Post(AuthURL + "/api/logbox/oauth2/loginSubmit.do")
	if err != nil {
		return err
	}
	if loginResp.Result != 0 {
		return fmt.Errorf("login failed: %s", loginResp.Msg)
	}
	if loginResp.ToUrl == "" {
		return errors.New("login failed: no toUrl")
	}
	c.cfg.LoginType = "password"
	c.cfg.Username = username
	c.cfg.Password = password
	_ = c.cfg.Save()
	return c.getSessionByRedirectURL(loginResp.ToUrl)
}

// ensureLogin 若未登录则根据配置触发登录
func (c *Client) ensureLogin() error {
	if c.IsLoggedIn() {
		return nil
	}
	if c.cfg.AccessToken != "" || c.cfg.RefreshToken != "" {
		if err := c.RefreshSession(); err == nil && c.IsLoggedIn() {
			return nil
		}
		if err := c.RefreshToken(); err == nil && c.IsLoggedIn() {
			return nil
		}
	}
	if c.cfg.Username != "" && c.cfg.Password != "" {
		return c.PasswordLogin(c.cfg.Username, c.cfg.Password, "")
	}
	return errors.New("not logged in: run 'tianyi-mount login' first")
}

// parseSize 兼容服务端返回的字符串/数字
func parseSize(v interface{}) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	}
	return 0
}
