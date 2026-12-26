# factory-ctl 公共函数,由主程序与各测试项 source。
# 测试项约定:stdout 只输出一行结论(测量值或失败原因,英文),过程细节写 stderr;退出码 0 = 通过。

FACTORY_LIB=${FACTORY_LIB:-/usr/local/lib/factory-ctl}
FACTORY_RUN=${FACTORY_RUN:-/run/factory-ctl}
FACTORY_CONF_DIR=${FACTORY_CONF_DIR:-/etc/nvr}
NPU_BIN=$FACTORY_LIB/npu-check
NPU_MODEL=$FACTORY_LIB/npu-check.rknn
# 阶段标记存厂商区自定义 ID 0x20,与 SN(VENDOR_SN_ID)/MAC(VENDOR_LAN_MAC_ID)并列,
# 恢复出厂与整机重烧都不擦
STAGE_ID=VENDOR_CUSTOM_ID_20

# 板型:rk3566-nvr-sata / rk3566-nvr-sata-xml / rk3566-nvr / rv1126b-nvr-sata / 空(未知)
board() {
	[ -r /proc/device-tree/compatible ] || return 0
	case "$(tr '\0' ' ' < /proc/device-tree/compatible 2>/dev/null)" in
	*rockchip,rk3566-nvr-ddr3-sata-v1.0*) echo rk3566-nvr-sata ;;
	*rockchip,rk3566-nvr-ddr3-sata-xml-v1.0*) echo rk3566-nvr-sata-xml ;;
	*rockchip,rk3566-nvr-ddr3-v1.0*) echo rk3566-nvr ;;
	*rockchip,rv1126b-nvr-sata-v1.0*) echo rv1126b-nvr-sata ;;
	esac
}

. "$FACTORY_CONF_DIR/factory.conf"
# 板型差异(内存容量、无 HDMI/TF 等)放 factory-<板型>.conf,叠加在通用阈值之上
[ -f "$FACTORY_CONF_DIR/factory-$(board).conf" ] && . "$FACTORY_CONF_DIR/factory-$(board).conf"
# 调试用覆盖,在 /run 下,重启即失效,不会带进出厂状态
[ -f "$FACTORY_RUN/factory.conf" ] && . "$FACTORY_RUN/factory.conf"

# NPU 测试模型按芯片分(rknn 模型不跨平台),文件由 mk-rootfs-bookworm.sh 装入
case "$(board)" in
rv1126b-*) NPU_MODEL=$FACTORY_LIB/npu-check-rv1126b.rknn ;;
esac

# 读厂商区某 ID 的原始字节(-t file 落盘,不经 vendor_storage 的打印格式);未写过时输出为空
vendor_read() {
	local f
	f=$(mktemp)
	vendor_storage -r "$1" -t file -i "$f" >/dev/null 2>&1
	tr -d '\0' < "$f"
	rm -f "$f"
}

stage_get() { vendor_read "$STAGE_ID"; }

# vendor 区驱动(sdmmc_vendor_storage.c)在内核线程里最多等 eMMC 3 秒,超时则本次开机不注册
# /dev/vendor_storage。此时读出来全是空,不能当成"没写过"
vendor_ready() { [ -c /dev/vendor_storage ]; }

# vendor 区写入直接发 eMMC 读写命令,不经块层,不会刷 eMMC 内部写缓存;写完立刻断电可能丢
# (回读校验读的是内核内存里的副本,证明不了已落盘)。对 eMMC 块设备 fsync 会下发 FLUSH_CACHE
vendor_flush() {
	local b
	for b in /sys/block/mmcblk*; do
		[ "$(cat "$b/device/type" 2>/dev/null)" = MMC ] && sync "/dev/${b##*/}"
	done
	return 0
}

# 写入后回读校验:vendor_storage -w 无论成败都退出 0(见 provision 文件头)
stage_set() {
	vendor_storage -w "$STAGE_ID" -t string -i "$1" >/dev/null 2>&1
	sync
	vendor_flush
	[ "$(stage_get)" = "$1" ] || { echo "failed to write stage: $1" >&2; return 1; }
}

