# nvr-os

RK3566 / RV1126B Debian 12 SDK 与固件构建（完整硬件 Bringup 与板型细节见 [hardware-and-build-notes.md](../nvr-contracts/docs/nvr-os/hardware-and-build-notes.md)）。

## 命令

```bash
# 容器编译（切板 ./build.sh lunch 与编译必须分两条命令；严禁 build.sh all）
docker/run.sh ./build.sh uboot && docker/run.sh ./build.sh kernel && docker/run.sh ./build.sh debian
./mkfirmware.sh                                   # 宿主机执行
./release.sh rk3566-nvr-ddr3-sata-v1.0            # 正式出货包（宿主机执行，带校验与加锁）
cd debian && ./sync-nvr-edge.sh ../../nvr-edge    # 装入 nvr-edge 出厂基线
```

## 本仓红线

- **板型固件不通用**：烧前必核 `.BoardConfig.mk`（SATA/无 SATA/xml 电源域互斥）；RK3566 SATA 板 DDR 定频 780MHz 且 DDR bin 须 `phy_ddr3_clk_sr_when_odten/odtoff=31`。
- **命令行烧写必用 v2.17**：用 `tools/linux/Linux_Upgrade_Tool/Linux_Upgrade_Tool/upgrade_tool`（禁 `rkbin/tools/` v1.54）；串口 `1500000`。
- **写号与产测**：原厂 `vendor_storage -w` 退出码不可信，一律经 `provision` 写后回读比对；`factory-ctl` 运行时输出一律英文。
- **运行体在 `/userdata`**：`ProtectSystem=full` 下 `/usr` 只读，`nvr-edge` 须从 `/userdata/nvr/bin/nvr-edge` 启动；勿按名误删 `linaro-rootfs.img` / `overlay*`；改 SDK 文件必同步 `../nvr-contracts/docs/nvr-os/nvr-customizations.md`。
