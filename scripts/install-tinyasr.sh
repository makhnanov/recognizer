#!/usr/bin/env bash
# Downloads the TinyASR engine with one model and builds the helper process
# used by TRANSCRIBE_PROVIDER=tinyasr. Everything lands in .tinyasr/.
#
# Usage: scripts/install-tinyasr.sh [model]   (default: en-ru-uk)
set -euo pipefail

PROJECT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
DIR="$PROJECT_DIR/.tinyasr"
ENGINE="$DIR/engine"
MODEL="${1:-en-ru-uk}"
REPO="https://github.com/dkaraush/tinyasr.git"
REVISION="39021c5372df3d311c9968583c60331e03ab097b"

if ! command -v cargo >/dev/null; then
    echo "ERROR: Rust is required (cargo not found), see https://rustup.rs" >&2
    exit 1
fi

mkdir -p "$DIR"

# The repository holds over a gigabyte of models for other languages, so only
# the needed files are fetched
if [ ! -d "$ENGINE/.git" ]; then
    git init -q "$ENGINE"
    git -C "$ENGINE" remote add origin "$REPO"
fi
git -C "$ENGINE" sparse-checkout set --no-cone \
    '/src/' '/include/' '/Cargo.toml' '/README.md' '/LICENSE' \
    "/models/$MODEL.tzf.gz" '/models/silero_vad.onnx.gz'
git -C "$ENGINE" fetch -q --depth 1 --filter=blob:none origin "$REVISION"
git -C "$ENGINE" checkout -q --detach "$REVISION"

for file in "$MODEL.tzf" silero_vad.onnx; do
    gunzip -c "$ENGINE/models/$file.gz" > "$DIR/$file.tmp"
    mv "$DIR/$file.tmp" "$DIR/$file"
done

cargo build --release --manifest-path "$PROJECT_DIR/tinyasr/Cargo.toml" --target-dir "$DIR/target"
# Replaced by rename: a running helper keeps its old binary
cp "$DIR/target/release/tinyasr-helper" "$DIR/tinyasr-helper.tmp"
mv "$DIR/tinyasr-helper.tmp" "$DIR/tinyasr-helper"

echo "TinyASR is ready. Set TRANSCRIBE_PROVIDER=tinyasr in .env"
