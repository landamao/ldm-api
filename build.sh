#!/usr/bin/env bash
# 默认构建 linux/amd64；发布 release 时用 --release 构建全部平台。
set -euo pipefail

RELEASE=0
VERSION=""
for arg in "$@"; do
  case "$arg" in
    --release|release) RELEASE=1 ;;
    *) VERSION="$arg" ;;
  esac
done

# 版本号默认取 main.go 里的 version，避免脚本和代码不一致；
# 需要临时指定时传第一个参数，例如 ./build.sh 1.17.3 或 ./build.sh --release 1.17.3。
VERSION="${VERSION:-$(sed -n 's/^var version = "\([^"]*\)".*/\1/p' main.go)}"
OUT="dist"
LDFLAGS="-s -w -X main.version=${VERSION}"

if [ "$RELEASE" = "1" ]; then
  # Windows 图标与版本信息：生成 rsrc_windows_{amd64,arm64}.syso，go build 会自动链接。
  # 没装 go-winres 时沿用仓库里已有的 syso 文件。
  WINRES="$(go env GOPATH)/bin/go-winres"
  [ -x "${WINRES}.exe" ] && WINRES="${WINRES}.exe"
  if [ -x "$WINRES" ]; then
    "$WINRES" simply --arch amd64,arm64 \
      --icon assets/ldmapi.ico \
      --product-name "懒大猫 API" \
      --file-description "懒大猫 API - 模型聚合网关" \
      --product-version "$VERSION" \
      --file-version "$VERSION" \
      --original-filename ldmapi.exe
  else
    echo "提示：未安装 go-winres，使用仓库内已有的 Windows 资源文件"
    echo "      安装命令：go install github.com/tc-hib/go-winres@latest"
  fi
fi

mkdir -p "$OUT"

build() {
  local goos="$1" goarch="$2" name="$3"
  printf '  %-22s' "${goos}/${goarch}"
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/$name" .
  printf '✓  %s\n' "$(du -h "$OUT/$name" | cut -f1)"
}

if [ "$RELEASE" = "1" ]; then
  TARGETS="全平台"
else
  TARGETS="linux/amd64"
fi
echo "构建 懒大猫 API v${VERSION}（${TARGETS}）"
echo

if [ "$RELEASE" = "1" ]; then
  build windows amd64 "ldmapi-windows-amd64.exe"
  build windows arm64 "ldmapi-windows-arm64.exe"
  build linux   amd64 "ldmapi-linux-amd64"
  build linux   arm64 "ldmapi-linux-arm64"
  build darwin  amd64 "ldmapi-darwin-amd64"
  build darwin  arm64 "ldmapi-darwin-arm64"
else
  build linux amd64 "ldmapi-linux-amd64"
fi

echo
echo "完成，产物在 $OUT/"
