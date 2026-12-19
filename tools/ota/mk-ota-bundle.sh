#!/bin/bash
# 生成 RAUC .raucb 固件升级包与符合 artifact-manifest.schema.json 的 manifest.json。
# 用法:
#   tools/ota/mk-ota-bundle.sh \
#     --board rk3566-sata|rk3566-xml|rv1126b-sata \
#     --version 3.1.0 \
#     --boot rockdev/boot.img \
#     --rootfs rockdev/rootfs.img \
#     --out-dir rockdev/ota/ \
#     [--rauc-cert cert.pem --rauc-key key.pem [--intermediate ca.pem]] \
#     [--bundle-format plain|verity] \
#     [--sign-key ed25519.pem --key-id r1] \
#     [--pipeline local]
set -euo pipefail

BOARD="" VERSION="" BOOT_IMG="" ROOTFS_IMG="" OUT_DIR=""
RAUC_CERT="" RAUC_KEY="" SIGN_KEY="" KEY_ID="" PIPELINE="nvr-os-local"
RAUC_INTERMEDIATES=()
BUNDLE_FORMAT="plain"

while [ $# -gt 0 ]; do
	case "$1" in
	--board) BOARD=$2; shift 2 ;;
	--version) VERSION=$2; shift 2 ;;
	--boot) BOOT_IMG=$2; shift 2 ;;
	--rootfs) ROOTFS_IMG=$2; shift 2 ;;
	--out-dir) OUT_DIR=$2; shift 2 ;;
	--rauc-cert) RAUC_CERT=$2; shift 2 ;;
	--rauc-key) RAUC_KEY=$2; shift 2 ;;
	--intermediate) RAUC_INTERMEDIATES+=("$2"); shift 2 ;;
	--bundle-format) BUNDLE_FORMAT=$2; shift 2 ;;
	--sign-key) SIGN_KEY=$2; shift 2 ;;
	--key-id) KEY_ID=$2; shift 2 ;;
	--pipeline) PIPELINE=$2; shift 2 ;;
	*) echo "未知参数: $1" >&2; exit 2 ;;
	esac
done

case "$BOARD" in
rk3566-sata|rk3566-xml) SOC="rk3566" ;;
rv1126b-sata) SOC="rv1126b" ;;
*) echo "无效 --board: '$BOARD' (仅支持 rk3566-sata / rk3566-xml / rv1126b-sata)" >&2; exit 2 ;;
esac
case "$BUNDLE_FORMAT" in
plain|verity) ;;
*) echo "无效 --bundle-format: '$BUNDLE_FORMAT' (仅支持 plain / verity)" >&2; exit 2 ;;
esac
[ -n "$VERSION" ] || { echo "缺少 --version" >&2; exit 2; }
if ! [[ "$VERSION" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[1-9])?$ ]]; then
	echo "无效 --version: '$VERSION' (须匹配 X.Y.Z 或 X.Y.Z-(alpha|beta|rc).N，不含 v 前缀或非标后缀)" >&2
	exit 2
fi
[ -f "$BOOT_IMG" ] || { echo "找不到 --boot: $BOOT_IMG" >&2; exit 2; }
[ -f "$ROOTFS_IMG" ] || { echo "找不到 --rootfs: $ROOTFS_IMG" >&2; exit 2; }
[ -n "$OUT_DIR" ] || { echo "缺少 --out-dir" >&2; exit 2; }

mkdir -p "$OUT_DIR"
BUNDLE="$OUT_DIR/nvr-os-${BOARD}-${VERSION}.raucb"
MANIFEST_OUT="$OUT_DIR/manifest.json"
COMMIT=$(git rev-parse --short=12 HEAD 2>/dev/null || echo "unknown")

# 1. 组装 RAUC bundle 目录并调用 rauc bundle 签出 .raucb
command -v rauc >/dev/null 2>&1 || { echo "宿主机未安装 rauc，请先安装 rauc 后再生成 .raucb" >&2; exit 1; }
[ -f "$RAUC_CERT" ] && [ -f "$RAUC_KEY" ] || { echo "生成 .raucb 必须提供 --rauc-cert 与 --rauc-key" >&2; exit 2; }

