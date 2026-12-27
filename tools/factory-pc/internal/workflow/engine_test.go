package workflow

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"factory-pc/internal/agent"
	"factory-pc/internal/agentclient"
	"factory-pc/internal/board"
	"factory-pc/internal/ledger"
	"factory-pc/internal/pki"
	"factory-pc/internal/proto"
)

type mockExec struct {
	mu          sync.Mutex
	calls       [][]string
	board       string
	stage       string
	sn          string
	mac1        string
	mac2        string
	resOut      string
	csrOut      string
	certOK      bool
	boardTime   time.Time
	dateSetArg  string
	finishCalls int
}

func (m *mockExec) Run(_ context.Context, name string, args ...string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, append([]string{name}, args...))

	if name == "date" && len(args) >= 3 && args[0] == "-u" && args[1] == "-s" {
		m.dateSetArg = args[2]
		if parsed, err := time.Parse("2006-01-02 15:04:05", args[2]); err == nil {
			m.boardTime = parsed.UTC()
		}
		return "", "", nil
	}
	if name == "hwclock" {
		return "", "", nil
	}
	if len(args) == 0 {
		return "", "no subcmd", errors.New("no subcmd")
	}
	switch args[0] {
	case "stage":
		if len(args) == 3 && args[1] == "set" {
			m.stage = args[2]
			return "stage -> " + args[2] + "\n", "", nil
		}
		return "stage: " + stageLabel(m.stage) + "\nsn   : " + stageLabel(m.sn) + "\nmac1 : " + stageLabel(m.mac1) + "\nmac2 : " + stageLabel(m.mac2) + "\n", "", nil
	case "result":
		return m.resOut, "", nil
	case "provision":
		// 校验无 shell 拼接且使用 --defer-pass
		m.stage = "pcba"
		if len(args) >= 3 && args[1] == "--defer-pass" {
			m.sn = args[2]
			if len(args) >= 4 {
				m.mac1 = args[3]
			}
			if len(args) >= 5 {
				m.mac2 = args[4]
			}
		}
		m.resOut = `{"board":"` + m.board + `","stage":"pcba","sn":"` + m.sn + `","result":"PROVISIONED","full":false}`
		return "provisioned (deferred), stage=pcba\n", "", nil
	case "csr":
		return m.csrOut, "", nil
	case "cert-install":
		if len(args) < 2 {
			return "", "missing cert", errors.New("missing cert")
		}
		if _, err := os.Stat(args[1]); err != nil {
			return "", "cert file missing", err
		}
		m.certOK = true
		return "installed\n", "", nil
	case "cert-verify":
		if !m.certOK {
			return "", "cert missing", errors.New("verify failed")
		}
		return "cert verify ok\n", "", nil
	case "finish":
		m.finishCalls++
		m.stage = "shipped"
		return "finished, stage -> shipped\n", "", nil
	default:
		return "", "", nil
	}
}

func startMockAgent(t *testing.T, ex *mockExec, factoryKey string, onFinish func(string)) (*agent.Server, *httptest.Server, *agentclient.HTTPClient, string) {
	t.Helper()
	agSrv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: "/usr/local/sbin/factory-ctl",
		FactoryKey:    factoryKey,
		Exec:          ex,
		ReadFile: func(path string) ([]byte, error) {
			if path == agent.DefaultBoardFile {
				return []byte(ex.board + "\n"), nil
			}
			return nil, os.ErrNotExist
		},
		Now:      func() time.Time { ex.mu.Lock(); defer ex.mu.Unlock(); return ex.boardTime },
		OnFinish: onFinish,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ts := httptest.NewServer(agSrv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	cli := &agentclient.HTTPClient{Port: port, FactoryKey: factoryKey, Client: ts.Client()}
	return agSrv, ts, cli, u.Hostname()
}

func TestShippedHardLockAndFactoryKey(t *testing.T) {
	// 1. stage=shipped 硬锁拒启
	exShipped := &mockExec{board: "rv1126b-sata", stage: "shipped", sn: "UMI0000000000001"}
	srv, _ := agent.NewServer(agent.Options{Exec: exShipped, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }})
	if _, _, err := srv.CheckAllowed(context.Background()); !errors.Is(err, agent.ErrShippedBlocked) {
		t.Fatalf("stage=shipped must be blocked, got %v", err)
	}

	// 2. 老开发板“空 stage + 非空 SN”同样硬锁拒启
	exLegacy := &mockExec{
		board:  "rk3566-sata",
		stage:  "",
		sn:     "LEGACY0000000001",
		resOut: `{"board":"rk3566-sata","stage":"","sn":"LEGACY0000000001","result":"PASS","full":true}`,
	}
	srv2, _ := agent.NewServer(agent.Options{Exec: exLegacy, ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }})
	if _, _, err := srv2.CheckAllowed(context.Background()); !errors.Is(err, agent.ErrShippedBlocked) {
		t.Fatalf("empty stage + non-empty SN must be blocked, got %v", err)
	}

	// 3. X-Factory-Key 校验：缺失或错误返回 401
	ex := &mockExec{board: "rv1126b-sata", stage: "", boardTime: time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)}
	_, ts, _, _ := startMockAgent(t, ex, "workshop-key-1", nil)
	resp, err := ts.Client().Get(ts.URL + proto.PathStatus)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without X-Factory-Key, got %d", resp.StatusCode)
	}
}

