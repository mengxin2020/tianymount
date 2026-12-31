package cloud189

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
	"golang.org/x/time/rate"
)

// Client 天翼云 API 客户端
type Client struct {
	// mu 由 ForSpace 派生的客户端共享：它们共用同一个 *TokenInfo，
	// 若各用一把锁，刷新 token 时会写同一块内存而产生数据竞争。
	mu      *sync.RWMutex
	cfg     *Config
	rootCfg *Config // 指向主客户端配置；派生客户端只回写 token 到它，避免污染空间设置
	token   *TokenInfo
	client  *resty.Client
	stream  *http.Client // 无总超时，但连接/响应头有超时，用于大文件上传/下载

	// 全局限速器（原子替换，设置变更后立即生效；nil 表示不限速）。
	// 指针本体在 New/ForSpace 间共享，保证所有空间上下文（含家庭云中转）
	// 始终使用同一个限速器实例：SetRateLimits 更新后立即全局生效，
	// 各派生上下文不会各自懒加载出独立额度导致限速翻倍或失效。
	dlLimiter *atomic.Pointer[rate.Limiter]
	ulLimiter *atomic.Pointer[rate.Limiter]

	// PathCache 路径→fileId 缓存（带 TTL 与容量上限）
	pathCache map[string]pathCacheEntry
	// DownloadCache fileId→下载直链缓存（FUSE 顺序读/随机 seek 避免每次打 API）
	downloadCache map[string]downloadLink
	// ListCache parentID→目录列表缓存（WebDAV/FUSE 共享，避免重复分页拉取）
	listCache     map[string]listCacheEntry
	cacheMu       sync.RWMutex
	cacheEpoch    uint64 // 与全局 cacheEpoch 对比，惰性失效
	DirCacheEpoch uint64 // FUSE 目录缓存按客户端失效（导出供 fusemount 使用）

	// loginEpoch 防止旧的登录流程在换账号后写回 token
	loginEpoch uint64

	// pending 在途交互式登录状态（短信登录/设备锁二次验证），由 mu 保护
	pending *pendingLoginState

	// loginHTTP 登录链路专用 HTTP 客户端（独立 CookieJar），由 mu 保护。
	// 与共享 client 隔离的原因：登录成功后服务端会话 Cookie 会残留在 jar 里，
	// 下一次登录（即使本地 token 已退出）时统一登录入口会因会话 Cookie
	// 直接走 SSO 短路跳回 returnUrl，不下发 lt/reqId（NAS 实测复现）。
	// 每次登录尝试都新建 jar，等价于浏览器无痕窗口；登录完成后废弃，
	// 不影响共享 client 的 API 会话。
	loginHTTP *resty.Client

	// captchaMu 保护滑块验证码会话，与 mu 分离避免互相阻塞
	captchaMu sync.Mutex
	captcha   captchaState
}

// loginClient 返回当前登录链路客户端（登录流程各步骤共享同一 CookieJar）。
// 派生客户端（ForSpace）不参与登录流程，nil 时回退共享 client 兜底。
func (c *Client) loginClient() *resty.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.loginHTTP == nil {
		return c.client
	}
	return c.loginHTTP
}

// newLoginClient 创建登录链路专用客户端：全新 CookieJar + 与共享 client
// 相同的基础请求头。存在历史 DEVICEID 时写入新 jar（受信设备可跳过设备锁）。
func (c *Client) newLoginClient() *resty.Client {
	jar, _ := cookiejar.New(nil)
	lc := resty.New().
		SetCookieJar(jar).
		SetHeader("User-Agent", UserAgent).
		SetHeader("Accept", "application/json;charset=UTF-8").
		SetHeader("Referer", WebURL).
		SetTimeout(60 * time.Second)
	cfg := c.Config()
	if cfg.DeviceID != "" {
		if u, err := url.Parse(AuthURL); err == nil {
			jar.SetCookies(u, []*http.Cookie{{Name: "DEVICEID", Value: cfg.DeviceID, Domain: "e.189.cn", Path: "/"}})
		}
	}
	c.mu.Lock()
	c.loginHTTP = lc
	c.mu.Unlock()
	return lc
}

// newLoginEpoch 开启一次新的登录流程，返回当前代次
func (c *Client) newLoginEpoch() uint64 {
	c.mu.Lock()
	c.loginEpoch++
	e := c.loginEpoch
	c.mu.Unlock()
	return e
}

