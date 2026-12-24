#!/usr/bin/env bash
set -euo pipefail

# 用法:
#   ./scripts/package-linux.sh [amd64|arm64] [词库文件或目录1] [词库文件2 ...]
# 可选环境变量:
#   VERSION           注入二进制的版本号（默认取 git describe 或 dev）
#   COMPILE_ODICT=1   默认开启：离线编译所有输入词库为 data/dictionary.odict.gz（设为 0 则原样复制）
#   MAX_MEANINGS=20   编译合并时单条词头最大释义数
ARCH="${1:-amd64}"
shift || true
COMPILE_ODICT="${COMPILE_ODICT:-1}"
MAX_MEANINGS="${MAX_MEANINGS:-20}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
VERSION="${VERSION:-$(git -C "${REPO_ROOT}" describe --tags --always --dirty 2>/dev/null || echo dev)}"
OUT_DIR="${REPO_ROOT}/dist"
PKG_NAME="offline-dictionary-linux-${ARCH}"
STAGE_DIR="${OUT_DIR}/${PKG_NAME}"

rm -rf "${STAGE_DIR}"
mkdir -p "${STAGE_DIR}/deploy" "${STAGE_DIR}/data/dicts.d"

echo "[1/4] 交叉编译 Linux/${ARCH} 静态二进制 (version=${VERSION})..."
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH="${ARCH}" go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o "${STAGE_DIR}/offline-dictionary" ./cmd/offline-dictionary
)
chmod +x "${STAGE_DIR}/offline-dictionary"

echo "[2/4] 复制部署配置与文档..."
cp "${REPO_ROOT}/LICENSE" "${REPO_ROOT}/README.md" "${STAGE_DIR}/"
cp "${REPO_ROOT}/deploy/offline-dictionary.service" "${STAGE_DIR}/deploy/"

echo "[3/4] 准备离线词库数据..."
if [[ $# -gt 0 ]]; then
  if [[ "${COMPILE_ODICT}" == "1" ]]; then
    BUILD_ARGS=(run ./cmd/offline-dictionary build -out "${STAGE_DIR}/data/dictionary.odict.gz" -max-meanings "${MAX_MEANINGS}")
    for item in "$@"; do
      BUILD_ARGS+=(-in "${item}")
    done
    echo "    离线编译多源词库 -> data/dictionary.odict.gz ..."
    (cd "${REPO_ROOT}" && go "${BUILD_ARGS[@]}")
  else
    for item in "$@"; do
      if [[ -d "${item}" ]]; then
        cp -a "${item}/." "${STAGE_DIR}/data/dicts.d/"
        echo "    已复制词库目录: ${item}"
      else
        cp "${item}" "${STAGE_DIR}/data/"
        echo "    已复制原始词库文件: $(basename "${item}")"
      fi
    done
  fi
else
  echo "    未指定词库路径，部署时请将 dictionary.odict(.gz)、cedict*.zip 或自定义词库放入 data/ 目录。"
fi

echo "[4/4] 生成 tar.gz 发布包..."
ARCHIVE_PATH="${OUT_DIR}/${PKG_NAME}.tar.gz"
tar -czf "${ARCHIVE_PATH}" -C "${OUT_DIR}" "${PKG_NAME}"
echo "打包完成: ${ARCHIVE_PATH}"
