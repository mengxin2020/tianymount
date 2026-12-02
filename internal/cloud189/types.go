package cloud189

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	AppID       = "9317140619"
	ClientType  = "10020"
	Version     = "7.2.4.0"
	AccountType = "02"

	WebURL    = "https://cloud.189.cn"
	AuthURL   = "https://open.e.189.cn"
	APIURL    = "https://api.cloud.189.cn"
	UploadURL = "https://upload.cloud.189.cn"

	ReturnURL = "https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html"
	PC        = "TELEPC"
	ChannelID = "web_cloud.189.cn"

	RootFolderID = "-11"
	UserAgent    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
)

// Config 持久化到 disk 的配置
type Config struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	UserFinger   string `json:"user_finger"`
	DeviceID     string `json:"device_id"`
	// 登录方式 qrcode/password
	LoginType string `json:"login_type,omitempty"`
	Username  string `json:"username,omitempty"`
	Password  string `json:"password,omitempty"`

	// WebDAV 服务凭据（可在网页端修改，用户名留空表示不校验）
	WebDAVUser string `json:"webdav_user,omitempty"`
	WebDAVPass string `json:"webdav_pass,omitempty"`
	// AdminPass 管理页面访问密码（留空表示不校验）
	AdminPass string `json:"admin_pass,omitempty"`

	// WebDAV 服务开关（默认启用；true 表示关闭）
	WebDAVDisabled bool `json:"webdav_disabled,omitempty"`

	// 统一根目录及只读保护
	FileRootPath     string `json:"file_root_path,omitempty"`
	FileRootReadOnly bool   `json:"file_root_read_only,omitempty"`

	// 云空间："" 或 "personal" = 个人云；"family" = 家庭云
	CloudSpace string `json:"cloud_space,omitempty"`
	// FamilyEnabled 是否启用家庭云。关闭时隐藏家庭云文件、挂载与 WebDAV 目录。
	FamilyEnabled bool `json:"family_enabled,omitempty"`
	// 家庭云 ID（家庭云模式下必填，可从 getFamilyList.action 获取）
	FamilyID string `json:"family_id,omitempty"`

	// FUSE 挂载配置（网页端管理）
	FuseMountPoint string `json:"fuse_mount_point,omitempty"`
	FuseAllowOther bool   `json:"fuse_allow_other,omitempty"`
	FuseAuto       bool   `json:"fuse_auto,omitempty"`

	// 家庭云独立的 FUSE 挂载配置
	FamilyFuseMountPoint string `json:"family_fuse_mount_point,omitempty"`
	FamilyFuseAllowOther bool   `json:"family_fuse_allow_other,omitempty"`
}

// 配置文件写入锁。放在包级别而不是 Config 内，避免 ForSpace 复制配置时复制 mutex。
var configSaveMu sync.Mutex

func ConfigPath() string {
	if p := os.Getenv("TIANYI_CONFIG"); p != "" {
		return p
	}
	// 兼容 cloudmount 时期的环境变量
	if p := os.Getenv("CLOUDMOUNT_CONFIG"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "tianyi-mount.json"
	}
	return filepath.Join(home, ".tianyi-mount.json")
}

// legacyConfigPaths 旧版本（cloudmount）的配置文件位置
func legacyConfigPaths() []string {
	out := make([]string, 0, 2)
	if v := os.Getenv("TRIM_PKGVAR"); v != "" {
		out = append(out, filepath.Join(filepath.Dir(v), "tianymount", "tianyi-mount.json"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".cloudmount.json"))
	}
	return out
}

func LoadConfig() (*Config, error) {
	p := ConfigPath()
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			// 首次以新名字启动时，沿用旧版本配置（登录 token、挂载点等）
			for _, legacy := range legacyConfigPaths() {
				if legacy == p {
					continue
				}
				if old, lerr := os.ReadFile(legacy); lerr == nil {
					var c Config
					if json.Unmarshal(old, &c) == nil {
						_ = os.WriteFile(p, old, 0600)
						stripPlainPassword(&c)
						return &c, nil
					}
				}
			}
			return &Config{}, nil
		}
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", p, err)
	}
	stripPlainPassword(&c)
	return &c, nil
}

// stripPlainPassword 清除历史版本明文保存的账号密码。
// 密码只用于换取 token，换取完成后不需要继续落盘。
func stripPlainPassword(c *Config) {
	if c.Username == "" && c.Password == "" {
		return
	}
	c.Username = ""
	c.Password = ""
	_ = c.Save()
}