func (c *Client) validLoginEpoch(e uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return e == c.loginEpoch
}

func (c *Client) currentLoginEpoch() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.loginEpoch
}

// applyTokenIfEpoch 在**同一把锁内**校验代次并写入 token，
// 消除"校验后、写入前"被新登录抢占的 TOCTOU 窗口。
func (c *Client) applyTokenIfEpoch(e uint64, token TokenInfo) bool {
	c.mu.Lock()
	if c.loginEpoch != e {
		c.mu.Unlock()
		return false
	}
	if c.token == nil {
		c.token = &token
	} else {
		*c.token = token
	}
	c.mu.Unlock()
	c.clearCaches()
	return true
}

// InvalidatePendingLogins 废弃所有在途登录流程，使它们取回 session 后不会写回 token。
// 退出登录/刷新状态时调用，避免旧二维码把账号重新登录回来。
func (c *Client) InvalidatePendingLogins() {
	c.newLoginEpoch()
	c.clearPending()
}

type downloadLink struct {
	url string
	at  time.Time
}

type listCacheEntry struct {
	objects []Object
	at      time.Time
}

type pathCacheEntry struct {
	id string
	at time.Time
}

const (
	listCacheTTL    = 30 * time.Second
	listCacheMax    = 256
	pathCacheTTL    = 5 * time.Minute
	pathCacheMax    = 1024
	maxAuthRetry    = 3 // RefreshSession/RefreshToken 互相重试的最大次数
	maxSessionRetry = 2 // 单个请求遇会话失效时最多刷新重试次数
)

// newStreamClient 为流媒体构造 HTTP 客户端：不设总超时（大文件传输可能持续很久），
// 但限制连接等待与响应头等待，避免网络停滞时永久挂起。
func newStreamClient(jar http.CookieJar) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	transport.IdleConnTimeout = 90 * time.Second
	return &http.Client{Transport: transport, Jar: jar} // 无总超时：大文件传输不受时长限制
}

type BaseLoginParam struct {
	Lt         string
	ReqId      string
	Referer    string
	ParamId    string
	MailSuffix string // appConf 下发的邮箱后缀，loginSubmit 表单需要
}

func New(cfg *Config) (*Client, error) {
	if cfg == nil {
		var err error
		cfg, err = LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("加载配置失败: %w", err)
		}
		if cfg == nil {
			return nil, errors.New("配置为空")
		}
	}
	if cfg.UserFinger == "" {
		cfg.UserFinger = fmt.Sprint(time.Now().UnixNano() % 10000000000)
		// 首次保存设备指纹时不能把命令行明文密码落盘：登录失败路径不会清理它。
		pendingPassword := cfg.Password
		cfg.Password = ""
		err := cfg.Save()
		cfg.Password = pendingPassword
		if err != nil {
			fmt.Fprintln(os.Stderr, "[cloud189] 保存设备指纹失败:", err)
		}
	}
	jar, _ := cookiejar.New(nil)
	restyClient := resty.New().
		SetCookieJar(jar).
		SetHeader("User-Agent", UserAgent).
		SetHeader("Accept", "application/json;charset=UTF-8").
		SetHeader("Referer", WebURL).
		SetTimeout(60 * time.Second)

	c := &Client{
		mu:            &sync.RWMutex{},
		cfg:           cfg,
		rootCfg:       cfg,
		client:        restyClient,
		stream:        newStreamClient(jar),
		dlLimiter:     new(atomic.Pointer[rate.Limiter]),
		ulLimiter:     new(atomic.Pointer[rate.Limiter]),
		pathCache:     make(map[string]pathCacheEntry),
		downloadCache: make(map[string]downloadLink),
		listCache:     make(map[string]listCacheEntry),
	}
	// 按启动配置急切初始化限速器（nil=不限速），之后仅由 SetRateLimits 原子替换；
	// 不做懒加载，避免"指针为 nil"与"已清除限速"两种状态无法区分。
	c.dlLimiter.Store(newSpeedLimiter(mustParseSpeed(cfg.RateLimitDownload)))
	c.ulLimiter.Store(newSpeedLimiter(mustParseSpeed(cfg.RateLimitUpload)))
	// 必须在任何可能提前 return 的 token 刷新之前注册，
	// 否则缓存统一失效会漏掉该客户端。
	if cfg.AccessToken != "" {
		c.token = &TokenInfo{AccessToken: cfg.AccessToken, RefreshToken: cfg.RefreshToken}
		if err := c.RefreshSession(); err != nil {
			// token 无效时尝试 refreshToken
			if e := c.RefreshToken(); e != nil {
				return c, nil // 返回客户端，由调用方触发登录
			}
		}
	} else if cfg.RefreshToken != "" {
		if err := c.RefreshToken(); err != nil {
			fmt.Fprintln(os.Stderr, "[cloud189] 刷新 token 失败，请重新登录:", err)
		}
	}
	return c, nil
}

