#!/bin/sh
set -eu

REPO="${LARAVEL_DEPLOY_REPO:-runforyou-ai/laravel-deploy}"
VERSION="${LARAVEL_DEPLOY_VERSION:-latest}"
INSTALL_DIR="${LARAVEL_DEPLOY_INSTALL_DIR:-}"

fail() {
  printf '错误: %s\n' "$1" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || fail "缺少依赖命令: $1"
}

need_cmd uname
need_cmd curl
need_cmd mktemp
need_cmd chmod
need_cmd mv

RAW_OS="$(uname -s)"
case "$RAW_OS" in
  Darwin) OS="darwin" ;;
  Linux) OS="linux" ;;
  *) fail "当前脚本支持 macOS 与 Linux，检测到系统: $RAW_OS" ;;
esac

RAW_ARCH="$(uname -m)"
case "$RAW_ARCH" in
  arm64|aarch64) ARCH="arm64" ;;
  x86_64|amd64) ARCH="amd64" ;;
  *) fail "当前仅支持 amd64 与 arm64 架构，检测到架构: $RAW_ARCH" ;;
esac

if [ "$OS" = "darwin" ] && [ "$ARCH" != "arm64" ]; then
  fail "macOS 发行包面向 Apple Silicon (darwin/arm64)，当前架构为: $RAW_ARCH"
fi

if [ -z "$INSTALL_DIR" ]; then
  if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="${HOME}/.local/bin"
  fi
fi

if [ "$VERSION" = "latest" ]; then
  API_URL="https://api.github.com/repos/${REPO}/releases/latest"
  TAG="$(curl -fsSL "$API_URL" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  [ -n "$TAG" ] || fail "无法从 ${API_URL} 获取最新 Release 版本"
else
  case "$VERSION" in
    v*) TAG="$VERSION" ;;
    *) TAG="v${VERSION}" ;;
  esac
fi

ASSET="laravel-deploy_${OS}_${ARCH}"
BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

printf '正在下载 laravel-deploy %s (%s/%s)...\n' "$TAG" "$OS" "$ARCH"
curl -fsSL "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}"
curl -fsSL "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt"

EXPECTED_SHA="$(awk -v name="$ASSET" '$2 == name { print $1 }' "${TMP_DIR}/checksums.txt" | head -n 1)"
[ -n "$EXPECTED_SHA" ] || fail "checksums.txt 中未找到 ${ASSET} 的校验记录"

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA="$(sha256sum "${TMP_DIR}/${ASSET}" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA="$(shasum -a 256 "${TMP_DIR}/${ASSET}" | awk '{ print $1 }')"
else
  fail "系统缺少 sha256sum 或 shasum 命令"
fi

if [ "$ACTUAL_SHA" != "$EXPECTED_SHA" ]; then
  fail "SHA256 校验失败: 期望 ${EXPECTED_SHA}，实际 ${ACTUAL_SHA}"
fi

chmod 0755 "${TMP_DIR}/${ASSET}"
mkdir -p "$INSTALL_DIR"
DEST="${INSTALL_DIR}/laravel-deploy"
mv -f "${TMP_DIR}/${ASSET}" "$DEST"

printf '安装完成: %s (%s)\n' "$DEST" "$("$DEST" --version 2>/dev/null || printf '%s' "$TAG")"
case ":${PATH:-}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    printf '\n请将以下目录加入 shell PATH:\n  export PATH="%s:$PATH"\n' "$INSTALL_DIR"
    ;;
esac
