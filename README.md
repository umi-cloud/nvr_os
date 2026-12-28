# nvr-os

RK3566 与 RV1126B 系列 NVR 板型 Linux SDK：kernel 6.1 + Debian 12 bookworm headless。

项目文档统一见 [nvr-contracts](../nvr-contracts/docs/nvr-os/README.md)。本仓执行约定见 [CLAUDE.md](CLAUDE.md)。

## 仓库结构

本仓原为 Rockchip `repo` 多仓库结构，2026-09-09 收敛为单仓：各子目录的 `.git` 已拆除，内容直接纳入本仓。各子仓原有的独立提交历史保存在 `/data/backup/nvr-os-subrepos-20260909/` 的 git bundle 里（debian、device/rockchip、docs、u-boot、tools、buildroot、rkbin 七份，外加 kernel 的完整 `.git` 目录）。

`.repo/` 已不可用（Rockchip Gerrit 需要账号，`repo sync` 拉不回任何东西），2026-10-21 已删除。把 SDK 收进单仓正是为了不再依赖它。

## 最小可构建集

为控制仓库体积（GitHub 软上限 5G），以下内容**不入库**，克隆后需自行补齐：

| 路径 | 体积 | 构建是否必需 | 来源 |
|---|---|---|---|
| `prebuilts/gcc/` | 1.4G | **是**，内核与 `vendor_storage` / `nvr-tee-seal` / `bootctl` 交叉编译 | Rockchip SDK 原始 `prebuilts` 仓，或 ARM 官方 `aarch64-none-linux-gnu` 工具链 |
| `debian/overlay-firmware/` | 565M | **是**，rootfs 构建时复制后裁剪出 `rockchip` 子集 | 上游 linux-firmware，或 Rockchip SDK 原始 debian 仓 |
| `external/rknpu2/` | 813M | **产测固件需要**：产测 NPU 自检取它的头文件与测试模型；运行库仍取 `debian/packages/arm64/rknpu2/` | Rockchip rknpu2 发布页 |
| `external/security/` | 105M | **OP-TEE 固件需要**：rootfs 取 `bin/optee_v2/` 预编译 `tee-supplicant` / `libteec` / `librk_tee_service` 与 TA | Rockchip SDK |
| `external/rknn-toolkit2/` | 277M | 否，PC 侧模型转换工具 | 同上 |
| `docs/Common/` | 533M | 否，厂商 PDF 参考资料 | Rockchip 官方文档包 |
| `tools/windows/` | 317M | 否，Windows 烧写工具 | Rockchip 工具包 |

补齐上述必选项即可完整构建。开发机工作区中均已保留，仅由 `.gitignore` 排除。

## 构建与发布

一律在 docker 环境里编译，宿主机缺内核构建依赖；首次构建先建镜像：

```bash
docker build --network=host -t nvr-os-builder:20.04 docker/
```

### 1. 正式出货构建（唯一入口）

rootfs 要装入两个不入库的产物，克隆后或版本更新后先在宿主机准备好：

```bash
./tools/factory-pc/build.sh        # 产测二进制 → tools/factory-pc/dist/factory-ctl
make -C ../nvr-edge baseline       # nvr-edge 出厂基线 → nvr-edge/out/baseline/
./debian/sync-nvr-edge.sh          # 校验基线并装入 debian/overlay-nvr/（默认取 ../nvr-edge）
```

在宿主机直接执行 `./release.sh <板型>`，脚本自动加锁、切 `.BoardConfig.mk`、全量重编 `u-boot` / `kernel` / `debian`、执行 `mkfirmware.sh` 与 `updateimg`（含芯片与板型一致性校验），产物输出到 `rockdev/<板型>/<板型>-<时间>/`（含 `update-*.img`、分区单烧件、`SHA256SUMS`、`README.txt` 及 `.zip`）：

```bash
./release.sh rv1126b-nvr-sata-v1.0
./release.sh rk3566-nvr-ddr3-sata-v1.0
```

### 2. 分步调试构建

日常开发调试可分步构建（切板 `./build.sh lunch` 与编译须分两条命令，严禁 `build.sh all`）：

```bash
./docker/run.sh ./build.sh uboot     # loader + uboot.img
./docker/run.sh ./build.sh kernel    # 内核 → boot.img
./docker/run.sh ./build.sh debian    # bookworm rootfs
./mkfirmware.sh                      # 在宿主机跑，汇总到 rockdev/
./build.sh updateimg                 # 整机包 rockdev/update.img
```

