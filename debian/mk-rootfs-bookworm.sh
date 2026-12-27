#!/bin/bash -e

# NVR headless Debian 12 (bookworm, glibc 2.36) rootfs
# 调用约定与 mk-rootfs-bullseye.sh 一致: VERSION=release ARCH=arm64 ./mk-rootfs-bookworm.sh
# 差异: 不依赖 linaro 桌面基底,直接 debootstrap;不装 X/桌面;
#       安装硬件加速组件: mpp / rga / rknpu2 / libmali(g24p0-x11-wayland-gbm,同时支持 GBM/X11/Wayland)

TARGET_ROOTFS_DIR="binary"
MIRROR=${MIRROR:-http://deb.debian.org/debian}
BASE_TARBALL=bookworm-base-arm64.tar.gz

case "${ARCH:-$1}" in
	arm|arm32|armhf)
		echo "bookworm rootfs 仅支持 arm64" && exit 1
		;;
	*)
		ARCH=arm64
		;;
esac

if [ ! $VERSION ]; then
	VERSION="release"
fi
if [ -n "${MIN_FW_VERSION:-}" ]; then
	../tools/ota/write-min-fw-version.sh --validate-only "$MIN_FW_VERSION"
fi
echo -e "\033[36m Building bookworm ($VERSION) for $ARCH \033[0m"

finish() {
	sudo umount -l $TARGET_ROOTFS_DIR/dev 2>/dev/null || true
	sudo umount -l $TARGET_ROOTFS_DIR/proc 2>/dev/null || true
	sudo umount -l $TARGET_ROOTFS_DIR/sys 2>/dev/null || true
	exit -1
}
trap finish ERR

# ---------- 基底(带缓存,重建 rootfs 不重复 debootstrap) ----------
# 注意: SDK 所在盘常带 nodev 挂载参数,chroot 内设备节点不可用会导致
# debootstrap 失败,故基底在容器内部文件系统(/tmp)构建,仅产物 tar 落盘
if [ ! -e $BASE_TARBALL ]; then
	echo -e "\033[36m debootstrap bookworm base... \033[0m"
	BASE_WORK=$(mktemp -d /tmp/bookworm-base.XXXXXX)
	sudo debootstrap --arch=$ARCH --foreign bookworm $BASE_WORK/rootfs $MIRROR
	sudo cp /usr/bin/qemu-aarch64-static $BASE_WORK/rootfs/usr/bin/
	sudo chroot $BASE_WORK/rootfs /debootstrap/debootstrap --second-stage
	sudo tar -cpzf $BASE_TARBALL -C $BASE_WORK/rootfs .
	sudo rm -rf $BASE_WORK
fi

echo -e "\033[36m Extract base \033[0m"
sudo rm -rf $TARGET_ROOTFS_DIR
sudo mkdir -p $TARGET_ROOTFS_DIR
sudo tar -xpf $BASE_TARBALL -C $TARGET_ROOTFS_DIR

