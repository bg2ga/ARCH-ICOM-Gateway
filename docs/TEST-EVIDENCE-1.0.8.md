# ARCH ICOM Gateway 1.0.8 测试证据

## 构建与静态检查

- 96 Docker：`go test -count=1 ./...` 通过
- `go vet ./...` 通过
- `go test -race -count=1 ./...` 通过
- `staticcheck ./...` 通过
- `govulncheck ./...`：代码路径 0 个漏洞
- `bash -n install.sh`、`arch-icom-gateway-update`、`arch-icom-gateway-restart` 通过
- 安装包内配置模板确认不含固定默认网关密码

## 真机与 UI 验证

- 树莓派 `<树莓派测试机>` 已从 1.0.7 在线升级到 1.0.8。
- `/api/update/status` 返回 `status=success`、`installed=1.0.8`。
- `/healthz` 返回 200，网关服务在线。
- 在真实网关页保存“网关配置”成功，不再出现 `signal: terminated`。
- 服务由独立 systemd 临时单元重启；页面重新登录时显示“网关配置已保存，服务已重启，请重新登录管理页”。
- 管理页已只显示“网关密码”，不再显示默认密码提示。

## 截图

- `arch-icom-gateway-1.0.8-password-save-success.png`
- SHA-256：`596237434b6a246cffa0dc7998550e98d8f82a64186866d3e4da1f8df360aa02`

## 未执行

- 未开启真实发射。
- 未执行射频验收。