func TestEndToEndPlanBProvisionIdempotentAnd409Guards(t *testing.T) {
	const secretTok = "FT-PLANB-SECRET-TOKEN-888"
	const sn = "UMI0000000000001"
	pcNow := time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)

	ex := &mockExec{
		board:     "rv1126b-sata",
		stage:     "",
		boardTime: time.Date(2017, 8, 4, 0, 0, 0, 0, time.UTC), // 触发主动校时
		resOut:    `{"item":"tee","pass":true,"msg":"ok","sec":1}` + "\n" + `{"board":"rv1126b-nvr-sata","stage":"","sn":"","result":"PASS","full":true}`,
		csrOut:    `{"device_sn":"UMI0000000000001","csr_pem":"-----BEGIN CERTIFICATE REQUEST-----\nMOCK\n-----END CERTIFICATE REQUEST-----\n"}`,
	}
	agSrv, _, agCli, ip := startMockAgent(t, ex, "line-A", nil)

	// 测试 1：错误 boot_nonce 必须返回 409 Conflict
	_, err := agCli.ProvisionCSR(context.Background(), ip, proto.ProvisionCSRRequest{
		BootNonce: "wrong-nonce", ExpectedStage: "", SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	})
	var apiErr *agentclient.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on wrong boot_nonce, got %v", err)
	}

	// 测试 2：错误 expected_stage 必须返回 409 Conflict
	_, err = agCli.ProvisionCSR(context.Background(), ip, proto.ProvisionCSRRequest{
		BootNonce: agSrv.BootNonce(), ExpectedStage: "pcba", SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on wrong expected_stage, got %v", err)
	}

	// 启动模拟云平台（首次写号期间持续 500 模拟断网，手动重扫前恢复）
	var pkiOutage atomic.Bool
	pkiOutage.Store(true)
	var pkiCalls atomic.Int32
	pkiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pkiCalls.Add(1)
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["enroll_token"] != secretTok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if pkiOutage.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"temporary outage"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pki.IssuedCertificate{
			CertificatePEM: "-----BEGIN CERTIFICATE-----\nMOCKCERT\n-----END CERTIFICATE-----\n",
			CAChainPEM:     "-----BEGIN CERTIFICATE-----\nMOCKCA\n-----END CERTIFICATE-----\n",
			CertificateSN:  "CERT999",
			ExpiresAtMs:    pcNow.Add(365 * 24 * time.Hour).UnixMilli(),
		})
	}))
	defer pkiSrv.Close()

	logDir := t.TempDir()
	eng := &Engine{
		Agent:  agCli,
		PKI:    &pki.Client{URL: pkiSrv.URL, HTTPClient: pkiSrv.Client()},
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return pcNow }, Location: time.UTC},
		Now:    func() time.Time { return pcNow },
	}

	// Inspect 触发主动校时
	snap, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if !snap.ClockSynced || ex.dateSetArg == "" {
		t.Fatalf("expected clock sync to execute date -u -s, snap=%+v", snap)
	}

	// 首次写号成功但平台 500 -> 主板停在 stage=pcba
	_, err = eng.ProvisionAndSign(context.Background(), snap, ProvisionRequest{
		SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02", Token: secretTok, Operator: "op1",
	})
	if err == nil {
		t.Fatal("expected first ProvisionAndSign to fail on PKI 500")
	}
	if ex.stage != "pcba" {
		t.Fatalf("expected stage=pcba after PKI failure, got %q", ex.stage)
	}

	// 换不同 SN 尝试覆盖必须返回 409
	_, err = agCli.ProvisionCSR(context.Background(), ip, proto.ProvisionCSRRequest{
		BootNonce: agSrv.BootNonce(), ExpectedStage: "pcba", SN: "UMI0000000000999", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on different SN overwrite, got %v", err)
	}

	// #3：同 SN 但 MAC2 不一致时必须返回 409，禁止跳过写号
	_, err = agCli.ProvisionCSR(context.Background(), ip, proto.ProvisionCSRRequest{
		BootNonce: agSrv.BootNonce(), ExpectedStage: "pcba", SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:ff",
	})
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Code != "mac_mismatch" {
		t.Fatalf("expected 409 mac_mismatch on different MAC2, got %v", err)
	}

	// 重扫同 SN 幂等重试：跳过 provision --defer-pass，复用密钥完成发证并推进至 pcba-pass
	pkiOutage.Store(false)
	snap2, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("second Inspect failed: %v", err)
	}
	res, err := eng.ProvisionAndSign(context.Background(), snap2, ProvisionRequest{
		SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02", Token: secretTok, Operator: "op1",
	})
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if !res.SkippedWrite || res.StageAfter != "pcba-pass" || res.CertSN != "CERT999" || pkiCalls.Load() != 4 {
		t.Fatalf("unexpected retry result: %+v pkiCalls=%d", res, pkiCalls.Load())
	}

	// 安全红线：板端任何执行参数与 CSV 台账绝不含 token 明文
	for _, call := range ex.calls {
		if strings.Contains(strings.Join(call, " "), secretTok) {
			t.Fatalf("SECURITY VIOLATION: token leaked to board exec: %v", call)
		}
	}
	rawCSV, err := os.ReadFile(filepath.Join(logDir, "factory-log-20261213.csv"))
	if err != nil {
		t.Fatalf("read CSV failed: %v", err)
	}
	if strings.Contains(string(rawCSV), secretTok) {
		t.Fatal("SECURITY VIOLATION: token leaked into CSV")
	}
	rows, err := csv.NewReader(strings.NewReader(string(rawCSV))).ReadAll()
	if err != nil || len(rows) != 3 || len(rows[0]) != 17 {
		t.Fatalf("unexpected CSV rows=%d cols=%d err=%v", len(rows), len(rows[0]), err)
	}
	// 验证新增的 pcba_summary 列已写入
	if rows[0][11] != "pcba_summary" || rows[0][12] != "aging_minutes" || rows[0][13] != "aging_max_temp_c" {
		t.Fatalf("unexpected extended CSV headers: %v", rows[0][11:14])
	}
}

