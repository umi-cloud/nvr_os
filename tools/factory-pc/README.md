# factory-pc & factory-agent（方案 B · 零 SSH 私钥）

UMI 产线统一双二进制产测与发证工装，遵循 `nvr-contracts/docs/v3/shared/factory-test-pc-v3.md`，同时覆盖 `nvr-os`（RK3566 / RV1126B 双网口）与 `ipc-os`（RV1126B IPC 单网口）。

## 双入口与架构特点

- **`cmd/factory-agent`**（Linux arm64 静态单文件，`nvr-os` 与 `ipc-os` 共用）：仅在产测态启动，暴露 5 个固定 HTTP 接口（默认 `:18080`），零 shell 拼接、`shipped` 硬锁拒启、`128-bit boot_nonce` 防串台、可选 `X-Factory-Key` 防误触。
- **`cmd/factory-pc`**（Windows amd64 单文件，内置 `go:embed` 回环 Web 大屏）：零 SSH 私钥、零外部依赖，通过 HTTP 与主板 `factory-agent` 通讯，由 PC 直连 `https://api.vis.chinac.net/api/v3/pki/factory/sign` 完成发证并追加当日 14 列 CSV 台账（`factory_token` 永不离开 PC）。

## 一键交叉编译双产物

```bash
./build.sh
# 产物（不入 Git）：
#   dist/factory-pc.exe              (Windows amd64)
#   dist/factory-agent               (Linux arm64，供 nvr-os / ipc-os 镜像集成)
```

## 运行单元测试

```bash
go test -race -timeout 120s -v ./...
```

## 产线使用

1. 将 `dist/factory-pc.exe` 与按 `factory-pc.example.yaml` 复制修改的 `factory-pc.yaml` 放在同一目录（无需任何 SSH 私钥）。
2. 双击 `factory-pc.exe`（Windows GUI 模式无黑框控制台），自动以系统 Edge / Chrome `--app=` 独立桌面窗口打开 `http://127.0.0.1:18090` 大屏（无地址栏与标签页；关闭窗口或点击右上角“退出工装”即干净退出；缺 Edge/Chrome 时自动回退系统默认浏览器，运行日志落 `<log_dir>/factory-pc.log`）。
3. 在顶部输入当批 `factory_token`（仅驻留内存）与操作员工号，接入主板即可按 `stage` 自动切换 PCBA 写号发证 / `pcba-pass` 补签 / `aging` 监控 / `aging-pass` 出货收尾界面。
4. **写号模式**：支持「扫码枪模式」与「号池自动取号」随时切换。导入编排好的 `sn,mac1,mac2` CSV 号池（或在 `factory-pc.yaml` 配置 `pool_file`）后，工装自动核对历史台账去重、持久化进度至 `<log_dir>/identity-pool.json`；主板 PCBA 全项 PASS 后自动预填下一条未用号码（或自动匹配本板续办/保留号），操作员核对后按回车或点「确认写号并签发」即可完成写号与发证。
5. **网口直连内置 DHCPv4（免路由器 / 免第三方软件）**：
   - 顶部点击「直连 DHCP」展开面板，选择直连主板的独立网卡（工装默认拦截存在默认网关的办公/外网网卡，防止误向办公网发 DHCP，需二次确认方可强制放行）。
   - 首次使用时点击「一键配置网卡 IP 与防火墙（需 UAC）」，工装将一次性 UAC 提权把该网卡设为静态 IP（默认 `192.168.10.1/24` 且 `gateway=none`，不抢 PC 默认路由），并幂等放行 Windows 防火墙 `FactoryPC-DHCP-UDP67`（UDP 67 入站）与 `FactoryPC-ICMPv4-Ping`（ICMPv4 入站）。
   - 点击「启动 DHCP」后，工装严格绑定所选单网卡（`WSARecvMsg`/`WSASendMsg` + `IP_PKTINFO` + `IP_UNICAST_IF`，禁用 `SO_REUSEADDR`；若本机启用了 Windows ICS/`SharedAccess` 占用 UDP 67 将明确报错）。DHCP 响应仅下发 IP、掩码、默认网关（`Router = server_ip`）与租期，**不下发 Option 6 DNS**。
   - 发现主板时优先探测当前 DHCP 活跃租约 IP（毫秒级发现），并将直连子网并入自动扫描；双网口主板同时拿两个 IP 时，按 `boot_nonce` 自动去重为一台设备。也可在 `factory-pc.yaml` 中配置 `dhcp:` 段实现启动自动拉起。
