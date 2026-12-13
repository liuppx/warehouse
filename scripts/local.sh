#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CONFIG_PATH="${1:-${ROOT_DIR}/config.yaml}"

if [[ "${CONFIG_PATH}" != /* ]]; then
  CONFIG_PATH="${ROOT_DIR}/${CONFIG_PATH}"
fi
if [[ ! -f "${CONFIG_PATH}" ]]; then
  printf '配置文件不存在: %s\n' "${CONFIG_PATH}" >&2
  exit 1
fi
if ! command -v go >/dev/null 2>&1; then
  printf '缺少依赖命令: go\n' >&2
  exit 1
fi

cd "${ROOT_DIR}"
exec go run ./cmd/warehouse -c "${CONFIG_PATH}"
