# ARCH ICOM Gateway 树莓派正式安装说明

作者：ARCH 项目组（BG2GA）  
官网：https://arch.hljrsa.cn/downloads/

## 一键安装

适用于已安装原厂 Raspberry Pi OS / Debian 的 Raspberry Pi 4 或 Raspberry Pi 5，系统架构必须为 arm64。

```bash
curl -fsSL https://hljrsa.cn:50113/releases/latest/arch-icom-gateway/download.tar.gz | sudo tar -xz -C /tmp && sudo bash /tmp/arch-icom-gateway-installer/install.sh
```

安装脚本会自动安装运行依赖、Nginx、NetworkManager 组件、ALSA 工具，安装 ARCH ICOM Gateway 服务并启动 80 端口管理页。

## 首次设置

安装完成后打开树莓派 IP，例如：

```text
http://<树莓派IP>/
```

第一次访问只能从局域网或 VPN 内完成初始化。页面会要求设置 8–16 位管理密码；该密码会同时成为电台网关连接密码。首次设置不提供固定默认密码，也不再使用首次设置码。以后修改 Web 登录密码不会自动修改网关密码，网关密码可在“电台网关”中单独修改。

## USB 电台与声卡自动识别

默认连接方式为真实 USB 电台和真实 USB 声卡，不会默认进入模拟模式。未插入电台时页面显示“未连接电台”。插入 ICOM USB 设备后，软件会自动识别 `/dev/ttyUSB*` 或 `/dev/ttyACM*` 串口，并从 miniaudio 枚举结果中选择 ICOM USB Audio 录音和播放设备。

只有用户主动把串口驱动切换为“模拟电台（仅测试）”时，音频驱动才会自动切换为模拟音频。真实串口模式下不允许误用模拟音频。旧的 `/dev/ttyUSB0` 或 `USB Audio CODEC` 配置在设备名变化时会自动尝试当前检测到的 USB 设备。

## 在线升级

软件启动后会自动检查 95 更新服务器。发现新版本时，页面会显示版本说明，用户可以选择：

- 稍后提醒
- 立即更新

更新助手只接受 ARCH HTTPS 发布域，校验 SHA-256，拒绝绝对路径、上级目录和符号链接，更新完成后自动重启服务。页面会等待助手报告 `success` 后再刷新，避免把“服务暂时仍在线”误判为更新完成。

## 安全要求

远程 PTT 前必须在电台本机开启 TX Time-out Timer，并使用假负载、最低功率和人工值守。网络中断、USB 掉线、APP 被杀或树莓派崩溃时，软件无法保证 PTT OFF 指令送达电台。

管理页默认是局域网 HTTP 服务，请只在可信局域网或 VPN 内使用，不要直接暴露到公网。软件会在 HTTPS 反向代理下使用 Secure Cookie，并校验更新下载地址、SHA-256 和安装包路径；首次设置在 10 分钟窗口内只绑定到第一个打开设置页的浏览器，但这不能替代物理现场确认。

详细免责声明见 `DISCLAIMER.md`。继续安装即表示用户理解并接受免责声明与安全条款。

## 支持型号

当前界面提供 16 个 ICOM 连接档案：IC-705、IC-7100、IC-7200、IC-7300、IC-7300MK2、IC-7410、IC-7600、IC-7610、IC-7700、IC-7760、IC-7800、IC-7850、IC-7851、IC-905、IC-9100、IC-9700。

连接档案只用于填入对应的 CI-V 地址、常用串口参数和连接方式，不代表所有机型的全部菜单、频谱、双接收、卫星或扩展功能均已实现。不同机型和固件版本的菜单名称、音频路由与功能范围可能不同，请以设备说明书、实际接口和现场测试结果为准。插入 USB 后页面会显示自动识别结果；如果与当前配置不一致，可在电台参数区一键应用检测到的型号。

## 许可

本软件包含的第三方组件保留各自原始许可证。项目源码中的开源桥接部分采用 MIT License。ICOM、RS-BA1 等商标归其权利人所有。