# 精简: 不安装文档/手册页/无关语言(en/zh 保留)
sudo mkdir -p $TARGET_ROOTFS_DIR/etc/dpkg/dpkg.cfg.d
sudo tee $TARGET_ROOTFS_DIR/etc/dpkg/dpkg.cfg.d/01-slim > /dev/null <<'EOF'
path-exclude /usr/share/doc/*
path-exclude /usr/share/man/*
path-exclude /usr/share/info/*
path-exclude /usr/share/locale/*
path-include /usr/share/locale/en*
path-include /usr/share/locale/zh*
path-include /usr/share/locale/locale.alias
EOF

# ---------- 装配 ----------
sudo cp /usr/bin/qemu-aarch64-static $TARGET_ROOTFS_DIR/usr/bin/

# overlay: udev 规则、rockchip 脚本等;debug 版本附加调试工具
sudo cp -rpf overlay/* $TARGET_ROOTFS_DIR/
if [ "$VERSION" == "debug" ]; then
	sudo cp -rpf overlay-debug/* $TARGET_ROOTFS_DIR/
fi
# 移除 overlay 带来的桌面时代服务和 WiFi/BT 服务(本板无此硬件)
sudo rm -f $TARGET_ROOTFS_DIR/usr/lib/systemd/system/resize-disk.service \
	$TARGET_ROOTFS_DIR/usr/lib/systemd/system/rockchip.service \
	$TARGET_ROOTFS_DIR/usr/lib/systemd/system/rkwifibt.service \
	$TARGET_ROOTFS_DIR/etc/systemd/system/multi-user.target.wants/resize-disk.service \
	$TARGET_ROOTFS_DIR/etc/systemd/system/multi-user.target.wants/rockchip.service \
	$TARGET_ROOTFS_DIR/etc/systemd/system/multi-user.target.wants/rkwifibt.service \
	$TARGET_ROOTFS_DIR/etc/init.d/resize-disk.sh $TARGET_ROOTFS_DIR/etc/init.d/rockchip.sh \
	$TARGET_ROOTFS_DIR/etc/init.d/rkwifibt.sh \
	$TARGET_ROOTFS_DIR/etc/Powermanager/03wifibt $TARGET_ROOTFS_DIR/etc/Powermanager/04wifibt
# overlay 为 dragon 板(bullseye)共用,其 NetworkManager 配置在本板无用 —— 网络改由
# systemd-networkd 接管;残留配置目录会误导现场排查,一并移除(勿删 overlay 内的原件)
sudo rm -rf $TARGET_ROOTFS_DIR/etc/NetworkManager
# NVR 应用层: nvr-edge 出厂基线 + 引导器 + systemd unit(见 nvr-contracts/docs/nvr-os/nvr-edge-integration.md)
# 只内置 nvr-edge 一个组件,sidecar/ffmpeg/ffprobe/go2rtc 与引擎 .so、模型均远程下发
if [ -x overlay-nvr/usr/local/lib/nvr/nvr-edge ]; then
	sudo cp -rpf overlay-nvr/* $TARGET_ROOTFS_DIR/
	# 若宿主机已预先通过 tools/factory-pc/build.sh 编译出静态 arm64 factory-ctl,装入镜像(单一可执行文件,不建软链,二进制不入 git)
	FACTORY_CTL_BIN="${FACTORY_PC_DIST_DIR:-../tools/factory-pc/dist}/factory-ctl"
	if [ -f "$FACTORY_CTL_BIN" ]; then
		sudo rm -f $TARGET_ROOTFS_DIR/usr/local/sbin/factory-agent \
			$TARGET_ROOTFS_DIR/usr/local/sbin/provision
		sudo install -m 755 -o root -g root "$FACTORY_CTL_BIN" \
			$TARGET_ROOTFS_DIR/usr/local/sbin/factory-ctl
		echo -e "\033[36m factory-ctl(linux/arm64) 已装入 /usr/local/sbin/factory-ctl \033[0m"
	else
		echo -e "\033[31m 错误: 未找到 $FACTORY_CTL_BIN,中止构建;请先运行 tools/factory-pc/build.sh 编入统一产测二进制 \033[0m" >&2
		exit 1
	fi
	# cp -p 连属主一起保留,装进镜像就成了构建机的 UID 1000(builder/song)。
	# 设备上 1000 可能是别的用户甚至不存在,系统文件必须归 root。
	sudo chown -R root:root $TARGET_ROOTFS_DIR/usr/local $TARGET_ROOTFS_DIR/etc/nvr \
		$TARGET_ROOTFS_DIR/etc/ssl/local $TARGET_ROOTFS_DIR/etc/sysctl.d \
		$TARGET_ROOTFS_DIR/etc/docker \
		$TARGET_ROOTFS_DIR/usr/lib/systemd/system $TARGET_ROOTFS_DIR/etc/systemd \
		$TARGET_ROOTFS_DIR/etc/udev $TARGET_ROOTFS_DIR/etc/dbus-1 $TARGET_ROOTFS_DIR/etc/rauc
	# cp -p 原样保留权限,源文件漏了可执行位就会装出一个 203/EXEC 起不来的服务
	# (vsync 启动脚本踩过:真机手动 chmod 过,恰好掩盖了镜像里的 644)
	for f in $TARGET_ROOTFS_DIR/usr/local/bin/* $TARGET_ROOTFS_DIR/usr/local/sbin/* $TARGET_ROOTFS_DIR/usr/local/lib/factory-ctl/plugins/*; do
		[ -f "$f" ] && [ ! -L "$f" ] && [ ! -x "$f" ] && {
			echo -e "\033[33m 补可执行位: ${f#$TARGET_ROOTFS_DIR} \033[0m"
			sudo chmod 755 "$f"
		}
	done
else
	# 基线二进制不入 git(见 nvr-contracts/docs/nvr-os/nvr-edge-integration.md 第 6 节),克隆后必须先同步。
	# 这里不能只告警跳过:那样会静默产出一个没有 nvr 应用层的镜像,烧进设备才发现
	echo -e "\033[31m overlay-nvr 无 nvr-edge 基线;先执行 ./sync-nvr-edge.sh \033[0m" >&2
	exit 1
fi

# Rockchip 官方 vendor storage 工具(external/rktoolkit),产线写 SN/MAC 与开机套 USB 网口 MAC 都靠它。
# 静态链接,构建机上用 SDK 自带的 aarch64 工具链编;源码不入 overlay,避免二进制入库。
CROSS_GCC=$(ls ../prebuilts/gcc/linux-x86/aarch64/*/bin/aarch64-none-linux-gnu-gcc 2>/dev/null | head -1)
if [ -n "$CROSS_GCC" ] && [ -f ../external/rktoolkit/vendor_storage.c ]; then
	$CROSS_GCC -O2 -static -o /tmp/vendor_storage.$$ ../external/rktoolkit/vendor_storage.c
	sudo install -m 755 /tmp/vendor_storage.$$ $TARGET_ROOTFS_DIR/usr/local/sbin/vendor_storage
	rm -f /tmp/vendor_storage.$$
	echo -e "\033[36m vendor_storage 工具已编入 \033[0m"
else
	echo -e "\033[33m 未找到交叉编译器或 external/rktoolkit,跳过 vendor_storage \033[0m"
fi

# OP-TEE 硬件密封工具(来源 nvr-edge/tools/nvr-tee-seal/main.c),运行期 dlopen librk_tee_service.so
if [ -d ../external/security/bin/optee_v2 ]; then
	if [ -z "$CROSS_GCC" ] || [ ! -f tools/nvr-tee-seal.c ]; then
		echo -e "\033[31m 已启用 OP-TEE 但缺少交叉编译器或 tools/nvr-tee-seal.c,中止构建避免静默退回明文存储 \033[0m" >&2
		exit 1
	fi
	$CROSS_GCC -O2 -Wall -Wextra -fstack-protector-strong -D_FORTIFY_SOURCE=2 -Wl,-z,relro,-z,now -o /tmp/nvr-tee-seal.$$ tools/nvr-tee-seal.c -ldl
	sudo install -m 755 /tmp/nvr-tee-seal.$$ $TARGET_ROOTFS_DIR/usr/bin/nvr-tee-seal
	rm -f /tmp/nvr-tee-seal.$$
	echo -e "\033[36m nvr-tee-seal 工具已编入 \033[0m"
fi

# A/B 切槽工具(读写 misc 2K 处 AvbABData,同时作为 RAUC bootloader=custom 后端)
if [ -n "$CROSS_GCC" ] && [ -f tools/bootctl.c ]; then
	$CROSS_GCC -O2 -Wall -Wextra -fstack-protector-strong -D_FORTIFY_SOURCE=2 -Wl,-z,relro,-z,now \
		-o /tmp/bootctl.$$ tools/bootctl.c
	sudo install -m 755 /tmp/bootctl.$$ $TARGET_ROOTFS_DIR/usr/local/sbin/bootctl
	rm -f /tmp/bootctl.$$
	echo -e "\033[36m bootctl 工具已编入 \033[0m"
fi

# 产测 NPU 自检(factory-ctl/npu-check.c)与测试模型。头文件和模型取自 external/rknpu2
# (不入库);缺了只告警,镜像照出,但产测的 npu 项会判失败,产测固件必须带上
RKNPU2=../external/rknpu2
NPU_MODEL=$RKNPU2/examples/rknn_common_test/model/RK356X/mobilenet_v1.rknn
if [ -n "$CROSS_GCC" ] && [ -f $NPU_MODEL ]; then
	$CROSS_GCC -O2 -o /tmp/npu-check.$$ factory-ctl/npu-check.c \
		-I $RKNPU2/runtime/RK356X/Linux/librknn_api/include \
		-L packages/$ARCH/rknpu2/rknpu2-rk356x-v2.5.0 -lrknnrt
	sudo install -D -m 755 /tmp/npu-check.$$ $TARGET_ROOTFS_DIR/usr/local/lib/factory-ctl/npu-check
	sudo install -m 644 $NPU_MODEL $TARGET_ROOTFS_DIR/usr/local/lib/factory-ctl/npu-check.rknn
	rm -f /tmp/npu-check.$$
	echo -e "\033[36m 产测 npu-check 已编入 \033[0m"
