# ARCH ICOM Gateway 1.0.15

- 更新助手改回独立 systemd transient unit，避免 setsid 进程仍留在网关 service cgroup 内被重启杀死。
- 更新助手保持 LF 换行，修复此前 CRLF 导致 systemd-run 参数异常的问题。
- 更新接口等待新状态写入后才确认启动成功。
- Web 更新弹窗显示阶段进度，成功后刷新页面，不再重复弹出同一版本。
- 版本：1.0.15 / versionCode 115
