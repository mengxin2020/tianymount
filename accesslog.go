package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	logKindAdmin = "管理端"
	logKindDAV   = "WebDAV"
)

// 管理端 API 路径 -> 中文操作名
var adminOpNames = map[string]string{
	"/_admin":                           "打开管理页",
	"/_admin/":                          "打开管理页",
	"/_admin/index.html":                "打开管理页",
	"/_admin/api/auth":                  "管理页认证",
	"/_admin/api/admin-logout":          "退出管理登录",
	"/_admin/api/status":                "查询运行状态",
	"/_admin/api/login/qr":              "扫码登录",
	"/_admin/api/login/password":        "账号密码登录",
	"/_admin/api/login/sms/prepare":     "短信登录准备",
	"/_admin/api/login/sms/send":        "发送短信验证码",
	"/_admin/api/login/sms/submit":      "短信验证码登录",
	"/_admin/api/login/captcha":         "获取图形验证码",
	"/_admin/api/login/captcha/check":   "校验图形验证码",
	"/_admin/api/devicelock/sms/send":   "发送设备锁验证码",
	"/_admin/api/devicelock/sms/submit": "设备锁短信验证",
	"/_admin/api/devicelock/password":   "设备锁密码验证",
	"/_admin/api/logout":                "退出云盘登录",
	"/_admin/api/qr.png":                "获取登录二维码",
	"/_admin/api/quota":                 "查询容量",
	"/_admin/api/space":                 "切换云空间",
	"/_admin/api/list":                  "浏览云盘目录",
	"/_admin/api/mkdir":                 "新建文件夹",
	"/_admin/api/rename":                "重命名",
	"/_admin/api/delete":                "删除文件",
	"/_admin/api/move":                  "移动文件",
	"/_admin/api/copy":                  "复制文件",
	"/_admin/api/upload":                "上传文件",
	"/_admin/api/download":              "下载文件",
	"/_admin/api/settings":              "修改设置",
	"/_admin/api/logs":                  "查看日志",
	"/_admin/api/logs/clear":            "清空日志",
	"/_admin/api/transfer":              "跨云转存",
	"/_admin/api/browse":                "浏览本地目录",
	"/_admin/api/fuse":                  "查询挂载状态",
	"/_admin/api/fuse/mount":            "FUSE 挂载",
	"/_admin/api/fuse/unmount":          "FUSE 卸载",
	"/_admin/api/refresh":               "刷新登录态",
	"/_admin/api/update/check":          "检查更新",
	"/_admin/api/update":                "在线更新",
}

// 高频轮询 / 纯查询类 GET 不单独记一行，避免日志被刷屏；出错时仍会记录
var skipAdminQueries = map[string]bool{
	"/_admin/api/auth":   true,
	"/_admin/api/status": true, // 10 秒轮询，纯健康检查
	"/_admin/api/logs":   true, // 日志页刷新
	"/_admin/api/qr.png": true, // 扫码时高频轮询
}

// adminPath 归一化管理端请求路径。飞牛统一网关模式下网关把完整原始路径
// /app/<应用名>/_admin/... 转发给 Socket，而 accessLog 包在网关前缀剥离的
// 外层，看到的路径带前缀；统一剥离到 /_admin 开头，保证操作分类与
// 高频轮询跳过逻辑在直连模式和网关模式下行为一致。
func adminPath(p string) string {
	if strings.HasPrefix(p, "/_admin") {
		return p
	}
	if i := strings.Index(p, "/_admin"); i > 0 {
		return p[i:]
	}
	return p
}

// 查询类请求按「方法+路径+来源+状态」限频，避免系统自带探测/前端轮询刷屏；写操作不受限
var dedup = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

const dedupWindow = 10 * time.Second

func tooFrequent(kind string, r *http.Request, status int) bool {
	if r.Method == http.MethodPost || r.Method == "PUT" || r.Method == "DELETE" ||
		r.Method == "MKCOL" || r.Method == "MOVE" || r.Method == "COPY" || r.Method == "PROPPATCH" {
		return false
	}
	// URI 可能极长（探测/攻击），截断后再做 key，避免 dedup map 被唯一长 URI 撑爆；
	// 同时附加完整 URI 的哈希，避免共享前缀的不同路径被误合并而漏记日志。
	uri := r.URL.RequestURI()
	h := fnv.New64a()
	_, _ = h.Write([]byte(uri))
	key := kind + "|" + r.Method + "|" + oneLine(uri, 256) + "|" + strconv.FormatUint(h.Sum64(), 16) +
		"|" + clientIP(r) + "|" + strconv.Itoa(status)
	dedup.Lock()
	defer dedup.Unlock()
	if last, ok := dedup.m[key]; ok && time.Since(last) < dedupWindow {
		return true
	}
	dedup.m[key] = time.Now()
	if len(dedup.m) > 1000 {
		for k, v := range dedup.m {
			if time.Since(v) > dedupWindow*3 {
				delete(dedup.m, k)
			}
		}
		// 突发大量唯一 URI 时旧条目都还在窗口内，上面的清理无效；
		// 超过上限则整体丢弃，宁可少去重也不能无界增长。
		if len(dedup.m) > 4000 {
			dedup.m = make(map[string]time.Time)
		}
	}
	return false
}

