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

func TestIPCFinishQCGateAndAsyncShutdown(t *testing.T) {
	finishCh := make(chan string, 1)
	pcNow := time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)
	ex := &mockExec{
		board:     "rv1126b-ipc",
		stage:     "aging-pass",
		sn:        "IPC0000000000001",
		mac1:      "02:aa:bb:cc:dd:91",
		certOK:    true,
		boardTime: pcNow,
		resOut:    `{"board":"rv1126b-ipc","stage":"aging-pass","sn":"IPC0000000000001","overall":"PASS","full_pass":true}`,
	}
	var qcPassJSON string
	agSrv, err := agent.NewServer(agent.Options{
		FactoryCtlBin: "/usr/local/sbin/factory-ctl",
		Exec:          ex,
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
	// 1. 板端未过 QC 时（qc.passed=false）必须门禁拦截
	snapNoQC, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("IPC Inspect failed: %v", err)
	}
	if _, err := eng.Finish(context.Background(), snapNoQC, FinishRequest{FinishAction: "reboot", QCConfirmed: true}); err == nil {
		t.Fatal("finish without board qc.passed must fail")
	}

	// 2. 板端落盘 qc-pass（SN 匹配）后，未勾选 QCConfirmed 仍拦截；勾选后放行并记 MAC1 台账
	qcPassJSON = `{"status":"PASS","sn":"IPC0000000000001","ts":"2026-12-13T06:29:00Z"}`
	snap, err := eng.Inspect(context.Background(), ip)
	if err != nil {
		t.Fatalf("IPC Inspect with qc-pass failed: %v", err)
	}
	if !snap.QC.Passed || !snap.QC.SNMatch {
		t.Fatalf("expected qc.passed=true sn_match=true, got %+v", snap.QC)
	}
	if _, err := eng.Finish(context.Background(), snap, FinishRequest{FinishAction: "reboot", QCConfirmed: false}); err == nil {
		t.Fatal("ipc-os finish without QCConfirmed must fail")
	}
	fres, err := eng.Finish(context.Background(), snap, FinishRequest{FinishAction: "reboot", QCConfirmed: true, Operator: "qc1"})
	if err != nil {
		t.Fatalf("ipc-os finish with QCConfirmed failed: %v", err)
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

func TestEnrichAgingFromFallback(t *testing.T) {
	eng := &Engine{Now: func() time.Time { return time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC) }}
	snap := eng.InspectWithStatus(context.Background(), "192.168.10.100", proto.StatusResponse{
		OK:          true,
		OSFamily:    "nvr-os",
		Board:       "rv1126b-sata",
		MACCount:    2,
		Stage:       "pcba-pass",
		SN:          "SZNVRB1126001964",
		UTCTime:     "2026-12-23T03:00:00Z",
		Device:      proto.DeviceInfo{TempC: 28},
		Aging:       proto.AgingStatus{Status: "fail", FailReason: "thermal 85C >= 85C"},
		AgingFail:   "thermal 85C >= 85C\nat 86:10 of 120:00, max 85C, 2026-12-22 20:09:05",
		AgingScreen: "ddr1|RUN||4 rounds\nnpu|RUN||300 rounds\nvenc|FAIL||oom\nthermal|FAIL||now 85C, max 85C, limit 85C",
	})
	if snap.Aging.ElapsedS != 86*60+10 || snap.Aging.TargetS != 120*60 || snap.Aging.MaxTempC != 85 || snap.Aging.TempC != 28 {
		t.Fatalf("unexpected enriched aging: %+v", snap.Aging)
	}
	if len(snap.Aging.Loads) != 3 || snap.Aging.Loads[0].Rounds != 4 || snap.Aging.Loads[2].Status != "fail" {
		t.Fatalf("unexpected enriched loads: %+v", snap.Aging.Loads)
	}
}

func TestEnrichAgingFromFallbackOverridesStalePass(t *testing.T) {
	eng := &Engine{Now: func() time.Time { return time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC) }}
	// 兼容旧板端 agent：残留旧 PASS JSON 导致 Aging.Status="pass"，但 AgingFail 非空时必须强制覆盖为 fail
	snap := eng.InspectWithStatus(context.Background(), "192.168.10.101", proto.StatusResponse{
		OK:          true,
		OSFamily:    "nvr-os",
		Board:       "rv1126b-sata",
		MACCount:    2,
		Stage:       "pcba-pass",
		SN:          "SZNVRB1126001948",
		UTCTime:     "2026-12-23T03:00:00Z",
		Device:      proto.DeviceInfo{TempC: 38},
		Aging:       proto.AgingStatus{Status: "pass", ElapsedS: 7200, TargetS: 7200, MaxTempC: 68},
		AgingFail:   "ddr2 exited unexpectedly\nat 45:30 of 120:00, max 88C, 2026-12-23 02:10:00",
		AgingScreen: "ddr1|RUN||5 rounds\nddr2|FAIL||load process exited (rounds=3) | oom\nnpu|OK||120 rounds",
	})
	if snap.Aging.Status != "fail" || snap.Aging.ElapsedS != 45*60+30 || snap.Aging.MaxTempC != 88 || snap.Aging.TempC != 38 {
		t.Fatalf("stale pass must be overridden by aging_fail: %+v", snap.Aging)
	}
	if len(snap.Aging.Loads) != 3 || snap.Aging.Loads[1].Rounds != 3 || !strings.Contains(snap.Aging.Loads[1].Message, "| oom") {
		t.Fatalf("unexpected loads parsing: %+v", snap.Aging.Loads)
	}

	// 无 AgingScreen 时，整体重置必须清除旧 PASS 残留的 Loads 与 TempC（仅回填当前 Device.TempC）
	snapNoScreen := eng.InspectWithStatus(context.Background(), "192.168.10.102", proto.StatusResponse{
		OK:       true,
		OSFamily: "nvr-os",
		Board:    "rv1126b-sata",
		MACCount: 2,
		Stage:    "pcba-pass",
		SN:       "SZNVRB1126001949",
		UTCTime:  "2026-12-23T03:00:00Z",
		Device:   proto.DeviceInfo{TempC: 35},
		Aging: proto.AgingStatus{
			Status: "pass", ElapsedS: 7200, TargetS: 7200, TempC: 68, MaxTempC: 70,
			Loads: []proto.AgingLoad{{Name: "ddr1", Rounds: 99, Status: "pass"}},
		},
		AgingFail: "USERDATA NOT MOUNTED",
	})
	if snapNoScreen.Aging.Status != "fail" || len(snapNoScreen.Aging.Loads) != 0 ||
		snapNoScreen.Aging.ElapsedS != 0 || snapNoScreen.Aging.MaxTempC != 0 || snapNoScreen.Aging.TempC != 35 {
		t.Fatalf("stale PASS fields must be cleared on reset: %+v", snapNoScreen.Aging)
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
