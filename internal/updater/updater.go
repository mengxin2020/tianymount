// Package updater checks GitHub Releases and installs the Linux binary
// contained in the FPK for the current architecture. It is intentionally
// dependency-free so it can be used by the web admin without pulling more
// third-party code.
package updater

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// Repo is the GitHub repository that publishes release assets.
	Repo = "mengxin2020/tianymount"

	cacheTTL        = 5 * time.Minute
	maxAssetSize    = int64(512) << 20 // 512 MiB，足够 FPK 更新且避免异常响应撑爆磁盘
	userAgent       = "tianyi-mount-updater"
	checkAPITimeout = 20 * time.Second
)

// APIBase 可被测试替换；生产环境始终指向 GitHub API。
var APIBase = "https://api.github.com"

// Asset 是 GitHub Release 资产的最小字段集。
type Asset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	Digest             string `json:"digest"` // GitHub 可能返回 "sha256:<hex>"
	BrowserDownloadURL string `json:"browser_download_url"`
}

// Release 是 GitHub Release 的最小字段集。
type Release struct {
	TagName     string  `json:"tag_name"`
	PublishedAt string  `json:"published_at"`
	HTMLURL     string  `json:"html_url"`
	Body        string  `json:"body"`
	Assets      []Asset `json:"assets"`
}

