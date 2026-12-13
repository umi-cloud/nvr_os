# umi-factory-pc

UMI 产线统一 PC 产测与发证工装（纯 Go 单文件 + 内置 Web 大屏），遵循 `nvr-contracts/docs/v3/shared/factory-test-pc-v3.md`，同时覆盖 `nvr-os`（RK3566 / RV1126B 双网口）与 `ipc-os`（RV1126B IPC 单网口）。

## 架构特点

- **PC 直签模式**：主板通过 SSH 执行 `factory-ctl provision --defer-pass` 与 `factory-ctl csr`，由 PC 本地直连 `https://api.vis.chinac.net/api/v3/pki/factory/sign` 完成签发，再灌回证书并 `cert-verify`、`stage set pcba-pass`。
- **令牌安全**：`factory_token` 仅驻留 PC 内存，绝不经 SSH 传给主板，绝不写入日志或 `factory-log-YYYYMMDD.csv`。
- **零环境依赖**：内置 `golang.org/x/crypto/ssh`（自动忽略 `known_hosts` 防换板冲突）与 `go:embed` Web 大屏（仅监听 `127.0.0.1`），Windows 双击即用。

## 编译 Windows 单文件

```bash
./build.sh
# 产物：dist/umi-factory-pc.exe
```

## 运行单元测试

```bash
go test -race -timeout 120s ./...
```

## 产线使用

1. 将 `dist/umi-factory-pc.exe`、产线 SSH 私钥与按 `factory-pc.example.yaml` 复制修改的 `factory-pc.yaml` 放在同一目录。
2. 双击 `umi-factory-pc.exe`，自动打开 `http://127.0.0.1:18090` 大屏。
3. 在顶部输入当批 `factory_token`（仅存内存）与操作员工号，接入主板即可按 `stage` 自动切换 PCBA 写号发证 / `pcba-pass` 补签 / `aging` 监控 / `aging-pass` 出货收尾界面。
