# ARCH ICOM Gateway — 把 USB 连接的 ICOM 电台变成“网络电台”

电脑或树莓派用 USB 接 ICOM 电台，程序模拟 ICOM 网络电台的三个 UDP 端口（50001 控制 / 50002 CI-V / 50003 音频），让支持 ICOM 网络协议的客户端连接并使用 CAT、频谱瀑布和收发音频。

本项目的桥接核心源自 IC-7300，但 ARCH ICOM Gateway 客户端不是 IC-7300 专用版：管理页提供 16 个 ICOM 型号档案，按所选型号填写 CI-V、串口和 MK2 兼容参数。未做真机验证的型号只能视为兼容档案，不能视为所有菜单和扩展功能均已通过。

作者：ARCH 项目组（BG2GA）。桥接核心作者：NIM。许可：MIT（见 `LICENSE`）。核心是 Go，macOS 图形外壳是 SwiftUI；树莓派 Web 客户端与多机型档案见 `README_PI.md`。

## 能力
- 三端口会话：握手、登录、token 续期、ping、空闲包、乱序整理、双向重传、超时断开；同时只允许一个客户端操作。
- MK2 适配：CI-V 地址改写，部分 `1A 05` 菜单号和调制源取值双向翻译，0x12 天线查询本地应答。
- 频谱：把 7300 串口的 11 段 `27 00` 拼成网络电台的 497 字节单帧；可做时间插值（实测原始约 4.1 fps，默认插到 30 fps，只是显示更平滑，不增加信息）。
- 带宽优化：接收时本地应答发射类表头轮询、短时缓存慢变状态，把 115200 串口留给频谱。
- 音频：S16LE / U8 / µ-law，单双声道；用 miniaudio 重采样。
- macOS 图形程序：启停服务、电台开关机、频率/帧率/电平、日志；核心也可单独命令行运行。

## 安全，先读这里
1. **默认只读**：`radio.tx_enabled=false` 时拦下 PTT（`1C 00 01`）、CW 发报（`17`）、天调启动（`1C 01 02`），并丢弃发射音频。它不拦改频率、改菜单、开关机。
2. **DTR/RTS**：程序打开串口后会把两根线拉低，但 macOS/Linux 内核在打开的瞬间仍会拉高几毫秒（串口库文档写明，用户态避免不了），每次启动、重连、`-probe-radio` 都会发生。接真机前仍要在电台菜单里确认 **USB SEND、USB Keying（CW/RTTY）都是 OFF**，否则这个脉冲可能短暂触发发射，只读保护拦不住。
3. 打开发射前先接假负载、小功率，电台上开 TOT（发射限时）。软件在音频断开、串口重连、控制会话结束和 180 秒 PTT watchdog 触发时会强制发送 PTT OFF；程序被强杀、崩溃或 USB 完全掉线时仍发不出 PTT OFF，最终必须依赖电台自身 TOT。
4. **不要暴露到公网**：登录口令只是固定换表的混淆，后续流量不加密。数据端口只接受当前活动操作席的同一来源 IP，但这不是链路加密。远程使用请走 VPN（WireGuard、Tailscale 等）。改掉示例密码（用户名、密码各 ≤ 16 个 ASCII 字符）。
5. `1A D0..EF`（未公开的工厂/校准命令）永远拦截，不要去掉。

## 目录
| 路径 | 内容 |
|---|---|
| `cmd/icom-lan-bridge/` | 命令行入口、开关机/探测、本机管理接口 |
| `internal/protocol/` | Icom LAN 各种包的编解码、口令换表、音频编码 |
| `internal/session/` | 单个 UDP 流的会话：序号、重传、ping、超时 |
| `internal/server/` | 三个端口的业务，`bridge.go` 把它们串起来 |
| `internal/civ/` | CI-V 分帧、MK2 翻译和安全拦截（`shim.go`）、频谱拼帧与插值 |
| `internal/hal/` | 串口和音频的抽象、真实实现、模拟实现 |
| `internal/config/`、`configs/` | 配置结构、示例配置、LaunchAgent 模板 |
| `macos/`、`scripts/` | SwiftUI 外壳、打包脚本 |
| `test/` | 端到端离线测试和模拟客户端 |
| `docs/PORTING.md` | 换电台、换平台的改造指南 |
| `AGENTS.md` | 给 AI 编程助手（Claude Code、Codex 等）的工作说明 |