// Status 返回给管理页的更新状态。
type Status struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	PublishedAt     string `json:"published_at,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
	Notes           string `json:"notes,omitempty"`
	Asset           string `json:"asset,omitempty"`
	CheckedAt       int64  `json:"checked_at"`
	Cached          bool   `json:"cached,omitempty"`
}

// Result 是在线更新的结果。
type Result struct {
	Version          string `json:"version"`
	Asset            string `json:"asset"`
	RestartScheduled bool   `json:"restart_scheduled"`
	Message          string `json:"message"`
}

var releaseCache = struct {
	sync.Mutex
	at      time.Time
	release Release
}{}

var applyMu sync.Mutex

// ResetCache 清空发布信息缓存，供测试或手动强制检查使用。
func ResetCache() {
	releaseCache.Lock()
	releaseCache.at = time.Time{}
	releaseCache.release = Release{}
	releaseCache.Unlock()
}

func fetchLatest(force bool) (Release, bool, error) {
	releaseCache.Lock()
	if !force && !releaseCache.at.IsZero() && time.Since(releaseCache.at) < cacheTTL && releaseCache.release.TagName != "" {
		r := releaseCache.release
		releaseCache.Unlock()
		return r, true, nil
	}
	releaseCache.Unlock()

	client := &http.Client{Timeout: checkAPITimeout}
	url := strings.TrimRight(APIBase, "/") + "/repos/" + Repo + "/releases/latest"
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return Release{}, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	res, err := client.Do(req)
	if err != nil {
		return Release{}, false, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Release{}, false, fmt.Errorf("查询最新版本失败: HTTP %d", res.StatusCode)
	}
	var release Release
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&release); err != nil {
		return Release{}, false, fmt.Errorf("解析版本信息失败: %w", err)
	}
	if release.TagName == "" {
		return Release{}, false, errors.New("版本信息为空")
	}

	releaseCache.Lock()
	releaseCache.at = time.Now()
	releaseCache.release = release
	releaseCache.Unlock()
	return release, false, nil
}

// NormalizeVersion 去掉 v 前缀和预发布/构建后缀，便于比较。
func NormalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	return v
}

// CompareVersion 比较两个版本号；a 大于 b 返回正数，相等返回 0，小于返回负数。
func CompareVersion(a, b string) int {
	av := strings.Split(NormalizeVersion(a), ".")
	bv := strings.Split(NormalizeVersion(b), ".")
	for i := 0; i < 3; i++ {
		var an, bn int
		if i < len(av) {
			an, _ = strconv.Atoi(av[i])
		}
		if i < len(bv) {
			bn, _ = strconv.Atoi(bv[i])
		}
		if an != bn {
			if an > bn {
				return 1
			}
			return -1
		}
	}
	return 0
}

// AssetSuffixFor 返回当前架构对应的 FPK 资产后缀。
func AssetSuffixFor(goarch string) string {
	switch goarch {
	case "amd64":
		return "_x86.fpk"
	case "arm64":
		return "_arm.fpk"
	default:
		return ""
	}
}

// BinaryNameFor 返回 FPK 内当前架构的程序名。
func BinaryNameFor(goarch string) string {
	switch goarch {
	case "amd64", "arm64":
		return "tianyi-mount-linux-" + goarch
	default:
		return ""
	}
}

// SelectAsset 从发布信息中选中当前架构的 FPK。
func SelectAsset(release Release, goarch string) (Asset, error) {
	suffix := AssetSuffixFor(goarch)
	if suffix == "" {
		return Asset{}, fmt.Errorf("不支持的架构: %s", goarch)
	}
	expected := "tianymount_" + NormalizeVersion(release.TagName) + suffix
	var fallback Asset
	for _, a := range release.Assets {
		if !strings.HasSuffix(a.Name, suffix) {
			continue
		}
		if a.Name == expected {
			return validateAsset(a)
		}
		if fallback.Name == "" {
			fallback = a
		}
	}
	if fallback.Name != "" {
		return validateAsset(fallback)
	}
	return Asset{}, fmt.Errorf("最新版本未提供资产 %s", expected)
}

func validateAsset(a Asset) (Asset, error) {
	if a.BrowserDownloadURL == "" {
		return Asset{}, fmt.Errorf("资产 %s 缺少下载地址", a.Name)
	}
	return a, nil
}

// Check 查询并返回更新状态。force=true 时忽略 5 分钟缓存。
func Check(current string, force bool) (Status, error) {
	release, cached, err := fetchLatest(force)
	if err != nil {
		return Status{}, err
	}
	latest := NormalizeVersion(release.TagName)
	status := Status{
		CurrentVersion:  NormalizeVersion(current),
		LatestVersion:   latest,
		UpdateAvailable: CompareVersion(latest, current) > 0,
		PublishedAt:     release.PublishedAt,
		ReleaseURL:      release.HTMLURL,
		Notes:           limitNotes(release.Body, 1200),
		CheckedAt:       time.Now().Unix(),
		Cached:          cached,
	}
	if asset, err := SelectAsset(release, runtime.GOARCH); err == nil {
		status.Asset = asset.Name
	}
	return status, nil
}

func limitNotes(s string, max int) string {
	rs := []rune(strings.TrimSpace(s))
	if len(rs) <= max {
		return string(rs)
	}
	return string(rs[:max]) + "…"
}

// Apply 下载并安装当前架构的最新 FPK 中的程序。
// target 为空表示安装最新版本；非空时必须与最新版本一致，避免误降级。
func Apply(target string) (Result, error) {
	applyMu.Lock()
	defer applyMu.Unlock()

	if runtime.GOOS != "linux" {
		return Result{}, errors.New("在线更新仅支持 Linux")
	}
	goarch := runtime.GOARCH
	binaryName := BinaryNameFor(goarch)
	if binaryName == "" {
		return Result{}, fmt.Errorf("不支持的架构: %s", goarch)
	}

	release, _, err := fetchLatest(true)
	if err != nil {
		return Result{}, err
	}
	if target != "" && NormalizeVersion(target) != NormalizeVersion(release.TagName) {
		return Result{}, fmt.Errorf("目标版本 %s 与最新版本 %s 不一致", target, release.TagName)
	}
	asset, err := SelectAsset(release, goarch)
	if err != nil {
		return Result{}, err
	}
	if asset.Size > maxAssetSize {
		return Result{}, fmt.Errorf("更新包过大: %d 字节", asset.Size)
	}

	exe, err := os.Executable()
	if err != nil {
		return Result{}, err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		exe, _ = filepath.Abs(exe)
	}
	st, err := os.Stat(exe)
	if err != nil {
		return Result{}, err
	}

	// 重装 FPK 时应用中心会重写 target 目录，更新包要放在系统临时目录，
	// 避免安装过程中还没读取就被清掉。
	fpk, err := os.CreateTemp(os.TempDir(), ".tianyi-update-fpk-*")
	if err != nil {
		return Result{}, err
	}
	fpkName := fpk.Name()
	// 完整重装路径会把 FPK 交给 appcenter-cli，临时文件由重装协程负责清理。
	fpkKept := false
	defer func() {
		if !fpkKept {
			_ = os.Remove(fpkName)
		}
	}()

	hasher := sha256.New()
	client := &http.Client{Transport: newStreamTransport()}
	res, err := client.Get(asset.BrowserDownloadURL)
	if err != nil {
		_ = fpk.Close()
		return Result{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		_ = fpk.Close()
		return Result{}, fmt.Errorf("下载更新失败: HTTP %d", res.StatusCode)
	}
	var reader io.Reader = res.Body
	if asset.Size > 0 {
		reader = io.LimitReader(res.Body, asset.Size+1)
	}
	written, err := io.Copy(io.MultiWriter(fpk, hasher), reader)
	_ = fpk.Close()
	if err != nil {
		return Result{}, fmt.Errorf("下载更新失败: %w", err)
	}
	if asset.Size > 0 && written != asset.Size {
		return Result{}, fmt.Errorf("更新包大小不符: 得到 %d 字节，期望 %d 字节", written, asset.Size)
	}
	if err := verifyDigest(asset.Digest, hasher.Sum(nil)); err != nil {
		return Result{}, err
	}

	appTGZ, manifest, err := readFPK(fpkName)
	if err != nil {
		return Result{}, err
	}
	if err := verifyManifest(manifest, appTGZ, NormalizeVersion(release.TagName)); err != nil {
		return Result{}, err
	}
	bin, err := extractBinary(appTGZ, binaryName)
	if err != nil {
		return Result{}, err
	}
	if err := verifyELF(bin, goarch); err != nil {
		return Result{}, err
	}

	binFile, err := os.CreateTemp(filepath.Dir(exe), ".tianyi-update-bin-*")
	if err != nil {
		return Result{}, err
	}
	binName := binFile.Name()
	defer os.Remove(binName)
	if _, err := binFile.Write(bin); err != nil {
		_ = binFile.Close()
		return Result{}, err
	}
	if err := binFile.Chmod(st.Mode().Perm()); err != nil {
		_ = binFile.Close()
		return Result{}, err
	}
	if err := binFile.Close(); err != nil {
		return Result{}, err
	}

	result := Result{
		Version: NormalizeVersion(release.TagName),
		Asset:   asset.Name,
	}

	// FPK 安装布局：交给应用中心完整重装，确保生命周期脚本、ui/config 里的
	// 网关入口与 manifest 一起更新。仅替换二进制会让旧的端口模式脚本继续生效，
	// 桌面图标也不会切到 /app/tianymount。
	if cli := findAppCenterCLI(); cli != "" {
		fpkKept = true
		go func() {
			time.Sleep(500 * time.Millisecond) // 先让更新响应返回给浏览器
			// 重装脚本在独立进程里使用更新包，这里不能提前删除。
			if err := reinstallFPK(cli, fpkName); err != nil {
				fmt.Fprintln(os.Stderr, "[update] 启动 FPK 重装失败:", err)
			}
		}()
		result.RestartScheduled = true
		result.Message = "已验证更新包，正在按飞牛统一网关模式重新安装 FPK 并重启服务"
		return result, nil
	}

	// 直接运行二进制的部署：没有应用中心可用，沿用替换程序 + 重启脚本。
	backup := exe + ".bak"
	_ = os.Remove(backup)
	if err := os.Rename(exe, backup); err != nil {
		return Result{}, fmt.Errorf("备份当前程序失败: %w", err)
	}
	if err := os.Rename(binName, exe); err != nil {
		_ = os.Rename(backup, exe)
		return Result{}, fmt.Errorf("替换程序失败: %w", err)
	}
	result.Message = "更新包已替换，重启后生效"
	if script := findRestartScript(exe); script != "" {
		go func() {
			time.Sleep(500 * time.Millisecond)
			cmd := exec.Command(script, "restart")
			if err := cmd.Run(); err != nil {
				fmt.Fprintln(os.Stderr, "[update] 自动重启失败:", err)
			}
		}()
		result.RestartScheduled = true
		result.Message = "更新包已替换，正在自动重启服务"
	}
	if os.Getenv("TRIM_APPDEST") != "" {
		// 没有 appcenter-cli 时无法刷新网关入口，明确告知而不是让用户以为已切换。
		result.Message += "；未找到 appcenter-cli，网关入口未更新，请在应用中心手动重新安装 FPK"
	}
	return result, nil
}

// lookPath 可被测试替换，用于模拟设备上是否存在 appcenter-cli。
var lookPath = exec.LookPath

// findAppCenterCLI 查找飞牛应用中心命令行工具。
func findAppCenterCLI() string {
	if p, err := lookPath("appcenter-cli"); err == nil && p != "" {
		return p
	}
	for _, p := range []string{"/usr/trim/bin/appcenter-cli", "/usr/bin/appcenter-cli", "/usr/local/bin/appcenter-cli", "/bin/appcenter-cli"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// reinstallScript 用独立脚本完成重装。本机 appcenter-cli 的 install-fpk 对
// 已安装应用只会返回 "Application [...] is installed."，必须先卸载；卸载会
// 停止当前进程，所以重装流程放到独立进程，脚本自身先复制备份再执行。
const reinstallScript = `#!/bin/bash
set -uo pipefail
FPK="$1"
APP=tianymount
CLI="${TM_CLI:-/usr/trim/bin/appcenter-cli}"
LOG="${TIANYI_LOG:-/tmp/tianymount.log}"
DATA_DIR="${TM_DATA_DIR:-}"
CONF_DIR="${TM_CONF_DIR:-}"
STAMP="$(date +%Y%m%d%H%M%S)"
BACKUP="/tmp/${APP}-update-backup-${STAMP}"
ENV_FILE="/tmp/${APP}-update-env-${STAMP}"
log() { printf '%s [reinstall] %s\n' "$(date '+%F %T')" "$*" >> "$LOG" 2>/dev/null || true; }