func (c *Config) Save() error {
	configSaveMu.Lock()
	defer configSaveMu.Unlock()
	p := ConfigPath()
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	// 原子写入，避免进程异常退出时配置文件被截断
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("save config %s: %w", p, err)
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("save config %s: %w", p, err)
	}
	return nil
}

// TokenInfo 会话信息
type TokenInfo struct {
	ResCode             int    `json:"res_code"`
	ResMessage          string `json:"res_message"`
	AccessToken         string `json:"accessToken"`
	RefreshToken        string `json:"refreshToken"`
	SessionKey          string `json:"sessionKey"`
	SessionSecret       string `json:"sessionSecret"`
	FamilySessionKey    string `json:"familySessionKey"`
	FamilySessionSecret string `json:"familySessionSecret"`
	UserID              string `json:"userId"`
	LoginName           string `json:"loginName"`
	NickName            string `json:"nickName"`
	KeepAlive           int    `json:"keepAlive"`
}

type RespErr struct {
	ResCode    string `json:"res_code"`
	ResMessage string `json:"res_message"`
	ErrorCode  string `json:"errorCode"`
	ErrorMsg   string `json:"errorMsg"`
	Code       string `json:"code"`
	Msg        string `json:"msg"`
	Message    string `json:"message"`
	Error      string `json:"error"`
}

func (e *RespErr) HasError() bool {
	return e.ResCode != "" || e.ErrorCode != "" || e.Code != "" || e.Error != ""
}

func (e *RespErr) ErrorText() string {
	for _, s := range []string{e.ResMessage, e.ErrorMsg, e.Msg, e.Message, e.Error, e.ResCode, e.ErrorCode, e.Code} {
		if s != "" {
			return s
		}
	}
	return "unknown error"
}

// Params query 参数
type Params map[string]string

func (p Params) Encode() string {
	values := url.Values{}
	for k, v := range p {
		values.Set(k, v)
	}
	return values.Encode()
}

func (p Params) Set(k, v string) { p[k] = v }

// ---- 文件模型 ----

type File struct {
	ID          string `json:"fileId"`
	Name        string `json:"fileName"`
	Size        int64  `json:"fileSize"`
	ParentID    string `json:"parentFolderId"`
	CreateTime  string `json:"createTime"`
	ModifyTime  string `json:"lastOpTime"`
	MD5         string `json:"md5"`
	DownloadURL string `json:"fileDownloadUrl"`
}

func (f *File) GetID() string         { return f.ID }
func (f *File) GetName() string       { return f.Name }
func (f *File) GetSize() int64        { return f.Size }
func (f *File) IsDir() bool           { return false }
func (f *File) GetModifyTime() string { return f.ModifyTime }

type Folder struct {
	ID         string `json:"folderId"`
	Name       string `json:"folderName"`
	ParentID   string `json:"parentFolderId"`
	CreateTime string `json:"createTime"`
	ModifyTime string `json:"lastOpTime"`
}

func (f *Folder) GetID() string         { return f.ID }
func (f *Folder) GetName() string       { return f.Name }
func (f *Folder) GetSize() int64        { return 0 }
func (f *Folder) IsDir() bool           { return true }
func (f *Folder) GetModifyTime() string { return f.ModifyTime }

// ---- 新版 listFiles.action 返回模型（字段名与旧接口不同）----

type newListResp struct {
	ResCode    int    `json:"res_code"`
	ResMessage string `json:"res_message"`
	FileListAO struct {
		Count      int64       `json:"count"`
		FileList   []newFile   `json:"fileList"`
		FolderList []newFolder `json:"folderList"`
	} `json:"fileListAO"`
}

// FlexString 兼容接口返回数字或字符串类型的 ID
type FlexString string

func (s *FlexString) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	if b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = FlexString(v)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*s = FlexString(n.String())
	return nil
}

func (s FlexString) String() string { return string(s) }

type newFile struct {
	ID         FlexString `json:"id"`
	Name       string     `json:"name"`
	Size       int64      `json:"size"`
	MD5        string     `json:"md5"`
	ParentID   FlexString `json:"parentId"`
	ModifyTime string     `json:"lastOpTime"`
	CreateTime string     `json:"createDate"`
}

func (f *newFile) GetID() string         { return f.ID.String() }
func (f *newFile) GetName() string       { return f.Name }
func (f *newFile) GetSize() int64        { return f.Size }
func (f *newFile) IsDir() bool           { return false }
func (f *newFile) GetModifyTime() string { return f.ModifyTime }

