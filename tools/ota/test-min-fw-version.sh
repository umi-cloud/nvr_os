#!/bin/bash
# 轻量验证 /etc/nvr/min_fw_version 校验与写入逻辑（不触发容器或整机编译）。
set -euo pipefail

TOP=$(cd "$(dirname "$0")/../.." && pwd)
HELPER="$TOP/tools/ota/write-min-fw-version.sh"

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

assert_exit() {
	local want=$1
	shift
	local got=0
	"$@" >/dev/null 2>&1 || got=$?
	[ "$got" -eq "$want" ] || fail "命令退出码不符: want=$want got=$got ($*)"
}

# 1. --validate-only 空值与合法值
assert_exit 0 "$HELPER" --validate-only ""
for ver in 3.0.0 3.1.2 10.20.30 3.1.0-alpha.1 3.1.0-beta.2 3.1.0-rc.9; do
	assert_exit 0 "$HELPER" --validate-only "$ver"
done

# 2. --validate-only 非法值
for bad in v3.0.0 3.0 3.0.0-alpha.0 3.0.0-alpha.10 3.0.0-dev.1 " 3.0.0" "3.0.0 " "3.0.0+build1" abc; do
	assert_exit 2 "$HELPER" --validate-only "$bad"
done
assert_exit 2 "$HELPER" --validate-only $'3.0.0\n3.0.1'

# 3. 写入合法值并校验路径、权限与单行内容
ROOTFS="$TMP_DIR/rootfs"
mkdir -p "$ROOTFS"
"$HELPER" "$ROOTFS" "3.1.0"
TARGET="$ROOTFS/etc/nvr/min_fw_version"
[ -f "$TARGET" ] || fail "未生成 $TARGET"
PERM=$(stat -c '%a' "$TARGET")
[ "$PERM" = "644" ] || fail "文件权限不符: want=644 got=$PERM"
CONTENT=$(cat "$TARGET")
[ "$CONTENT" = "3.1.0" ] || fail "文件内容不符: got='$CONTENT'"
LINES=$(wc -l <"$TARGET")
[ "$LINES" -eq 1 ] || fail "文件行数不符: want=1 got=$LINES"

# 4. 非法值不破坏已写入的水位文件
assert_exit 2 "$HELPER" "$ROOTFS" "v3.2.0"
[ "$(cat "$TARGET")" = "3.1.0" ] || fail "非法值破坏了既有水位文件"

# 5. 合法值覆盖写入
"$HELPER" "$ROOTFS" "3.2.0-rc.1"
[ "$(cat "$TARGET")" = "3.2.0-rc.1" ] || fail "覆盖写入失败"
[ "$(stat -c '%a' "$TARGET")" = "644" ] || fail "覆盖写入后权限不符"

# 6. 空值清理既有水位且不重新生成
"$HELPER" "$ROOTFS" ""
[ ! -e "$TARGET" ] || fail "空值未清理既有水位文件"

# 7. 空目录传空值不创建文件
ROOTFS_EMPTY="$TMP_DIR/rootfs-empty"
mkdir -p "$ROOTFS_EMPTY"
"$HELPER" "$ROOTFS_EMPTY" ""
[ ! -e "$ROOTFS_EMPTY/etc/nvr/min_fw_version" ] || fail "空值意外创建了水位文件"

# 8. 不存在的 rootfs 目录与宿主机根目录拦截
assert_exit 2 "$HELPER" "$TMP_DIR/not-exists" "3.1.0"
assert_exit 2 "$HELPER" "/" "3.1.0"
assert_exit 2 "$HELPER" "/" ""

# 9. 软链接目标拦截（不得覆盖软链指向的外部文件）
ROOTFS_LINK="$TMP_DIR/rootfs-link"
OUTSIDE_FILE="$TMP_DIR/outside.txt"
printf 'keep\n' >"$OUTSIDE_FILE"
mkdir -p "$ROOTFS_LINK/etc/nvr"
ln -s "$OUTSIDE_FILE" "$ROOTFS_LINK/etc/nvr/min_fw_version"
assert_exit 2 "$HELPER" "$ROOTFS_LINK" "3.1.0"
[ "$(cat "$OUTSIDE_FILE")" = "keep" ] || fail "软链接指向的外部文件被意外改写"

# 10. 关联脚本语法与接线回归检查
for script in release.sh docker/run.sh debian/mk-rootfs-bookworm.sh tools/ota/write-min-fw-version.sh; do
	bash -n "$TOP/$script" || fail "语法检查失败: $script"
done
grep -q -- '-e MIN_FW_VERSION' "$TOP/docker/run.sh" || fail "docker/run.sh 未透传 MIN_FW_VERSION"
grep -q -- 'write-min-fw-version.sh' "$TOP/release.sh" || fail "release.sh 未接入 MIN_FW_VERSION 校验"
grep -q -- 'write-min-fw-version.sh' "$TOP/debian/mk-rootfs-bookworm.sh" || fail "mk-rootfs-bookworm.sh 未接入水位写入"

echo "PASS: min_fw_version 打包校验与写入测试全部通过"
