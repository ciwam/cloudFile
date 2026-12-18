#!/bin/zsh
# cloudFile 构建脚本
#
# 用法（在仓库根目录执行，或任意位置）:
#   deploy/build.sh pack       构建打包（macOS .app/.dmg + Windows exe），清理缓存，成品留 dist/
#   deploy/build.sh run        构建运行（开发模式，直接打开窗口方便测试），退出后清理
#   deploy/build.sh clean      仅清理缓存与产物
#   deploy/build.sh release    打包 + 发布更新到 GitHub Releases（见下）
#
# pack 默认构建 darwin/arm64 + windows/amd64；NSIS 未装时 Windows 只出
# 绿色版 exe，不出安装器（自动跳过）。
#
# release 流程（检查更新用）：
#   1. 打包（mygo.json 的 updates 配置使 mygo build 产出签名更新档
#      update-<platform>.json）
#   2. 发布 tag v<版本>：删除旧 tag 与旧 Release（用户要求 tag 只保留
#      一个），创建新 Release 并上传全部产物（含更新清单）
#   3. 应用内检查更新走 GitHub releases/latest + 国内加速镜像下载
#
# 环境变量：
#   VERSION      要发布的版本号（默认 mygo.json 里的 version）
#   SKIP_DELETE  跳过删除旧 Release（默认删）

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
GH_REPO="ciwam/cloudFile"

# gh_token 取 git credential 里的 GitHub 令牌（无 gh CLI 依赖）。
# 一次性取到全局 GH_TOKEN，避免在 while 循环/管道里反复调 credential。
gh_token() {
  local out
  out=$(git credential fill 2>/dev/null <<'CREDEOF'
protocol=https
host=github.com

CREDEOF
)
  GH_TOKEN=$(printf '%s' "$out" | /usr/bin/sed -n 's/^password=//p')
  if [[ -z "$GH_TOKEN" ]]; then
    echo "错误：git credential 里没有 GitHub 令牌（gh auth login 或 git push 过一次即可）" >&2
    return 1
  fi
}

# gh_api 用令牌调 GitHub API。用法: gh_api GET repos/owner/repo/releases ；
# POST/DELETE 时请求体从 stdin 读。参数名不能用 path（zsh 里 path 是
# 绑定 PATH 的特殊数组，赋值会清空 PATH，curl 就找不到了）。
gh_api() {
  local method="$1" api_path="$2"
  local extra=()
  if [[ "$method" != GET ]]; then
    extra=(-H "Content-Type: application/json" -d @-)
  fi
  curl -sS -X "$method" -H "Authorization: Bearer $GH_TOKEN" \
    -H "Accept: application/vnd.github+json" "${extra[@]}" \
    "https://api.github.com/$api_path"
}

clean_go_cache() {
  echo "==> 清理 Go 构建缓存"
  go clean -cache -testcache 2>/dev/null || true
}

