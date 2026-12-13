package workflow

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"umi-factory-pc/internal/ledger"
	"umi-factory-pc/internal/pki"
)

type mockRunner struct {
	mu       sync.Mutex
	cmds     []string
	board    string
	stage    string
	sn       string
	dateOut  string
	resOut   string
	csrOut   string
	certOK   bool
	failCmd  string
	failMsg  string
}

func (m *mockRunner) Exec(_ context.Context, cmd string) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cmds = append(m.cmds, cmd)
	if m.failCmd != "" && strings.Contains(cmd, m.failCmd) {
		return "", m.failMsg, errors.New("mock fail")
	}
	switch {
	case strings.HasPrefix(cmd, "cat /etc/nvr/board"):
		return m.board + "\n", "", nil
	case cmd == "factory-ctl stage":
		if strings.Contains(m.board, "-ipc") {
			return "stage: " + stageLabel(m.stage) + "\nsn   : " + m.sn + "\n", "", nil
		}
		return stageLabel(m.stage) + "\n", "", nil
	case strings.HasPrefix(cmd, "date -u '+%Y %s'"):
		return m.dateOut + "\n", "", nil
	case strings.HasPrefix(cmd, "date -u -s "):
		return "", "", nil
	case cmd == "factory-ctl result":
		return m.resOut, "", nil
	case strings.HasPrefix(cmd, "factory-ctl provision --defer-pass"):
		m.stage = "pcba"
		parts := strings.Fields(cmd)
		if len(parts) >= 4 {
			m.sn = strings.Trim(parts[3], "'")
		}
		// 模拟 factory-ctl provision --defer-pass 消费本次 PASS 摘要并写入已落盘的 SN
		m.resOut = `{"board":"` + m.board + `","stage":"pcba","sn":"` + m.sn + `","result":"PROVISIONED","full":false}`
		return "provisioned (deferred), stage=pcba\n", "", nil
	case strings.HasPrefix(cmd, "factory-ctl csr "):
		return m.csrOut, "", nil
	case strings.Contains(cmd, "factory-ctl cert-install"):
		m.certOK = true
		return "installed\n", "", nil
	case strings.HasPrefix(cmd, "factory-ctl cert-verify"):
		if !m.certOK {
			return "", "cert missing", errors.New("verify failed")
		}
		return "cert verify ok\n", "", nil
	case cmd == "factory-ctl stage set pcba-pass":
		m.stage = "pcba-pass"
		return "stage -> pcba-pass\n", "", nil
	case strings.HasPrefix(cmd, "factory-ctl finish"):
		m.stage = "shipped"
		return "finished, stage -> shipped\n", "", nil
	default:
		return "", "", nil
	}
}

func (m *mockRunner) Close() error { return nil }