func TestManualQCConfirmCapabilityGateAndBootIDAndResignMACs(t *testing.T) {
	finishCh := make(chan string, 1)
	pcNow := time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-ipc",
		stage:     "aging-pass",
		sn:        "IPC0000000000001",
		mac1:      "02:aa:bb:cc:dd:91",
		certOK:    true,
		boardTime: pcNow,
		resOut:    `{"board":"rv1126b-ipc","stage":"aging-pass","sn":"IPC0000000000001","result":"PASS","full":true}`,
	}
	var qcPassJSON string
	curBoot := "boot-ipc-1"
	agSrv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: "/usr/local/sbin/factory-ctl",
		Exec:          ex,
		Board:         "rv1126b-ipc",
		OSFamily:      "ipc-os",
		Capabilities:  &proto.Capabilities{MACCount: 1, ManualQCConfirm: true, QCTimeoutSec: 330},
		ReadBootID:    func() string { return curBoot },
		ReadFile: func(path string) ([]byte, error) {
			switch path {
			case agent.DefaultBoardFile:
				return []byte(ex.board + "\n"), nil
			case agent.DefaultQCPassFile:
				if qcPassJSON != "" {
					return []byte(qcPassJSON), nil
				}
			}
			return nil, os.ErrNotExist
		},
		Now:      func() time.Time { return pcNow },
		OnFinish: func(action string) { finishCh <- action },
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ts := httptest.NewServer(agSrv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	agCli := &agentclient.HTTPClient{Port: port, Client: ts.Client()}
	ip := u.Hostname()

	logDir := t.TempDir()
	eng := &Engine{
		Agent:  agCli,
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return pcNow }, Location: time.UTC},
		Now:    func() time.Time { return pcNow },
	}
	// 1. 板端未过 QC 时拦截
	snapNoQC, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("IPC Inspect failed: %v", err)
	}
	if _, err := eng.Finish(context.Background(), snapNoQC, FinishRequest{FinishAction: "reboot", QCConfirmed: true}); err == nil {
		t.Fatal("finish without board qc.passed must fail")
	}

	// 2. boot_id 不匹配（跨重启旧 QC 凭证）必须拦截
	qcPassJSON = `{"status":"PASS","sn":"IPC0000000000001","boot_id":"old-boot-0","ts":"2026-12-13T06:29:00Z"}`
	snapStaleBoot, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatal(err)
	}
	if snapStaleBoot.QC.Passed || snapStaleBoot.QC.BootMatch {
		t.Fatalf("stale boot_id must not pass: %+v", snapStaleBoot.QC)
	}
	if _, err := eng.Finish(context.Background(), snapStaleBoot, FinishRequest{FinishAction: "reboot", QCConfirmed: true}); err == nil {
		t.Fatal("finish with stale boot_id must fail")
	}

	// 3. boot_id + SN 匹配，由 capabilities.manual_qc_confirm=true 驱动拦截未勾选，勾选后成功出货
	qcPassJSON = `{"status":"PASS","sn":"IPC0000000000001","boot_id":"boot-ipc-1","ts":"2026-12-13T06:29:00Z"}`
	snap, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("IPC Inspect with qc-pass failed: %v", err)
	}
	if !snap.QC.Passed || !snap.QC.SNMatch || !snap.QC.BootMatch || !snap.Capabilities.ManualQCConfirm {
		t.Fatalf("expected qc.passed+sn_match+boot_match+manual_qc_confirm, got qc=%+v caps=%+v", snap.QC, snap.Capabilities)
	}
	if _, err := eng.Finish(context.Background(), snap, FinishRequest{FinishAction: "reboot", QCConfirmed: false}); err == nil {
		t.Fatal("manual_qc_confirm=true finish without QCConfirmed must fail")
	}
	fres, err := eng.Finish(context.Background(), snap, FinishRequest{FinishAction: "reboot", QCConfirmed: true, Operator: "qc1"})
	if err != nil {
		t.Fatalf("finish with QCConfirmed failed: %v", err)
	}
	if ex.stage != "shipped" {
		t.Fatalf("expected stage=shipped, got %s", ex.stage)
	}
	rawCSV, err := os.ReadFile(fres.LedgerFile)
	if err != nil {
		t.Fatalf("read finish ledger: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(rawCSV))).ReadAll()
	if err != nil || len(rows) != 2 || rows[1][5] != "02:aa:bb:cc:dd:91" || rows[1][6] != "" {
		t.Fatalf("expected finish ledger mac1=02:aa:bb:cc:dd:91 mac2='', got rows=%v err=%v", rows, err)
	}
	select {
	case got := <-finishCh:
		if got != "reboot" {
			t.Fatalf("expected OnFinish(reboot), got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnFinish callback not triggered")
	}
}

// T4 回归：台账目录不可写时预检即阻断不碰主板；板端完成后若 CSV 写盘失败，返回 NeedsReconcile=true 绝不吞错。
func TestT4LedgerUnwritablePrecheckAndNoSwallow(t *testing.T) {
	pcNow := time.Date(2026, 12, 13, 7, 10, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-sata",
		stage:     "",
		boardTime: pcNow,
		resOut:    `{"board":"rv1126b-sata","stage":"","sn":"","result":"PASS","full":true}`,
		csrOut:    `{"device_sn":"UMI0000000000002","csr_pem":"MOCK"}`,
	}
	_, _, agCli, ip := startMockAgent(t, ex, "", nil)

	// 1. 预检阻断：logDir 指向普通文件导致不可写 -> 直接报错且不调用板端 provision
	badFile := filepath.Join(t.TempDir(), "not-a-dir")
	_ = os.WriteFile(badFile, []byte("x"), 0o644)
	engBad := &Engine{
		Agent:  agCli,
		PKI:    &pki.Client{URL: "http://127.0.0.1:1"},
		Ledger: &ledger.Writer{Dir: badFile, Now: func() time.Time { return pcNow }},
		Now:    func() time.Time { return pcNow },
	}
	snap, _ := engBad.Inspect(context.Background(), ip)
	if _, err := engBad.ProvisionAndSign(context.Background(), snap, ProvisionRequest{
		SN: "UMI0000000000002", MAC1: "02:aa:bb:cc:dd:11", MAC2: "02:aa:bb:cc:dd:12", Token: "tok",
	}); err == nil {
		t.Fatal("T4 precheck should block unwritable log_dir")
	}
	if ex.stage != "" {
		t.Fatalf("T4 board must NOT be touched when log_dir is unwritable, stage=%q", ex.stage)
	}

	// 2. 板端已完成但落盘时失败：在 PKI 回调中把目标 CSV 路径替换成目录使 Append 失败，验证 NeedsReconcile=true
	logDir := t.TempDir()
	csvTarget := filepath.Join(logDir, "factory-log-20261213.csv")
	pkiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = os.MkdirAll(csvTarget, 0o755) // 制造写盘失败
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pki.IssuedCertificate{
			CertificatePEM: "-----BEGIN CERTIFICATE-----\nOK\n-----END CERTIFICATE-----\n",
			CertificateSN:  "SN99",
		})
	}))
	defer pkiSrv.Close()

	eng := &Engine{
		Agent:  agCli,
		PKI:    &pki.Client{URL: pkiSrv.URL, HTTPClient: pkiSrv.Client()},
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return pcNow }, Location: time.UTC},
		Now:    func() time.Time { return pcNow },
	}
	res, err := eng.ProvisionAndSign(context.Background(), snap, ProvisionRequest{
		SN: "UMI0000000000002", MAC1: "02:aa:bb:cc:dd:11", MAC2: "02:aa:bb:cc:dd:12", Token: "tok",
	})
	if err != nil {
		t.Fatalf("board side succeeded, expected nil err with NeedsReconcile=true, got err=%v", err)
	}
	if !res.NeedsReconcile || res.LedgerError == "" {
		t.Fatalf("T4 FAILED: CSV write error was swallowed! res=%+v", res)
	}
}

