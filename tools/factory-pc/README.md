# factory-pc & factory-ctl（方案 B · 零 SSH 私钥）

UMI 产线统一双二进制产测与组装终检工装，遵循 `nvr-contracts/docs/v3/shared/factory-test-pc-v3.md`，同时覆盖 `nvr-os`（RK3566 / RV1126B 双网口量产板）与 `ipc-os`（RV1126B IPC 单网口）。

## 双入口与架构特点

- **`cmd/factory-ctl`**（Linux arm64 静态单文件，`nvr-os` 与 `ipc-os` 共用，无任何软链）：
  - 统一承载板端全部产测子命令：`boot`、`auto`、`test`、`provision`、`csr`、`cert-install`、`cert-verify`、`aging`、`qc`、`finish`、`status`、`result`、`stage`、`profile`、`led`、`version`，并通过显式子命令 **`factory-ctl agent`** 启动 `:18080` HTTP 产测代理。
  - `factory-ctl agent` 仅在产测态启动（`nvr-os` 由独立 `factory-agent.service` 托管，按 `ConditionPathExists=/run/factory-ctl/agent-enabled` 启停，避免 `factory-ctl.service` 退出时 cgroup 误杀）。
  - 暴露 **7 个固定 HTTP 接口**（默认 `:18080`）：`GET /api/v1/status`、`POST /api/v1/sync-time`、`POST /api/v1/provision-csr`、`POST /api/v1/cert-install`、`POST /api/v1/qc/run`、`POST /api/v1/aging/reset`、`POST /api/v1/finish`。
  - 声明式板级配置 `/etc/nvr/factory-board.yaml`（强校 `/etc/nvr/board` 一致性）、零 shell 拼接、进程组隔离超时（`Setpgid` + `SIGTERM -> 5s -> SIGKILL`）、原生 `syscall.Flock` 与 `syscall.Fsync`、写接口脱离 `r.Context()` 独立 60s 超时上下文、`shipped` 硬锁拒启、`128-bit boot_nonce` 防串台、可选 `X-Factory-Key` 防误触。
  - 关机/重启优先检测 `/run/systemd/system` 调 `systemctl` 并失败回退 `/sbin/poweroff` 或 `/sbin/reboot`（Buildroot/BusyBox `ipc-os` 直接走 `/sbin/`）。
- **`cmd/factory-pc`**（Windows amd64 单文件，内置 `go:embed` 回环 Web 大屏，版本由 `VERSION` 编译注入）：
  - 零 SSH 私钥、零外部依赖，全量按板端 `capabilities` 驱动（无板型名或 OS 分支猜测），通过 HTTP 与主板 `factory-ctl agent` 通讯，由 PC 直连 `https://api.vis.chinac.net/api/v3/pki/factory/sign` 完成发证（`factory_token` 永不离开 PC）。
  - 全部写号、补签与出货收尾操作统一追加当日 **17 列 CSV 台账**（`factory-log-YYYYMMDD.csv`，含 `timestamp_utc, station, board, os_family, device_sn, mac1, mac2, cert_sn, cert_expires_at, stage_before, stage_after, pcba_summary, aging_minutes, aging_max_temp_c, result, error_message, operator`），触板前直探当日 CSV 可写性防 Excel 锁表，写盘强制 `fsync` 与 `Close` 校验。

## 组装终检（QC）与 PC 单主控收尾契约

- **统一快检报告 `/run/factory-ctl/qc.json`**（原子写盘，`nvr-os` 与 `ipc-os` 同构）：

```json
{
  "schema_version": 1,
  "board": "rv1126b-sata",
  "sn": "SZNVRB1126000001",
  "state": "running|pass|fail|timeout",
  "elapsed_ms": 3420,
  "updated_at": "2026-12-26T18:20:00Z",
  "items": [
    {"name": "sata", "status": "pass|fail|pending|skip", "detail": "..."}
  ]
}
```