TMP=$(mktemp -d /tmp/rauc-bundle.XXXXXX)
trap 'rm -rf "$TMP"' EXIT INT TERM
cat >"$TMP/manifest.raucm" <<EOF
[update]
compatible=umi-${BOARD}
version=${VERSION}

[bundle]
format=${BUNDLE_FORMAT}

[image.boot]
filename=boot.img

[image.rootfs]
filename=rootfs.img
EOF
cp -f "$BOOT_IMG" "$TMP/boot.img"
cp -f "$ROOTFS_IMG" "$TMP/rootfs.img"

rm -f "$BUNDLE"
RAUC_BUNDLE_ARGS=(--cert="$RAUC_CERT" --key="$RAUC_KEY")
for ic in "${RAUC_INTERMEDIATES[@]}"; do
	[ -f "$ic" ] || { echo "找不到 --intermediate: $ic" >&2; exit 2; }
	RAUC_BUNDLE_ARGS+=(--intermediate="$ic")
done
rauc bundle "${RAUC_BUNDLE_ARGS[@]}" "$TMP" "$BUNDLE"

# 2. 计算摘要、体积与 Ed25519 发布签名
# 按 contracts/release/v3/README.md 约定签 5 行 UTF-8 文本(每行 \n 结尾)，name 固定为 board
SHA256=$(sha256sum "$BUNDLE" | awk '{print $1}')
SIZE_BYTES=$(stat -c '%s' "$BUNDLE")
BUILT_AT_MS=$(($(date +%s) * 1000))
SIGN_MSG="$TMP/sign.msg"
printf 'nvr-release-v1\nfirmware\n%s\n%s\n%s\n' "$BOARD" "$VERSION" "$SHA256" >"$SIGN_MSG"

SIGNATURE=""
if [ -n "$SIGN_KEY" ]; then
	[ -f "$SIGN_KEY" ] || { echo "找不到 --sign-key: $SIGN_KEY" >&2; exit 2; }
	[ -n "$KEY_ID" ] || { echo "使用 --sign-key 时必须指定 --key-id" >&2; exit 2; }
	SIGNATURE=$(openssl pkeyutl -sign -inkey "$SIGN_KEY" -rawin -in "$SIGN_MSG" | base64 -w 0)
else
	KEY_ID="${KEY_ID:-unsigned-dev}"
	SIGNATURE="UNSIGNED_DEV_PLACEHOLDER"
fi

# 3. 使用 python3 安全序列化符合 contracts/release/v3/artifact-manifest.schema.json 的 manifest.json
BOARD="$BOARD" VERSION="$VERSION" COMMIT="$COMMIT" SOC="$SOC" \
SHA256="$SHA256" SIZE_BYTES="$SIZE_BYTES" SIGNATURE="$SIGNATURE" \
KEY_ID="$KEY_ID" BUILT_AT_MS="$BUILT_AT_MS" PIPELINE="$PIPELINE" \
MANIFEST_OUT="$MANIFEST_OUT" \
python3 -c '
import json, os
manifest = {
    "schema_version": 3,
    "artifact_type": "firmware",
    "name": os.environ["BOARD"],
    "version": os.environ["VERSION"],
    "commit": os.environ["COMMIT"],
    "soc": os.environ["SOC"],
    "board": os.environ["BOARD"],
    "arch": "arm64",
    "sha256": os.environ["SHA256"],
    "size_bytes": int(os.environ["SIZE_BYTES"]),
    "signature": os.environ["SIGNATURE"],
    "key_id": os.environ["KEY_ID"],
    "built_at_ms": int(os.environ["BUILT_AT_MS"]),
    "pipeline": os.environ["PIPELINE"],
}
with open(os.environ["MANIFEST_OUT"], "w", encoding="utf-8") as f:
    json.dump(manifest, f, indent=2, ensure_ascii=False)
    f.write("\n")
'

echo "完成: $BUNDLE"
echo "清单: $MANIFEST_OUT"
