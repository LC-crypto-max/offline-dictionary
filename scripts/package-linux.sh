#!/usr/bin/env bash
set -euo pipefail

# 用法:
#   ./scripts/package-linux.sh [amd64|arm64] [可选词库路径]
ARCH="${1:-amd64}"
DICT_FILE="${2:-}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
OUT_DIR="${REPO_ROOT}/dist"
PKG_NAME="offline-dictionary-linux-${ARCH}"
STAGE_DIR="${OUT_DIR}/${PKG_NAME}"

rm -rf "${STAGE_DIR}"
mkdir -p "${STAGE_DIR}/deploy" "${STAGE_DIR}/data"

echo "[1/3] 交叉编译 Linux/${ARCH} 静态二进制..."
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH="${ARCH}" go build -trimpath -ldflags="-s -w" -o "${STAGE_DIR}/offline-dictionary" .
)
chmod +x "${STAGE_DIR}/offline-dictionary"

echo "[2/3] 复制部署配置与文档..."
cp "${REPO_ROOT}/LICENSE" "${REPO_ROOT}/README.md" "${STAGE_DIR}/"
cp "${REPO_ROOT}/deploy/offline-dictionary.service" "${STAGE_DIR}/deploy/"

if [[ -n "${DICT_FILE}" ]]; then
  cp "${DICT_FILE}" "${STAGE_DIR}/data/"
  echo "    已打包词库文件: $(basename "${DICT_FILE}")"
else
  echo "    未指定词库路径，部署时请将 cedict_ts.u8 或 .zip 放入 data/ 目录。"
fi

echo "[3/3] 生成 tar.gz 发布包..."
ARCHIVE_PATH="${OUT_DIR}/${PKG_NAME}.tar.gz"
tar -czf "${ARCHIVE_PATH}" -C "${OUT_DIR}" "${PKG_NAME}"
echo "打包完成: ${ARCHIVE_PATH}"
