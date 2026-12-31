package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/tianyi-mount/tianyi-mount/internal/cloud189"
	"github.com/tianyi-mount/tianyi-mount/internal/webadmin"
	webdavfs "github.com/tianyi-mount/tianyi-mount/internal/webdav"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	switch cmd {
	case "login":
		loginCmd(args)
	case "webdav":
		webdavCmd(args)
	case "fuse":
		fuseCmd(args)
	case "ls":
		lsCmd(args)
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", cmd)
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Println(`tianyi-mount - 天翼云盘挂载工具（WebDAV + FUSE，支持秒传）

用法:
  tianyi-mount login                          扫码登录（推荐）
  tianyi-mount login -username X -password Y  账号密码登录
  tianyi-mount webdav                         启动服务（8055 管理端 / 5255 WebDAV）
  tianyi-mount webdav -dav-addr :5256         自定义 WebDAV 监听端口
  tianyi-mount webdav -socket /var/apps/tianymount/target/app.sock \
      -gateway-prefix /app/tianymount         飞牛统一网关模式（管理端走 Socket）
  tianyi-mount fuse -mount /mnt/tianyi        挂载为本地目录（需 FUSE 权限）
  tianyi-mount ls [path]                      列出目录内容

通用环境变量:
  TIANYI_TMPDIR    上传临时目录
  TIANYI_MAX_UPLOAD_MB  管理端单次上传上限（MB，默认 10240，0 表示不限）
  TIANYI_USER      WebDAV 用户名
  TIANYI_PASS      WebDAV 密码
  TIANYI_ADMIN_PASS 管理端密码（仅首次写入配置）
  TIANYI_CONFIG    配置文件路径（默认 ~/.tianyi-mount.json）
  TIANYI_DAV_ADDR  WebDAV 监听地址（等同 -dav-addr，默认 :5255）
  TIANYI_DAV_PORT  WebDAV 监听端口（等同 -dav-addr :端口，优先级低于 TIANYI_DAV_ADDR）
  TIANYI_GH_PROXY  更新下载加速代理（默认 https://gh-proxy.org/；设为 off 可直连 GitHub）
  SOCKET_PATH      Unix Socket 路径（等同 -socket，飞牛应用中心注入）
  GATEWAY_PREFIX   网关前缀（等同 -gateway-prefix，默认 /app/tianymount）`)
}

func newClient() *cloud189.Client {
	cfg, err := cloud189.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取配置失败:", err)
		os.Exit(1)
	}
	c, err := cloud189.New(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "初始化失败:", err)
		os.Exit(1)
	}
	return c
}

// ensureAdminPassword 只在启动网页管理端时执行：纯 CLI 子命令（ls/fuse/login）
// 不应该修改配置或输出敏感信息。
func ensureAdminPassword(c *cloud189.Client) {
	// FPK 安装向导写入的管理端密码通过环境变量注入；只在配置中为空时生效。
	if p := os.Getenv("TIANYI_ADMIN_PASS"); p != "" && c.AdminPassword() == "" {
		if err := c.SetAdminPassword(p); err != nil {
			fmt.Fprintln(os.Stderr, "保存管理端密码失败:", err)
		}
	}
	if c.AdminPassword() != "" {
		return
	}
	// 管理端不允许无密码访问：历史配置或向导留空时自动生成一次性初始密码。
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		fmt.Fprintln(os.Stderr, "生成管理端密码失败:", err)
		os.Exit(1)
	}
	pass := hex.EncodeToString(b)
	if err := c.SetAdminPassword(pass); err != nil {
		fmt.Fprintln(os.Stderr, "保存管理端密码失败:", err)
		os.Exit(1)
	}
	// 不在日志中打印明文密码：日志可能被其他本地用户读取或被日志页回显。
	fmt.Fprintf(os.Stderr, "已生成随机管理端初始密码并写入 %s，请从该文件读取 admin_pass 字段\n", cloud189.ConfigPath())
}

