#!/usr/bin/env bash
set -euo pipefail

HOST="${1:-root@10.0.0.110}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT_DIR/dist/xiaoya-ai"

if [ ! -f "$BIN" ]; then
  echo "Binary not found at $BIN, building first..."
  "$ROOT_DIR/scripts/build.sh"
fi

echo "[1/4] Stopping existing xiaoya-ai & Rokid services on $HOST..."
ssh "$HOST" "killall xiaoya-ai 2>/dev/null || true; sleep 1; killall -9 xiaoya-ai arecord pacat 2>/dev/null || true; \
  for svc in light.service lumenflinger.service turenproc.service activation.service zygote.service \
             cmccmqtt.service mqtt.service homebase.service voiceip.service track.service \
             pivotdb.service servicemanager.service ota.timer; do \
    systemctl stop \"\$svc\" 2>/dev/null || true; \
  done; \
  mkdir -p /data/bin /data/xiaoya /data/burn-in"

if [ -f /usr/share/zoneinfo/America/Los_Angeles ]; then
  ssh "$HOST" "mkdir -p /data/zoneinfo && cat > /data/zoneinfo/America_Los_Angeles && \
    (grep -q 'zoneinfo/Asia/Shanghai' /proc/mounts || mount --bind /data/zoneinfo/America_Los_Angeles /etc/localtime)" < /usr/share/zoneinfo/America/Los_Angeles
fi

ssh "$HOST" "mkdir -p /data/etc && printf '[Time]\nNTP=time.google.com time.cloudflare.com pool.ntp.org\nFallbackNTP=0.pool.ntp.org 1.pool.ntp.org\n' > /data/etc/timesyncd.conf && \
  (grep -q ' /etc/systemd/timesyncd.conf ' /proc/mounts || mount --bind /data/etc/timesyncd.conf /etc/systemd/timesyncd.conf)"

echo "[2/4] Uploading /data/bin/xiaoya-ai and /data/burn-in/burn.sh..."
ssh "$HOST" "cat > /data/bin/xiaoya-ai.new" < "$BIN"
ssh "$HOST" "cat > /data/burn-in/burn.sh" < "$ROOT_DIR/scripts/burn.sh"
ssh "$HOST" "mv /data/bin/xiaoya-ai.new /data/bin/xiaoya-ai && chmod +x /data/bin/xiaoya-ai /data/burn-in/burn.sh"

echo "[3/4] Starting xiaoya-ai..."
ssh "$HOST" "export HOME=/root PATH=/data/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin; \
  nohup /data/bin/xiaoya-ai -addr :8080 -config /data/xiaoya/config.json >/tmp/xiaoya-ai.log 2>&1 </dev/null &"

sleep 2
echo "[4/4] Checking process and log..."
ssh "$HOST" "ps | grep xiaoya-ai | grep -v grep; echo '---'; cat /tmp/xiaoya-ai.log"
