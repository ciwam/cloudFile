#!/bin/zsh
# cloudFile 构建脚本
#
# 用法（在仓库根目录执行，或任意位置）:
#   deploy/build.sh pack     构建打包（macOS .app/.dmg + Windows exe），清理缓存，成品留 dist/
#   deploy/build.sh run      构建运行（开发模式，直接打开窗口方便测试），退出后清理
#   deploy/build.sh clean    仅清理缓存与产物
#
# pack 默认构建 darwin/arm64 + windows/amd64；NSIS 未装时 Windows 只出
# 绿色版 exe，不出安装器（自动跳过）。

set -euo pipefail
cd "$(dirname "$0")/.."   # 项目根（脚本在 deploy/ 下）

# Ctrl+C / 终止时也执行清理
NEED_CLEAN_DEV=0
cleanup() {
  if [[ $NEED_CLEAN_DEV == 1 ]]; then
    echo "==> 中断，清理缓存与 dev 构建产物"
    go clean -cache -testcache 2>/dev/null || true
    rm -rf .mygo
  fi
  exit 130
}
trap cleanup INT TERM

APP_NAME="cloudFile"
BUILD_DIR="build"
KEEP_DIR="dist"   # 成品保留处（在 build 外，不被清理）

clean_go_cache() {
  echo "==> 清理 Go 构建缓存"
  go clean -cache -testcache 2>/dev/null || true
}

clean_packaging() {
  echo "==> 清理打包产物（保留成品到 ${KEEP_DIR}/）"
  mkdir -p "$KEEP_DIR"
  # macOS：dmg 是分发形态
  find "$BUILD_DIR" -name "*.dmg" -maxdepth 4 -exec mv -f {} "$KEEP_DIR"/ \; 2>/dev/null || true
  # Windows：安装器 exe 与绿色版 exe 目录（zip 起来便于分发）
  find "$BUILD_DIR" -name "*-setup-*.exe" -maxdepth 4 -exec mv -f {} "$KEEP_DIR"/ \; 2>/dev/null || true
  for windir in "$BUILD_DIR"/windows-amd64*/; do
    [[ -d "$windir" ]] || continue
    (cd "$(dirname "$windir")" && zip -qr "$OLDPWD/${KEEP_DIR}/${APP_NAME}-windows-amd64.zip" "$(basename "$windir")")
  done
  rm -rf "$BUILD_DIR"
}

do_pack() {
  echo "==> 构建打包开始"
  clean_go_cache

  echo "==> mygo build（macOS .app/.dmg + Windows exe）"
  # 打包也用稳定的自签证书：ad-hoc 签名（-sign -）每次构建身份都变，
  # 覆盖安装 /Applications 后 Keychain 的"始终允许"授权失效，用户每次
  # 更新都要重新输密码、重新同意权限申请
  go tool mygo build -skip-notarize -sign "cloudFile Dev" \
    -platform darwin/arm64,windows/amd64

  clean_packaging
  echo "==> 完成。成品在 ${KEEP_DIR}/:"
  ls -lh "$KEEP_DIR" | grep -vE "^total|^d" || echo "  （无成品）"
}

do_run() {
  echo "==> 构建运行开始"
  clean_go_cache

  # 清掉上次 dev 构建的 .app，确保干净构建
  rm -rf .mygo
  NEED_CLEAN_DEV=1

  echo "==> mygo dev（编译后直接打开窗口，退出应用或 Ctrl+C 结束）"
  # -sign 指定稳定的自签证书：ad-hoc 签名每次构建都变，Keychain 的
  # "始终允许"授权会随之失效，每次都要重新输密码
  # CLOUDFILE_KEY_FILE：dev 重编译频繁，凭据加密密钥改存文件，避免每次
  # 启动弹 Keychain 授权框（生产 .app 不设置，仍走 Keychain）
  export CLOUDFILE_KEY_FILE=1
  local rc=0
  go tool mygo dev -sign "cloudFile Dev" || rc=$?

  echo "==> 运行结束，清理缓存与 dev 构建产物"
  clean_go_cache
  rm -rf .mygo
  NEED_CLEAN_DEV=0
  return $rc
}

case "${1:-}" in
  pack)  do_pack ;;
  run)   do_run ;;
  clean) clean_go_cache; rm -rf "$BUILD_DIR" .mygo; echo "==> 已清理" ;;
  *)
    echo "用法: $0 {pack|run|clean}"
    echo "  pack  构建打包（macOS + Windows），清理缓存，成品留 dist/"
    echo "  run   构建运行（直接打开窗口测试），退出后清理"
    echo "  clean 仅清理缓存与产物"
    exit 1
    ;;
esac
