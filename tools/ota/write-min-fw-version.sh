#!/bin/bash
# 校验并按需将防降级水位写入只读根分区 /etc/nvr/min_fw_version（兼容 RAUC 1.8）。
# 用法:
#   tools/ota/write-min-fw-version.sh --validate-only <version>
#   tools/ota/write-min-fw-version.sh <rootfs_dir> [version]
# 约定:
#   - version 非空时须符合 X.Y.Z 或 X.Y.Z-(alpha|beta|rc).N（不含 v 前缀与空白），写入单行且权限 0644。
#   - version 为空时不写入（并清理 rootfs 内可能残留的旧水位文件），保持默认构建行为。
set -euo pipefail

SEMVER_REGEX='^[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[1-9])?$'

validate_min_fw_version() {
	local ver=$1
	if [ -z "$ver" ]; then
		return 0
	fi
	if [[ "$ver" == *$'\n'* ]] || ! [[ "$ver" =~ $SEMVER_REGEX ]]; then
		echo "无效 MIN_FW_VERSION: '$ver' (须匹配 X.Y.Z 或 X.Y.Z-(alpha|beta|rc).N，不含 v 前缀或非标后缀)" >&2
		return 2
	fi
}

if [ "${1:-}" = "--validate-only" ]; then
	validate_min_fw_version "${2:-}"
	exit $?
fi

rootfs_dir=${1:-}
version=${2:-}

if [ -z "$rootfs_dir" ] || [ ! -d "$rootfs_dir" ]; then
	echo "无效 rootfs 目录: '$rootfs_dir'" >&2
	exit 2
fi

real_rootfs=$(cd -- "$rootfs_dir" && pwd -P)
if [ "$real_rootfs" = "/" ]; then
	echo "拒绝直接写入宿主机根目录 '/'" >&2
	exit 2
fi

target="$real_rootfs/etc/nvr/min_fw_version"

if [ -z "$version" ]; then
	rm -f -- "$target"
	exit 0
fi

validate_min_fw_version "$version"

mkdir -p -- "$real_rootfs/etc/nvr"
if [ -L "$target" ]; then
	echo "拒绝覆盖软链接目标: '$target'" >&2
	exit 2
fi
printf '%s\n' "$version" >"$target"
chmod 0644 -- "$target"