func loginCmd(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	username := fs.String("username", "", "手机号/账号")
	password := fs.String("password", "", "密码")
	vcode := fs.String("vcode", "", "验证码")
	_ = fs.Parse(args)

	cfg, err := cloud189.LoadConfig()
	if err != nil {
		// 配置损坏时 cfg 可能为 nil，必须在此拦截，否则登录流程会空指针崩溃
		fmt.Fprintln(os.Stderr, "读取配置失败:", err)
		os.Exit(1)
	}
	if *username != "" {
		if *password == "" {
			fmt.Fprintln(os.Stderr, "使用账号密码登录必须提供 -password")
			os.Exit(1)
		}
		cfg.Username, cfg.Password = *username, *password
		c, err := cloud189.New(cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := c.PasswordLogin(*username, *password, *vcode); err != nil {
			fmt.Fprintln(os.Stderr, "登录失败:", err)
			os.Exit(1)
		}
		fmt.Println("登录成功（账号密码）")
		return
	}

	c, err := cloud189.New(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// 如果已有有效 token，先尝试刷新
	if err := c.RefreshSession(); err == nil && c.IsLoggedIn() {
		fmt.Println("已登录，token 有效")
		return
	}
	fmt.Println("请使用天翼云盘 App 扫描下面的二维码，并在手机上确认登录：")
	var prevQR string
	onQR := func(content string) error {
		// 终端二维码
		qr, err := qrcode.New(content, qrcode.Medium)
		if err != nil {
			return err
		}
		fmt.Println(qr.ToString(false))
		fmt.Println("二维码内容:", content)
		// 同时保存为 PNG，方便在服务器上用其他工具扫码。
		// 使用随机临时文件名：固定路径可预测，多用户机器上可能被抢占或预创建。
		f, ferr := os.CreateTemp(os.TempDir(), "tianyi-qrcode-*.png")
		if ferr != nil {
			return nil
		}
		pngPath := f.Name()
		f.Close()
		if err := qrcode.WriteFile(content, qrcode.Medium, 512, pngPath); err == nil {
			if prevQR != "" {
				os.Remove(prevQR) // 二维码刷新时清理上一张，避免残留
			}
			prevQR = pngPath
			fmt.Println("二维码图片:", pngPath)
		}
		return nil
	}
	if err := c.QRLogin(onQR, 4*time.Minute); err != nil {
		fmt.Fprintln(os.Stderr, "扫码登录失败:", err)
		os.Exit(1)
	}
	fmt.Println("扫码登录成功，token 已保存到", cloud189.ConfigPath())
}

func webdavCmd(args []string) {
	fs := flag.NewFlagSet("webdav", flag.ExitOnError)
	addr := fs.String("addr", ":8055", "网页管理端监听地址")
	davAddr := fs.String("dav-addr", defaultDAVAddr(), "WebDAV 监听地址（默认 :5255，可用 -dav-addr 或 TIANYI_DAV_ADDR/PORT 修改）")
	user := fs.String("user", os.Getenv("TIANYI_USER"), "WebDAV 用户名（可选）")
	pass := fs.String("pass", os.Getenv("TIANYI_PASS"), "WebDAV 密码（可选）")
	socketPath := fs.String("socket", os.Getenv("SOCKET_PATH"), "管理端 Unix Socket 路径（飞牛统一网关模式；留空则监听 TCP 端口）")
	gatewayPrefix := fs.String("gateway-prefix", envDefault(os.Getenv("GATEWAY_PREFIX"), "/app/tianymount"), "飞牛统一网关前缀")
	_ = fs.Parse(args)

	// 网关模式：管理端不再占用 TCP 端口，改由飞牛网关转发到 Unix Socket。
	// WebDAV 仍监听 TCP，供飞牛文件管理等 WebDAV 客户端直连。
	gatewayBase := ""
	if *socketPath != "" {
		gatewayBase = normalizeGatewayPrefix(*gatewayPrefix)
	}

	c := newClient()
	ensureAdminPassword(c)
	// 命令行显式指定的凭据写入配置，之后以配置为准（网页端可随时修改）
	if *user != "" || *pass != "" {
		du, dp := c.WebDAVCredentials()
		if *user == "" {
			*user = du
		}
		if *pass == "" {
			*pass = dp
		}
		if err := c.SetWebDAVCredentials(*user, *pass); err != nil {
			fmt.Fprintln(os.Stderr, "保存 WebDAV 凭据失败:", err)
			os.Exit(1)
		}
	}

	// WebDAV：个人云作为根，家庭云作为 /家庭云/ 虚拟目录。
	// 只有概览页启用家庭云时才派生客户端；开关变化由 SetFamilyEnabled 重置缓存。
	var familyMu sync.Mutex
	var familyClient *cloud189.Client
	var familyGen uint64 // 换账号/换家庭时递增，丢弃网络调用期间的旧派生结果
	resetFamilyClient := func() {
		familyMu.Lock()
		familyClient = nil
		familyGen++
		familyMu.Unlock()
	}
	familyProvider := func() *cloud189.Client {
		if !c.FamilyEnabled() {
			return nil
		}
		familyMu.Lock()
		if familyClient != nil {
			c := familyClient
			familyMu.Unlock()
			return c
		}
		gen := familyGen
		familyMu.Unlock()
		// 网络调用必须在锁外：否则 FamilyList 慢响应会阻塞所有 WebDAV 请求
		_, fid := c.SpaceConfig()
		if fid == "" {
			if families, err := c.FamilyList(); err == nil && len(families) > 0 {
				fid = fmt.Sprint(families[0].FamilyID)
			}
		}
		if fid == "" {
			return nil
		}
		cli := c.ForSpace("family", fid)
		familyMu.Lock()
		if familyGen != gen {
			// 派生期间发生了账号/家庭切换，丢弃旧客户端，下次请求重试。
			familyMu.Unlock()
			return nil
		}
		if familyClient == nil {
			familyClient = cli
		}
		result := familyClient
		familyMu.Unlock()
		return result
	}
	fsys := webdavfs.NewMultiFileSystem(c, familyProvider)
	initRoot, initReadOnly := c.FileSettings()
	if initRoot != "" {
		fsys.SetBase(initRoot)
	}
	fsys.SetReadOnly(initReadOnly)
	var rootMu sync.Mutex
	lastRoot := initRoot
	adminSrv := webadmin.New(c, version)
	adminSrv.SetBasePath(gatewayBase)
	adminSrv.SetDAVPort(davPortFromAddr(*davAddr))
	if p := os.Getenv("TIANYI_LOG"); p != "" {
		adminSrv.SetLogFile(p)
	}
	fuseCtl := newFuseController(c)
	adminSrv.SetFuse(fuseCtl)
	adminSrv.SetSpaceChangeHook(func(familyID string) {
		fsys.ResetFamily()
		resetFamilyClient()
		if mf, ok := fuseCtl.(interface{ ResetFamily() }); ok {
			mf.ResetFamily()
		}
	})
	adminSrv.SetFamilyChangeHook(func(enabled bool) {
		fsys.SetFamilyEnabled(enabled)
		resetFamilyClient()
		// 开启/关闭都必须丢弃旧的家庭云 Manager；ResetFamily 会顺带卸载旧挂载。
		// 仅调用 FuseUnmountFor 可能在从未创建 Manager 时触发家庭列表网络请求。
		if mf, ok := fuseCtl.(interface{ ResetFamily() }); ok {
			mf.ResetFamily()
		} else if !enabled {
			_ = fuseCtl.FuseUnmountFor("family")
		}
	})
	adminSrv.SetRootChangeHook(func(root string, readOnly bool) {
		fsys.SetBase(root)
		fsys.SetReadOnly(readOnly)
		// 只有根目录变化才需要重新挂载；只读开关实时生效
		rootMu.Lock()
		changed := root != lastRoot
		if changed {
			lastRoot = root
		}
		rootMu.Unlock()
		if changed {
			if err := fuseCtl.FuseApplyRoot(); err != nil {
				fmt.Fprintln(os.Stderr, "FUSE 重新挂载失败:", err)
			}
		}
	})
	// 按配置自动挂载；使用可取消 context，退出时不再启动后台挂载。
	// 手动挂载会写入 auto 配置，卸载会清除，重启后行为与上次操作一致。
	mountCtx, mountCancel := context.WithCancel(context.Background())
	defer mountCancel()
	personalMP, _, personalAuto := c.FuseSettings()
	familyMP, _, familyAuto := c.FamilyFuseSettings()
	if (personalAuto && personalMP != "") || (familyAuto && familyMP != "" && c.FamilyEnabled()) {
		go func() {
			select {
			case <-mountCtx.Done():
				return
			case <-time.After(1500 * time.Millisecond):
			}
			if mountCtx.Err() != nil {
				return
			}
			// 延迟结束后重新读取配置，避免这 1.5 秒内用户操作了挂载/卸载。
			if mp, allow, auto := c.FuseSettings(); auto && mp != "" {
				if err := fuseCtl.FuseMount(mp, allow); err != nil {
					fmt.Fprintln(os.Stderr, "FUSE 自动挂载失败:", err)
				} else {
					fmt.Println("FUSE 已自动挂载到", mp)
				}
			}
			if c.FamilyEnabled() {
				if mp, allow, auto := c.FamilyFuseSettings(); auto && mp != "" {
					if err := fuseCtl.FuseMountFor("family", mp, allow); err != nil {
						fmt.Fprintln(os.Stderr, "家庭云 FUSE 自动挂载失败:", err)
					} else {
						fmt.Println("家庭云 FUSE 已自动挂载到", mp)
					}
				}
			}
		}()
	}
	davHandler := webdavfs.NewHandler(fsys, adminSrv.AuthWebDAV)
	// WebDAV 可在网页端关闭，关闭后仅保留管理页面
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.WebDAVEnabled() {
			http.Error(w, "WebDAV 服务已关闭，请在管理页面开启", http.StatusServiceUnavailable)
			return
		}
		if c.FileReadOnly() && webdavWriteMethod(r.Method) {
			http.Error(w, "目录为只读，已禁止写入", http.StatusForbidden)
			return
		}
		davHandler.ServeHTTP(w, r)
	})
	// 管理端：TCP 模式只接受 /_admin；网关模式接受 /app/<应用名>/... 并剥离前缀。
	adminHandler := adminSrv.Wrap(http.NotFoundHandler())
	if gatewayBase != "" {
		adminHandler = gatewayPrefixHandler(gatewayBase, adminHandler)
	}
	adminHTTP := &http.Server{Handler: accessLog(logKindAdmin, adminHandler), ReadHeaderTimeout: 30 * time.Second}

	var adminLn net.Listener
	var err error
	if *socketPath != "" {
		if err := os.MkdirAll(filepath.Dir(*socketPath), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "创建 Socket 目录失败:", err)
			os.Exit(1)
		}
		// 残留 Socket 会让 listen 失败，飞牛网关侧表现为 502。
		if err := os.Remove(*socketPath); err != nil && !os.IsNotExist(err) {
			fmt.Fprintln(os.Stderr, "清理旧 Socket 失败:", err)
			os.Exit(1)
		}
		adminLn, err = net.Listen("unix", *socketPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "监听 Unix Socket 失败:", err)
			os.Exit(1)
		}
		// 飞牛网关工作进程可能与应用不是同一用户，0666 是网关模式必需的；
		// 这允许任意本地用户连接本 Socket，安全边界由管理端密码保护兜底。
		// 若部署在单用户环境，可自行收紧为 0660。
		if err := os.Chmod(*socketPath, 0o666); err != nil {
			fmt.Fprintln(os.Stderr, "设置 Socket 权限失败:", err)
		}
	} else {
		adminLn, err = net.Listen("tcp", *addr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "监听管理端端口失败:", err)
			os.Exit(1)
		}
	}

	// WebDAV 端口：只提供 WebDAV，管理页路径不可达
	davHTTP := &http.Server{Addr: *davAddr, ReadHeaderTimeout: 30 * time.Second,
		Handler: accessLog(logKindDAV, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/_admin") {
				http.NotFound(w, r)
				return
			}
			gated.ServeHTTP(w, r)
		}))}

	errCh := make(chan error, 2)
	go func() { errCh <- adminHTTP.Serve(adminLn) }()
	go func() {
		err := davHTTP.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			err = fmt.Errorf("WebDAV 监听 %s 失败（端口可能被占用，可在安装向导或 -dav-addr / TIANYI_DAV_ADDR 中修改）: %w", *davAddr, err)
		}
		errCh <- err
	}()
	if gatewayBase != "" {
		fmt.Printf("飞牛统一网关管理端: %s/_admin/\n", gatewayBase)
		fmt.Printf("网关 Socket: %s\n", *socketPath)
	} else {
		fmt.Printf("网页管理端: http://%s/_admin\n", *addr)
	}
	fmt.Printf("WebDAV 服务: http://%s\n", *davAddr)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	select {
	case <-ctx.Done():
		fmt.Println("\n正在关闭服务...")
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fmt.Fprintln(os.Stderr, "服务错误:", err)
		}
	}
	// 卸载 FUSE 要快：App Center 的 stop 脚本 10 秒后会 kill -KILL。
	// 用可选接口只卸载已存在的 Manager，避免 FuseUnmountFor("family") 在
	// 没有实例时触发 FamilyList 网络请求（resty 超时 60 秒）。
	mountCancel()
	if s, ok := fuseCtl.(interface{ Shutdown() }); ok {
		s.Shutdown()
	} else {
		_ = fuseCtl.FuseUnmount()
	}
	// 两个服务并行关闭，总预算控制在 8 秒内（低于脚本的 10 秒 kill 窗口）。
	shutdownDone := make(chan struct{}, 2)
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = adminHTTP.Shutdown(c)
		shutdownDone <- struct{}{}
	}()
	go func() {
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = davHTTP.Shutdown(c)
		shutdownDone <- struct{}{}
	}()
	<-shutdownDone
	<-shutdownDone
	if *socketPath != "" {
		_ = os.Remove(*socketPath)
	}
}