sn_get() { vendor_read VENDOR_SN_ID | grep -aoE '[0-9A-Za-z]+' | head -1; }

# 读厂商区第一个 MAC(千兆口 MAC1),规范为小写冒号分隔;未写过或非法时输出为空
primary_mac_get() {
	local hex m1
	hex=$(vendor_storage -r VENDOR_LAN_MAC_ID -t hex 2>/dev/null | grep -aE '^ *0000-000f:' | sed 's/^ *0000-000f: *//' | tr -d ' \r')
	[ "${#hex}" -ge 12 ] || return 0
	m1=$(printf '%s' "$hex" | cut -c1-12 | tr 'A-F' 'a-f' | sed 's/../&:/g; s/:$//')
	case "$m1" in ?[13579bdf]:*) return 0 ;; esac
	printf '%s\n' "$m1"
}

# 读厂商区第二个 MAC(板载 USB 网口 MAC2),规范为小写冒号分隔;未写过或非法时输出为空
secondary_mac_get() {
	local hex m2
	hex=$(vendor_storage -r VENDOR_LAN_MAC_ID -t hex 2>/dev/null | grep -aE '^ *0000-000f:' | sed 's/^ *0000-000f: *//' | tr -d ' \r')
	[ "${#hex}" -ge 24 ] || return 0
	m2=$(printf '%s' "$hex" | cut -c13-24 | tr 'A-F' 'a-f' | sed 's/../&:/g; s/:$//')
	case "$m2" in ?[13579bdf]:*) return 0 ;; esac
	printf '%s\n' "$m2"
}

# 所有 thermal zone 的最高温度(摄氏度);未读到任何有效传感器时返回 1
max_temp_c() {
	local z t max= found=0
	for z in /sys/class/thermal/thermal_zone*/temp; do
		[ -r "$z" ] || continue
		t=$(cat "$z" 2>/dev/null) || continue
		[[ "$t" =~ ^-?[0-9]+$ ]] || continue
		if [ "$found" = 0 ] || [ "$t" -gt "$max" ]; then
			max=$t
			found=1
		fi
	done
	[ "$found" = 1 ] || return 1
	echo $((max / 1000))
}

# 读取指定网卡链路速率(Mbps)与双工模式,输出 "<speed> <duplex>"。
# RV1126B stmmac 读 sysfs speed 返回 EINVAL/-1 时,依次回退 ethtool 与 dmesg 最新链路日志
nic_speed_duplex() {
	local ifc=$1 n=/sys/class/net/$1 speed duplex eo gbps l
	speed=$(cat "$n/speed" 2>/dev/null || true)
	duplex=$(cat "$n/duplex" 2>/dev/null || true)
	if ! [[ "$speed" =~ ^[1-9][0-9]*$ ]]; then
		if command -v ethtool >/dev/null 2>&1; then
			eo=$(ethtool "$ifc" 2>/dev/null || true)
			speed=$(printf '%s\n' "$eo" | sed -nE 's/^[[:space:]]*Speed:[[:space:]]*([0-9]+)Mb\/s.*/\1/Ip' | head -1)
			if [ -z "$speed" ]; then
				gbps=$(printf '%s\n' "$eo" | sed -nE 's/^[[:space:]]*Speed:[[:space:]]*([0-9]+)Gb\/s.*/\1/Ip' | head -1)
				[ -n "$gbps" ] && speed=$((gbps * 1000))
			fi
			if [ -z "$duplex" ] || [ "$duplex" = unknown ]; then
				duplex=$(printf '%s\n' "$eo" | sed -nE 's/^[[:space:]]*Duplex:[[:space:]]*([A-Za-z]+).*/\1/Ip' | head -1 | tr 'A-Z' 'a-z')
			fi
		fi
	fi
	if ! [[ "$speed" =~ ^[1-9][0-9]*$ ]]; then
		l=$(dmesg 2>/dev/null | grep -o "$ifc: Link is Up - [0-9]*[MG]bps/[A-Za-z]*" | tail -1 || true)
		case "$l" in *" - 1Gbps/"*) speed=1000 ;; *" - 100Mbps/"*) speed=100 ;; *" - 10Mbps/"*) speed=10 ;; esac
		case "$l" in */Full) duplex=full ;; */Half) duplex=half ;; esac
	fi
	# CDC-ECM(cdc_ether,xml 板的 SR9900)协议只上报速率不上报双工,sysfs 恒为 half,不能据此判。
	# 2026-11-09 实测 SR9900 双向同时收发 8.9+8.1MB/s,超过百兆半双工上限,实为全双工
	[ "$(basename "$(readlink -f "$n/device/driver" 2>/dev/null)")" = cdc_ether ] && duplex=n/a
	printf '%s %s\n' "${speed:-0}" "${duplex:-unknown}"
}