clean_packaging() {
  echo "==> 清理打包产物（保留成品到 ${KEEP_DIR}/）"
  mkdir -p "$KEEP_DIR"
  # 先清掉上次打包的全部成品（版本号每次都变，任何残留都会混进 release
  # 上传清单——之前旧 dmg 留着就导致 Release 出现两个 dmg）
  find "$KEEP_DIR" \( -name "cloudfile-*.dmg" -o -name "cloudfile-*.tar.gz" \
    -o -name "update-*.json" -o -name "SHA256SUMS" -o -name "install.sh" \
    -o -name "install.ps1" -o -name "cloudFile-windows-amd64.zip" \) \
    -maxdepth 1 -delete 2>/dev/null || true
  # 签名更新档：update-<platform>.json 清单 + cloudfile-<版本>-<平台>.tar.gz
  # 更新档 + SHA256SUMS。release 发布与应用内检查更新用，先于 rm -rf 抢救
  find "$BUILD_DIR" \( -name "update-*.json" -o -name "cloudfile-*.tar.gz" -o -name "SHA256SUMS" -o -name "install.sh" -o -name "install.ps1" \) \
    -maxdepth 6 -exec mv -f {} "$KEEP_DIR"/ \; 2>/dev/null || true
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

# build_version 版本号：打包时刻的年月日时分秒（如 0.1.20261218214215）。
# 每次打包自动更新，不需要手改 mygo.json；VERSION 环境变量可覆盖。
build_version() {
  if [[ -n "${VERSION:-}" ]]; then
    print -r -- "$VERSION"
    return
  fi
  local base
  base=$(python3 -c "import json;print(json.load(open('mygo.json'))['version'].split('.')[0] + '.' + json.load(open('mygo.json'))['version'].split('.')[1])")
  print -r -- "$base.$(date +%Y%m%d%H%M%S)"
}

# do_pack [version] 打包。版本号由调用方传入（release 里与 tag 同源，
# 独立 pack 时才现取时间戳）——否则两次调用跨秒，tag 与产物差 1 秒。
do_pack() {
  echo "==> 构建打包开始"
  clean_go_cache

  local version="${1:-$(build_version)}"
  echo "==> 版本 $version（打包时刻时间戳）"

  echo "==> mygo build（macOS .app/.dmg + Windows exe + 签名更新档）"
  # 打包也用稳定的自签证书：ad-hoc 签名（-sign -）每次构建身份都变，
  # 覆盖安装 /Applications 后 Keychain 的"始终允许"授权失效，用户每次
  # 更新都要重新输密码、重新同意权限申请
  go tool mygo build -skip-notarize -sign "cloudFile Dev" \
    -version "$version" \
    -platform darwin/arm64,windows/amd64

  clean_packaging
  echo "==> 完成。成品在 ${KEEP_DIR}/:"
  ls -lh "$KEEP_DIR" | grep -vE "^total|^d" || echo "  （无成品）"
}

# do_release 打包并把全部产物发布成唯一的 GitHub Release（tag v<版本>）：
# 删旧 Release 与旧 tag（用户要求只保留一个），再建新。
do_release() {
  local version
  version=$(build_version)
  local tag="v$version"
  echo "==> 发布 $tag 到 github.com/$GH_REPO"

  gh_token

  do_pack "$version"

  echo "==> 删除旧 Release 与旧 tag（只保留一个）"
  if [[ "${SKIP_DELETE:-}" == "1" ]]; then
    echo "  SKIP_DELETE=1，跳过删除"
  else
  # 列出所有 release（含草稿），逐个删除
  gh_api GET "repos/$GH_REPO/releases?per_page=100" | python3 -c "
import json,sys
try:
    rels = json.load(sys.stdin)
except Exception:
    rels = []
for r in rels:
    print(r['id'], r['tag_name'])" | while read -r rid rtag; do
    echo "  删除 release $rtag (id=$rid)"
    gh_api DELETE "repos/$GH_REPO/releases/$rid" </dev/null >/dev/null || echo "  （删除失败，继续）"
  done
  # 删旧 tag（远端引用；tag 对象随 release 删除一并清理）
  git ls-remote --tags github "refs/tags/*" | awk '{print $2}' | grep -v '\^{}' | while read -r ref; do
    echo "  删除远端 tag ${ref#refs/tags/}"
    git push github --delete "${ref#refs/tags/}" 2>/dev/null || echo "  （无权限或已删）"
  done
  fi

  echo "==> 创建 Release $tag 并上传产物"
  local notes
  notes=$(python3 - "$version" <<'PYEOF'
import sys, pathlib
v = sys.argv[1]
# CHANGELOG.md 的 "## <version>" 段落做发布说明，没有用默认文案
notes = f"cloudFile {v}\n\n详见提交历史。"
try:
    text = pathlib.Path("CHANGELOG.md").read_text()
    import re
    m = re.search(rf"##\s+v?{re.escape(v)}\n(.*?)(?=\n##\s|\Z)", text, re.S)
    if m and m.group(1).strip():
        notes = f"## {v}\n" + m.group(1).strip()
except FileNotFoundError:
    pass
print(notes)
PYEOF
)
  local rel_id
  rel_id=$(python3 - "$tag" "$notes" <<'PYEOF'
import json, sys
print(json.dumps({"tag_name": sys.argv[1], "name": sys.argv[1],
                  "body": sys.argv[2], "draft": False, "prerelease": False}))
PYEOF
)
  local created
  created=$(printf '%s' "$rel_id" | gh_api POST "repos/$GH_REPO/releases") || {
    echo "错误：创建 Release 失败"; exit 1; }
  rel_id=$(printf '%s' "$created" | python3 -c "import json,sys; print(json.load(sys.stdin)['id'])")
  echo "  Release id=$rel_id"

  echo "==> 上传产物"
  # Release 资产：安装包（dmg/zip，应用内自动更新下载用）+ SHA256SUMS
  # （下载后校验）。tar.gz 更新档与 update-*.json 清单不进 Release，
  # tar.gz 仍留在 dist/（如需恢复 mygo 自动更新可用）。
  for f in "$KEEP_DIR"/cloudfile-*.dmg "$KEEP_DIR"/cloudFile-windows-amd64.zip "$KEEP_DIR"/SHA256SUMS; do
    [[ -f "$f" ]] || continue
    local name
    name=$(basename "$f")
    echo "  上传 $name ($(du -h "$f" | cut -f1))"
    local up_url
    up_url=$(printf '%s' "$created" | python3 -c "import json,sys; print(json.load(sys.stdin)['upload_url'].split('{')[0])")
    local ctype="application/octet-stream"
    [[ "$name" == *.json ]] && ctype="application/json"
    local code
    code=$(curl -sS -o /tmp/cf-upload-resp.json -w "%{http_code}" \
      -X POST -H "Authorization: Bearer $GH_TOKEN" -H "Content-Type: $ctype" \
      --data-binary "@$f" \
      "$up_url?name=$name")
    if [[ "$code" != 201 ]]; then
      echo "  上传 $name 失败（HTTP $code）：$(head -c 200 /tmp/cf-upload-resp.json)"
      exit 1
    fi
  done
  echo "==> 已发布 https://github.com/$GH_REPO/releases/tag/$tag"
  echo "    应用内检查更新将在下一次启动或手动检查时发现 $tag"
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
  pack)    do_pack ;;
  run)     do_run ;;
  clean)   clean_go_cache; rm -rf "$BUILD_DIR" .mygo; echo "==> 已清理" ;;
  release) do_release ;;
  *)
    echo "用法: $0 {pack|run|clean|release}"
    echo "  pack     构建打包（macOS + Windows + 签名更新档），清理缓存，成品留 dist/"
    echo "  run      构建运行（直接打开窗口测试），退出后清理"
    echo "  clean    仅清理缓存与产物"
    echo "  release  打包并发布更新到 GitHub Releases（tag 只保留一个）"
    echo "           环境变量: VERSION=覆盖版本号  SKIP_DELETE=1 跳过删旧"
    exit 1
    ;;
esac