var davOpNames = map[string]string{
	"GET":       "读取/下载文件",
	"HEAD":      "探测文件信息",
	"PUT":       "上传文件",
	"POST":      "WebDAV 请求",
	"DELETE":    "删除文件",
	"MKCOL":     "新建目录",
	"MOVE":      "移动/重命名",
	"COPY":      "复制文件",
	"PROPFIND":  "列出目录属性",
	"PROPPATCH": "修改文件属性",
	"LOCK":      "锁定文件",
	"UNLOCK":    "解锁文件",
	"OPTIONS":   "能力探测",
}

var secretKeys = []string{"pass", "token", "secret", "cookie", "auth", "pwd"}
var reMultipartName = regexp.MustCompile(`filename="([^"]*)"`)

// logWriter 捕获状态码、响应体开头与响应字节数
type logWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
	head   []byte
}

func (w *logWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *logWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if len(w.head) < 1024 {
		n := 1024 - len(w.head)
		if n > len(p) {
			n = len(p)
		}
		w.head = append(w.head, p[:n]...)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *logWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 让 http.ResponseController 能拿到底层 Flusher / Hijacker
func (w *logWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// limitedBuf 只保留前 max 字节，但始终向 TeeReader 报告全部写入成功
type limitedBuf struct {
	b   *bytes.Buffer
	max int
}

func (l *limitedBuf) Write(p []byte) (int, error) {
	if l.b.Len() < l.max {
		n := l.max - l.b.Len()
		if n > len(p) {
			n = len(p)
		}
		_, _ = l.b.Write(p[:n])
	}
	return len(p), nil
}

// accessLog 把各类操作写成一行结构化日志，输出到 stdout（启动脚本重定向到日志文件）
func accessLog(kind string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op, record := classifyOp(kind, r)
		start := time.Now()
		lw := &logWriter{ResponseWriter: w}

		var extra string
		var peek *bytes.Buffer
		if record {
			extra, peek = captureParams(r)
		}

		next.ServeHTTP(lw, r)

		status := lw.status
		if status == 0 {
			status = http.StatusOK
		}
		if !record && status < 400 {
			return
		}
		// 跨云转存的进度（开始/完成/失败原因）已由 [transfer] 日志统一输出，
		// 管理端不再记录该请求的任何日志行（成功与失败都不记）。
		if kind == logKindAdmin && adminPath(r.URL.Path) == "/_admin/api/transfer" {
			return
		}
		if tooFrequent(kind, r, status) {
			return
		}
		if !record {
			op += "（异常）"
		}
		if peek != nil && extra == "" {
			extra = peekExtra(peek.Bytes())
		} else if peek != nil {
			if s := peekExtra(peek.Bytes()); s != "" {
				extra += " " + s
			}
		}

		result := "成功"
		if status >= 400 {
			result = "失败"
		}
		reason := ""
		if status >= 400 {
			reason = extractError(lw.head)
		}
		// 日志里显示解码后的实际文件名，避免满屏 %E5%BD%B1%E8%A7%86 之类的编码。
		// %0A 等编码会被 URL 解析还原成真实换行，必须过 oneLine 并限长，
		// 否则未认证请求也能伪造日志行或撑爆日志文件。
		shownPath := r.URL.Path
		if decoded, err := url.PathUnescape(shownPath); err == nil {
			shownPath = decoded
		}
		if r.URL.RawQuery != "" {
			shownPath += "?" + redactQuery(r.URL.RawQuery)
		}
		shownPath = oneLine(shownPath, 512)
		line := fmt.Sprintf("%s [%s] %s | 来源=%s | %s %s%s 结果=%s HTTP %d | 耗时=%s | 响应=%s",
			time.Now().Format("2006-01-02 15:04:05"), kind, op, clientIP(r),
			r.Method, shownPath, paramSuffix(extra), result, status,
			fmt.Sprintf("%dms", time.Since(start).Milliseconds()), humanBytes(lw.bytes))
		if reason != "" {
			line += " | 原因=" + oneLine(reason, 160)
		}
		fmt.Println(line)
	})
}

func classifyOp(kind string, r *http.Request) (string, bool) {
	if kind == logKindAdmin {
		p := adminPath(r.URL.Path)
		name := adminOpNames[p]
		if name == "" {
			return "管理页请求", true
		}
		if r.Method == http.MethodGet && skipAdminQueries[p] {
			return name, false
		}
		// 跨云转存的进度（开始/完成/失败细节）已由 [transfer] 日志逐条输出，
		// 成功时不再重复记一条管理端请求日志；失败时仍由异常分支记录。
		if p == "/_admin/api/transfer" {
			return name, false
		}
		return name, true
	}
	if r.Method == "OPTIONS" {
		return "能力探测", false
	}
	// WebDAV 客户端（飞牛自带的 rclone 等）会每 5 分钟 PROPFIND 根目录做保活，
	// 成功时内容固定、没有排查价值，不再记日志；失败时仍由异常分支记录。
	if r.Method == "PROPFIND" {
		return "列出目录属性", false
	}
	name := davOpNames[r.Method]
	if name == "" {
		name = r.Method + " 请求"
	}
	return name, true
}

// captureParams 只提取 JSON/multipart 请求体中的参数（密码类字段脱敏）。
// query 参数已解码后直接显示在 URL 里，不再重复收集。
func captureParams(r *http.Request) (string, *bytes.Buffer) {
	parts := []string{}
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.Contains(ct, "application/json") && r.ContentLength > 0 && r.ContentLength <= 8192:
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8192))
		// 即使读取中途失败也要把已读字节放回，避免后续 handler 收到被截空的请求体
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if err == nil {
			var m map[string]interface{}
			if json.Unmarshal(raw, &m) == nil {
				if s := formatKV(m); s != "" {
					parts = append(parts, s)
				}
			}
		}
	case strings.Contains(ct, "multipart/form-data"):
		buf := &bytes.Buffer{}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(r.Body, &limitedBuf{b: buf, max: 4096}), r.Body}
		// multipart 参数不在此时解析：文件名等额外信息由请求完成后
		// 的 peekExtra 从缓存的原始字节中提取。
		return "", buf
	}
	return oneLine(strings.Join(parts, " "), 400), nil
}