func lsCmd(args []string) {
	p := ""
	if len(args) > 0 {
		p = strings.Trim(args[0], "/")
	}
	c := newClient()
	objs, err := c.ListByPath(p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "列出失败:", err)
		os.Exit(1)
	}
	for _, o := range objs {
		if o.IsDir() {
			fmt.Printf("d  %s\n", o.GetName())
		} else {
			fmt.Printf("-  %10d  %s\n", o.GetSize(), o.GetName())
		}
	}
}

// webdavWriteMethod 判断会修改数据的 WebDAV 方法
func webdavWriteMethod(m string) bool {
	switch m {
	// 常规写操作
	case "PUT", "DELETE", "MKCOL", "MOVE", "COPY", "PROPPATCH", "POST", "PATCH":
		return true
	// WebDAV 扩展方法：锁、版本、工作区、日历、ACL 等都可能改变服务端状态
	case "LOCK", "UNLOCK", "MKACTIVITY", "CHECKOUT", "CHECKIN", "MERGE",
		"MKWORKSPACE", "VERSION-CONTROL", "BASELINE-CONTROL",
		"MKCALENDAR", "ACL", "BIND", "REBIND", "UNBIND":
		return true
	}
	return false
}

func envDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// defaultDAVAddr 从环境变量推导 WebDAV 默认监听地址；TIANYI_DAV_ADDR 优先，
// TIANYI_DAV_PORT 只指定端口，便于 FPK 安装向导或容器部署避开端口冲突。
func defaultDAVAddr() string {
	if addr := strings.TrimSpace(os.Getenv("TIANYI_DAV_ADDR")); addr != "" {
		return addr
	}
	if port := strings.TrimSpace(os.Getenv("TIANYI_DAV_PORT")); port != "" {
		return ":" + port
	}
	return ":5255"
}

