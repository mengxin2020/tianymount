# tianymount

天翼云盘挂载工具：把个人云和家庭云通过 WebDAV / FUSE 暴露给 NAS、播放器和下载器使用，支持扫码登录、目录读写、CAS 秒传、统一根目录与只读保护。

## 架构支持

| 目标 | Go 架构 | FPK 平台 | 产物 |
|---|---|---|---|
| x86-64 | `linux/amd64` | `x86` | `tianymount_<version>_x86.fpk` |
| ARM64 | `linux/arm64` | `arm` | `tianymount_<version>_arm.fpk` |

FPK 内的生命周期脚本会按 `uname -m` 自动选择对应二进制；两个包分别只携带本架构的二进制，避免装错架构后启动失败。

## 构建

需要 Go 1.24+ 和 Python 3。

```bash
# 同时构建 x86 与 ARM64 的二进制和 FPK
bash scripts/build.sh

# 只构建 ARM64
bash scripts/build.sh --arch arm64
```

产物在 `build/`：

- `tianyi-mount-linux-amd64`
- `tianyi-mount-linux-arm64`
- `tianymount_<version>_x86.fpk`
- `tianymount_<version>_arm.fpk`

也可以只编译 Go 二进制：

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -ldflags "-s -w -X main.version=$(cat VERSION)" \
  -o build/tianyi-mount-linux-arm64 .
```

## 运行

```bash
# 扫码登录
./tianyi-mount-linux-arm64 login

# 启动服务：8055 管理端，5255 WebDAV
./tianyi-mount-linux-arm64 webdav -addr :8055 -dav-addr :5255

# 挂载为本地目录（需要 /dev/fuse）
./tianyi-mount-linux-arm64 fuse -mount /mnt/tianyi
```

管理页面：`http://<NAS IP>:8055/_admin`。  
WebDAV 地址：`http://<NAS IP>:5255`。

家庭云默认关闭。在管理页「概览」中勾选「启用家庭云」后，才会显示家庭云容量、文件面板、FUSE 挂载设置，以及 WebDAV 根目录下的 `/家庭云/`。关闭时会自动卸载家庭云挂载点。

## 环境变量

| 变量 | 说明 | 默认值 |
|---|---|---|
| `TIANYI_CONFIG` | 配置文件路径 | `~/.tianyi-mount.json` |
| `TIANYI_TMPDIR` | 上传临时目录 | 系统临时目录 |
| `TIANYI_USER` | WebDAV 用户名 | 空（不校验） |
| `TIANYI_PASS` | WebDAV 密码 | 空（不校验） |
| `TIANYI_LOG` | 日志文件路径 | 标准输出 |

## 目录结构

- 根目录：Go 命令行入口与构建脚本
- `internal/cloud189/`：天翼云盘 API、登录、文件操作与上传
- `internal/webdav/`：WebDAV 文件系统与个人云/家庭云分流
- `internal/fusemount/`：FUSE 文件系统
- `internal/webadmin/`：网页管理端，HTML 通过 `go:embed` 编译进二进制
- `packaging/`：FPK 图标、生命周期脚本、配置与清单模板
- `scripts/`：二进制与 FPK 构建脚本

## 许可与免责声明

本项目采用 [GNU AGPL-3.0](LICENSE) 授权；上游来源与第三方依赖说明见 [NOTICE.md](NOTICE.md)。使用前请阅读 [DISCLAIMER.md](DISCLAIMER.md)，了解非官方声明、合规使用要求、数据风险与责任限制。

## 安全说明

登录 token、WebDAV 密码和管理页密码只保存在本机配置文件中。不要把配置文件、token 或 NAS 上导出的用户数据提交到仓库。安装向导中的默认 WebDAV 凭据仅用于首次安装，请在管理页修改。