type captureMACPKI struct {
	gotMACs []string
}

func (c *captureMACPKI) FactorySign(_ context.Context, _ []byte, _ string, macs []string) (pki.IssuedCertificate, error) {
	c.gotMACs = append([]string(nil), macs...)
	return pki.IssuedCertificate{
		CertificateSN:  "CERT-RESIGN-01",
		CertificatePEM: "-----BEGIN CERTIFICATE-----\nOK\n-----END CERTIFICATE-----\n",
		ExpiresAtMs:    time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli(),
	}, nil
}

func TestResignPCBAPassesSnapshotMACsToPKI(t *testing.T) {
	pcNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-sata",
		stage:     "pcba-pass",
		sn:        "SZNVRN0000000011",
		mac1:      "02:aa:bb:cc:11:01",
		mac2:      "02:aa:bb:cc:11:02",
		certOK:    false,
		boardTime: pcNow,
		csrOut:    `{"device_sn":"SZNVRN0000000011","csr_pem":"MOCK"}`,
	}
	_, _, agCli, ip := startMockAgent(t, ex, "", nil)
	capPKI := &captureMACPKI{}
	eng := &Engine{
		Agent:  agCli,
		PKI:    capPKI,
		Ledger: &ledger.Writer{Dir: t.TempDir(), Now: func() time.Time { return pcNow }, Location: time.UTC},
		Now:    func() time.Time { return pcNow },
	}
	snap, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.ResignPCBA(context.Background(), snap, "tok", "op1")
	if err != nil {
		t.Fatalf("ResignPCBA failed: %v", err)
	}
	if res.CertSN != "CERT-RESIGN-01" || len(capPKI.gotMACs) != 2 || capPKI.gotMACs[0] != "02:aa:bb:cc:11:01" || capPKI.gotMACs[1] != "02:aa:bb:cc:11:02" {
		t.Fatalf("ResignPCBA must pass snapshot MACs to PKI: res=%+v gotMACs=%v", res, capPKI.gotMACs)
	}
}

