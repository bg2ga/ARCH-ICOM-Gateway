# ARCH ICOM Gateway 1.0.18

- 修复无 `type` 属性的文本输入框未命中样式规则、被浏览器套用 2px inset 深色边框的问题。
- 为登录用户名、网络参数、电台参数等文本输入框补齐 `type="text"`。
- 通用输入框 CSS 改为覆盖所有非复选框、非单选框、非隐藏输入框。
- 只读和禁用输入框强制使用 1px 正常边框、白色背景，不再出现上边和左边发黑。
- 保留 1.0.16 的在线更新进度、自动重启和并发互斥修复。
- 版本：1.0.18 / versionCode 118

## 验证

- 96 Docker：`gofmt`、`go vet ./...`、`go test -count=1 -race ./...` 全部通过。
- 部署脚本通过 `bash -n`。
- 浏览器最终计算样式确认：客户端 CI-V、电台 CI-V、MAC 地址、连接类型均为白色背景，四边均为 `1px solid rgb(217,217,217)`，不再出现 `2px inset rgb(118,118,118)`。
- 截图：`output/playwright/arch-icom-gateway-1.0.18-radio-params.png`，SHA-256 `613B84824F445AF9271F315DABB66E81E37470A3A78C1C4705447489B15CB4E0`。
- 本轮不执行真实射频发射。