else
	echo -e "\033[31m 未找到交叉编译器或 external/rknpu2,产测 npu 项将判失败 \033[0m"
fi
# RV1126B 板的 NPU 模型(rknn 模型不跨平台,/etc/nvr/factory-board.yaml 按板型指定路径)。rknpu2 示例树里没有
# RV1126B 目录,文件取自 /data/backup/sdk-inspect/rknpu2x/usr/share/model/RV1126B/,手工放到这里
NPU_MODEL_RV1126B=$RKNPU2/examples/rknn_mobilenet_demo/model/RV1126B/mobilenet_v1.rknn
if [ -f $NPU_MODEL_RV1126B ]; then
	sudo install -D -m 644 $NPU_MODEL_RV1126B $TARGET_ROOTFS_DIR/usr/local/lib/factory-ctl/npu-check-rv1126b.rknn
	echo -e "\033[36m RV1126B 版 NPU 测试模型已装入 \033[0m"
else
	echo -e "\033[31m 未找到 RV1126B 版 NPU 模型,rv1126b 板产测 npu 项将判失败 \033[0m"
fi

# 串口 getty:Rockchip overlay 的 serial-getty@.service 写死 --autologin root,串口敲回车
# 直接进 root shell、连密码都不要。去掉它,配合下方构建期 passwd -l root 封闭无密钥串口登录。
sudo sed -i 's/ --autologin root//' $TARGET_ROOTFS_DIR/usr/lib/systemd/system/serial-getty@.service

# ssh root 密钥登录:公钥来自 debian/authorized_keys(公钥入库是安全的,私钥永远不入)
# 装了有效公钥才会在 chroot 段锁定 root 并禁用密码认证 —— 没有有效公钥就禁密码会造出一台谁也登不上的机器
if [ -f authorized_keys ] && grep -Eq '^(ssh-|ecdsa-sha2-|sk-)' authorized_keys; then
	sudo install -d -m 700 $TARGET_ROOTFS_DIR/root/.ssh
	sudo install -m 600 authorized_keys $TARGET_ROOTFS_DIR/root/.ssh/authorized_keys
	echo -e "\033[36m ssh 公钥已装入($(grep -Ec '^(ssh-|ecdsa-sha2-|sk-)' authorized_keys) 把) \033[0m"
else
	echo -e "\033[33m 无有效 debian/authorized_keys,ssh 保持开发回退密码登录 \033[0m"
fi