func TestInspectWithStatusPopulatesResultFailed(t *testing.T) {
	eng := &Engine{Now: func() time.Time { return time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC) }}
	snap := eng.InspectWithStatus(context.Background(), "192.168.10.50", proto.StatusResponse{
		OK:       true,
		OSFamily: "nvr-os",
		Board:    "rv1126b-sata",
		MACCount: 2,
		Overall:  "FAIL",
		UTCTime:  "2026-12-23T06:00:00Z",
		Items: []board.ItemResult{
			{Item: "ddr", Pass: true},
			{Item: "hdmi", Skip: true},
			{Item: "sata", Pass: false, Msg: "no disk"},
			{Item: "eth", Pass: false, Msg: "no link"},
		},
	})
	if len(snap.Result.Failed) != 2 || snap.Result.Failed[0] != "sata" || snap.Result.Failed[1] != "eth" {
		t.Fatalf("expected Result.Failed=[sata eth], got %v", snap.Result.Failed)
	}
}

func TestFormatPCBASummaryWithSkipItems(t *testing.T) {
	// SKIP 且 pass=false（旧 ipc-os 格式）不应被判定为失败项
	got := FormatPCBASummary(board.TestSummary{
		Status: "PASS",
		Items: []board.ItemResult{
			{Item: "ddr", Pass: true},
			{Item: "tf", Pass: false, Skip: true},
			{Item: "hdmi", Pass: true, Skip: true},
		},
	})
	if got != "1/3 PASS" {
		t.Fatalf("FormatPCBASummary with skip = %q, want %q", got, "1/3 PASS")
	}

	gotFail := FormatPCBASummary(board.TestSummary{
		Status: "FAIL",
		Items: []board.ItemResult{
			{Item: "ddr", Pass: true},
			{Item: "tf", Pass: false, Skip: true},
			{Item: "eth", Pass: false, Skip: false},
		},
	})
	if gotFail != "FAIL(1/3):eth" {
		t.Fatalf("FormatPCBASummary with fail+skip = %q, want %q", gotFail, "FAIL(1/3):eth")
	}
}

func TestNVRFinishLedgerFillsMAC1AndMAC2(t *testing.T) {
	pcNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-nvr-sata",
		stage:     "aging-pass",
		sn:        "SZNVRB1126009001",
		mac1:      "02:aa:bb:cc:11:01",
		mac2:      "02:aa:bb:cc:11:02",
		certOK:    true,
		boardTime: pcNow,
	}
	agSrv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: "/usr/local/sbin/factory-ctl",
		Exec:          ex,
		ReadFile: func(path string) ([]byte, error) {
			switch path {
			case agent.DefaultBoardFile:
				return []byte("rv1126b-nvr-sata\n"), nil
			case agent.DefaultQCPassFile:
				return []byte(`{"status":"PASS","sn":"SZNVRB1126009001","ts":"2026-12-26T09:59:00Z"}`), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return pcNow },
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(agSrv.Handler())
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	logDir := t.TempDir()
	eng := &Engine{
		Agent:  &agentclient.HTTPClient{Port: port, Client: ts.Client()},
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return pcNow }, Location: time.UTC},
		Now:    func() time.Time { return pcNow },
	}
	snap, err := eng.Inspect(context.Background(), u.Hostname())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	fres, err := eng.Finish(context.Background(), snap, FinishRequest{FinishAction: "poweroff", Operator: "op9"})
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	raw, err := os.ReadFile(fres.LedgerFile)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("unexpected CSV rows=%d err=%v", len(rows), err)
	}
	if rows[1][5] != "02:aa:bb:cc:11:01" || rows[1][6] != "02:aa:bb:cc:11:02" {
		t.Fatalf("expected finish MAC1/MAC2 populated, got mac1=%q mac2=%q", rows[1][5], rows[1][6])
	}
}