log "start: ${FPK}"
mkdir -p "$BACKUP" || exit 1
if [ -n "$DATA_DIR" ] && [ -d "$DATA_DIR" ]; then
    cp -a "$DATA_DIR" "$BACKUP/data" && log "backup data dir"
fi
if [ -n "$CONF_DIR" ] && [ -d "$CONF_DIR" ]; then
    cp -a "$CONF_DIR" "$BACKUP/conf" && log "backup conf dir"
fi
# 向导字段留空，config_callback 会从恢复的 webdav.conf 保留原凭据
printf 'wizard_webdav_user=\nwizard_webdav_pass=\nwizard_admin_pass=\n' > "$ENV_FILE"

"$CLI" manual-install enable >> "$LOG" 2>&1 </dev/null || log "manual-install enable failed (ignored)"
log "uninstall ${APP}"
"$CLI" uninstall "$APP" >> "$LOG" 2>&1 </dev/null
# 卸载可能删除 @appdata；安装前恢复，确保安装回调能读到旧配置
if [ -n "$DATA_DIR" ] && [ ! -d "$DATA_DIR" ] && [ -d "$BACKUP/data" ]; then
    mkdir -p "$DATA_DIR" && cp -a "$BACKUP/data/." "$DATA_DIR/" && log "restore data dir before install"