# WiFi/BT/NPU 等固件
sudo cp -rpf overlay-firmware/* $TARGET_ROOTFS_DIR/
# overlay-firmware 是全量 linux-firmware;本板无 WiFi/BT,只保留 rockchip
sudo find $TARGET_ROOTFS_DIR/usr/lib/firmware -mindepth 1 -maxdepth 1 \
	! -name rockchip -exec rm -rf {} +
# /system 为 WiFi/BT 厂商固件目录,整体移除
sudo rm -rf $TARGET_ROOTFS_DIR/system

# Rockchip 组件包(仅 headless 需要的子集;GStreamer 已裁,nvr-edge 走 ffmpeg/mpp)
TARGET_PRODUCT=$(sed -n 's/^export RK_TARGET_PRODUCT=//p' ../device/rockchip/.BoardConfig.mk 2>/dev/null | tr -d '"\r' | head -1)
INSTALL_MALI=1
[ "$TARGET_PRODUCT" = "rv1126b" ] && INSTALL_MALI=0

sudo mkdir -p $TARGET_ROOTFS_DIR/packages
sudo cp -pf packages/$ARCH/mpp/librockchip-mpp1_*.deb \
	packages/$ARCH/mpp/librockchip-vpu0_*.deb \
	packages/$ARCH/mpp/rockchip-mpp-demos_*.deb \
	packages/$ARCH/rga/librga2_*.deb \
	packages/$ARCH/opencv/*.deb \
	$TARGET_ROOTFS_DIR/packages/
if [ "$INSTALL_MALI" = "1" ]; then
	sudo cp -pf packages/$ARCH/libmali/libmali-bifrost-g52-g24p0-x11-wayland-gbm_*.deb \
		$TARGET_ROOTFS_DIR/packages/
fi
# NPU runtime v2.5.0(airockchip/rknn-toolkit2,配 6.1 内核 rknpu 驱动 0.9.8;2026-10-21 由 2.3.2 升级,SATA 板实测无驱动版本警告)
sudo cp -rpf packages/$ARCH/rknpu2/rknpu2-rk356x-v2.5.0 $TARGET_ROOTFS_DIR/packages/rknpu2
# OP-TEE 用户态(tee-supplicant + libteec + 内置 TA),配合 security 裸分区提供安全存储
if [ -d ../external/security/bin/optee_v2 ]; then
	sudo mkdir -p $TARGET_ROOTFS_DIR/packages/optee/lib $TARGET_ROOTFS_DIR/packages/optee/ta
	sudo cp -a ../external/security/bin/optee_v2/lib/arm64/* $TARGET_ROOTFS_DIR/packages/optee/lib/
	sudo cp -a ../external/security/bin/optee_v2/ta/*.ta $TARGET_ROOTFS_DIR/packages/optee/ta/ 2>/dev/null || true
fi

# apt 源:packages/apt-mirror-bookworm 有内容则全走本地快照(严格钉版、离线可复现);
# 否则在线构建并在结束后自动把本次下载的全部 deb 捕获入镜像目录
APT_MIRROR_DIR=packages/apt-mirror-bookworm
if ls $APT_MIRROR_DIR/*.deb >/dev/null 2>&1; then
	echo -e "\033[36m 使用本地 apt 镜像($(ls $APT_MIRROR_DIR/*.deb | wc -l) 个包) \033[0m"
	sudo mkdir -p $TARGET_ROOTFS_DIR/packages-mirror
	sudo cp -pf $APT_MIRROR_DIR/*.deb $TARGET_ROOTFS_DIR/packages-mirror/
	( cd $TARGET_ROOTFS_DIR/packages-mirror && \
	  dpkg-scanpackages --multiversion . 2>/tmp/scanpkg.err | sudo tee Packages > /dev/null )
	sudo tee $TARGET_ROOTFS_DIR/etc/apt/sources.list > /dev/null <<'EOF'
deb [trusted=yes] file:///packages-mirror ./
EOF
else
	echo -e "\033[33m 本地 apt 镜像为空:在线构建并捕获 \033[0m"
	sudo touch $TARGET_ROOTFS_DIR/.capture-apt
	sudo tee $TARGET_ROOTFS_DIR/etc/apt/sources.list > /dev/null <<'EOF'
deb http://deb.debian.org/debian bookworm main contrib non-free non-free-firmware
deb http://deb.debian.org/debian bookworm-updates main contrib non-free non-free-firmware
deb http://deb.debian.org/debian-security bookworm-security main contrib non-free non-free-firmware
EOF
fi

# 主机名 / hosts / fstab / dns(chroot 内 apt 需要)
# rootfs 多芯片共用,默认名不带芯片型号;有序列号的板子开机由 hostname-from-sn 改成 UMI-<SN后6位>
echo nvr | sudo tee $TARGET_ROOTFS_DIR/etc/hostname > /dev/null
sudo tee $TARGET_ROOTFS_DIR/etc/hosts > /dev/null <<'EOF'
127.0.0.1	localhost
127.0.1.1	nvr
::1		localhost ip6-localhost ip6-loopback
EOF
sudo tee $TARGET_ROOTFS_DIR/etc/fstab > /dev/null <<'EOF'
/dev/root	/	ext4	defaults,noatime,x-systemd.growfs	0	1
PARTLABEL=userdata	/userdata	ext4	defaults,noatime,nofail,x-systemd.makefs	0	2
PARTLABEL=vcache	/vcache	ext4	defaults,noatime,nofail,x-systemd.makefs	0	0
tmpfs	/tmp	tmpfs	defaults,noatime,nosuid,nodev,size=512M,mode=1777	0	0
EOF

# 网络: systemd-networkd(systemd 自带,替代 NetworkManager)
# 本板无 WiFi/BT,产品形态为有线接入免配网,NM 的连接管理与 D-Bus 链路用不上。
# DNS 交给 systemd-resolved:各网口用自己 DHCP 下发的 DNS、从自己的口发查询,阿里 DNS 只兜底
# (overlay-nvr/etc/systemd/resolved.conf.d)。原来静态 resolv.conf 固定阿里 DNS、不用 DHCP 下发的,
# 两口接不同网络或现场禁公网 DNS 时解析不了。源地址路由与上行口切换见 netpolicy。
# 两个口分两份配置,靠路由 metric 定优先级:gmac1(systemd 按设备树别名命名为 end0,曾是 end1)
# 是千兆 RGMII 口,metric 100;板载 USB 百兆网口 metric 2000:SATA 板是 RTL8152(驱动 r8152),
# xml 板(C032)是 SR9900(CDC-ECM,驱动 cdc_ether),无别名,内核默认名 eth1/usb0。
# 两口同网段时内核只看 metric,实测两者都 1024 会把摄像头 RTSP 和默认出口全压到 100M 的 USB 口上,
# 千兆口空转。
# **USB 口按驱动匹配,且文件名排在千兆口之前**(08- < 10-)。接口名不是稳定契约:
# USB 网卡现在叫 eth1,只是因为 udev 没为它生成基于路径的名字而落到内核默认名;
# 换个 USB 口或换版 systemd 都可能变成 en 开头,那样会被 Name=en* 抢走、拿到
# metric 100 与千兆口并列,正是上面那个坑。networkd 取**字典序第一个**匹配的
# .network,所以 08- 先把 r8152/cdc_ether 认走,10-lan 只可能剩下千兆口。
# 千兆口只能按名字匹配:udev 不给 stmmac 平台网卡上报 ID_NET_DRIVER
# (ethtool 报 st_gmac,udevadm info 里没有该属性),写 Driver= 会匹配不上 →
# 网口拿不到任何配置、没有 DHCP。改这两行前先在板上核对 `networkctl status`。
# 05- 前缀留给 nvr-edge 运行时写的网卡配置,优先级高于出厂这两份。
sudo mkdir -p $TARGET_ROOTFS_DIR/etc/systemd/network
sudo tee $TARGET_ROOTFS_DIR/etc/systemd/network/10-lan.network > /dev/null <<'EOF'
[Match]
Name=en*

[Network]
DHCP=yes
# 主口(千兆)允许 mDNS 局域网发现;与 08-usb-eth.network 的 MulticastDNS=no 配套
MulticastDNS=yes

[DHCPv4]
RouteMetric=100
# 按 MAC 标识客户端,不用默认的 DUID —— DUID 由 /etc/machine-id 派生,而整包重刷会
# 重新生成 machine-id,DHCP 服务器当成新设备另发地址。实测同一块板刷几次换了三个 IP,
# 出厂重刷或现场恢复出厂后依赖固定 IP 的对接方会断
ClientIdentifier=mac
# 主机名由 hostname-from-sn 按 SN 定为 UMI-<后 6 位>,不让 DHCP 下发的主机名覆盖;
# 不关的话 networkd 每次拿到租约都去改主机名,被拒后报 "Could not set hostname: Access denied"
UseHostname=no
# 不给网段外的 DNS 服务器加主机路由:resolved 按网口发查询,包自然从该口出去。
# 开着时某个口的 DHCP 下发 223.5.5.5 之类公网 DNS,就会多出 "223.5.5.5 via <该口网关>",
# 全机到这个地址的流量都被钉在该口,不再跟主出口走
RoutesToDNS=no

[DHCPv6]
UseHostname=no

[IPv6AcceptRA]
# IPv6 默认路由与 IPv4 同样千兆口优先;不设时两口 RA 路由都是 1024,走哪个口不确定
RouteMetric=100
EOF
sudo tee $TARGET_ROOTFS_DIR/etc/systemd/network/08-usb-eth.network > /dev/null <<'EOF'
[Match]
Driver=r8152 cdc_ether

[Network]
DHCP=yes
# 副口(USB 百兆/相机专网)关闭 mDNS,避免向相机内网广播与重复应答
MulticastDNS=no

[DHCPv4]
RouteMetric=2000
# 同千兆口:按 MAC 标识客户端,重刷或收尾清空 machine-id 后 IP 不变(MAC 来自厂商区,固定)
ClientIdentifier=mac
UseHostname=no
RoutesToDNS=no

[DHCPv6]
UseHostname=no

[IPv6AcceptRA]
RouteMetric=2000
EOF

# NTP:不配则吃编译进去的 FallbackNTP(debian.pool.ntp.org)。实测设备在国内会先
# 连试多个境外 IPv6 地址超时,第四个才通(日志三条 Timed out 后才 Contacted)。
# 这块板无 RTC,对不上时只能用 clock file 的旧时间,而录像索引与事件时间戳都依赖
# 系统时间,故钉阿里云。两个主源都只有 A 记录(无 AAAA),从根上避开 v6 超时。
# 用 drop-in 而非改 timesyncd.conf:后者是发行版配置,升级会冲突。
# 只列这两个:ntp2~ntp7.aliyun.com 实测全部解析到与 ntp.aliyun.com 相同的
# anycast 地址(203.107.6.88),多写不增加冗余;ntp1 才是独立地址(121.199.69.55)。
# ntp.cloud.aliyuncs.com 是 ECS 内网源(100.100.x),公网无响应,不能用。
# 实测(2026-08):ntp.aliyun.com stratum3/24ms、ntp1 stratum2/11ms。
# FallbackNTP 仅在阿里云全部不可达时才启用,给无 RTC 的板子留条后路。
sudo mkdir -p $TARGET_ROOTFS_DIR/etc/systemd/timesyncd.conf.d
sudo tee $TARGET_ROOTFS_DIR/etc/systemd/timesyncd.conf.d/10-ntp-servers.conf > /dev/null <<'EOF'
[Time]
NTP=ntp.aliyun.com ntp1.aliyun.com
FallbackNTP=cn.pool.ntp.org
EOF

# 分区首启处理改用 systemd 原生机制(fstab 里的 x-systemd.growfs / x-systemd.makefs):
#  根分区每次开机由 systemd-growfs-root 在线扩到分区大小(已满时毫秒级空操作,刷机后自动扩);
#  userdata/vcache 由 systemd-makefs@ 在无文件系统时 mkfs.ext4。原来自写的 format-data-parts
#  脚本每次开机要等 by-partlabel 设备出现再 blkid,占 300-700ms 且挡在 local-fs-pre 前面。
sudo cp /etc/resolv.conf $TARGET_ROOTFS_DIR/etc/resolv.conf

# ---------- chroot 安装 ----------
sudo mount -o bind /dev $TARGET_ROOTFS_DIR/dev
sudo mount -t proc none $TARGET_ROOTFS_DIR/proc
sudo mount -t sysfs none $TARGET_ROOTFS_DIR/sys
sudo mount -t devpts none $TARGET_ROOTFS_DIR/dev/pts 2>/dev/null || true

sudo chroot $TARGET_ROOTFS_DIR /bin/bash -e <<'EOF'
export DEBIAN_FRONTEND=noninteractive
# 配置文件冲突一律保留现有文件(overlay 预放的,如 /etc/pulse/client.conf)。不加时 dpkg 会停下来问
# Y/I/N/O/D/Z,而本脚本是经标准输入喂给 bash 的,dpkg 会把后面几行脚本当回答读走:
# 以前碰巧读到空行按默认保留,2026-11-06 读走了 if 开头的一行(当成 I),构建报语法错
APT_OPTS="-y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold"
APT_INSTALL="apt-get install $APT_OPTS --no-install-recommends"

apt-get update
# debootstrap 基底缓存里的包(perl-base、liblzma5、libpcre2、tzdata 等)只靠 install 不会升级,
# 清空 apt 快照联网重建时也拿不到安全更新;离线时只从本地快照取版本,不影响可复现
apt-get $APT_OPTS upgrade

# 基础系统 + 网络 + ssh + 存储/调试工具(headless,本板无 WiFi/BT)
${APT_INSTALL} systemd-sysv systemd-timesyncd systemd-resolved udev dbus kmod sudo \
	ca-certificates bash-completion \
	ethtool \
	iptables \
	docker.io \
	iputils-ping curl wget openssh-server \
	parted dosfstools e2fsprogs xz-utils \
	rauc rauc-service squashfs-tools \
	smartmontools \
	htop usbutils vim-tiny less \
	libdrm2
# 仅带 Mali GPU 的芯片(rk356x)装 Wayland/XCB 依赖与 libmali;rv1126b 无 Mali 跳过
if ls /packages/libmali-bifrost-g52-*.deb >/dev/null 2>&1; then
	${APT_INSTALL} libwayland-client0 libwayland-server0 libx11-xcb1 libxcb1 libxcb-dri2-0 libxcb-dri3-0 libxcb-present0 libxcb-xfixes0
fi
# systemd-resolved 的 postinst 把 /etc/resolv.conf 换成指向 /run 的软链,chroot 里没有 resolved,
# 后续联网装包会解析失败;构建期先换回宿主那份,出厂软链在最后写(见"设备端 DNS")
if [ -L /etc/resolv.conf ] && [ -f /etc/.resolv.conf.systemd-resolved.bak ]; then
	rm -f /etc/resolv.conf
	mv /etc/.resolv.conf.systemd-resolved.bak /etc/resolv.conf
fi

# locale / 时区:统一用 glibc 内置 C.UTF-8(24 小时制且稳定,免装 ~20MB locales/libc-l10n)
printf 'LANG=C.UTF-8\n' > /etc/default/locale
ln -sf /usr/share/zoneinfo/Asia/Shanghai /etc/localtime
echo Asia/Shanghai > /etc/timezone

# Docker 无损瘦身:保留 docker CLI / dockerd / containerd / runc / shim-v2,
# 移除 Docker 20.10+ 不用的旧版 v1 shim 与 containerd 底层调试 CLI ctr(省 ~29.5MB)
rm -f /usr/bin/ctr /usr/bin/containerd-shim /usr/bin/containerd-shim-runc-v1

# Rockchip 加速组件(bullseye 构建的 deb 在更新的 glibc 上直接可用)
dpkg -i --force-confdef --force-confold /packages/librockchip-mpp1_*.deb /packages/librockchip-vpu0_*.deb \
	/packages/rockchip-mpp-demos_*.deb /packages/librga2_*.deb
if ls /packages/libmali-bifrost-g52-*.deb >/dev/null 2>&1; then
	dpkg -i --force-confdef --force-confold /packages/libmali-bifrost-g52-*.deb
fi

# OpenCV 4.6 core + imgproc:nvr-edge sidecar 内的推理引擎动态链接它(.so.406),由固件提供。
# libopencv-core406 硬依赖 libglx0 → libglx-mesa0,装包会拖入 mesa + llvm15 共 100M+;
# 引擎用不到 OpenGL,只是 core 的 NEEDED 里有 libGLX.so.0(后者 NEEDED libX11.so.6)。
# 故 opencv 两包与 libglx0 只抽 .so,其余依赖(tbb、blas/lapack、glvnd、libx11-6)正常装包
${APT_INSTALL} libtbb12 libblas3 liblapack3 libglvnd0 libx11-6
for deb in /packages/libopencv-core406_*.deb /packages/libopencv-imgproc406_*.deb /packages/libglx0_*.deb; do
	dpkg-deb --fsys-tarfile $deb | tar -x -C / --wildcards "./usr/lib/aarch64-linux-gnu/lib*.so.*"
done
ldconfig

# NPU: 仅装入本地推理运行库 librknnrt(v2.5.0);不再安装 rknn_server 调试守护进程
install -m644 /packages/rknpu2/librknnrt.so /usr/lib/
# OP-TEE: tee-supplicant + libteec + libckteec + librk_tee_service + TA(使用 security 裸分区,禁止格式化挂载)
if [ -f /packages/optee/lib/tee-supplicant ]; then
	install -m755 /packages/optee/lib/tee-supplicant /usr/bin/
	cp -a /packages/optee/lib/libteec.so* /packages/optee/lib/libckteec.so* /packages/optee/lib/librk_tee_service.so /usr/lib/aarch64-linux-gnu/
	mkdir -p /lib/optee_armtz /data/tee
	chmod 700 /data/tee
	cp -a /packages/optee/ta/*.ta /lib/optee_armtz/ 2>/dev/null || true
fi
ldconfig

# 时钟:SATA 板有 HYM8563 RTC(内核 hctosys 开机恢复,timesyncd NTP 校准并回写);
# 无 SATA 板(v1.0)无 RTC,靠 timesyncd clock file(每分钟落盘)恢复,已不用 fake-hwclock

# 账号与 SSH 安全基线:
# - 有 /root/.ssh/authorized_keys（所有量产与标准镜像）：构建期直接 passwd -l root 锁定口令（/etc/shadow 为 !），
#   并写入 10-key-only.conf 强制仅公钥登录；factory-ctl finish 只读核验该状态，兼容未来只读 rootfs。
# - 仅当无 authorized_keys 时才给出开发回退（root/root + SSH 密码登录），此类镜像不可通过出货安全门禁。
if [ -f /root/.ssh/authorized_keys ] && grep -Eq '^(ssh-|ecdsa-sha2-|sk-)' /root/.ssh/authorized_keys; then
	passwd -l root
	cat > /etc/ssh/sshd_config.d/10-key-only.conf <<'SSHD'
# 仅密钥登录；root 密码已在构建期通过 passwd -l root 锁定。
PermitRootLogin prohibit-password
PubkeyAuthentication yes
PasswordAuthentication no
KbdInteractiveAuthentication no
SSHD
	# 主文件里那行显式的 yes 会让人误判实际策略,一并对齐
	sed -i 's/#\?PermitRootLogin.*/PermitRootLogin prohibit-password/' /etc/ssh/sshd_config