func TestEngineRunQCSendsExpectedStageAndGetsRunningState(t *testing.T) {
	pcNow := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-nvr-sata",
		stage:     "aging-pass",
		sn:        "SZNVRB1126009002",
		boardTime: pcNow,
	}
	agSrv, _, agCli, ip := startMockAgent(t, ex, "", nil)
	eng := &Engine{Agent: agCli, Now: func() time.Time { return pcNow }}
	snap, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := eng.RunQC(context.Background(), snap)
	if err != nil {
		t.Fatalf("RunQC failed: %v", err)
	}
	agSrv.WaitQC()
	if !resp.OK || resp.State != "running" || !resp.Started {
		t.Fatalf("unexpected RunQC response: %+v", resp)
	}
}

type stubResetAgent struct {
	resetResp proto.AgingResetResponse
	resetErr  error
	lastReq   proto.AgingResetRequest
	calls     int
}

func (s *stubResetAgent) Status(_ context.Context, _ string) (proto.StatusResponse, error) {
	return proto.StatusResponse{}, nil
}
func (s *stubResetAgent) SyncTime(_ context.Context, _ string, _ proto.SyncTimeRequest) (proto.SyncTimeResponse, error) {
	return proto.SyncTimeResponse{}, nil
}
func (s *stubResetAgent) ProvisionCSR(_ context.Context, _ string, _ proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error) {
	return proto.ProvisionCSRResponse{}, nil
}
func (s *stubResetAgent) CertInstall(_ context.Context, _ string, _ proto.CertInstallRequest) (proto.CertInstallResponse, error) {
	return proto.CertInstallResponse{}, nil
}
func (s *stubResetAgent) Finish(_ context.Context, _ string, _ proto.FinishRequest) (proto.FinishResponse, error) {
	return proto.FinishResponse{}, nil
}
func (s *stubResetAgent) RunQC(_ context.Context, _ string, _ proto.QCRunRequest) (proto.QCRunResponse, error) {
	return proto.QCRunResponse{}, nil
}
func (s *stubResetAgent) ResetAging(_ context.Context, _ string, req proto.AgingResetRequest) (proto.AgingResetResponse, error) {
	s.calls++
	s.lastReq = req
	if s.resetErr != nil {
		return proto.AgingResetResponse{}, s.resetErr
	}
	return s.resetResp, nil
}

func TestEngineResetAgingSuccessAndLedger(t *testing.T) {
	pcNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	ag := &stubResetAgent{
		resetResp: proto.AgingResetResponse{
			OK:            true,
			Stage:         "pcba-pass",
			Action:        "reboot",
			ClearedReason: "ddr1 memtester error",
		},
	}
	eng := &Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
		Now:    func() time.Time { return pcNow },
	}
	snap := BoardSnapshot{
		IP:        "192.168.10.20",
		Connected: true,
		Profile:   board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 2},
		Stage:     "pcba-pass",
		SN:        "SZNVRB1126001964",
		MAC1:      "c4:2a:fe:00:96:44",
		MAC2:      "c4:2a:fe:00:9e:14",
		BootNonce: "nonce-reset-1",
		Aging:     proto.AgingStatus{Status: "fail", ElapsedS: 1800, MaxTempC: 88, FailReason: "ddr1 memtester error"},
	}

	res, err := eng.ResetAging(context.Background(), snap, AgingResetRequest{
		Reboot:   true,
		Reason:   "更换电源并重涂硅脂",
		Operator: "OP01",
	})
	if err != nil {
		t.Fatalf("ResetAging failed: %v", err)
	}
	if ag.calls != 1 || !ag.lastReq.Reboot || ag.lastReq.ExpectedStage != "pcba-pass" || ag.lastReq.BootNonce != "nonce-reset-1" {
		t.Fatalf("unexpected ResetAging agent req: calls=%d req=%+v", ag.calls, ag.lastReq)
	}
	if res.Action != "reboot" || res.ClearedReason != "ddr1 memtester error" || res.LedgerFile == "" {
		t.Fatalf("unexpected ResetAging result: %+v", res)
	}

	raw, err := os.ReadFile(res.LedgerFile)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil || len(rows) != 2 {
		t.Fatalf("unexpected ledger rows: %v (err=%v)", rows, err)
	}
	if rows[1][1] != "aging_reset" || rows[1][4] != "SZNVRB1126001964" || rows[1][14] != "PASS" || rows[1][16] != "OP01" {
		t.Fatalf("unexpected ledger row: %v", rows[1])
	}
	if !strings.Contains(rows[1][11], "ddr1 memtester error") || !strings.Contains(rows[1][11], "更换电源并重涂硅脂") {
		t.Fatalf("expected cleared_reason and note in ledger summary, got %q", rows[1][11])
	}
}

