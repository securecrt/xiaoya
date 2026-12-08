#!/usr/bin/env bash
set -euo pipefail

HOST="${1:-root@10.0.0.110}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if [ ! -f "$ROOT_DIR/dist/xiaoya-kws" ] || [ ! -f "$ROOT_DIR/dist/kws-lib/libsherpa-onnx-c-api.so" ]; then
  echo "KWS artifacts missing, building first..."
  "$ROOT_DIR/scripts/build-kws.sh"
fi

echo "[1/3] Preparing /data/bin, /data/lib, /data/kws on $HOST..."
ssh "$HOST" "mkdir -p /data/bin /data/lib /data/kws"

echo "[2/3] Uploading xiaoya-kws & shared libraries..."
ssh "$HOST" "cat > /data/bin/xiaoya-kws.new && mv /data/bin/xiaoya-kws.new /data/bin/xiaoya-kws && chmod +x /data/bin/xiaoya-kws" < "$ROOT_DIR/dist/xiaoya-kws"
for f in "$ROOT_DIR"/dist/kws-lib/*.so; do
  name="$(basename "$f")"
  echo "  -> /data/lib/$name"
  ssh "$HOST" "cat > /data/lib/${name}.new && mv /data/lib/${name}.new /data/lib/${name} && chmod 755 /data/lib/${name}" < "$f"
done

echo "[3/3] Uploading int8 Chinese KWS model..."
for f in "$ROOT_DIR"/dist/kws-model/*; do
  name="$(basename "$f")"
  echo "  -> /data/kws/$name"
  ssh "$HOST" "cat > /data/kws/${name}.new && mv /data/kws/${name}.new /data/kws/${name}" < "$f"
done

ssh "$HOST" "ls -lh /data/bin/xiaoya-kws /data/lib /data/kws"