else
	echo "警告: 无 authorized_keys,开发回退设置 root/root 并保持 SSH 密码登录(不满足出货安全门禁)"
	echo root:root | chpasswd
	sed -i 's/#\?PermitRootLogin.*/PermitRootLogin yes/' /etc/ssh/sshd_config
fi

mkdir -p /userdata /vcache
systemctl enable tee-supplicant.service 2>/dev/null || true
systemctl enable rauc.service 2>/dev/null || true
# Docker 改为 socket 按需激活:常规开机不常驻 dockerd/containerd,首次调用 docker CLI 时自动拉起
systemctl disable docker.service containerd.service 2>/dev/null || true
systemctl enable docker.socket 2>/dev/null || true

# smartctl 供 nvr-edge 读盘健康;smartd 后台守护默认关闭
# (无 SATA 板无 SMART 设备,起来即失败;SATA 板需要后台监控时现场 enable)
systemctl disable smartd.service 2>/dev/null || true

# 设备形态收敛:关掉对离线 NVR 无意义、还会写 eMMC/联网或拖慢启动的周期任务与基底残留服务
#  apt-daily*:设备不在线升级;e2scrub*:只针对 LVM;dpkg-db-backup:每天备份 dpkg 库;
#  networking.service:已全面切 systemd-networkd,/etc/network/interfaces 为空,ifupdown 白占 ~250ms;
#  async.service:RK 桌面 lightdm 的 DRM modetest 脚本(S10atomic_commit.sh),无桌面 NVR 不需要,白占 ~130ms;
#  adbd:USB 是 host 模式,adb gadget 永远起不来,只是白占 1.4 秒启动时间
for u in apt-daily.timer apt-daily-upgrade.timer e2scrub_all.timer dpkg-db-backup.timer networking.service async.service; do
	systemctl disable $u 2>/dev/null || true
	systemctl mask $u 2>/dev/null || true