func TestEngineResetAgingLegacy404FriendlyError(t *testing.T) {
	pcNow := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	ag := &stubResetAgent{
		resetErr: &agentclient.APIError{StatusCode: http.StatusNotFound, Message: "404 page not found"},
	}
	eng := &Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
		Now:    func() time.Time { return pcNow },
	}
	snap := BoardSnapshot{
		IP:        "192.168.10.21",
		Connected: true,
		Stage:     "pcba-pass",
		SN:        "SZNVRB1126001965",
		BootNonce: "nonce-old-agent",
		AgingFail: "overheat 90C",
	}

	_, err := eng.ResetAging(context.Background(), snap, AgingResetRequest{Reboot: true, Operator: "OP02"})
	if err == nil {
		t.Fatal("expected friendly error on 404")
	}
	if !strings.Contains(err.Error(), "factory-ctl stage set pcba-pass && reboot") {
		t.Fatalf("expected legacy 404 hint, got %q", err.Error())
	}
}

func TestEngineResetAgingRejectsNonFailed(t *testing.T) {
	ag := &stubResetAgent{}
	eng := &Engine{Agent: ag}
	snap := BoardSnapshot{
		IP:        "192.168.10.22",
		Connected: true,
		Stage:     "pcba-pass",
		Aging:     proto.AgingStatus{Status: "running"},
	}
	if _, err := eng.ResetAging(context.Background(), snap, AgingResetRequest{Reboot: true}); err == nil {
		t.Fatal("expected running aging to be rejected")
	}
	if ag.calls != 0 {
		t.Fatalf("agent must not be called when rejected locally, got %d", ag.calls)
	}
}

type finishReconcileAgent struct {
	finishErr error
	statusOut proto.StatusResponse
	statusErr error
}

func (a *finishReconcileAgent) Status(_ context.Context, _ string) (proto.StatusResponse, error) {
	return a.statusOut, a.statusErr
}
func (a *finishReconcileAgent) SyncTime(context.Context, string, proto.SyncTimeRequest) (proto.SyncTimeResponse, error) {
	return proto.SyncTimeResponse{}, nil
}
func (a *finishReconcileAgent) ProvisionCSR(context.Context, string, proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error) {
	return proto.ProvisionCSRResponse{}, nil
}
func (a *finishReconcileAgent) CertInstall(context.Context, string, proto.CertInstallRequest) (proto.CertInstallResponse, error) {
	return proto.CertInstallResponse{}, nil
}
func (a *finishReconcileAgent) Finish(context.Context, string, proto.FinishRequest) (proto.FinishResponse, error) {
	return proto.FinishResponse{}, a.finishErr
}
func (a *finishReconcileAgent) RunQC(context.Context, string, proto.QCRunRequest) (proto.QCRunResponse, error) {
	return proto.QCRunResponse{}, nil
}
func (a *finishReconcileAgent) ResetAging(context.Context, string, proto.AgingResetRequest) (proto.AgingResetResponse, error) {
	return proto.AgingResetResponse{}, nil
}

