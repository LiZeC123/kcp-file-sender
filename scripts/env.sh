#!/usr/bin/env bash
# 把工具链缓存重定向到项目内 .cache/，适配 DSH workspace-write 沙箱。
# 用法：source scripts/env.sh（Makefile 内部也 source）；可重复执行。
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CACHE="${APP_CACHE_DIR:-$ROOT/.cache}"

export GOPATH="$CACHE/gopath"
export GOMODCACHE="$GOPATH/pkg/mod"
export GOCACHE="$CACHE/go-build"
export GOTMPDIR="$CACHE/tmp"
export GOTELEMETRY=off

mkdir -p "$GOPATH" "$GOCACHE" "$GOTMPDIR"