- **本轮快检通过凭证 `/run/factory-ctl/qc-pass.json`（tmpfs）**：`{"status":"PASS","sn":"...","boot_id":"...","ts":"..."}`（绑定当次开机内核 `boot_id`，断电重启自动失效）。`GET /api/v1/status` 的 `qc` 字段同步返回 `state`、`passed`、`sn_match`、`boot_id`、`boot_match`、`items`、`elapsed_ms`、`updated_at`。
- **在线重测闭环 `POST /api/v1/qc/run`**（PC 端路由 `POST /api/qc/run`）：后台异步持 `qc.lock` 执行快检，占锁冲突返回 `409 Conflict` 且不覆写进行中的 `qc.json`。
- **老化失败受控解锁重跑 `POST /api/v1/aging/reset`**（PC 端路由 `POST /api/aging/reset`）：仅允许在 `pcba-pass` 且存在老化失败记录时执行（运行中 / `aging-pass` / `shipped` 均拒绝），清理持久化失败证据与 `/run/factory-ctl/*` 缓存并异步延迟重启，PC 端自动追加当日 `aging_reset` 台账留痕。
- **PC 单主控放行与门禁**：
  - `factory-ctl agent` 收到 PC 探测后创建/刷新 `/run/factory-ctl/pc-attached`；默认 `auto_finish: false`，交由 PC 核验并登记 17 列台账后调 `POST /api/v1/finish` 收尾（`finish_action` 默认 `"poweroff"`）。
  - PC 终检卡片展示 QC 各项绿/红/黄状态与「重测快检」按钮；未满足 `qc.passed && qc.sn_match && qc.boot_match`（或 `capabilities.manual_qc_confirm == true` 未勾选感官复检确认）时，前后端双重拦截「出货收尾」。

## 一键交叉编译双产物

```bash
./build.sh
# 读取 VERSION 注入版本并同步 Windows PE 版本资源，产物（不入 Git）：
#   dist/factory-pc.exe              (Windows amd64)
#   dist/factory-ctl                 (Linux arm64，供 nvr-os / ipc-os 镜像集成)
```

## 运行单元测试

```bash
go test -race -p 2 -timeout 120s -count=1 ./...
```

## 产线使用

1. 将 `dist/factory-pc.exe` 与按 `factory-pc.example.yaml` 复制修改的 `factory-pc.yaml` 放在同一目录（无需任何 SSH 私钥）。
2. 双击 `factory-pc.exe`（Windows GUI 模式无黑框控制台），自动以系统 Edge / Chrome `--app=` 独立桌面窗口打开 `http://127.0.0.1:18090` 大屏（无地址栏与标签页；关闭窗口或点击右上角“退出”即干净退出；缺 Edge/Chrome 时自动回退系统默认浏览器，运行日志落 `<log_dir>/factory-pc.log`）。
3. 在顶部输入当批 `factory_token`（仅驻留内存）与操作员工号，接入主板即可按 `stage` 自动切换 PCBA 写号发证 / `pcba-pass` 补签 / `aging` 监控 / `aging-pass` 整机快检与出货收尾界面。
4. **写号模式**：支持「扫码枪模式」与「号池自动取号」随时切换。导入编排好的 `sn,mac1,mac2[,board]` CSV 号池（或在 `factory-pc.yaml` 配置 `pool_file`）后，工装自动按 `mac_count` / `board` / `sn_prefix` 精确匹配并核对历史台账去重、持久化进度至 `<log_dir>/identity-pool.json`；主板 PCBA 全项 PASS 后自动预填下一条未用号码（或自动匹配本板续办/保留号），操作员核对后按回车或点「确认写号并签发」即可完成写号与发证。
5. **网口直连内置 DHCPv4（免路由器 / 免第三方软件，仅 Windows）**：
   - 顶部点击「直连未开启」展开面板，选择直连主板的独立网卡（工装默认拦截存在默认网关的办公/外网网卡，防止误向办公网发 DHCP，需二次确认方可强制放行）。
   - 首次使用时点击「开启直连」或「配置网卡 IP 与防火墙」，工装将一次性 UAC 提权把该网卡设为静态 IP（默认 `192.168.10.1/24` 且 `gateway=none`，不抢 PC 默认路由），并幂等放行 Windows 防火墙 `FactoryPC-DHCP-UDP67`（UDP 67 入站）与 `FactoryPC-ICMPv4-Ping`（ICMPv4 入站）。
   - 启动 DHCP 后严格绑定所选单网卡（`WSARecvMsg`/`WSASendMsg` + `IP_PKTINFO` + `IP_UNICAST_IF`，禁用 `SO_REUSEADDR`；若本机启用了 Windows ICS/`SharedAccess` 占用 UDP 67 将明确报错）。DHCP 响应仅下发 IP、掩码、默认网关（`Router = server_ip`）与租期，**不下发 Option 6 DNS**。
   - 发现主板时优先 2s 快轮询已知在线板与 DHCP 活跃租约 IP，后台 20s 异步扫描合并新板；双网口主板同时拿两个 IP 时，按 `boot_nonce` 自动去重为一台设备。也可在 `factory-pc.yaml` 中配置 `dhcp:` 段实现启动自动拉起。