// Config 返回配置的快照，避免调用方无锁读写内部配置。
func (c *Client) Config() Config {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return *c.cfg
}

// familyID 安全读取当前家庭云 ID
func (c *Client) familyID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyID
}

// ForSpace 派生一个指定云空间的客户端上下文。
// 共享 token/HTTP 客户端与登录态（token 指针共享，刷新对两个上下文同时生效），
// 但使用独立的 cfg 与缓存，使个人云与家庭云可以同时浏览、互不污染。
func (c *Client) ForSpace(space, familyID string) *Client {
	cc := &Client{
		mu:            c.mu, // 与主客户端共享锁，保护共享的 token 对象
		client:        c.client,
		stream:        c.stream,
		pathCache:     make(map[string]pathCacheEntry),
		downloadCache: make(map[string]downloadLink),
		listCache:     make(map[string]listCacheEntry),
	}
	// 复制配置，避免 SetSpace 写回主配置；只调整云空间字段
	c.mu.RLock()
	cfg := *c.cfg
	c.mu.RUnlock()
	cfg.CloudSpace = space
	cfg.FamilyID = familyID
	// 家庭云与个人云文件树不同，个人云的根目录（如 nas）不适用于家庭云
	if strings.EqualFold(space, "family") {
		cfg.FileRootPath = ""
	}
	cc.cfg = &cfg
	cc.rootCfg = c.rootCfg // token 只回写到主配置，避免家庭云副本覆盖全局空间/根目录设置
	// 限速器全局共享：派生上下文直接复用主客户端的指针，
	// SetRateLimits 更新后所有空间（含家庭云中转上传）立即生效
	cc.dlLimiter = c.dlLimiter
	cc.ulLimiter = c.ulLimiter
	// 首次登录前派生时主客户端 token 可能为 nil。先创建一个空的共享对象，
	// 这样登录 applyToken 原地写入后所有已派生客户端立即可见。
	c.mu.Lock()
	if c.token == nil {
		c.token = &TokenInfo{}
	}
	cc.token = c.token // 共享 token 指针：任一方刷新 session，另一方立即生效
	c.mu.Unlock()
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
	p["familyId"] = c.familyID()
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
	t := c.tokenSnapshot()
	if t.AccessToken == "" && t.SessionKey == "" {
		return nil, errors.New("not logged in")
	}
	sk, ss := t.FamilySessionKey, t.FamilySessionSecret
	if sk == "" || ss == "" {
		if err := c.RefreshSession(); err != nil {
			return nil, err
		}
		t = c.tokenSnapshot()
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

// updateConfig 在写锁内修改配置并拍下快照，然后在锁外原子写盘。
// Config 全是值字段，浅拷贝即完整快照；磁盘 IO 不持锁，
// 写盘慢时不会阻塞所有并发 API 调用（token 刷新等高频路径不受影响）。
// 注意 rootCfg：若设置方法只应作用于主配置，调用方自行判断（当前 Set* 仅在主客户端使用）。
func (c *Client) updateConfig(mutate func(cfg *Config)) error {
	c.mu.Lock()
	mutate(c.cfg)
	snapshot := *c.cfg
	c.mu.Unlock()
	return snapshot.Save()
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
	err := c.updateConfig(func(cfg *Config) {
		cfg.CloudSpace = space
		cfg.FamilyID = familyID
	})
	// 切换空间后清掉全部缓存，避免混入另一个空间的数据
	c.clearCaches()
	return err
}

func (c *Client) clearCaches() {
	c.cacheMu.Lock()
	c.pathCache = make(map[string]pathCacheEntry)
	c.downloadCache = make(map[string]downloadLink)
	c.listCache = make(map[string]listCacheEntry)
	c.cacheMu.Unlock()
}

// InvalidateCaches 供管理端在写操作后清理主客户端缓存。
// 管理端的派生客户端各有独立缓存，只清派生实例会留下主 WebDAV/FUSE 上下文的旧数据。
func (c *Client) InvalidateCaches() { c.clearCaches() }

// cacheEpoch 全局缓存代次：管理端写操作只递增它，不做客户端注册表。
// 每个 Client 在使用缓存前对比代次，发现落后则惰性清空——
// 避免 map[*Client] 强引用导致的永久泄漏，也不需要 weak/finalizer。
var cacheEpoch uint64

// InvalidateAllClients 递增全局缓存代次，所有客户端下次访问缓存时自动失效。
func InvalidateAllClients() { atomic.AddUint64(&cacheEpoch, 1) }

// ensureCacheFresh 惰性清理由全局代次触发的缓存失效
func (c *Client) ensureCacheFresh() {
	want := atomic.LoadUint64(&cacheEpoch)
	if atomic.LoadUint64(&c.cacheEpoch) == want {
		return
	}
	c.cacheMu.Lock()
	if atomic.LoadUint64(&c.cacheEpoch) != want {
		c.pathCache = make(map[string]pathCacheEntry)
		c.downloadCache = make(map[string]downloadLink)
		c.listCache = make(map[string]listCacheEntry)
		atomic.StoreUint64(&c.cacheEpoch, want)
	}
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

// Logout 清除本地登录态（不影响云端其他设备）
func (c *Client) Logout() error {
	// 先递增代次：在途的 refresh / 扫码响应发现代次变化后丢弃结果，
	// 避免退出后旧 token 被重新写入。
	c.newLoginEpoch()
	c.mu.Lock()
	if c.token != nil {
		*c.token = TokenInfo{}
	} else {
		c.token = nil
	}
	c.cfg.AccessToken, c.cfg.RefreshToken = "", ""
	snapshot := *c.cfg
	c.mu.Unlock()
	err := snapshot.Save()
	c.clearCaches()
	return err
}

// SetWebDAVCredentials 更新 WebDAV 访问凭据。
// 用户名非空而密码为空会让“已启用认证”形同虚设，直接拒绝。
func (c *Client) SetWebDAVCredentials(user, pass string) error {
	if user != "" && pass == "" {
		return errors.New("启用 WebDAV 认证时密码不能为空；如需关闭认证请清空用户名")
	}
	return c.updateConfig(func(cfg *Config) {
		cfg.WebDAVUser, cfg.WebDAVPass = user, pass
	})
}

// WebDAVCredentials 读取当前 WebDAV 访问凭据
func (c *Client) WebDAVCredentials() (user, pass string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.WebDAVUser, c.cfg.WebDAVPass
}

// SetAdminPassword 设置管理页面访问密码。管理端不允许空密码；
// 启动时若配置为空会自动生成随机初始密码并写入配置。
func (c *Client) SetAdminPassword(pass string) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.AdminPass = pass
	})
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
	return c.updateConfig(func(cfg *Config) {
		cfg.WebDAVDisabled = !enabled
	})
}

