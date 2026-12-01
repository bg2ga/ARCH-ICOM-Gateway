#!/bin/bash
set -euo pipefail

if [ "$(id -u)" -ne 0 ]; then
  echo "请使用 sudo 运行本安装脚本" >&2
  exit 1
fi

PKG_DIR="$(cd "$(dirname "$0")" && pwd)"
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/arch-icom-gateway-install.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT
APP_DIR=/opt/arch-icom-gateway
ETC_DIR=/etc/arch-icom-gateway
SERVICE=arch-icom-gateway.service
ARCH_UPDATE="${ARCH_UPDATE:-0}"
APP_USER="${SUDO_USER:-}"
if [ -z "$APP_USER" ] || [ "$APP_USER" = "root" ]; then
  APP_USER="$(id -nu 1000 2>/dev/null || echo pi)"
fi
if ! id "$APP_USER" >/dev/null 2>&1; then
  echo "找不到运行用户：$APP_USER" >&2
  exit 1
fi
APP_GROUP="$(id -gn "$APP_USER")"
VERSION="$(tr -d '\r\n' < "$PKG_DIR/VERSION" 2>/dev/null || true)"
[ -n "$VERSION" ] || VERSION="1.0.0"

echo "ARCH ICOM Gateway 安装版本：$VERSION"
echo "运行用户：$APP_USER:$APP_GROUP"

if [ "$ARCH_UPDATE" != "1" ]; then
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -y
  apt-get install -y ca-certificates curl tar gzip alsa-utils network-manager nginx avahi-daemon
  # Debian 12 使用 libasound2；Debian 13 可能提供 libasound2t64 过渡包。
  apt-get install -y libasound2 || apt-get install -y libasound2t64
fi

for g in dialout audio netdev; do
  if getent group "$g" >/dev/null 2>&1; then
    usermod -aG "$g" "$APP_USER" || true
  fi
done

install -d -o "$APP_USER" -g "$APP_GROUP" -m 0750 "$APP_DIR" "$ETC_DIR"
install -o "$APP_USER" -g "$APP_GROUP" -m 0755 "$PKG_DIR/arch-icom-gateway" "$APP_DIR/arch-icom-gateway"
printf '%s\n' "$VERSION" > "$APP_DIR/VERSION"
chown "$APP_USER:$APP_GROUP" "$APP_DIR/VERSION"

if [ ! -f "$ETC_DIR/config.json" ]; then
  install -o "$APP_USER" -g "$APP_GROUP" -m 0600 "$PKG_DIR/config.json" "$ETC_DIR/config.json"
  GENERATED_PASSWORD="$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n' | cut -c1-16)"
  if [ -z "$GENERATED_PASSWORD" ]; then
    echo "无法生成网关初始密码" >&2
    exit 1
  fi
  sed -i "s/__ARCH_GENERATE__/$GENERATED_PASSWORD/" "$ETC_DIR/config.json"
fi

sed -e "s/@APP_USER@/$APP_USER/g" -e "s/@APP_GROUP@/$APP_GROUP/g" "$PKG_DIR/arch-icom-gateway.service" > "$TMP_DIR/arch-icom-gateway.service"
install -o root -g root -m 0644 "$TMP_DIR/arch-icom-gateway.service" "/etc/systemd/system/$SERVICE"
sed -e "s/@APP_USER@/$APP_USER/g" "$PKG_DIR/arch-icom-gateway.sudoers" > "$TMP_DIR/arch-icom-gateway.sudoers"
install -o root -g root -m 0440 "$TMP_DIR/arch-icom-gateway.sudoers" /etc/sudoers.d/arch-icom-gateway
visudo -cf /etc/sudoers.d/arch-icom-gateway >/dev/null
install -o root -g root -m 0755 "$PKG_DIR/arch-icom-gateway-update" /usr/local/sbin/arch-icom-gateway-update
install -o root -g root -m 0755 "$PKG_DIR/arch-icom-gateway-restart" /usr/local/sbin/arch-icom-gateway-restart

install -o root -g root -m 0644 "$PKG_DIR/arch-icom-gateway.nginx" /etc/nginx/sites-available/arch-icom-gateway
ln -sfn /etc/nginx/sites-available/arch-icom-gateway /etc/nginx/sites-enabled/arch-icom-gateway
# 原厂 nginx 默认站点也监听 80，会与 ARCH 的 default_server 冲突。
if [ -L /etc/nginx/sites-enabled/default ] || [ -f /etc/nginx/sites-enabled/default ]; then
  rm -f /etc/nginx/sites-enabled/default
fi

systemctl daemon-reload
systemctl enable nginx >/dev/null 2>&1 || true
systemctl restart nginx
systemctl enable "$SERVICE" >/dev/null 2>&1 || true
if [ "$ARCH_UPDATE" = "1" ]; then
  echo "restarting" > /run/arch-icom-gateway-update.status
fi
systemctl restart "$SERVICE"
sleep 2

IP_ADDR="$(hostname -I 2>/dev/null | awk '{print $1}')"
[ -n "$IP_ADDR" ] || IP_ADDR="树莓派IP"
echo
echo "============================================================"
echo "ARCH ICOM Gateway 安装完成"
echo "管理页面：http://$IP_ADDR/"
echo "版本：$VERSION"
echo "服务：$(systemctl is-active $SERVICE 2>/dev/null || true)"
echo "============================================================"
if [ ! -f "$ETC_DIR/web.json" ]; then
  echo "首次打开页面后，请直接设置管理用户名和密码。"
  echo "首次设置仅允许从局域网或 VPN 内完成。"
fi
echo "安装日志：journalctl -u $SERVICE -n 100 --no-pager"
echo "更新日志：/var/log/arch-icom-gateway-update.log"
echo "网关连接密码：请在管理页的“电台网关”中查看或修改。"