// davPortFromAddr 从监听地址提取 WebDAV 端口供管理页展示；无法解析时回退 5255。
func davPortFromAddr(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		port = strings.TrimSpace(strings.TrimPrefix(addr, ":"))
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "5255"
	}
	return strconv.Itoa(n)
}

// normalizeGatewayPrefix 只保留用于路由的路径前缀，去掉末尾斜杠。
func normalizeGatewayPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "/app/tianymount"
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	return strings.TrimRight(prefix, "/")
}

// gatewayPrefixHandler 处理飞牛统一网关转发的 /app/<应用名>/... 路径。
// 网关会把完整原始路径转发给 Socket，这里剥离前缀后再交给管理端路由；
// 根路径直接落到管理端首页，避免 iframe 内出现 3xx 重定向循环。
func gatewayPrefixHandler(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		strip := func(path string) {
			clone := new(http.Request)
			*clone = *r
			u := *r.URL
			u.Path = path
			u.RawPath = ""
			clone.URL = &u
			next.ServeHTTP(w, clone)
		}
		switch {
		case p == prefix, p == prefix+"/":
			strip("/_admin/")
		case strings.HasPrefix(p, prefix+"/"):
			strip(strings.TrimPrefix(p, prefix))
		case p == "/":
			strip("/_admin/")
		case strings.HasPrefix(p, "/_admin"), p == "/favicon.ico":
			// 兼容网关已剥离前缀的情况，便于本地用 curl --unix-socket 调试。
			next.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}