// FamilyEnabled 当前是否启用家庭云
func (c *Client) FamilyEnabled() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyEnabled
}

// SetFamilyID 设置管理端默认浏览的家庭 ID，不改变主客户端的全局空间。
// 主客户端始终是个人云上下文（WebDAV/FUSE 的个人云根依赖这一点）；
// 家庭云通过 ForSpace("family", fid) 派生独立客户端访问。
func (c *Client) SetFamilyID(fid string) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.FamilyID = fid
	})
}

// SetFamilyEnabled 启用/关闭家庭云。关闭时同时回到个人云上下文。
func (c *Client) SetFamilyEnabled(enabled bool) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.FamilyEnabled = enabled
		if !enabled {
			cfg.CloudSpace = ""
		}
	})
}

// FamilyTransfer 上传中转开关（原始配置值；需家庭云启用后才实际生效）
func (c *Client) FamilyTransfer() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyTransfer
}

// SetFamilyTransfer 保存上传中转开关
func (c *Client) SetFamilyTransfer(enabled bool) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.FamilyTransfer = enabled
	})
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
	return c.updateConfig(func(cfg *Config) {
		cfg.FileRootPath, cfg.FileRootReadOnly = fileRoot, readOnly
	})
}

// FuseSettings 读取 FUSE 挂载配置
func (c *Client) FuseSettings() (mountPoint string, allowOther, auto bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FuseMountPoint, c.cfg.FuseAllowOther, c.cfg.FuseAuto
}