func peekExtra(b []byte) string {
	names := reMultipartName.FindAllSubmatch(b, 3)
	if len(names) == 0 {
		return ""
	}
	ss := make([]string, 0, len(names))
	for _, m := range names {
		ss = append(ss, string(m[1]))
	}
	return "文件=" + oneLine(strings.Join(ss, ","), 200)
}

func formatKV(m map[string]interface{}) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := "***"
		if !isSecretKey(k) {
			v = stringify(m[k])
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, " ")
}

func isSecretKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range secretKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

func stringify(v interface{}) string {
	switch x := v.(type) {
	case string:
		return oneLine(x, 120)
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case []interface{}:
		ss := make([]string, 0, len(x))
		for _, it := range x {
			ss = append(ss, stringify(it))
		}
		return oneLine("["+strings.Join(ss, ",")+"]", 180)
	case []string:
		return oneLine("["+strings.Join(x, ",")+"]", 180)
	case nil:
		return ""
	default:
		return oneLine(fmt.Sprint(x), 120)
	}
}

// redactQuery 在解码显示前先遮蔽 query 中的敏感值，保留普通参数的解码效果。
func redactQuery(raw string) string {
	parts := strings.Split(raw, "&")
	for i, p := range parts {
		key, _, hasValue := strings.Cut(p, "=")
		if !hasValue {
			continue
		}
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			decodedKey = key
		}
		if !isSecretKey(decodedKey) {
			continue
		}
		parts[i] = key + "=***"
	}
	redacted := strings.Join(parts, "&")
	if decoded, err := url.QueryUnescape(redacted); err == nil {
		return decoded
	}
	return redacted
}

func oneLine(s string, max int) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)
	rs := []rune(s)
	if len(rs) > max {
		return string(rs[:max]) + "…"
	}
	return s
}

// query 参数已经在 URL 里显示了；这里只补 body 里的参数（如重命名/删除/移动），
// 空串则不插入任何内容，保持日志格式紧凑。
func paramSuffix(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return " " + s
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return strings.Trim(host, "[]")
}

func extractError(head []byte) string {
	var m map[string]interface{}
	if json.Unmarshal(head, &m) == nil {
		if e, ok := m["error"].(string); ok && e != "" {
			return e
		}
	}
	return ""
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTPE"[exp])
}