done
systemctl disable adbd.service e2scrub_reap.service 2>/dev/null || true

# ssh host key:镜像里不带,首启由 ssh-hostkeys.service 生成,每台设备各不相同
rm -f /etc/ssh/ssh_host_*_key /etc/ssh/ssh_host_*_key.pub
systemctl enable ssh-hostkeys.service

# machine-id:同 ssh host key,是每台设备必须唯一的身份,不能随镜像出厂。
# 截成 0 字节是 systemd 约定的「首启」标记,PID 1 开机自行生成并落盘。
# 不清空的后果:全部设备共用一个 machine-id,而 systemd-networkd 的 DUID 默认
# 由它派生(实测板上为 DUID-EN/Vendor:0000ab11...),DHCPv6 靠 DUID 认设备会直接
# 撞车;D-Bus 机器标识、journald 上报的机器身份也一并重复。
: > /etc/machine-id
# dbus 的那份改为软链,否则它会留着镜像里的旧值,与 /etc/machine-id 不一致
ln -sf /etc/machine-id /var/lib/dbus/machine-id
# 空 machine-id 会让 ConditionFirstBoot=yes 成立,而 systemd-firstboot 的命令是
# --prompt-locale --prompt-timezone --prompt-root-password,会在串口上等人输入、
# 卡住启动。本镜像这三项都已在构建期定好,该单元必须 mask。
systemctl mask systemd-firstboot.service