# 网口检查:有 link、协商到 $2 Mbps 全双工、DHCP 拿到地址、对网关(或 ETH_PING_TARGET)ping 零丢包。
# ping 最多测 ETH_PING_TRIES 轮,有一轮零丢包即通过:几十块板同时测时网关会限速丢 ICMP,
# 一轮偶发丢包不该判坏板;网口真有问题时每轮都丢,照样拦下。不放宽单轮丢包率,理由同上。
# 成功输出一行结论,失败输出原因并返回 1
nic_check() {
	local ifc=$1 want=$2 n=/sys/class/net/$1 i speed duplex t out loss
	[ -d "$n" ] || { echo "no $ifc"; return 1; }
	for i in $(seq 10); do
		[ "$(cat "$n/carrier" 2>/dev/null)" = 1 ] && break
		sleep 1
	done
	[ "$(cat "$n/carrier" 2>/dev/null)" = 1 ] || { echo "$ifc no link"; return 1; }
	read -r speed duplex < <(nic_speed_duplex "$ifc")
	[ "$speed" = "$want" ] && { [ "$duplex" = full ] || [ "$duplex" = n/a ]; } ||
		{ echo "$ifc link ${speed}M/${duplex}, need ${want}M/full"; return 1; }
	for i in $(seq "$ETH_DHCP_WAIT_SEC"); do
		ip -4 -o addr show dev "$ifc" | grep -q inet && break
		sleep 1
	done
	ip -4 -o addr show dev "$ifc" | grep -q inet ||
		{ echo "$ifc no DHCP address in ${ETH_DHCP_WAIT_SEC}s"; return 1; }
	t=${ETH_PING_TARGET:-$(ip -4 route show default dev "$ifc" | awk '{print $3; exit}')}
	[ -n "$t" ] || { echo "$ifc no default gateway and ETH_PING_TARGET unset"; return 1; }
	for i in $(seq "$ETH_PING_TRIES"); do
		out=$(ping -c "$ETH_PING_COUNT" -i 0.2 -W 1 -I "$ifc" "$t" 2>&1)
		echo "$out" >&2
		echo "$out" | grep -q ' 0% packet loss' && { echo "$ifc ${want}M/${duplex}, ping $t 0% loss (try $i)"; return 0; }
		loss=$(echo "$out" | grep -o '[0-9.]*% packet loss')
		sleep 1
	done
	echo "$ifc ping $t ${loss:-failed} in all $ETH_PING_TRIES tries"
	return 1
}

# 块设备顺序读速率(MB/s),绕过页缓存。$1=设备 $2=读取量(MB) [$3=超时秒数,默认30]
read_mbps() {
	local t0 t1 to=${3:-30}
	t0=$(date +%s%N)
	timeout "$to" dd if="$1" of=/dev/null bs=1M count="$2" iflag=direct 2>/dev/null || return 1
	t1=$(date +%s%N)
	echo $(($2 * 1000000000 / (t1 - t0 + 1)))
}

# 块设备所在 USB 设备的协商速率(Mbps);非 USB 设备输出空
usb_speed_of() {
	local d
	d=$(readlink -f "/sys/block/$1/device")
	while [ -n "$d" ] && [ "$d" != / ]; do
		[ -f "$d/speed" ] && { cat "$d/speed"; return; }
		d=${d%/*}
	done
}

# JSON 字符串转义:反斜杠与引号转义,其余控制字符(含换行、制表符)删掉
json_esc() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g' | tr -d '\000-\037'; }
