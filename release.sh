#!/bin/bash
# 出货固件唯一入口(宿主机跑):  ./release.sh <板型>
#   例: ./release.sh rk3566-nvr-ddr3-sata-v1.0      ./release.sh rv1126b-nvr-sata-v1.0
# kernel/、u-boot/、debian/ 的产物、rockdev/ 的软链与 .BoardConfig.mk 都是两颗芯片共用的全局状态,
# 手工切板、只重编一部分再打包会混出别的芯片的固件(2026-10 实测:RV1126B 内核配 RK3566 的 loader)。
# 这里加锁后显式切板、全量重编、打包前逐项核对(build.sh 的 check_updateimg_inputs),
# 产物放进 rockdev/<板型>/<板型>-<时间>/ 并生成 README/SHA256SUMS。约 15~20 分钟
set -eo pipefail
TOP=$(cd "$(dirname "$0")" && pwd)
cd "$TOP"

board=${1:?用法: ./release.sh <板型>,板型即 BoardConfig-<板型>.mk}
board=${board#BoardConfig-}
board=${board%.mk}
conf=$(ls device/rockchip/*/BoardConfig-"$board".mk 2>/dev/null | head -1)
if [ -z "$conf" ]; then
	echo "找不到板型 $board,可选:" >&2
	ls device/rockchip/*/BoardConfig-*.mk | sed 's#.*/BoardConfig-##; s#\.mk$##' >&2
	exit 2
fi

# rootfs 要装入的两个不入库产物,判断条件与 debian/mk-rootfs-bookworm.sh 相同。
# 那边要等 uboot、kernel 编完才会查到,这里提前拦下
missing=0
if [ ! -f tools/factory-pc/dist/factory-ctl ]; then
	echo "缺少产测二进制 tools/factory-pc/dist/factory-ctl;先执行 ./tools/factory-pc/build.sh" >&2
	missing=1
fi
if [ ! -x debian/overlay-nvr/usr/local/lib/nvr/nvr-edge ]; then
	echo "缺少 nvr-edge 出厂基线;先在 nvr-edge 仓执行 make baseline,再执行 ./debian/sync-nvr-edge.sh" >&2
	missing=1
fi
[ "$missing" -eq 0 ] || exit 1

# 同一时刻只允许一次出货构建;直接调 build.sh 的构建不受此锁约束,出货前确认没有别人在编
mkdir -p rockdev
exec 9>rockdev/.release.lock
flock -n 9 || { echo "另一个 release.sh 正在构建,稍后再试" >&2; exit 1; }

# 统一固件版本号来源: FW_VERSION → 精确匹配的 v[0-9]* Git tag(去前导 v) → 兼容旧 OTA_VERSION
FW_VERSION="${FW_VERSION:-}"
if [ -z "$FW_VERSION" ]; then
	tag_ver=$(git describe --tags --exact-match --match 'v[0-9]*' 2>/dev/null || true)
	FW_VERSION="${tag_ver#v}"
fi
[ -n "$FW_VERSION" ] || FW_VERSION="${OTA_VERSION:-}"
if [ -n "$FW_VERSION" ]; then
	if ! [[ "$FW_VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[1-9])?$ ]]; then
		echo "无效 FW_VERSION: '$FW_VERSION' (须匹配 X.Y.Z 或 X.Y.Z-(alpha|beta|rc).N，不含 v 前缀或非标后缀)" >&2
		exit 2
	fi
	export FW_VERSION
else
	echo "警告: 未指定 FW_VERSION 且当前提交无 v[0-9]* tag，出厂固件版本将回退为 3.0.0-alpha.1（正式出货请显式传入 FW_VERSION=X.Y.Z）" >&2
fi

# 可选防降级水位(MIN_FW_VERSION): 非空时校验 SemVer 并透传写入只读 rootfs /etc/nvr/min_fw_version
MIN_FW_VERSION="${MIN_FW_VERSION:-}"
if [ -n "$MIN_FW_VERSION" ]; then
	./tools/ota/write-min-fw-version.sh --validate-only "$MIN_FW_VERSION"
	export MIN_FW_VERSION
fi

ts=$(date +%Y%m%d-%H%M)
out=rockdev/$board/$board-$ts
mkdir -p "$out"
log=$out/build.log
echo "板型 $board → $out(日志 $log)"

ln -rsf "$conf" device/rockchip/.BoardConfig.mk

step() {
	echo "== $(date +%T) $*" | tee -a "$log"
	"$@" >>"$log" 2>&1 || { tail -30 "$log" >&2; echo "失败: $*,完整日志 $log" >&2; exit 1; }
}
step ./docker/run.sh ./build.sh uboot
step ./docker/run.sh ./build.sh kernel
step ./docker/run.sh ./build.sh debian
step ./mkfirmware.sh
step ./build.sh updateimg

cp rockdev/update.img "$out/update-$board-$ts.img"
for f in MiniLoaderAll.bin uboot.img boot.img parameter.txt; do
	cp -L "rockdev/$f" "$out/"
done

# README 只写自动取得的事实,不手写
# shellcheck disable=SC1090
dts=$(. "./$conf" >/dev/null 2>&1; echo "$RK_KERNEL_DTS")
product=$(. "./$conf" >/dev/null 2>&1; echo "$RK_TARGET_PRODUCT")
dirty=$(git status --porcelain)
{
	echo "板型      $board($conf)"
	echo "芯片      $product"
	echo "DTS       $dts"
	echo "固件版本  ${FW_VERSION:-3.0.0-alpha.1(默认兜底)}"
	if [ -n "${MIN_FW_VERSION:-}" ]; then
		echo "最低水位  $MIN_FW_VERSION"
	fi
	echo "内核      $(cat kernel/include/config/kernel.release)"
	echo "loader    $(basename "$(readlink -f rockdev/MiniLoaderAll.bin)")"
	echo "分区表    $(readlink -f rockdev/parameter.txt | sed "s#^$TOP/##")"
	echo "源码      $(git rev-parse --short HEAD) $(git log -1 --format=%s)"
	echo "构建时间  $(date '+%F %T')"
	echo
	echo "整包      update-$board-$ts.img(upgrade_tool uf;MaskRom 下先 db MiniLoaderAll.bin 再 uf)"
	echo "分区单烧  MiniLoaderAll.bin uboot.img boot.img parameter.txt"
	if [ -n "$dirty" ]; then
		echo
		echo "⚠ 构建时工作区有 $(echo "$dirty" | wc -l) 处未提交改动,已编进固件:"
		echo "$dirty"
	fi
} >"$out/README.txt"
(cd "$out" && sha256sum -- *.img *.bin parameter.txt >SHA256SUMS)

# 可选出 RAUC .raucb 固件升级包与 manifest.json(提供 FW_VERSION + RAUC_CERT + RAUC_KEY 时启用)
if [ -n "${FW_VERSION:-}" ] && [ -n "${RAUC_CERT:-}" ] && [ -n "${RAUC_KEY:-}" ]; then
	ota_board=""
	case "$dts" in
	rk3566-nvr-ddr3-sata-v1.0) ota_board="rk3566-sata" ;;
	rk3566-nvr-ddr3-sata-xml-v1.0) ota_board="rk3566-xml" ;;
	rv1126b-nvr-sata-v1.0) ota_board="rv1126b-sata" ;;
	esac
	if [ -n "$ota_board" ]; then
		ota_args=(--board "$ota_board" --version "$FW_VERSION"
			--boot "$out/boot.img" --rootfs rockdev/rootfs.img --out-dir "$out/ota"
			--rauc-cert "$RAUC_CERT" --rauc-key "$RAUC_KEY"
			--pipeline "${OTA_PIPELINE:-nvr-os-release}")
		if [ -n "${RAUC_INTERMEDIATE:-}" ]; then
			IFS=':' read -ra _rauc_ics <<<"$RAUC_INTERMEDIATE"
			for _ic in "${_rauc_ics[@]}"; do
				[ -n "$_ic" ] && ota_args+=(--intermediate "$_ic")
			done
		fi
		[ -n "${OTA_SIGN_KEY:-}" ] && ota_args+=(--sign-key "$OTA_SIGN_KEY" --key-id "${OTA_KEY_ID:-r1}")
		step ./tools/ota/mk-ota-bundle.sh "${ota_args[@]}"
	fi
fi

(cd "rockdev/$board" && zip -9 -qr "$board-$ts.zip" "$board-$ts" -x "*/build.log")

echo "完成: $out/"
echo "      rockdev/$board/$board-$ts.zip"
[ -z "$dirty" ] || echo "注意: 工作区有未提交改动,已写入 README"
