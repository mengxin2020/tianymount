# tianymount

`tianymount` 是一个面向飞牛 NAS 的天翼云盘挂载工具。它把天翼云盘账户映射为 WebDAV 服务和本地 FUSE 目录，并提供网页管理端完成登录、文件管理、挂载和运行状态查看。

## 功能

- 天翼云盘扫码登录，也支持账号密码和 Token 导入
- WebDAV 访问：个人云作为根目录，启用家庭云后可通过 `/家庭云/` 访问
- FUSE 本地挂载：个人云与家庭云各自独立挂载点
- 网页管理端：登录、文件浏览/上传/下载/重命名/移动/删除、容量、日志和设置
- 飞牛统一网关：管理端接入 `/app/tianymount`，复用 NAS 域名与登录态（HTTP/HTTPS 门户均可用）
- CAS 秒传，上传失败自动回退普通上传
- 统一根目录限制与只读保护
- 家庭云默认关闭；开启后才显示家庭云文件、设置、容量和 WebDAV 目录，关闭时不会查询家庭云信息
- 支持 x86-64 与 ARM64 架构

## 架构支持

| 设备架构 | Go 架构 | FPK 平台 | 安装包 |
|---|---|---|---|
| x86-64 | `linux/amd64` | `x86` | `tianymount_<version>_x86.fpk` |
| ARM64 / aarch64 | `linux/arm64` | `arm` | `tianymount_<version>_arm.fpk` |

安装包只携带对应架构的二进制。FPK 生命周期脚本会按 `uname -m` 选择正确的程序。

## 下载

当前版本：**1.0.3**

