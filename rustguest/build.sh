#!/bin/sh
# Builds the Rust guest into pkg/main.wasm using the private toolchain in .toolchain/root.
set -e
here=$(cd "$(dirname "$0")" && pwd)
"$here/.toolchain/root/bin/rustc" --edition 2021 --target wasm32-wasip1 \
  -C opt-level=3 -C strip=symbols -C panic=abort \
  "$here/main.rs" -o "$here/pkg/main.wasm"
ls -l "$here/pkg/main.wasm"
