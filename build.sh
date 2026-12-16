#!/usr/bin/env bash
set -euo pipefail

VERSION="${VERSION:-1.0.0}"
BUILD_DIR="dist"
DEFAULT_PLATFORMS=(
  "darwin/amd64"
  "darwin/arm64"
  "linux/amd64"
  "linux/arm64"
  "windows/amd64"
)
PLATFORMS=()
UNVERSIONED=false
ASSETS=(
  config.yaml
  teams.yaml
  docs/release-install-zh.md
  deploy/systemd/ai-agent.env.example
  deploy/systemd/config.single-node.example.yaml
  deploy/security/config.production.example.yaml
)
SKILLS=(
  skills/code-review/SKILL.md
  skills/local-rag-file-search/SKILL.md
)

usage() {
  cat <<'USAGE'
用法: ./build.sh [选项] [平台 ...]

平台格式: GOOS/GOARCH，多个平台可用空格或逗号分隔。
不指定平台时，构建 darwin/amd64、darwin/arm64、linux/amd64、linux/arm64、windows/amd64。

选项:
  -p, --platform <平台>  指定构建平台，可重复传入
  -v, --version <版本>   指定版本（默认读取 VERSION 环境变量，否则为 1.0.0）
  -o, --output <目录>    指定输出目录（默认 dist，可已存在；目标版本包不得已存在）
  --unversioned          包名省略版本号，供保留稳定资产名称的发布流程使用
  -h, --help             显示帮助

示例:
  ./build.sh linux/amd64
  ./build.sh linux/amd64 linux/arm64
  ./build.sh --platform linux/amd64,windows/amd64 --version 1.2.0
  ./build.sh -p darwin/arm64 -o dist-macos
USAGE
}

fail() {
  echo "错误: $*" >&2
  exit 1
}

add_platforms() {
  local value="$1" platform existing duplicate
  local -a entries
  [[ -n "$value" && "$value" != ,* && "$value" != *, && "$value" != *,,* ]] || fail "平台列表不能为空或包含空项"
  IFS=',' read -r -a entries <<< "$value"
  for platform in "${entries[@]}"; do
    [[ "$platform" =~ ^[a-z0-9]+/[a-z0-9]+$ ]] || fail "无效平台: ${platform}，请使用 GOOS/GOARCH 格式"
    duplicate=false
    for existing in "${PLATFORMS[@]+${PLATFORMS[@]}}"; do
      if [[ "$existing" == "$platform" ]]; then
        duplicate=true
        break
      fi
    done
    if [[ "$duplicate" == false ]]; then
      PLATFORMS+=("$platform")
    fi
  done
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    -p|--platform|-v|--version|-o|--output)
      [[ $# -ge 2 && -n "$2" && "$2" != -* ]] || fail "$1 需要参数值"
      case "$1" in
        -p|--platform) add_platforms "$2" ;;
        -v|--version) VERSION="$2" ;;
        -o|--output) BUILD_DIR="$2" ;;
      esac
      shift 2
      ;;
    --platform=*) add_platforms "${1#*=}"; shift ;;
    --version=*) VERSION="${1#*=}"; shift ;;
    --output=*) BUILD_DIR="${1#*=}"; shift ;;
    --unversioned) UNVERSIONED=true; shift ;;
    -h|--help) usage; exit 0 ;;
    -*) fail "未知选项: $1（使用 --help 查看用法）" ;;
    *) add_platforms "$1"; shift ;;
  esac
done