// SetFuseSettings 保存 FUSE 挂载配置
func (c *Client) SetFuseSettings(mountPoint string, allowOther, auto bool) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.FuseMountPoint, cfg.FuseAllowOther, cfg.FuseAuto = mountPoint, allowOther, auto
	})
}

// FamilyFuseSettings 家庭云独立挂载配置
func (c *Client) FamilyFuseSettings() (mountPoint string, allowOther, auto bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.FamilyFuseMountPoint, c.cfg.FamilyFuseAllowOther, c.cfg.FamilyFuseAuto
}

func (c *Client) SetFamilyFuseSettings(mountPoint string, allowOther, auto bool) error {
	return c.updateConfig(func(cfg *Config) {
		cfg.FamilyFuseMountPoint, cfg.FamilyFuseAllowOther, cfg.FamilyFuseAuto = mountPoint, allowOther, auto
	})
}

// applyToken 原地更新 token，保持 ForSpace 派生客户端共享的指针不变。
func (c *Client) applyToken(token TokenInfo) {
	c.mu.Lock()
	if c.token == nil {
		c.token = &token
	} else {
		*c.token = token
	}
	c.mu.Unlock()
	// 账号切换后旧的路径/列表/直链缓存全部失效
	c.clearCaches()
}

func (c *Client) saveTokens() {
	c.mu.Lock()
	// 只回写 token 到主配置：ForSpace 派生客户端的 cfg 是空间快照
	// （CloudSpace=family、FileRootPath=""），整份落盘会覆盖用户的空间/根目录设置。
	cfg := c.rootCfg
	if cfg == nil {
		cfg = c.cfg
	}
	if c.token != nil {
		cfg.AccessToken = c.token.AccessToken
		cfg.RefreshToken = c.token.RefreshToken
		if c.cfg != cfg {
			c.cfg.AccessToken = cfg.AccessToken
			c.cfg.RefreshToken = cfg.RefreshToken
		}
	}
	// 拍快照后锁外写盘，磁盘 IO 不阻塞并发 API 调用
	snapshot := *cfg
	c.mu.Unlock()
	_ = snapshot.Save()
}

// RefreshSession 用 accessToken 换取 sessionKey/sessionSecret
func (c *Client) RefreshSession() error { return c.refreshSession(0) }

// refreshSession depth 限制 RefreshSession/RefreshToken 互相重试的次数，
// 避免服务端持续返回无效 token 时无限递归导致栈溢出。
func (c *Client) refreshSession(depth int) error {
	t := c.tokenSnapshot()
	at := t.AccessToken
	if at == "" {
		return errors.New("no access token")
	}
	// 捕获发起时的代次与 accessToken：网络请求期间若退出/换账号，
	// 响应回来后不得把旧账号身份写回共享 token。
	epoch := c.currentLoginEpoch()
	issuedAt := at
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
			if depth >= maxAuthRetry {
				return errors.New("刷新 token 重试次数超限")
			}
			return c.refreshToken(depth + 1)
		}
		return errors.New(erron.ErrorText())
	}
	if resp.ResCode != 0 {
		return errors.New(resp.ResMessage)
	}
	// 函数开头已保证 token 非空（否则 at=="" 提前返回）；原地更新以维持
	// ForSpace 派生客户端共享的指针。校验代次与 token 身份，避免把旧账号写回。
	c.mu.Lock()
	if c.loginEpoch != epoch || c.token == nil || c.token.AccessToken != issuedAt {
		c.mu.Unlock()
		return errors.New("登录态已变化，丢弃过期的 session 刷新结果")
	}
	c.token.SessionKey = resp.SessionKey
	c.token.SessionSecret = resp.SessionSecret
	c.token.FamilySessionKey = resp.FamilySessionKey
	c.token.FamilySessionSecret = resp.FamilySessionSecret
	c.token.UserID = resp.UserID
	c.token.LoginName = resp.LoginName
	c.token.NickName = resp.NickName
	c.mu.Unlock()
	return nil
}

// RefreshToken 用 refreshToken 换取新的 accessToken
func (c *Client) RefreshToken() error { return c.refreshToken(0) }