# USB 网口 MAC:按 vendor 区第二个 MAC 生成 .link,由 udev 开机套用(不在运行中改 MAC)
if [ -f /lib/systemd/system/usb-eth-mac.service ]; then
	systemctl enable usb-eth-mac.service
fi

# 主机名唯一化(UMI-<SN 后 6 位>),两块板同名会被路由器派同一个 IP
# RPS:GMAC 单队列,中断固定在 CPU0,不开 RPS 时整条收包路径都挤在一个核上
if [ -f /lib/systemd/system/rps-tuning.service ]; then
	systemctl enable rps-tuning.service
fi

if [ -f /lib/systemd/system/hostname-from-sn.service ]; then
	systemctl enable hostname-from-sn.service
fi

# 产测:开机读厂商区阶段标记,未出厂的板子跑产测、不启动业务(见 /usr/local/sbin/factory-ctl)
if [ -f /lib/systemd/system/factory-ctl.service ]; then
	systemctl enable factory-stage.service factory-ctl.service
fi
if [ -f /lib/systemd/system/factory-agent.service ]; then
	systemctl enable factory-agent.service
fi

# 串口控制台:内核 cmdline 是 console=tty1 console=ttyFIQ0,启用串口登录服务(量产镜像已锁定 root 密码,仅观察启动日志;无密钥开发镜像可用开发回退密码登录)。
# ttyFIQ0 由 Rockchip FIQ debugger 提供(CONFIG_FIQ_DEBUGGER_CONSOLE_DEFAULT_ENABLE=y)。
systemctl enable serial-getty@ttyFIQ0.service

# 网络由 systemd-networkd 接管(配置见 /etc/systemd/network/10-lan.network)
systemctl enable systemd-networkd.service systemd-resolved.service
if [ -f /lib/systemd/system/netpolicy.service ]; then
	systemctl enable netpolicy.service
fi

# nvr-edge: 仅在 overlay-nvr 带了出厂基线时启用
if [ -f /lib/systemd/system/nvr.service ]; then
	systemctl enable nvr.service
fi
if [ -f /lib/systemd/system/led-watch.service ]; then
	systemctl enable led-watch.service
fi

# vsync 同步插件(32 位 ARM 静态二进制,依赖内核 CONFIG_COMPAT=y)
if [ -f /lib/systemd/system/vsync.service ]; then
	systemctl enable vsync.service
fi

# 加速启动
# 注意: wait-online 被屏蔽后 network-online.target 开机即就绪,而 DHCP 仍在进行;
# nvr.service 的 After=network-online.target 因此形同虚设,首启窗口内组件下发与
# NTP 会先失败一轮(均有重试)。要改为真正等待网络,去掉此处的 mask 即可。
systemctl mask systemd-networkd-wait-online.service