fi
if [ -n "$CONF_DIR" ] && [ ! -d "$CONF_DIR" ] && [ -d "$BACKUP/conf" ]; then
    mkdir -p "$CONF_DIR" && cp -a "$BACKUP/conf/." "$CONF_DIR/" && log "restore conf dir before install"
fi

log "install-fpk ${FPK}"
"$CLI" install-fpk "$FPK" -e "$ENV_FILE" >> "$LOG" 2>&1 </dev/null
rc=$?
if [ $rc -eq 0 ]; then
    log "start ${APP}"
    "$CLI" start "$APP" >> "$LOG" 2>&1 </dev/null
    rc=$?
fi
if [ $rc -eq 0 ]; then
    rm -f "$FPK"
fi
log "done rc=${rc} backup=${BACKUP}"
exit $rc
`

// reinstallFPK 启动独立重装进程。返回成功只表示脚本已启动，
// 后续进度与失败原因写入应用日志（重装会停掉当前进程）。
func reinstallFPK(cli, fpk string) error {
	if cli == "" {
		return errors.New("未找到 appcenter-cli")
	}
	script, err := os.CreateTemp(os.TempDir(), ".tianyi-reinstall-*.sh")
	if err != nil {
		return err
	}
	scriptName := script.Name()
	if _, err := script.WriteString(reinstallScript); err != nil {
		_ = script.Close()
		_ = os.Remove(scriptName)
		return err
	}
	if err := script.Chmod(0o700); err != nil {
		_ = script.Close()
		_ = os.Remove(scriptName)
		return err
	}
	if err := script.Close(); err != nil {
		_ = os.Remove(scriptName)
		return err
	}
	cmd := exec.Command("/bin/bash", scriptName, fpk)
	cmd.Env = append(os.Environ(),
		"TM_CLI="+cli,
		"TM_DATA_DIR="+os.Getenv("TRIM_PKGVAR"),
		"TM_CONF_DIR="+os.Getenv("TRIM_PKGETC"),
		"TIANYI_LOG="+os.Getenv("TIANYI_LOG"),
	)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(scriptName)
		return fmt.Errorf("启动 FPK 重装失败: %w", err)
	}
	return nil
}

func newStreamTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 60 * time.Second
	return transport
}

func verifyDigest(digest string, sum []byte) error {
	if digest == "" {
		return nil
	}
	const prefix = "sha256:"
	if !strings.HasPrefix(strings.ToLower(digest), prefix) {
		return nil // 未知摘要算法不阻断更新，HTTPS 与大小校验仍然生效
	}
	want, err := hex.DecodeString(strings.TrimSpace(digest[len(prefix):]))
	if err != nil {
		return fmt.Errorf("更新包摘要格式错误: %w", err)
	}
	if len(want) != len(sum) || hex.EncodeToString(want) != hex.EncodeToString(sum) {
		return errors.New("更新包摘要校验失败")
	}
	return nil
}

// readFPK 从 FPK 中读取 manifest 与 app.tgz。
func readFPK(path string) (appTGZ, manifest []byte, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, fmt.Errorf("FPK 不是 gzip 归档: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, nil, e
		}
		switch h.Name {
		case "app.tgz":
			appTGZ, e = io.ReadAll(io.LimitReader(tr, maxAssetSize))
		case "manifest":
			manifest, e = io.ReadAll(io.LimitReader(tr, 1<<20))
		}
		if e != nil {
			return nil, nil, e
		}
	}
	if len(appTGZ) == 0 || len(manifest) == 0 {
		return nil, nil, errors.New("FPK 缺少 app.tgz 或 manifest")
	}
	return appTGZ, manifest, nil
}

// verifyManifest 校验 FPK 版本与 app.tgz 校验和，避免用错包或被篡改的包。
func verifyManifest(manifest, appTGZ []byte, version string) error {
	values := map[string]string{}
	for _, line := range strings.Split(string(manifest), "\n") {
		if i := strings.IndexByte(line, '='); i > 0 {
			values[strings.TrimSpace(line[:i])] = strings.TrimSpace(line[i+1:])
		}
	}
	if values["version"] != version {
		return fmt.Errorf("FPK 版本不符: %q，期望 %q", values["version"], version)
	}
	sum := md5.Sum(appTGZ)
	if !strings.EqualFold(values["checksum"], hex.EncodeToString(sum[:])) {
		return errors.New("FPK 中 app.tgz 校验和不一致")
	}
	return nil
}

// extractBinary 从 app.tgz 中提取指定架构的程序。
func extractBinary(appTGZ []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(appTGZ))
	if err != nil {
		return nil, fmt.Errorf("app.tgz 不是 gzip 归档: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		if h.Name == name {
			return io.ReadAll(io.LimitReader(tr, maxAssetSize))
		}
	}
	return nil, fmt.Errorf("app.tgz 中缺少 %s", name)
}

func verifyELF(bin []byte, goarch string) error {
	r := bytes.NewReader(bin)
	f, err := elf.NewFile(r)
	if err != nil {
		return fmt.Errorf("更新文件不是有效的 ELF 程序: %w", err)
	}
	if f.Class != elf.ELFCLASS64 {
		return errors.New("更新文件不是 64 位程序")
	}
	var want elf.Machine
	switch goarch {
	case "amd64":
		want = elf.EM_X86_64
	case "arm64":
		want = elf.EM_AARCH64
	default:
		return fmt.Errorf("不支持的架构: %s", goarch)
	}
	if f.Machine != want {
		return fmt.Errorf("更新文件架构不符: %s", f.Machine)
	}
	return nil
}

// findRestartScript 在 FPK 安装布局中查找生命周期脚本。
func findRestartScript(exe string) string {
	dir := filepath.Dir(exe)
	candidates := []string{
		filepath.Join(dir, "cmd", "main"),
		filepath.Join(dir, "..", "cmd", "main"),
		filepath.Join(dir, "..", "..", "cmd", "main"),
	}
	for _, p := range candidates {
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		st, err := os.Stat(abs)
		if err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return abs
		}
	}
	return ""
}