func TestEngineFinishInterruptReconcileBranches(t *testing.T) {
	pcNow := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	baseSnap := BoardSnapshot{
		IP:           "192.168.10.30",
		Connected:    true,
		Profile:      board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 2},
		Capabilities: proto.Capabilities{MACCount: 2},
		BootID:       "boot-1",
		Stage:        "aging-pass",
		SN:           "SZNVRB1126001964",
		MAC1:         "c4:2a:fe:00:96:44",
		MAC2:         "c4:2a:fe:00:9e:14",
		BootNonce:    "nonce-fin-1",
		Aging:        proto.AgingStatus{Status: "pass", ElapsedS: 7200, MaxTempC: 68},
		QC:           proto.QCStatus{State: "pass", Passed: true, SNMatch: true, BootMatch: true},
	}

	readLastRow := func(t *testing.T, dir string) []string {
		t.Helper()
		fp := filepath.Join(dir, "factory-log-"+pcNow.In(time.Local).Format("20060102")+".csv")
		raw, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read ledger: %v", err)
		}
		rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
		if err != nil || len(rows) < 2 {
			t.Fatalf("unexpected ledger rows: %v (err=%v)", rows, err)
		}
		return rows[len(rows)-1]
	}

	// 分支 1a：回执中断，复查 status 返回 stage=shipped -> 补记 PASS/shipped
	t.Run("recheck confirms shipped via status stage", func(t *testing.T) {
		dir := t.TempDir()
		eng := &Engine{
			Agent: &finishReconcileAgent{
				finishErr: errors.New("EOF"),
				statusOut: proto.StatusResponse{OK: true, Stage: "shipped"},
			},
			Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
			Now:    func() time.Time { return pcNow },
		}
		res, err := eng.Finish(context.Background(), baseSnap, FinishRequest{FinishAction: "poweroff", Operator: "OP1"})
		if err != nil {
			t.Fatalf("expected nil err when recheck confirms shipped, got %v", err)
		}
		if res.NeedsReconcile || !strings.Contains(res.ReconcileMessage, "确认板端已出货") {
			t.Fatalf("unexpected FinishResult: %+v", res)
		}
		row := readLastRow(t, dir)
		if row[10] != "shipped" || row[14] != "PASS" {
			t.Fatalf("expected stage_after=shipped result=PASS, got %v", row)
		}
	})

	// 分支 1b：回执中断，复查 status 返回 403 shipped 硬锁 -> 补记 PASS/shipped
	t.Run("recheck confirms shipped via 403 shipped", func(t *testing.T) {
		dir := t.TempDir()
		eng := &Engine{
			Agent: &finishReconcileAgent{
				finishErr: errors.New("connection reset by peer"),
				statusErr: &agentclient.APIError{StatusCode: http.StatusForbidden, Code: "shipped", Message: "device is shipped"},
			},
			Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
			Now:    func() time.Time { return pcNow },
		}
		_, err := eng.Finish(context.Background(), baseSnap, FinishRequest{FinishAction: "poweroff", Operator: "OP1"})
		if err != nil {
			t.Fatalf("expected nil err on 403 shipped, got %v", err)
		}
		row := readLastRow(t, dir)
		if row[10] != "shipped" || row[14] != "PASS" {
			t.Fatalf("expected stage_after=shipped result=PASS, got %v", row)
		}
	})

	// 分支 2：回执中断，复查明确仍在 aging-pass -> 记 FAIL/aging-pass
	t.Run("recheck confirms still aging-pass records FAIL", func(t *testing.T) {
		dir := t.TempDir()
		eng := &Engine{
			Agent: &finishReconcileAgent{
				finishErr: errors.New("finish write failed"),
				statusOut: proto.StatusResponse{OK: true, Stage: "aging-pass"},
			},
			Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
			Now:    func() time.Time { return pcNow },
		}
		res, err := eng.Finish(context.Background(), baseSnap, FinishRequest{FinishAction: "poweroff", Operator: "OP2"})
		if err == nil || res.NeedsReconcile {
			t.Fatalf("expected normal FAIL error (not reconcile), got res=%+v err=%v", res, err)
		}
		row := readLastRow(t, dir)
		if row[10] != "aging-pass" || row[14] != "FAIL" {
			t.Fatalf("expected stage_after=aging-pass result=FAIL, got %v", row)
		}
	})

	// 分支 3：回执中断且复查仍连不上 -> 记 NEEDS_RECONCILE/unknown 且 NeedsReconcile=true
	t.Run("recheck unreachable records NEEDS_RECONCILE", func(t *testing.T) {
		dir := t.TempDir()
		eng := &Engine{
			Agent: &finishReconcileAgent{
				finishErr: errors.New("EOF"),
				statusErr: errors.New("dial tcp timeout"),
			},
			Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
			Now:    func() time.Time { return pcNow },
		}
		res, err := eng.Finish(context.Background(), baseSnap, FinishRequest{FinishAction: "poweroff", Operator: "OP3"})
		if err == nil || !res.NeedsReconcile || res.LedgerFile == "" {
			t.Fatalf("expected NeedsReconcile=true with error and ledger file, got res=%+v err=%v", res, err)
		}
		row := readLastRow(t, dir)
		if row[10] != "unknown" || row[14] != "NEEDS_RECONCILE" {
			t.Fatalf("expected stage_after=unknown result=NEEDS_RECONCILE, got %v", row)
		}
	})

	// 分支 3b：回执中断且复查返回非 shipped 的 HTTP 403（如代理拦截/空 code）-> 必须记 NEEDS_RECONCILE，绝不误判为 PASS
	t.Run("recheck non-shipped 403 records NEEDS_RECONCILE", func(t *testing.T) {
		dir := t.TempDir()
		eng := &Engine{
			Agent: &finishReconcileAgent{
				finishErr: errors.New("EOF"),
				statusErr: &agentclient.APIError{StatusCode: http.StatusForbidden, Code: "proxy_blocked", Message: "forbidden"},
			},
			Ledger: &ledger.Writer{Dir: dir, Now: func() time.Time { return pcNow }},
			Now:    func() time.Time { return pcNow },
		}
		res, err := eng.Finish(context.Background(), baseSnap, FinishRequest{FinishAction: "poweroff", Operator: "OP4"})
		if err == nil || !res.NeedsReconcile {
			t.Fatalf("non-shipped 403 must require reconcile, got res=%+v err=%v", res, err)
		}
		row := readLastRow(t, dir)
		if row[10] != "unknown" || row[14] != "NEEDS_RECONCILE" {
			t.Fatalf("expected stage_after=unknown result=NEEDS_RECONCILE, got %v", row)
		}
	})
}
