# 改造指南

## 0. 先跑通
```bash
make check && make mock
```
`make mock` 起来后用你的客户端连一次，能看到频率和瀑布再往下改。每改一步都跑 `make check`。

## 1. 数据通路
```
客户端 ─50001─▶ server/control.go   登录、能力、占用状态
       ─50002─▶ server/serial.go ─▶ civ.Shim.ClientToRadio ─▶ 写队列 ─▶ hal.SerialPort ─▶ 电台
       ◀────── 会话/重传 ◀─ 插值 ◀─ 拼帧 ◀─ RadioToClient ◀─ 分帧 ◀───────────────────┘
       ─50003─▶ server/audio.go  ◀─▶ 编解码 ◀─▶ hal.AudioEngine ◀─▶ USB 声卡
```
改造时通常只动 `civ/`（电台差异）和 `hal/`（平台差异）；`protocol/`、`session/` 是和客户端兼容的部分，能不动就不动。

## 2. 换电台
1. 查清：CI-V 地址、USB 波特率、有没有频谱输出（`27 00`）及格式、`1A 05` 菜单表、开机唤醒前导长度。
2. 选冒充的型号：选一台**客户端认识、原生带网口、命令集和你的电台最接近**的。`emulated_civ_addr` 填它的地址，`real_civ_addr` 填真实地址。
3. 翻译：`civ/shim.go` 的 `ClientToRadio` 和 `RadioToClient` 里 `1A 05` 那两段、`mk2ModInputTo7300` / `ic7300ModInputToMK2`、0x12 应答都是 7300↔MK2 专用的。别的电台要整段换，**不要留着 7300 的菜单号**，否则会写错菜单。`Shim` 是接口，建议新写一个实现，在 `server/bridge.go` 的 `NewBridge` 里替换（`IsInTX` 也要有）。
4. 不做型号伪装：`enable_mk2_shim=false`，同时把 `emulated_civ_addr` 设成和 `real_civ_addr` 一样。注意 `makeNAK` 之外的本地应答、发射状态跟踪都按 `EmulatedAddr` 判断。
5. 频谱：`civ/scope.go` 只拼 11 段的；`civ/interp.go` 按 475 点、幅度 0–160、497 字节写死。点数或段数不同要一起改。没有频谱的电台设 `spectrum_interp_fps=0`。
6. 安全拦截：`isDangerousFactoryCmd` 和 `isTransmitCmd` 必须留在最前面。新电台若有别的发射命令（例如语音/CW 存储播放），补进 `isTransmitCmd` 并加测试。
7. 模拟电台 `hal/serial_mock.go` 同步改成新电台的应答，离线测试才有意义。
8. 开机前导：`shim.go` 里 150 个、`bridge.go` 和 `main.go` 里 160 个 0xFE，按 115200 估的；波特率不同要调。

## 3. 换平台
- **Linux**（树莓派等）：本机 `go build` 就带音频（miniaudio 走 ALSA/PulseAudio，需要 C 编译器）。交叉编译带音频要对应的 C 工具链；只要 CAT 和频谱用 `make linux-cat`，配置里 `audio.driver` 设 `none`。用户要在 `dialout`、`audio` 组。作者没有在 Linux 真机上跑过。
- **Windows**：串口库和 miniaudio 都支持，没试过；`device` 填 COM 口。
- **换音频后端**：实现 `hal.AudioEngine` 三个方法，PCM 统一 S16LE，`StartRX` 每次回调一帧 20 ms。
- **网络串口**（电台接在另一台机器上）：实现 `hal.SerialPort` 五个方法即可。

## 4. 验证顺序
1. `make check`。
2. 真机只读：`tx_enabled=false`，核对频率、模式、S 表、瀑布中心和带宽、收音。
3. 日志：`log_level=debug` 会打印双向 CI-V 和 `radio returned FA (NAK)`。翻译不对的命令基本都会在这里露出来。
4. 稳定性：挂几小时，拔插 USB、断网再连，看能否恢复。
5. 发射：假负载、小功率、电台 TOT 打开，先验证 PTT 能收回（正常断开、直接断网、退出程序），再看音频电平。

## 5. 踩过的坑
- 登录应答在 50001 上的序号必须是 1（kappanhang 要求），所以空闲包要等登录应答之后才开始（`DelayIdleUntilTracked`）。
- 应答连接请求时先发 Status(0x50) 再发 ConnInfo(0x90)，两类客户端分别认其中一个。
- 音频流不发 16 字节空闲包。
- 客户端会一次连发好几条表头轮询，直接灌给 7300 会丢，所以写队列里逐条等应答或最多 12 ms。
- 重传请求找不到缓存包时，回一个同序号的空闲包，否则对端会一直卡着等。
- macOS 没给麦克风权限不报错，只是全零；看 `/status` 的 `rx_peak` 是否一直为 0。
- 多台电台都叫 “USB Audio CODEC”，用 UID 区分，别用默认设备。
- DTR/RTS：`hal/serial_real.go` 用 `InitialStatusBits` 设成两位都低，不要去掉；打开瞬间的脉冲见 README “安全”。如果你的 USB 转串口线靠 DTR/RTS 供电或使能，要另想办法。没有 modem 控制线的虚拟串口（pty、socat）会因此打开失败。
