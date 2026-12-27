#!/usr/bin/env bash

set -euo pipefail

if [[ $# -ne 3 ]]; then
    printf 'Usage: %s <prepare|copy-config|post-copy|finalize> <current-dir> <target-dir>\n' "$0" >&2
    exit 1
fi

phase=$1
current_dir=$2
target_dir=$3

case "$phase" in
    prepare)
        "$target_dir/bin/warehouse" upgrade-config "$current_dir/config.yaml"
        ;;
    copy-config)
        "$target_dir/bin/warehouse" upgrade-config "$current_dir/config.yaml" "$target_dir/config.yaml"
        ;;
    post-copy|finalize) ;;
    *)
        printf 'Unsupported upgrade phase: %s\n' "$phase" >&2
        exit 1
        ;;
esac