`build.sh debian` 依次调用 `debian/mk-rootfs-bookworm.sh`（装配 rootfs，同样需要上面两个产物）和 `debian/mk-image.sh`（打成 ext4 镜像）。重打 Rockchip 组件 deb 见 [debian/pkgbuild/README.md](debian/pkgbuild/README.md)。

### 3. 版本号规则与透传

遵循 `nvr-contracts/docs/shared/engineering-rules.md` §2.3，版本号须符合 `^[0-9]+\.[0-9]+\.[0-9]+(-(alpha|beta|rc)\.[1-9])?$`（不含 `v` 前缀、芯片或板型）。多板型同版本共用同一 `FW_VERSION`，靠 `board` 字段区分。

- 优先级：`FW_VERSION` 环境变量 → 当前精确匹配的 `v[0-9]*` Git tag（自动去前导 `v`）→ 无 tag 时兜底 `3.0.0-alpha.1`（`release.sh` 过渡期兼容旧变量 `OTA_VERSION`）。
- `release.sh` 校验通过后由 `docker/run.sh` 透传 `FW_VERSION` 进容器，写入镜像 `/etc/os-release` 的 `BOARD` 与 `FW_VERSION`，并在产物 `README.txt` 记录 `固件版本`。
- 可选防降级水位 `MIN_FW_VERSION`（同 SemVer 格式）：传入非空值时经 `docker/run.sh` 透传并在 rootfs 打包阶段写入只读根分区 `/etc/nvr/min_fw_version`（权限 `0644`，单行版本号，兼容 RAUC 1.8）；为空时不写入。

### 4. RAUC OTA 固件包构建

提供 `FW_VERSION`、`RAUC_CERT`、`RAUC_KEY` 时，`release.sh` 会在出整包后自动调用 `tools/ota/mk-ota-bundle.sh` 产出 `.raucb` 与符合 `artifact-manifest.schema.json` 的 `manifest.json`（默认签名密钥标识 `OTA_KEY_ID=r1`）：

```bash
FW_VERSION=3.0.0 \
RAUC_CERT=/path/to/ota.crt \
RAUC_KEY=/path/to/ota.key \
OTA_SIGN_KEY=/path/to/release-r1-ed25519.pem \
OTA_KEY_ID=r1 \
./release.sh rv1126b-nvr-sata-v1.0
```

也可在已有 `boot.img` 与 `rootfs.img` 时独立打包：

```bash
./tools/ota/mk-ota-bundle.sh \
  --board rv1126b-sata \
  --version 3.0.0 \
  --boot rockdev/boot.img \
  --rootfs rockdev/rootfs.img \
  --out-dir rockdev/ota \
  --rauc-cert /path/to/ota.crt \
  --rauc-key /path/to/ota.key \
  --sign-key /path/to/release-r1-ed25519.pem \
  --key-id r1
```

### 5. 板型对照表

各板固件不通用，烧写前须核对板型（细节见 [CLAUDE.md](CLAUDE.md)）：

| BoardConfig 板型名 | DTS | `board` 标识（`/etc/nvr/board`） | 芯片与硬件概要 | 验证状态 |
|---|---|---|---|---|
| `rv1126b-nvr-sata-v1.0` | `rv1126b-nvr-sata-v1.0` | `rv1126b-sata` | RV1126B，4 GB LPDDR3（924 MHz + `lp3_odt_ohm=240`），双网口，JMS578 USB3-SATA，OP-TEE + A/B RAUC | **已真机验证**（含 3 GB 满载压测、OP-TEE 密封、RAUC A/B OTA 升级与云端一键回滚） |
| `rk3566-nvr-ddr3-sata-v1.0` | `rk3566-nvr-ddr3-sata-v1.0` | `rk3566-sata` | RK3566，DDR3 780 MHz（CK 压摆率 31），双网口（GMAC1 + RTL8152），原生 SATA2，RK809-5 + HYM8563，OP-TEE + A/B RAUC | 已切 A/B + RAUC（待真机复验） |
| `rk3566-nvr-ddr3-sata-xml-v1.0` | `rk3566-nvr-ddr3-sata-xml-v1.0` | `rk3566-xml` | RK3566 C032 板，VCCIO6 3.3V、I2C TCS4525 CPU 调压、GMAC1 M0 + SR9900 USB 网口，OP-TEE + A/B RAUC | 已切 A/B + RAUC（OTA 真机验证中） |
| `rk3566-nvr-ddr3-v1.0` | `rk3566-nvr-ddr3-v1.0` | — | RK3566 无 SATA 板，单千兆网口，无 PMIC / RTC | 已真机验证 |
| `rv1126b-evb1-v10` | `rv1126b-evb1-v10` | — | RV1126B 官方 EVB 标准配置 | 仅打通构建链 |