# 精简: 清除 debootstrap 基底阶段已装入的文档/手册/无关语言
rm -rf /usr/share/doc/* /usr/share/man/* /usr/share/info/*
find /usr/share/locale -mindepth 1 -maxdepth 1 \
	! -name 'en*' ! -name 'zh*' ! -name locale.alias -exec rm -rf {} +

systemctl set-default multi-user.target

# 清理(捕获模式保留 apt 缓存,由宿主侧取走后删除)
if [ ! -e /.capture-apt ]; then
	apt-get clean
fi
rm -rf /var/lib/apt/lists/* /packages
EOF

GLIBC_VER=$(sudo chroot $TARGET_ROOTFS_DIR /usr/bin/ldd --version 2>/dev/null | head -1 | grep -oE '[0-9.]+$' || echo '?')

sudo umount $TARGET_ROOTFS_DIR/dev/pts 2>/dev/null || true
sudo umount $TARGET_ROOTFS_DIR/dev
sudo umount $TARGET_ROOTFS_DIR/proc
sudo umount $TARGET_ROOTFS_DIR/sys

# 捕获:把本次 apt 下载的全部 deb 落库,下次构建即为离线钉版
if [ -e $TARGET_ROOTFS_DIR/.capture-apt ]; then
	mkdir -p $APT_MIRROR_DIR
	sudo cp -pf $TARGET_ROOTFS_DIR/var/cache/apt/archives/*.deb $APT_MIRROR_DIR/ 2>/dev/null || true
	sudo chown $(id -u):$(id -g) $APT_MIRROR_DIR/*.deb 2>/dev/null || true
	echo -e "\033[36m 已捕获 $(ls $APT_MIRROR_DIR/*.deb 2>/dev/null | wc -l) 个 deb 到 $APT_MIRROR_DIR \033[0m"
	sudo rm -f $TARGET_ROOTFS_DIR/.capture-apt
	sudo find $TARGET_ROOTFS_DIR/var/cache/apt/archives -name '*.deb' -delete
fi
sudo rm -rf $TARGET_ROOTFS_DIR/packages-mirror

# 设备端恢复在线源(板上 apt 正常使用官方仓库)
sudo tee $TARGET_ROOTFS_DIR/etc/apt/sources.list > /dev/null <<'EOF'
deb http://deb.debian.org/debian bookworm main contrib non-free non-free-firmware
deb http://deb.debian.org/debian bookworm-updates main contrib non-free non-free-firmware
deb http://deb.debian.org/debian-security bookworm-security main contrib non-free non-free-firmware
EOF

# 设备端 DNS: 换掉 chroot 阶段拷入的构建机 resolv.conf,指向 systemd-resolved 的本地 stub
# (127.0.0.53)。各网口 DNS 与兜底 DNS 见 overlay-nvr/etc/systemd/resolved.conf.d
sudo rm -f $TARGET_ROOTFS_DIR/etc/resolv.conf $TARGET_ROOTFS_DIR/etc/.resolv.conf.systemd-resolved.bak
sudo ln -s ../run/systemd/resolve/stub-resolv.conf $TARGET_ROOTFS_DIR/etc/resolv.conf

# 出厂基线写进 /etc/os-release(freedesktop 规范允许发行方扩展字段,按规范加 NVR_ 前缀)。
# 只写 OTA 之后运行时推不出来的出厂 nvr 版本;芯片、架构、glibc、librknnrt 版本
# 由 nvr-edge 运行时探测(镜像里写死会随 OTA 过时,rootfs 又由多颗芯片共用)。
if [ -f overlay-nvr/usr/local/lib/nvr/VERSION ]; then
	AGENT_VER=$(grep -oP '^version=\K.*' overlay-nvr/usr/local/lib/nvr/VERSION)
	AGENT_COMMIT=$(grep -oP '^commit=\K.*' overlay-nvr/usr/local/lib/nvr/VERSION)
	AGENT_SHA=$(grep -oP '^sha256=\K.*' overlay-nvr/usr/local/lib/nvr/VERSION)
	OS_RELEASE=$TARGET_ROOTFS_DIR/etc/os-release
	sudo sed -i '/^NVR_AGENT_/d' $OS_RELEASE
	sudo tee -a $OS_RELEASE > /dev/null <<EOF
NVR_AGENT_BASELINE="$AGENT_VER"
NVR_AGENT_COMMIT="$AGENT_COMMIT"
NVR_AGENT_SHA256="$AGENT_SHA"
EOF
fi

# 板型精确标识(/etc/nvr/board、/etc/os-release BOARD= 与 /etc/rauc/system.conf):
# 与 nvr-edge / nvr-platform firmware_versions.board 对齐(见 ota-edge-platform-v3.1.md §6)
BOARD_CONF=../device/rockchip/.BoardConfig.mk
BOARD_DTS=$(sed -n 's/^export RK_KERNEL_DTS=//p' "$BOARD_CONF" 2>/dev/null | tr -d '"\r' | head -1)
BOARD_ID=""
case "$BOARD_DTS" in
	rk3566-nvr-ddr3-sata-v1.0) BOARD_ID="rk3566-sata" ;;
	rk3566-nvr-ddr3-sata-xml-v1.0) BOARD_ID="rk3566-xml" ;;
	rv1126b-nvr-sata-v1.0) BOARD_ID="rv1126b-sata" ;;
esac
if [ -n "$BOARD_ID" ]; then
	sudo mkdir -p $TARGET_ROOTFS_DIR/etc/nvr $TARGET_ROOTFS_DIR/etc/rauc
	printf '%s\n' "$BOARD_ID" | sudo tee $TARGET_ROOTFS_DIR/etc/nvr/board > /dev/null
	sudo chmod 644 $TARGET_ROOTFS_DIR/etc/nvr/board
	if [ -f "$TARGET_ROOTFS_DIR/etc/nvr/factory-board-${BOARD_ID}.yaml" ]; then
		sudo install -m 644 -o root -g root \
			"$TARGET_ROOTFS_DIR/etc/nvr/factory-board-${BOARD_ID}.yaml" \
			"$TARGET_ROOTFS_DIR/etc/nvr/factory-board.yaml"
		# 清理其余板型源模板,镜像内仅保留生效的 /etc/nvr/factory-board.yaml
		sudo rm -f $TARGET_ROOTFS_DIR/etc/nvr/factory-board-*.yaml
		echo -e "\033[36m 已装配产测板型配置: /etc/nvr/factory-board.yaml (<- factory-board-${BOARD_ID}.yaml) \033[0m"
	else
		echo -e "\033[31m 错误: 未找到 factory-board-${BOARD_ID}.yaml,中止构建避免静默打包不可产测镜像 \033[0m" >&2
		exit 1
	fi
	sudo sed -i '/^UMI_BOARD=/d; /^BOARD=/d' $TARGET_ROOTFS_DIR/etc/os-release
	printf 'BOARD="%s"\n' "$BOARD_ID" | sudo tee -a $TARGET_ROOTFS_DIR/etc/os-release > /dev/null
	if [ -f $TARGET_ROOTFS_DIR/etc/rauc/system.conf.in ]; then
		sudo sed "s/@BOARD@/$BOARD_ID/g" $TARGET_ROOTFS_DIR/etc/rauc/system.conf.in \
			| sudo tee $TARGET_ROOTFS_DIR/etc/rauc/system.conf > /dev/null
		sudo chmod 644 $TARGET_ROOTFS_DIR/etc/rauc/system.conf
	fi
	# 若尚未放入专用 OTA 验签公钥链,暂以出厂根 CA 占位保证 rauc.service 正常启动
	if [ ! -f $TARGET_ROOTFS_DIR/etc/ssl/local/ota-keyring.pem ] && [ -f $TARGET_ROOTFS_DIR/etc/ssl/local/root-ca.pem ]; then
		sudo cp -p $TARGET_ROOTFS_DIR/etc/ssl/local/root-ca.pem $TARGET_ROOTFS_DIR/etc/ssl/local/ota-keyring.pem
	fi
	echo -e "\033[36m 已写入板型标识: BOARD=$BOARD_ID (compatible=umi-$BOARD_ID) \033[0m"
fi

# 出厂固件版本号(FW_VERSION):供首次刷机未 OTA 前上报,替代内核编译时间串
# 优先级: 环境变量 FW_VERSION → 精确匹配的 Git tag v[0-9]* → 兜底 3.0.0-alpha.1
FW_VER="${FW_VERSION:-}"
if [ -z "$FW_VER" ]; then
	FW_VER=$(git -C .. describe --tags --exact-match --match 'v[0-9]*' 2>/dev/null || true)
fi
FW_VER="${FW_VER#v}"
[ -n "$FW_VER" ] || FW_VER="3.0.0-alpha.1"
sudo sed -i '/^UMI_FW_VERSION=/d; /^FW_VERSION=/d' $TARGET_ROOTFS_DIR/etc/os-release
printf 'FW_VERSION="%s"\n' "$FW_VER" | sudo tee -a $TARGET_ROOTFS_DIR/etc/os-release > /dev/null
echo -e "\033[36m 已写入出厂固件版本: FW_VERSION=$FW_VER \033[0m"

# 可选防降级水位(MIN_FW_VERSION): 非空时写入只读根分区 /etc/nvr/min_fw_version(兼容 RAUC 1.8)
sudo ../tools/ota/write-min-fw-version.sh "$TARGET_ROOTFS_DIR" "${MIN_FW_VERSION:-}"
if [ -n "${MIN_FW_VERSION:-}" ]; then
	echo -e "\033[36m 已写入防降级水位: /etc/nvr/min_fw_version=$MIN_FW_VERSION \033[0m"
fi

sudo rm -f $TARGET_ROOTFS_DIR/usr/bin/qemu-aarch64-static

echo -e "\033[32m bookworm rootfs 完成: $TARGET_ROOTFS_DIR (glibc $GLIBC_VER) \033[0m"