func TestFullNVRProvisionRetryAndNoTokenLeak(t *testing.T) {
	const secretTok = "FT-SUPER-SECRET-TOKEN-999"
	const sn = "UMI0000000000001"
	fixedNow := time.Date(2026, 12, 13, 4, 30, 0, 0, time.UTC)

	var pkiCalls int
	var failFirstPKI = true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pkiCalls++
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req["enroll_token"] != secretTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"bad token"}`))
			return
		}
		if failFirstPKI {
			failFirstPKI = false
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"upstream busy"}`))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pki.IssuedCertificate{
			CertificatePEM: "-----BEGIN CERTIFICATE-----\nMOCKCERT\n-----END CERTIFICATE-----\n",
			CAChainPEM:     "-----BEGIN CERTIFICATE-----\nMOCKCA\n-----END CERTIFICATE-----\n",
			CertificateSN:  "ABC123",
			ExpiresAtMs:    fixedNow.Add(365 * 24 * time.Hour).UnixMilli(),
		})
	}))
	defer srv.Close()

	logDir := t.TempDir()
	eng := &Engine{
		PKI:    &pki.Client{URL: srv.URL, HTTPClient: srv.Client()},
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return fixedNow }},
		Now:    func() time.Time { return fixedNow },
	}
	runner := &mockRunner{
		board:   "rv1126b-sata",
		stage:   "",
		dateOut: "2017 1500000000", // 触发主动校时
		resOut:  `{"item":"tee","pass":true,"msg":"ok","sec":1}` + "\n" + `{"board":"rv1126b-nvr-sata","stage":"","sn":"","result":"PASS","full":true}`,
		csrOut:  `{"device_sn":"UMI0000000000001","csr_pem":"-----BEGIN CERTIFICATE REQUEST-----\nMOCK\n-----END CERTIFICATE REQUEST-----\n"}`,
	}

	snap, err := eng.Inspect(context.Background(), runner, "192.168.10.50")
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if !snap.ClockSynced {
		t.Fatal("expected SyncClock to run for year 2017")
	}

	// 第一次尝试：写号成功但平台失败 -> 停在 stage=pcba
	_, err = eng.ProvisionAndSign(context.Background(), runner, snap, ProvisionRequest{
		SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02", Token: secretTok, Operator: "op1",
	})
	if err == nil {
		t.Fatal("first attempt should fail on PKI 500")
	}
	if runner.stage != "pcba" {
		t.Fatalf("board must remain in stage=pcba after PKI failure, got %q", runner.stage)
	}

	// 第二次重扫同一 SN：应跳过 provision --defer-pass，幂等复用密钥完成发证并置 pcba-pass
	snap2, err := eng.Inspect(context.Background(), runner, "192.168.10.50")
	if err != nil {
		t.Fatalf("second Inspect failed: %v", err)
	}
	res, err := eng.ProvisionAndSign(context.Background(), runner, snap2, ProvisionRequest{
		SN: sn, MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02", Token: secretTok, Operator: "op1",
	})
	if err != nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
	if !res.SkippedWrite || res.StageAfter != "pcba-pass" || res.CertSN != "ABC123" || pkiCalls != 2 {
		t.Fatalf("unexpected retry result: %+v pkiCalls=%d", res, pkiCalls)
	}

	// 安全红线 1：SSH 命令记录中绝不能出现 factory_token 明文
	for _, c := range runner.cmds {
		if strings.Contains(c, secretTok) {
			t.Fatalf("SECURITY VIOLATION: token leaked in SSH command: %s", c)
		}
	}
	// 安全红线 2：CSV 台账存在、14 列对齐、绝不含 factory_token 明文
	csvPath := filepath.Join(logDir, "factory-log-20261213.csv")
	rawCSV, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("read CSV failed: %v", err)
	}
	if strings.Contains(string(rawCSV), secretTok) {
		t.Fatal("SECURITY VIOLATION: token leaked in CSV ledger")
	}
	rows, err := csv.NewReader(strings.NewReader(string(rawCSV))).ReadAll()
	if err != nil || len(rows) != 3 || len(rows[0]) != 14 {
		t.Fatalf("unexpected CSV rows=%d cols=%d err=%v", len(rows), len(rows[0]), err)
	}
}

func TestConflict409AndIPCFinishGate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"conflict","message":"key mismatch"}`))
	}))
	defer srv.Close()

	eng := &Engine{
		PKI:    &pki.Client{URL: srv.URL, HTTPClient: srv.Client()},
		Ledger: &ledger.Writer{Dir: t.TempDir()},
		Now:    func() time.Time { return time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC) },
	}
	ipcRunner := &mockRunner{
		board:   "rv1126b-ipc",
		stage:   "pcba",
		sn:      "IPC0000000000001",
		dateOut: "2026 1797138000",
		resOut:  `{"board":"rv1126b-ipc","stage":"pcba","sn":"IPC0000000000001","overall":"PASS","full_pass":true}`,
		csrOut:  `{"device_sn":"IPC0000000000001","csr_pem":"MOCK"}`,
	}

	snap, err := eng.Inspect(context.Background(), ipcRunner, "192.168.10.60")
	if err != nil {
		t.Fatalf("IPC Inspect failed: %v", err)
	}
	_, err = eng.ProvisionAndSign(context.Background(), ipcRunner, snap, ProvisionRequest{
		SN: "IPC0000000000001", MAC1: "02:aa:bb:cc:dd:99", Token: "tok",
	})
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("expected 409 conflict Chinese error, got: %v", err)
	}
	if ipcRunner.stage != "pcba" {
		t.Fatalf("stage must stay pcba on 409, got %s", ipcRunner.stage)
	}

	// IPC aging-pass 出货门禁：未确认 factory-qc 必须拦截
	ipcRunner.stage = "aging-pass"
	ipcRunner.certOK = true
	snapFinish, _ := eng.Inspect(context.Background(), ipcRunner, "192.168.10.60")
	if _, err := eng.Finish(context.Background(), ipcRunner, snapFinish, FinishRequest{FinishAction: "none", QCConfirmed: false}); err == nil {
		t.Fatal("ipc-os finish without QCConfirmed should be blocked")
	}
	if _, err := eng.Finish(context.Background(), ipcRunner, snapFinish, FinishRequest{FinishAction: "none", QCConfirmed: true}); err != nil {
		t.Fatalf("ipc-os finish with QCConfirmed failed: %v", err)
	}
	if ipcRunner.stage != "shipped" {
		t.Fatalf("expected stage=shipped after finish, got %s", ipcRunner.stage)
	}
}