func (c *Client) refreshToken(depth int) error {
	snapshot := c.tokenSnapshot()
	rt := snapshot.RefreshToken
	if rt == "" {
		rt = c.Config().RefreshToken
	}
	if rt == "" {
		return errors.New("no refresh token")
	}
	epoch := c.currentLoginEpoch()
	issuedRT := snapshot.RefreshToken
	if issuedRT == "" {
		// 快照为空、实际回退使用配置中的 refreshToken 发起刷新时，
		// 用实际参与请求的值参与代次校验，避免空串导致刷新结果被无条件误判丢弃。
		issuedRT = rt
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
	// token 中 refreshToken 为空说明尚无可靠的基线值，此时只依赖代次校验，
	// 避免与回退取自配置的 issuedRT 比较造成误判。
	if c.loginEpoch != epoch || (c.token != nil && c.token.RefreshToken != "" && c.token.RefreshToken != issuedRT) {
		c.mu.Unlock()
		return errors.New("登录态已变化，丢弃过期的 token 刷新结果")
	}
	if c.token == nil {
		c.token = &TokenInfo{}
	}
	c.token.AccessToken = resp.AccessToken
	// 服务端可能不下发新的 refreshToken；此时保留原值，避免把有效 token 置空后无法再刷新
	if resp.RefreshToken != "" {
		c.token.RefreshToken = resp.RefreshToken
	}
	c.mu.Unlock()
	c.saveTokens()
	if depth >= maxAuthRetry {
		return errors.New("刷新 session 重试次数超限")
	}
	return c.refreshSession(depth + 1)
}

// tokenSnapshot 在锁内复制 token，调用方读写副本不会产生数据竞争。
func (c *Client) tokenSnapshot() TokenInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.token == nil {
		return TokenInfo{}
	}
	return *c.token
}

// getTokenInfo 保留给已有调用方；返回快照指针而非内部指针。
func (c *Client) getTokenInfo() *TokenInfo {
	t := c.tokenSnapshot()
	return &t
}