type newFolder struct {
	ID         FlexString `json:"id"`
	Name       string     `json:"name"`
	ParentID   FlexString `json:"parentId"`
	ModifyTime string     `json:"lastOpTime"`
	CreateTime string     `json:"createDate"`
}

func (f *newFolder) GetID() string         { return f.ID.String() }
func (f *newFolder) GetName() string       { return f.Name }
func (f *newFolder) GetSize() int64        { return 0 }
func (f *newFolder) IsDir() bool           { return true }
func (f *newFolder) GetModifyTime() string { return f.ModifyTime }

// Object 统一文件/文件夹接口
type Object interface {
	GetID() string
	GetName() string
	GetSize() int64
	IsDir() bool
	GetModifyTime() string
}

// ParseModifyTime 解析天翼云返回的 lastOpTime。
// 服务端可能返回 "YYYY-MM-DD HH:MM:SS +08"、RFC3339、纯时间戳等格式；
// 无法识别时回退为当前时间，避免同步工具误判为远古文件。
func ParseModifyTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Now()
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05 -07",
		"2006-01-02 15:04:05 -0700",
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			n /= 1000
		}
		return time.Unix(n, 0)
	}
	return time.Now()
}

type FileListAO struct {
	Count      int64    `json:"count"`
	FileList   []File   `json:"fileList"`
	FolderList []Folder `json:"folderList"`
}

type FileListResp struct {
	ResCode    int        `json:"res_code"`
	ResMessage string     `json:"res_message"`
	FileListAO FileListAO `json:"fileListAO"`
}

type BatchTaskResp struct {
	ResCode int    `json:"res_code"`
	TaskID  string `json:"taskId"`
}

type CreateFolderResp struct {
	ResCode int    `json:"res_code"`
	Folder  Folder `json:"folder"`
}

type InitMultiUploadResp struct {
	ResCode int `json:"res_code"`
	Data    struct {
		UploadFileID int64  `json:"uploadFileId"`
		UploadURL    string `json:"uploadUrl"`
	} `json:"data"`
}

type CommitUploadResp struct {
	ResCode int  `json:"res_code"`
	File    File `json:"file"`
}

type RefreshTokenResp struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int    `json:"expiresIn"`
	Result       int    `json:"result"`
	Msg          string `json:"msg"`
}

// partSize 天翼云分片大小由文件大小唯一决定
func partSize(size int64) int64 {
	const kiB = 1024
	const miB = 1024 * kiB
	switch {
	case size <= 30*miB:
		return miB
	case size <= 100*miB:
		return 2 * miB
	case size <= 200*miB:
		return 5 * miB
	case size <= 1*1024*miB:
		return 10 * miB
	case size <= 2*1024*miB:
		return 20 * miB
	case size <= 4*1024*miB:
		return 40 * miB
	default:
		return 100 * miB
	}
}

// fileIDFromPath 把 WebDAV/FUSE 的相对路径解析为 fileId（根目录返回 -11）
func (c *Client) resolvePath(path string) (string, error) {
	path = strings.Trim(path, "/")
	if path == "" {
		return c.RootID(), nil
	}
	c.cacheMu.RLock()
	cachedID, ok := c.pathCache[path]
	c.cacheMu.RUnlock()
	if ok {
		return cachedID, nil
	}

	parts := strings.Split(path, "/")
	parentID := c.RootID()
	prefixParts := make([]string, 0, len(parts))
	for _, name := range parts {
		prefixParts = append(prefixParts, name)
		prefix := strings.Join(prefixParts, "/")
		c.cacheMu.RLock()
		cached, hit := c.pathCache[prefix]
		c.cacheMu.RUnlock()
		if hit {
			parentID = cached
			continue
		}
		obj, err := c.findChild(parentID, name)
		if err != nil {
			return "", err
		}
		parentID = obj.GetID()
		c.cacheMu.Lock()
		c.pathCache[prefix] = parentID
		c.cacheMu.Unlock()
	}
	return parentID, nil
}

func (c *Client) findChild(parentID, name string) (Object, error) {
	objs, err := c.List(parentID)
	if err != nil {
		return nil, err
	}
	for _, obj := range objs {
		if obj.GetName() == name {
			return obj, nil
		}
	}
	return nil, fmt.Errorf("not found: %s", name)
}

func toInt(v interface{}) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case string:
		n, _ := strconv.Atoi(x)
		return n
	}
	return 0
}