- [GitHub Releases（v1.0.3）](https://github.com/mengxin2020/tianymount/releases/tag/v1.0.3)
- [备用下载页](https://tianymount-fpk-download.app.workbuddy.host/?sharecode=KDNK3KAGUY)

两个安装包均在 Release 页面提供 SHA-256 校验值，下载后建议核对。

## 安装

1. 从 [Releases](https://github.com/mengxin2020/tianymount/releases) 下载与设备架构匹配的 1.0.3 FPK（`tianymount_1.0.3_x86.fpk` 或 `tianymount_1.0.3_arm.fpk`）。
2. 在飞牛 NAS 的「应用中心」中选择「手动安装应用」，上传 FPK。
3. 安装后打开桌面图标进入管理页（`https://<NAS 地址>/app/tianymount/`），使用天翼云盘 App 扫码登录。
4. 在飞牛「文件管理 → 添加远程存储 → WebDAV」中填写：
   - 地址：`http://<NAS IP>:5255`
   - 用户名/密码：安装向导中设置的 WebDAV 凭据，或管理页中修改后的凭据
5. 如需使用家庭云，在管理页「概览」勾选「启用家庭云」。启用后 WebDAV 地址为 `http://<NAS IP>:5255/家庭云/`。


## 访问方式与端口

FPK 安装后采用飞牛**统一网关模式**：

| 入口 | 地址 | 说明 |
|---|---|---|
| 网页管理端 | `https://<NAS 地址>/app/tianymount/` | 由 fnOS 校验登录态后转发到应用 Socket，无需开放独立端口 |
| WebDAV | `http://<NAS IP>:5255` | 独立 TCP 端口，供飞牛文件管理及其他 WebDAV 客户端直连 |

网关模式下管理端监听 `${TRIM_APPDEST}/app.sock`（入口声明 `gatewayPrefix=/app/tianymount`、`gatewaySocket=app.sock`），不再监听 8055。应用自身的 `/_admin` 路由与前端请求会自动加上网关前缀；页面资源与 API 均保持在 `/app/tianymount` 下，可同时兼容 HTTP 与 HTTPS 门户。

WebDAV 客户端必须带 NAS 登录会话才能走网关，因此仍保留 5255 直连端口；该端口有自己的 WebDAV 用户名/密码认证。要求 fnOS 1.2.0 及以上。

直接运行二进制时仍可使用原来的双端口模式：

```
./tianyi-mount-linux-amd64 webdav -addr :8055 -dav-addr :5255
```

## 在线更新

管理页「设置 → 在线更新」会在登录管理页面后检查最新版本，并下载当前架构的 FPK。更新会校验 FPK 大小、SHA-256（若 Release 提供）、manifest 版本、`app.tgz` MD5，以及解出程序的 ELF 架构，然后原子替换当前程序；FPK 安装会自动重启服务，直接运行二进制的部署需手动重启。

注意：在线更新只替换程序，不会更新生命周期脚本、`ui/config` 中的网关入口与 manifest。若从旧端口模式升级到统一网关模式，需要在应用中心重新安装 FPK 才能让 `/app/tianymount` 入口生效。

## 命令行使用

二进制可直接运行，不依赖 FPK：

```bash
# 扫码登录
./tianyi-mount-linux-arm64 login

# 启动 WebDAV 与管理端（双端口模式）
./tianyi-mount-linux-arm64 webdav -addr :8055 -dav-addr :5255

# 飞牛统一网关模式：管理端走 Unix Socket，WebDAV 仍监听 5255
./tianyi-mount-linux-arm64 webdav \
  -socket /var/apps/tianymount/target/app.sock \
  -gateway-prefix /app/tianymount -dav-addr :5255

# FUSE 挂载（需要 /dev/fuse 和相应权限）
./tianyi-mount-linux-arm64 fuse -mount /mnt/tianyi

# 查看目录
./tianyi-mount-linux-arm64 ls /

# 查看版本
./tianyi-mount-linux-arm64 version
```

FUSE 的 `allow_other` 按管理页配置生效，默认关闭。需要飞牛文件管理器以普通用户身份读写时，请在挂载时勾选「允许其他用户访问」，并确保系统已开启 `user_allow_other`。

### 关于飞牛应用中心的文件授权

fnOS 1.2 及以上的应用中心使用 Windows ACL / Trim ACL 管理「可访问文件」。FUSE 挂载点对外表现为普通 POSIX ACL 路径，因此**不能直接在应用中心的「可访问文件」中单独添加 FUSE 挂载目录**，会提示 `POSIX ACL paths do not support application authorization or wizard configuration`。

这属于 fnOS 的权限机制限制，不是 `chmod 777` 或 `allow_other` 能解决的问题。若需要让「飞牛音乐」等应用读取天翼云盘文件，请优先使用以下方式：

1. 在飞牛「文件管理 → 远程挂载 → WebDAV」中挂载本服务的 `5255` 端口，再把该远程挂载目录授权给应用；
2. 将 FUSE 挂载到目标应用**已经授权**的文件夹内，并把该已授权文件夹作为应用的媒体库路径。

FUSE 挂载点本身仍可通过飞牛文件管理器、SSH/命令行和第三方工具直接访问。

## 环境变量

| 变量 | 说明 | 默认值 |
|---|---|---|
| `TIANYI_CONFIG` | 配置文件路径 | `~/.tianyi-mount.json` |
| `TIANYI_TMPDIR` | 上传临时目录 | 系统临时目录 |
| `TIANYI_USER` | WebDAV 用户名 | 空，表示不启用认证 |
| `TIANYI_PASS` | WebDAV 密码 | 空 |
| `TIANYI_ADMIN_PASS` | 管理端密码，仅配置为空时写入 | 空；启动网页服务时自动生成随机密码并写入配置文件 |
| `TIANYI_LOG` | 日志文件路径 | 标准输出 |
| `SOCKET_PATH` | 管理端 Unix Socket 路径（等同 `-socket`，非空即启用网关模式） | 空 |
| `GATEWAY_PREFIX` | 飞牛统一网关前缀（等同 `-gateway-prefix`） | `/app/tianymount` |

## 从源码构建

需要 Go 1.24+ 和 Python 3。

```bash
# 构建 x86 与 ARM64 的二进制和 FPK
bash scripts/build.sh

# 只构建 ARM64
bash scripts/build.sh --arch arm64
```

产物位于 `build/`：

- `tianyi-mount-linux-amd64`
- `tianyi-mount-linux-arm64`
- `tianymount_<version>_x86.fpk`
- `tianymount_<version>_arm.fpk`

也可以单独编译：

```bash
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -ldflags "-s -w -X main.version=$(cat VERSION)" \
  -o build/tianyi-mount-linux-arm64 .
```

## 项目结构

- `internal/cloud189/`：天翼云盘 API、登录、文件操作、家庭云与上传
- `internal/webdav/`：WebDAV 文件系统与个人云/家庭云分流
- `internal/fusemount/`：FUSE 文件系统
- `internal/webadmin/`：网页管理端，HTML 通过 `go:embed` 编译进二进制
- `packaging/`：FPK 图标、生命周期脚本、配置与清单模板
- `scripts/`：二进制与 FPK 构建脚本

## 安全与隐私

登录 token、WebDAV 密码和管理页密码只保存在本机配置文件中。请不要提交、上传或分享配置文件。账号密码登录仅用于换取 token，换取成功后不再持久化密码。

管理端不允许无密码访问，安装时建议显式设置，留空会在首次启动时生成随机初始密码并写入配置文件（日志中不再打印明文，请从该文件读取 `admin_pass`）。

## 许可与免责声明

本项目采用 [GNU AGPL-3.0](LICENSE) 授权。上游来源与依赖说明见 [NOTICE.md](NOTICE.md)，使用前请阅读 [DISCLAIMER.md](DISCLAIMER.md)。本项目不是中国电信或天翼云盘的官方产品。
