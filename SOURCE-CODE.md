# 源码说明

- 项目：ARCH ICOM Gateway
- 版本：1.0.8
- versionCode：108
- 正式源码包：`pi-gateway-source-1.0.8.tar.gz`
- SHA-256：`e159870cdeb169d7e3ca7d64d2d8b75912669009942b5ff789ca0123b4433bfb`
- 许可：MIT

GitHub 版本来自 1.0.8 正式源码包，并做了以下发布处理：

- 将示例局域网地址替换为通用占位地址。
- 不提交内部 AI 助手指令文件。
- 仅发布源码和文档，不发布 Linux 二进制、安装包或本地配置。

## 构建

需要 Go 和 C 编译器。离线检查和构建：

```bash
make check
make
```

树莓派安装与 Web 管理页说明见 `README_PI.md`，完整部署说明见 `docs/`。