func (c *Client) signatureHeader(fullURL, method, params string) map[string]string {
	t := c.tokenSnapshot()
	if t.AccessToken == "" && t.SessionKey == "" {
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
				t = c.tokenSnapshot()
				sessionKey, sessionSecret = t.FamilySessionKey, t.FamilySessionSecret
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
	return c.requestWithRetry(rawURL, method, params, result, callback, 0)
}

// requestWithRetry 限制会话失效后的刷新重试次数，避免无界递归。
func (c *Client) requestWithRetry(rawURL, method string, params Params, result interface{}, callback func(*resty.Request), retries int) ([]byte, error) {
	t := c.tokenSnapshot()
	hasSession := t.SessionSecret != "" || t.FamilySessionSecret != ""
	if !hasSession {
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
		// 重试前清零结果对象：首次响应可能在报错前已部分反序列化，
		// json.Unmarshal 不会清除旧字段，重试成功时会残留脏数据。
		if retries > 0 {
			zeroResult(result)
		}
		req.SetResult(result)
	}
	res, err := req.Execute(method, rawURL)
	if err != nil {
		return nil, err
	}
	body := res.Body()
	if strings.Contains(string(body), "userSessionBO is null") || strings.Contains(string(body), "InvalidSessionKey") {
		if retries >= maxSessionRetry {
			return nil, errors.New("会话刷新重试次数超限")
		}
		if err := c.RefreshSession(); err != nil {
			return nil, err
		}
		return c.requestWithRetry(rawURL, method, params, result, callback, retries+1)
	}
	if erron.HasError() {
		return nil, errors.New(erron.ErrorText())
	}
	return body, nil
}

func (c *Client) get(rawURL string, params Params, result interface{}) ([]byte, error) {
	return c.request(rawURL, http.MethodGet, params, result, nil)
}

// zeroResult 在会话重试前清零结果对象，避免首次响应部分反序列化后残留脏字段
func zeroResult(result interface{}) {
	if result == nil {
		return
	}
	v := reflect.ValueOf(result)
	if v.Kind() == reflect.Ptr && !v.IsNil() {
		v.Elem().Set(reflect.Zero(v.Elem().Type()))
	}
}

// getEncrypted 按 OpenList 189pc 的方式请求：参数 AES-ECB 加密成 params 查询串，
// 并把加密串纳入签名。upload.cloud.189.cn 的 CAS 秒传接口要求这种方式。
func (c *Client) getEncrypted(rawURL string, params Params, result interface{}) ([]byte, error) {
	return c.getEncryptedWithRetry(rawURL, params, result, 0)
}

func (c *Client) getEncryptedWithRetry(rawURL string, params Params, result interface{}, retries int) ([]byte, error) {
	t := c.tokenSnapshot()
	if t.SessionSecret == "" {
		return nil, errors.New("not logged in")
	}
	if len(t.SessionSecret) < 16 {
		return nil, errors.New("session secret 长度不足，请重新登录")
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
	body := res.Body()
	if strings.Contains(string(body), "InvalidSessionKey") || strings.Contains(string(body), "userSessionBO is null") {
		if retries >= 1 {
			return nil, errors.New("会话刷新重试次数超限")
		}
		if err := c.RefreshSession(); err != nil {
			return nil, err
		}
		zeroResult(result)
		return c.getEncryptedWithRetry(rawURL, params, result, retries+1)
	}
	if erron.HasError() {
		return nil, errors.New(erron.ErrorText())
	}
	return body, nil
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
// epoch 用于确保响应返回时登录流程仍是最新的一次，避免旧扫码覆盖新账号。
func (c *Client) getSessionByRedirectURL(redirectURL string, epoch uint64) error {
	var token TokenInfo
	var erron RespErr
	_, err := c.loginClient().R().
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
	if !c.applyTokenIfEpoch(epoch, token) {
		return errors.New("登录已被其他方式取代，忽略旧的登录结果")
	}
	c.saveTokens()
	return c.RefreshSession()
}

// ---- 初始化登录参数 ----

// 登录页 HTML 中内嵌的 lt/reqId（部分网络环境下 302 链会停在无参数的中间页，
// 此时只能从页面内容提取；alist 驱动即采用此方式）
var (
	ltHTMLRE    = regexp.MustCompile(`lt\s*=\s*"([A-Za-z0-9_\-]+)"`)
	reqIDHTMLRE = regexp.MustCompile(`reqId\s*=\s*"([A-Za-z0-9_\-]+)"`)
)

// extractLoginParams 依次从最终 URL query 与响应 HTML 中提取 lt/reqId
func extractLoginParams(finalURL *url.URL, body []byte) (lt, reqID string) {
	q := finalURL.Query()
	lt, reqID = q.Get("lt"), q.Get("reqId")
	if lt == "" {
		if m := ltHTMLRE.FindSubmatch(body); m != nil {
			lt = string(m[1])
		}
	}
	if reqID == "" {
		if m := reqIDHTMLRE.FindSubmatch(body); m != nil {
			reqID = string(m[1])
		}
	}
	return lt, reqID
}

// initBaseParams 初始化登录会话参数（lt/reqId/paramId）。
// 统一登录入口在个别网络环境/风控状态下可能落在无参数中间页，
// 先走主入口，失败自动换备用入口重试一次。
func (c *Client) initBaseParams() (*BaseLoginParam, error) {
	param, err := c.initBaseParamsEntry(WebURL + "/api/portal/unifyLoginForPC.action")
	if err == nil {
		return param, nil
	}
	// 备用入口：loginUrl.action（旧版网页登录链路，重定向后同样携带 lt/reqId）
	retryURL := WebURL + "/api/portal/loginUrl.action?redirectURL=" + url.QueryEscape(ReturnURL)
	param, retryErr := c.initBaseParamsEntry(retryURL)
	if retryErr == nil {
		return param, nil
	}
	return nil, fmt.Errorf("初始化登录会话失败: %v；备用入口重试仍失败: %v", err, retryErr)
}

// initBaseParamsEntry 打开登录入口并完成 appConf 拉取。
// 每次登录尝试都新建独立的登录 CookieJar（见 loginHTTP 注释），
// 本入口及其后的全部登录请求都使用该隔离容器。
func (c *Client) initBaseParamsEntry(entry string) (*BaseLoginParam, error) {
	lc := c.newLoginClient()
	res, err := lc.R().
		SetQueryParams(map[string]string{
			"appId":      AppID,
			"clientType": ClientType,
			"returnURL":  ReturnURL,
			"timeStamp":  fmt.Sprint(timestamp()),
		}).
		Get(entry)
	if err != nil {
		return nil, err
	}
	finalURL := res.RawResponse.Request.URL
	lt, reqID := extractLoginParams(finalURL, res.Body())
	if lt == "" || reqID == "" {
		// 错误信息带上最终落地页与响应片段，便于在 NAS 上远端定位
		// （风控页/已登录短路/入口变更三种情况的落地页特征完全不同）。
		return nil, fmt.Errorf("login page does not contain lt/reqId (final=%s, body=%s)",
			oneLineBody([]byte(finalURL.String())), oneLineBody(res.Body()))
	}
	param := &BaseLoginParam{Lt: lt, ReqId: reqID, Referer: finalURL.String()}

	var appConf struct {
		Result interface{} `json:"result"`
		Msg    string      `json:"msg"`
		Data   struct {
			ParamId    string `json:"paramId"`
			MailSuffix string `json:"mailSuffix"`
		} `json:"data"`
	}
	_, err = lc.R().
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
	param.MailSuffix = appConf.Data.MailSuffix
	return param, nil
}

func (c *Client) loginHeaders(p BaseLoginParam) map[string]string {
	return map[string]string{
		"REQID":       p.ReqId,
		"lt":          p.Lt,
		"user-finger": c.Config().UserFinger,
		"Referer":     p.Referer,
	}
}

// QRLogin 扫码登录，onQRCode 回调用于展示二维码内容
func (c *Client) QRLogin(onQRCode func(qrContent string) error, timeout time.Duration) error {
	return c.QRLoginWithContext(context.Background(), onQRCode, timeout)
}

// QRLoginWithContext 支持取消的扫码登录。
// 管理端在改用密码/Token 登录或退出时会取消仍在轮询的二维码流程，
// 避免旧二维码被扫描后覆盖新账号。
func (c *Client) QRLoginWithContext(ctx context.Context, onQRCode func(qrContent string) error, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	epoch := c.newLoginEpoch()
	param, err := c.initBaseParams()
	if err != nil {
		return err
	}
	var qr qrParam
	// 官方登录页与参考实现都用 GET + query 传 appId，并带 lt/reqId 请求头；
	// 之前用 POST FormData 在部分网络环境下服务端不返回 uuid。
	res, err := c.loginClient().R().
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
		if err := ctx.Err(); err != nil {
			return err
		}
		state, err := c.checkQRCodeState(param, qr)
		if err != nil {
			return err
		}
		last = state.Status
		switch state.Status {
		case 0:
			if err := ctx.Err(); err != nil {
				return err
			}
			c.mu.Lock()
			c.cfg.LoginType = "qrcode"
			_ = c.cfg.Save()
			c.mu.Unlock()
			return c.getSessionByRedirectURL(state.RedirectURL, epoch)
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
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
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
	res, err := c.loginClient().R().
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

// PasswordLogin 账号密码登录。
// 触发设备锁时返回 *DeviceLockError，先完成短信/密码二次验证（DeviceLock* 系列）；
// 需要图形验证码时返回 ErrCaptchaRequired，先完成 CaptchaChallenge/CaptchaVerify 再重试。
func (c *Client) PasswordLogin(username, password, vcode string) error {
	username = strings.TrimSpace(username)
	epoch := c.newLoginEpoch()
	param, err := c.initBaseParams()
	if err != nil {
		return err
	}
	pre, pubKey, err := c.fetchEncryptConf()
	if err != nil {
		return err
	}
	p := &pendingLoginState{epoch: epoch, param: param, pre: pre, pubKey: pubKey, lockUsername: username}
	c.setPending(p)

	resp, err := c.loginSubmitPassword(p,
		encryptLoginField(pre, pubKey, username),
		encryptLoginField(pre, pubKey, password), vcode)
	if err != nil {
		return err
	}
	if err := c.handleLoginResult(p, resp, username, "login failed"); err != nil {
		return err
	}
	// 密码只用于换取 token，不持久化；token 失效后提示用户重新登录。
	c.mu.Lock()
	c.cfg.Username = ""
	c.cfg.Password = ""
	c.mu.Unlock()
	return c.finishLogin(epoch, resp.ToUrl, "password")
}

// ensureLogin 若未登录则根据配置触发登录
func (c *Client) ensureLogin() error {
	if c.IsLoggedIn() {
		return nil
	}
	cfg := c.Config()
	if cfg.AccessToken != "" || cfg.RefreshToken != "" {
		if err := c.RefreshSession(); err == nil && c.IsLoggedIn() {
			return nil
		}
		if err := c.RefreshToken(); err == nil && c.IsLoggedIn() {
			return nil
		}
	}
	if cfg.Username != "" && cfg.Password != "" {
		return c.PasswordLogin(cfg.Username, cfg.Password, "")
	}
	return errors.New("not logged in: run 'tianyi-mount login' first")
}
