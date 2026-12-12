#!/bin/zsh
# cloudFile 构建脚本
#
# 用法（在仓库根目录执行，或任意位置）:
#   deploy/build.sh pack     构建打包（.app + .dmg），清理缓存，只保留 dmg 成品
#   deploy/build.sh run      构建运行（开发模式，直接打开窗口方便测试），退出后清理
#   deploy/build.sh clean    仅清理缓存与产物
#
# 两种模式都在构建前清理 Go 构建缓存，构建/运行后清理产物，只留 dmg（pack）。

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
KEEP_DIR="dist"   # 成品 dmg 保留处（在 build 外，不被清理）

clean_go_cache() {
  echo "==> 清理 Go 构建缓存"
  go clean -cache -testcache 2>/dev/null || true
}

clean_packaging() {
  echo "==> 清理打包产物（保留 dmg 到 ${KEEP_DIR}/）"
  mkdir -p "$KEEP_DIR"
  find "$BUILD_DIR" -name "*.dmg" -maxdepth 3 -exec mv -f {} "$KEEP_DIR"/ \; 2>/dev/null || true
  rm -rf "$BUILD_DIR"
}

do_pack() {
  echo "==> 构建打包开始"
  clean_go_cache

  echo "==> mygo build（.app + .dmg）"
  go tool mygo build -skip-notarize -sign -

  clean_packaging
  echo "==> 完成。dmg 成品在 ${KEEP_DIR}/:"
  ls -lh "$KEEP_DIR" | grep dmg || echo "  （无 dmg）"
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
    echo "  pack  构建打包，清理缓存，只保留 dmg"
    echo "  run   构建运行（直接打开窗口测试），退出后清理"
    echo "  clean 仅清理缓存与产物"
    exit 1
    ;;
esac