## 快速开始
需要 Go（版本见 `go.mod`，较新的 Go 会自动下载对应工具链）和 C 编译器。
```bash
make check        # 全部离线测试，不需要电台
make mock         # 模拟电台 + 模拟音频，客户端可先连上来试（用户名密码见示例配置）
make              # bin/icom-lan-bridge
```
接真机：
```bash
cp configs/config.example.json config.json         # 改密码，driver 按下表改成 real / malgo
bin/icom-lan-bridge -list-audio                    # 找电台 USB 声卡的名字或 UID
ls /dev/cu.usbserial* /dev/ttyUSB* 2>/dev/null     # 找电台串口
bin/icom-lan-bridge -config config.json -probe-radio   # 只读查询频率，确认串口通（会打开串口，先看“安全”第 2 条）
bin/icom-lan-bridge -config config.json
```
电台菜单：CI-V USB Port = Unlink from [REMOTE]、CI-V USB Baud Rate = 115200、CI-V Address = 94h。频谱在串口上要 115200 且 Unlink 才会输出。

客户端：选择与实际电台对应的型号档案，地址填这台电脑或树莓派的 IP，端口 50001。

### 配置
| 键 | 说明 |
|---|---|
| `bind_addr`、`control_port` / `serial_port` / `audio_port` | 监听地址和三个 UDP 端口 |
| `auth.username` / `auth.password` | 也可用环境变量 `ICOM_BRIDGE_USER` / `ICOM_BRIDGE_PASS` |
| `radio.emulated_model` / `emulated_civ_addr` / `real_civ_addr` | 冒充的型号、地址；真实电台地址 |
| `radio.enable_mk2_shim` | 地址改写和 MK2 菜单翻译；关掉后用真实地址直通（安全拦截仍在） |
| `radio.spectrum_mode` | `reassemble` 拼成单帧，`passthrough` 原样转发 |
| `radio.spectrum_interp_fps` | 插值帧率 0–60，0 = 关，只在 reassemble 下有效 |
| `radio.tx_enabled` | 是否允许发射，默认 false |
| `radio.mac_address` | 报给客户端的设备标识，任意；同一网内跑多份时要不同 |
| `serial.driver` / `device` / `baud_rate` | `mock` 或 `real`；串口掉线会自动重连 |
| `audio.driver` | `malgo`、`mock` 或 `none` |
| `audio.capture_device` / `playback_device` | 名字或 UID 的子串。有多个 “USB Audio CODEC” 时用 UID 区分 |

### macOS 图形程序
```bash
make app          # bin/IcomLanBridge.app
```
把 app 和 `config.json` 放在同一目录打开即可（也可用环境变量 `ICOM_BRIDGE_CONFIG` 指定配置）。第一次要允许麦克风权限：USB 声卡采集也归它管，没给就是静音。app 是临时签名（ad-hoc），重新编译后可能要重新授权。

想开机后台运行、不要界面：把 `configs/launchagent.plist.template` 里的 `@DIR@` 换成实际目录，存为 `~/Library/LaunchAgents/local.ic7300.lanbridge.plist`，再 `launchctl bootstrap gui/$(id -u) <该文件>`。先用图形程序把麦克风权限授好。图形程序和 LaunchAgent 二选一，会抢端口和串口。

### 命令行与本机管理接口
`-power-on` / `-power-off` / `-probe-radio` / `-list-audio` 执行完就退出。`-admin-addr 127.0.0.1:50010` 打开只允许回环地址的 HTTP 接口：`GET /status`、`POST /power/on`、`POST /power/off`（无认证，本机任何程序都能调）。

## 现状和限制
- 自动测试覆盖：kappanhang、wfview 两种连接顺序、CAT 翻译与拦截、频谱拼帧/插值、48k 与 µ-law 音频、错误口令、断线重连、发射音频回环；全部基于模拟电台，不代替真机验证。
- MK2 兼容层只翻译 `shim.go` 中明确列出的菜单；未映射的 `1A 05` 读写会被本地 NAK 拦截，不会原样写入实体电台。
- 登录口令换表和数据端口授权是为了兼容 ICOM 协议；它们不是链路加密机制，远程使用必须走可信 VPN。

## 文档与发布信息

- [ARCH ICOM Gateway 1.0.18 发布说明](docs/RELEASE-1.0.18.md)
- [1.0.18 测试证据](docs/TEST-EVIDENCE-1.0.18.md)
- [使用与安装说明 PDF](docs/ARCH-ICOM-Gateway-使用与安装说明-2026.12.pdf)
- [换电台与跨平台移植说明](docs/PORTING.md)