[[ "$VERSION" =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ ]] || fail "版本只能包含字母、数字、点、下划线、加号和连字符，且须以字母或数字开头"
[[ -n "$BUILD_DIR" && "$BUILD_DIR" != -* ]] || fail "输出目录不能为空或以连字符开头"
if [[ ${#PLATFORMS[@]} -eq 0 ]]; then
  PLATFORMS=("${DEFAULT_PLATFORMS[@]}")
fi

# 资源路径相对于脚本目录；输出路径相对于调用时的工作目录。
if [[ "$BUILD_DIR" != /* ]]; then
  BUILD_DIR="${PWD}/${BUILD_DIR}"
fi
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR"

package_name() {
  local platform="$1" prefix="ai-agent"
  if [[ "$UNVERSIONED" == false ]]; then
    prefix="${prefix}-${VERSION}"
  fi
  printf '%s-%s-%s' "$prefix" "${platform%/*}" "${platform#*/}"
}

if [[ -e "$BUILD_DIR" || -L "$BUILD_DIR" ]]; then
  [[ -d "$BUILD_DIR" ]] || fail "输出路径 ${BUILD_DIR} 不是目录"
fi
# 在开始构建前检查所有目标，避免覆盖版本包或产生部分平台的构建结果。
for PLATFORM in "${PLATFORMS[@]}"; do
  PACKAGE_NAME="$(package_name "$PLATFORM")"
  ARCHIVE_EXT="tar.gz"
  if [[ "$PLATFORM" == windows/* ]]; then
    ARCHIVE_EXT="zip"
  fi
  for PACKAGE_PATH in "${BUILD_DIR}/${PACKAGE_NAME}" \
    "${BUILD_DIR}/${PACKAGE_NAME}.${ARCHIVE_EXT}" \
    "${BUILD_DIR}/${PACKAGE_NAME}.${ARCHIVE_EXT}.sha256" \
    "${BUILD_DIR}/.${PACKAGE_NAME}.partial.${ARCHIVE_EXT}"; do
    [[ ! -e "$PACKAGE_PATH" && ! -L "$PACKAGE_PATH" ]] || fail "版本包 ${PACKAGE_PATH} 已存在，请确认内容后手动移除或改名，或指定其他版本或输出目录"
  done
done
command -v go >/dev/null 2>&1 || fail "未找到 go 命令"
SUPPORTED_PLATFORMS="$(go tool dist list)"
for PLATFORM in "${PLATFORMS[@]}"; do
  case $'\n'"$SUPPORTED_PLATFORMS"$'\n' in
    *$'\n'"$PLATFORM"$'\n'*) ;;
    *) fail "当前 Go 工具链不支持平台: ${PLATFORM}（使用 go tool dist list 查看支持的平台）" ;;
  esac
  if [[ "$PLATFORM" == windows/* ]]; then
    command -v zip >/dev/null 2>&1 || fail "Windows 打包需要 zip 命令"
  else
    command -v tar >/dev/null 2>&1 || fail "打包需要 tar 命令"
  fi
done
for ASSET in "${ASSETS[@]}" "${SKILLS[@]}" deploy/systemd/ai-agent.service; do
  [[ -f "$ASSET" && ! -L "$ASSET" ]] || fail "缺少发布文件或文件是符号链接: $ASSET"
done
if command -v sha256sum >/dev/null; then
  HASH_COMMAND=(sha256sum)
elif command -v shasum >/dev/null; then
  HASH_COMMAND=(shasum -a 256)
else
  fail "需要 sha256sum 或 shasum"
fi

GIT_COMMIT=unknown
GIT_DIRTY=null
if command -v git >/dev/null && [[ -e .git ]]; then
  GIT_COMMIT="$(git rev-parse --verify HEAD)"
  GIT_STATUS="$(git status --porcelain --untracked-files=normal)"
  GIT_DIRTY=false
  if [[ -n "$GIT_STATUS" ]]; then
    GIT_DIRTY=true
  fi
fi
GO_VERSION="$(go env GOVERSION)"
[[ "$GO_VERSION" =~ ^[a-zA-Z0-9._+-]+$ ]] || fail "无法记录 Go 版本: $GO_VERSION"
REPOSITORY="${GITHUB_REPOSITORY:-}"
RUN_ID="${GITHUB_RUN_ID:-}"
[[ -z "$REPOSITORY" || "$REPOSITORY" =~ ^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$ ]] || fail "GITHUB_REPOSITORY 格式无效"
[[ -z "$RUN_ID" || "$RUN_ID" =~ ^[0-9]+$ ]] || fail "GITHUB_RUN_ID 格式无效"

mkdir -p -- "$BUILD_DIR"
for PLATFORM in "${PLATFORMS[@]}"; do
  TARGET_OS=${PLATFORM%/*}
  TARGET_ARCH=${PLATFORM#*/}
  PACKAGE_NAME="$(package_name "$PLATFORM")"
  TARGET_DIR="${BUILD_DIR}/${PACKAGE_NAME}"
  EXEC_NAME="server"
  ARCHIVE_EXT="tar.gz"
  if [[ "$TARGET_OS" == windows ]]; then
    EXEC_NAME="server.exe"
    ARCHIVE_EXT="zip"
  fi

  echo "--> 正在构建: GOOS=${TARGET_OS} GOARCH=${TARGET_ARCH}..."
  # 独占创建版本目录，避免并发构建写入同一个版本包。
  mkdir -- "$TARGET_DIR" || fail "无法创建版本包目录 ${TARGET_DIR}，请检查是否已有同版本构建或目录权限"
  CGO_ENABLED=0 GOOS="$TARGET_OS" GOARCH="$TARGET_ARCH" go build -mod=readonly -trimpath \
    -ldflags="-s -w -X github.com/wuxujun/ai-agent/internal/buildinfo.Version=${VERSION}" \
    -o "${TARGET_DIR}/${EXEC_NAME}" \
    ./cmd/server

  # 仅打包明确列出的文件，避免混入本机 Skill、密钥和运行状态。
  cp -- "${ASSETS[@]}" "$TARGET_DIR/"
  for SKILL in "${SKILLS[@]}"; do
    mkdir -p -- "$TARGET_DIR/${SKILL%/*}"
    cp -- "$SKILL" "$TARGET_DIR/$SKILL"
  done
  if [[ "$TARGET_OS" == linux ]]; then
    cp deploy/systemd/ai-agent.service "$TARGET_DIR/"
  fi
  mkdir -p "${TARGET_DIR}/data" "${TARGET_DIR}/logs" "${TARGET_DIR}/workspace"

  cat > "$TARGET_DIR/build-provenance.json" <<EOF
{
  "version": "$VERSION",
  "commit": "$GIT_COMMIT",
  "git_dirty": $GIT_DIRTY,
  "go_version": "$GO_VERSION",
  "platform": "$PLATFORM",
  "repository": "$REPOSITORY",
  "run_id": "$RUN_ID"
}
EOF

  ARCHIVE="${PACKAGE_NAME}.${ARCHIVE_EXT}"
  PARTIAL_ARCHIVE=".${PACKAGE_NAME}.partial.${ARCHIVE_EXT}"
  if [[ "$TARGET_OS" == windows ]]; then
    (cd "$BUILD_DIR" && zip -q -X -r "$PARTIAL_ARCHIVE" "$PACKAGE_NAME")
  else
    (cd "$BUILD_DIR" && COPYFILE_DISABLE=1 tar -czf "$PARTIAL_ARCHIVE" "$PACKAGE_NAME")
  fi
  DIGEST="$("${HASH_COMMAND[@]}" < "$BUILD_DIR/$PARTIAL_ARCHIVE")"
  printf '%s  %s\n' "${DIGEST%% *}" "$ARCHIVE" > "$BUILD_DIR/$ARCHIVE.sha256"
  mv -- "$BUILD_DIR/$PARTIAL_ARCHIVE" "$BUILD_DIR/$ARCHIVE"
  echo "打包完成: $BUILD_DIR/$ARCHIVE"
done

echo "=== 所选 ${#PLATFORMS[@]} 个平台构建完成！输出文件位于 ${BUILD_DIR}/ 目录 ==="
