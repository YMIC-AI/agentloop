#!/usr/bin/env bash
# 交叉编译各平台的 agentloopd，gzip 后放进 sdk/bin 供 go:embed；新增平台要同时加 sdk/embed_<os>_<arch>.go。
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
out="$root/sdk/bin"
mkdir -p "$out"
cd "$root"
for target in linux/amd64 linux/arm64 windows/amd64; do
  os=${target%/*} arch=${target#*/} ext=
  [ "$os" = windows ] && ext=.exe
  bin="$out/agentloopd-$os-$arch$ext"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags='-s -w' -o "$bin" ./cmd/agentloopd
  gzip -9 -n -f "$bin"
  echo "built $bin.gz"
done
