#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

CACHE_DIR="$ROOT_DIR/.cache/sherpa-onnx"
SHERPA_VER="2.0.3"
LIB_TAR="sherpa-onnx-v${SHERPA_VER}-linux-aarch64-shared-cpu-lib.tar.bz2"
MODEL_DIR_NAME="sherpa-onnx-kws-zipformer-wenetspeech-3.3M-2024-01-01"
MODEL_TAR="${MODEL_DIR_NAME}.tar.bz2"

mkdir -p "$CACHE_DIR" dist/kws-lib dist/kws-model "$CACHE_DIR/include/sherpa-onnx/c-api"

if [ ! -f "$CACHE_DIR/$LIB_TAR" ]; then
  echo "[1/4] Downloading sherpa-onnx v${SHERPA_VER} aarch64 shared libs..."
  curl -fL "https://github.com/k2-fsa/sherpa-onnx/releases/download/v${SHERPA_VER}/${LIB_TAR}" -o "$CACHE_DIR/$LIB_TAR"
fi

if [ ! -f "$CACHE_DIR/include/sherpa-onnx/c-api/c-api.h" ]; then
  echo "[1/4] Downloading sherpa-onnx v${SHERPA_VER} c-api.h..."
  curl -fL "https://raw.githubusercontent.com/k2-fsa/sherpa-onnx/v${SHERPA_VER}/sherpa-onnx/c-api/c-api.h" -o "$CACHE_DIR/include/sherpa-onnx/c-api/c-api.h"
fi

if [ ! -f "$CACHE_DIR/$MODEL_TAR" ]; then
  echo "[1/4] Downloading WenetSpeech 3.3M Chinese KWS model..."
  curl -fL "https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/${MODEL_TAR}" -o "$CACHE_DIR/$MODEL_TAR"
fi

echo "[2/4] Extracting shared libraries & int8 KWS model..."
rm -rf "$CACHE_DIR/lib_extract" "$CACHE_DIR/model_extract"
mkdir -p "$CACHE_DIR/lib_extract" "$CACHE_DIR/model_extract"
tar -xjf "$CACHE_DIR/$LIB_TAR" -C "$CACHE_DIR/lib_extract"
tar -xjf "$CACHE_DIR/$MODEL_TAR" -C "$CACHE_DIR/model_extract"

LIB_SRC_DIR="$(find "$CACHE_DIR/lib_extract" -maxdepth 3 -type d -name lib | head -n 1)"
MODEL_SRC_DIR="$CACHE_DIR/model_extract/$MODEL_DIR_NAME"

cp -f "$LIB_SRC_DIR/libonnxruntime.so" "$LIB_SRC_DIR/libsherpa-onnx-c-api.so" dist/kws-lib/
cp -f \
  "$MODEL_SRC_DIR/encoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx" \
  "$MODEL_SRC_DIR/decoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx" \
  "$MODEL_SRC_DIR/joiner-epoch-12-avg-2-chunk-16-left-64.int8.onnx" \
  "$MODEL_SRC_DIR/tokens.txt" \
  dist/kws-model/

echo "[3/4] Cross-compiling cmd/xiaoya-kws/main.c for aarch64 (glibc <= 2.23)..."
docker run --rm \
  -v "$ROOT_DIR:/src" \
  -w /src \
  ubuntu:16.04 \
  bash -c '
    set -e
    apt-get update -qq
    DEBIAN_FRONTEND=noninteractive apt-get install -y -qq gcc-aarch64-linux-gnu >/dev/null
    aarch64-linux-gnu-gcc -O2 -Wall -Wextra \
      -I.cache/sherpa-onnx/include \
      cmd/xiaoya-kws/main.c \
      -Ldist/kws-lib -lsherpa-onnx-c-api -lm \
      -Wl,-rpath-link,dist/kws-lib \
      -Wl,-rpath,/data/lib \
      -s -o dist/xiaoya-kws
  '

echo "[4/4] Verifying ABI & artifact sizes..."
file dist/xiaoya-kws
readelf -V dist/xiaoya-kws | grep -oE 'GLIBC_[0-9.]+' | sort -uV
ls -lh dist/xiaoya-kws dist/kws-lib dist/kws-model
