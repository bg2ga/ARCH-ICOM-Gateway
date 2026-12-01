# 源码说明

- 项目：ARCH ICOM Gateway
- 版本：1.0.18
- versionCode：118
- 正式源码包：`pi-gateway-source-1.0.18.tar.gz`
- SHA-256：`b42a393abb7ae65bf5a0bc08a4a9d66597c5b06273d9a44331e4549795435b54`
- 许可：MIT

GitHub 版本来自 1.0.18 正式源码包，并做了以下发布处理：

- 将示例局域网地址替换为通用占位地址。
- 不提交内部 AI 助手指令文件。
- 仅发布源码和文档，不发布 Linux 二进制、安装包或本地配置。

## 构建

需要 Go 和 C 编译器：

```bash
make check
make
```

树莓派安装与 Web 管理页说明见 `README_PI.md`，完整部署说明见 `docs/`。