package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"factory-pc/internal/agentclient"
	"factory-pc/internal/board"
	"factory-pc/internal/config"
	"factory-pc/internal/dhcpserver"
	"factory-pc/internal/ledger"
	"factory-pc/internal/pki"
	"factory-pc/internal/pool"
	"factory-pc/internal/proto"
	"factory-pc/internal/workflow"
)

type spyAgent struct {
	mu             sync.Mutex
	status         proto.StatusResponse
	provisionCalls int
	provisionErr   error
	qcRunCalls       int
	qcRunLastReq     proto.QCRunRequest
	qcRunErr         error
	agingResetCalls  int
	agingResetReq    proto.AgingResetRequest
	agingResetResp   proto.AgingResetResponse
	agingResetErr    error
	statusHook       func(ctx context.Context, ip string)
	finishHook       func()
}

func (s *spyAgent) Status(ctx context.Context, ip string) (proto.StatusResponse, error) {
	s.mu.Lock()
	hook := s.statusHook
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, ip)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, nil
}
func (s *spyAgent) SyncTime(_ context.Context, _ string, _ proto.SyncTimeRequest) (proto.SyncTimeResponse, error) {
	return proto.SyncTimeResponse{OK: true}, nil
}
func (s *spyAgent) ProvisionCSR(_ context.Context, _ string, req proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.provisionCalls++
	if s.provisionErr != nil {
		return proto.ProvisionCSRResponse{}, s.provisionErr
	}
	s.status.SN = req.SN
	s.status.Stage = "pcba"
	return proto.ProvisionCSRResponse{OK: true, Provisioned: true, CSR: json.RawMessage(`{"csr_pem":"-----BEGIN CERTIFICATE REQUEST-----"}`)}, nil
}
func (s *spyAgent) CertInstall(_ context.Context, _ string, _ proto.CertInstallRequest) (proto.CertInstallResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Stage = "pcba-pass"
	s.status.CertVerified = true
	return proto.CertInstallResponse{OK: true, Stage: "pcba-pass"}, nil
}
func (s *spyAgent) Finish(_ context.Context, _ string, _ proto.FinishRequest) (proto.FinishResponse, error) {
	s.mu.Lock()
	hook := s.finishHook
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return proto.FinishResponse{OK: true}, nil
}
func (s *spyAgent) RunQC(_ context.Context, _ string, req proto.QCRunRequest) (proto.QCRunResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.qcRunCalls++
	s.qcRunLastReq = req
	if s.qcRunErr != nil {
		return proto.QCRunResponse{}, s.qcRunErr
	}
	return proto.QCRunResponse{OK: true, State: "running", Started: true, Message: "started"}, nil
}
func (s *spyAgent) ResetAging(_ context.Context, _ string, req proto.AgingResetRequest) (proto.AgingResetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agingResetCalls++
	s.agingResetReq = req
	if s.agingResetErr != nil {
		return proto.AgingResetResponse{}, s.agingResetErr
	}
	resp := s.agingResetResp
	if !resp.OK {
		resp.OK = true
		resp.Stage = "pcba-pass"
		if req.Reboot {
			resp.Action = "reboot"
		} else {
			resp.Action = "none"
		}
	}
	return resp, nil
}

type fakePKISigner struct {
	certSN string
}

func (f fakePKISigner) FactorySign(_ context.Context, _ []byte, _ string, _ []string) (pki.IssuedCertificate, error) {
	return pki.IssuedCertificate{
		CertificateSN:  f.certSN,
		CertificatePEM: "-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----",
		CAChainPEM:     "-----BEGIN CERTIFICATE-----\nCA\n-----END CERTIFICATE-----",
		ExpiresAtMs:    time.Date(2027, 12, 14, 0, 0, 0, 0, time.UTC).UnixMilli(),
	}, nil
}

// T2 回归：同 IP 换板（boot_nonce 变更）提交写操作必须 409 拦截，且 B 板零写操作。
func TestT2SameIPHotSwapBlocked409(t *testing.T) {
	boardB := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "", SN: "", BootNonce: "nonce-board-B-9999", FullPass: true, Overall: "PASS",
			UTCTime: "2026-12-13T07:00:00Z",
		},
	}
	cfg := config.Default()
	cfg.FactoryToken = "tok"
	srv := NewServer(cfg, &workflow.Engine{Agent: boardB})

	body := `{"expected_ip":"192.168.10.74","expected_boot_nonce":"nonce-board-A-1111","expected_stage":"","expected_sn":"","sn":"UMI0000000000001","mac1":"02:aa:bb:cc:dd:01","mac2":"02:aa:bb:cc:dd:02"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(body)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("T2 expected 409 Conflict on hot-swap, got %d: %s", rr.Code, rr.Body.String())
	}
	if boardB.provisionCalls != 0 {
		t.Fatalf("T2 FAILED: Board B was touched (%d provision calls)!", boardB.provisionCalls)
	}
}

func TestReportExportJSONAndTXTNoTokenLeakAndT5Offline404(t *testing.T) {
	cfg := config.Default()
	cfg.FactoryToken = "SECRET-EXPORT-TOKEN-777"
	srv := NewServer(cfg, &workflow.Engine{})
	snap := workflow.BoardSnapshot{
		IP:        "192.168.10.74",
		Connected: true,
		Profile:   board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 2},
		Stage:     "aging",
		SN:        "UMI0000000000074",
		Device:    proto.DeviceInfo{Kernel: "6.1.172", FWVersion: "3.0.1-rc.2", Slot: "a", TempC: 58, MemTotalMB: 3951},
		Result: board.TestSummary{
			Status: "PASS", FullPass: true,
			Items: []board.ItemResult{{Item: "ddr", Pass: true, Msg: "3951MB", Sec: 1}},
		},
		Aging: proto.AgingStatus{
			Status: "running", ElapsedS: 2700, TargetS: 7200, TempC: 58, MaxTempC: 63, LimitTempC: 85,
			Loads: []proto.AgingLoad{{Name: "ddr1", Rounds: 2, Status: "running"}},
		},
		UpdatedAtUTC: "2026-12-13T06:35:00Z",
	}
	srv.mu.Lock()
	srv.boards[snap.IP] = snap
	srv.snapshot = snap
	srv.selectedIP = snap.IP
	srv.mu.Unlock()

	h := srv.Handler()

	// JSON 报告导出
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/report?format=json&ip=192.168.10.74", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("JSON report status=%d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), cfg.FactoryToken) {
		t.Fatal("SECURITY VIOLATION: token leaked in JSON report")
	}
	var got workflow.BoardSnapshot
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || got.SN != snap.SN || got.Aging.MaxTempC != 63 {
		t.Fatalf("unexpected JSON report: err=%v got=%+v", err, got)
	}

	// TXT 报告导出
	rrTxt := httptest.NewRecorder()
	h.ServeHTTP(rrTxt, httptest.NewRequest(http.MethodGet, "/api/report?format=txt&ip=192.168.10.74", nil))
	if rrTxt.Code != http.StatusOK {
		t.Fatalf("TXT report status=%d", rrTxt.Code)
	}
	body := rrTxt.Body.String()
	if strings.Contains(body, cfg.FactoryToken) {
		t.Fatal("SECURITY VIOLATION: token leaked in TXT report")
	}
	if !strings.Contains(body, "UMI0000000000074") || !strings.Contains(body, "45/120 min") || !strings.Contains(body, "峰值 63 C") {
		t.Fatalf("TXT report missing expected fields:\n%s", body)
	}

	// T5 回归：请求离线/不存在 IP 的报告必须返回 404，严禁回退导出当前选中的其他板
	rrOff := httptest.NewRecorder()
	h.ServeHTTP(rrOff, httptest.NewRequest(http.MethodGet, "/api/report?format=json&ip=192.168.10.99", nil))
	if rrOff.Code != http.StatusNotFound {
		t.Fatalf("T5 expected 404 for offline IP, got %d: %s", rrOff.Code, rrOff.Body.String())
	}
	if strings.Contains(rrOff.Body.String(), "UMI0000000000074") {
		t.Fatal("T5 FAILED: offline report fell back to wrong board!")
	}
}

func TestShutdownEndpointBusyGuardAndTrigger(t *testing.T) {
	srv := NewServer(config.Config{ListenAddr: "127.0.0.1:18090"}, &workflow.Engine{})
	called := make(chan struct{}, 1)
	srv.OnShutdown = func() { called <- struct{}{} }
	h := srv.Handler()

	// 任务执行中严禁退出
	srv.mu.Lock()
	srv.busy = true
	srv.mu.Unlock()
	rrBusy := httptest.NewRecorder()
	h.ServeHTTP(rrBusy, httptest.NewRequest(http.MethodPost, "/api/shutdown", nil))
	if rrBusy.Code != http.StatusConflict {
		t.Fatalf("busy shutdown status=%d, want 409", rrBusy.Code)
	}

	// 空闲时允许退出并触发回调
	srv.mu.Lock()
	srv.busy = false
	srv.mu.Unlock()
	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, httptest.NewRequest(http.MethodPost, "/api/shutdown", nil))
	if rrOK.Code != http.StatusOK {
		t.Fatalf("idle shutdown status=%d, want 200", rrOK.Code)
	}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("OnShutdown callback not invoked")
	}
}

func TestPoolImportProvisionReserveMarkUsedAndRelease(t *testing.T) {
	dir := t.TempDir()
	poolStore, err := pool.Open(dir)
	if err != nil {
		t.Fatalf("pool.Open: %v", err)
	}
	agent := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "", SN: "", BootNonce: "nonce-pool-1", FullPass: true, Overall: "PASS",
			UTCTime: "2026-12-14T12:00:00Z",
			Device:  proto.DeviceInfo{ChipSerial: "CHIP-POOL-01"},
		},
	}
	cfg := config.Default()
	cfg.FactoryToken = "tok-pool"
	cfg.LogDir = dir
	eng := &workflow.Engine{
		Agent:  agent,
		PKI:    fakePKISigner{certSN: "CERT-POOL-01"},
		Ledger: &ledger.Writer{Dir: dir},
	}
	srv := NewServer(cfg, eng)
	srv.Pool = poolStore
	srv.snapshot = workflow.BoardSnapshot{
		IP: "192.168.10.20", Connected: true,
		Profile: board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 2},
		Stage:   "", SN: "", BootNonce: "nonce-pool-1",
		Device: proto.DeviceInfo{ChipSerial: "CHIP-POOL-01"},
	}
	h := srv.Handler()

	// 1. 导入 CSV 号池（2 条双网口记录）
	impBody := `{"filename":"batch.csv","csv":"sn,mac1,mac2\nUMI0000000000101,02:aa:bb:cc:01:01,02:aa:bb:cc:01:02\nUMI0000000000102,02:aa:bb:cc:02:01,02:aa:bb:cc:02:02\n"}`
	rrImp := httptest.NewRecorder()
	h.ServeHTTP(rrImp, httptest.NewRequest(http.MethodPost, "/api/pool/import", strings.NewReader(impBody)))
	if rrImp.Code != http.StatusOK {
		t.Fatalf("pool import status=%d body=%s", rrImp.Code, rrImp.Body.String())
	}

	// 2. GET /api/state 应自动给出第一条预填记录
	rrState := httptest.NewRecorder()
	h.ServeHTTP(rrState, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rrState.Code != http.StatusOK || !strings.Contains(rrState.Body.String(), "UMI0000000000101") {
		t.Fatalf("state missing pool next_entry: %d %s", rrState.Code, rrState.Body.String())
	}

	// 3. 带 from_pool=true 确认写号：应成功并自动把 101 标为 used
	prov1 := `{"expected_ip":"192.168.10.20","expected_boot_nonce":"nonce-pool-1","expected_stage":"","expected_sn":"","sn":"UMI0000000000101","mac1":"02:aa:bb:cc:01:01","mac2":"02:aa:bb:cc:01:02","from_pool":true}`
	rrProv1 := httptest.NewRecorder()
	h.ServeHTTP(rrProv1, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(prov1)))
	if rrProv1.Code != http.StatusOK {
		t.Fatalf("provision 101 failed: %d %s", rrProv1.Code, rrProv1.Body.String())
	}
	sumAfter1 := poolStore.Summary("", "CHIP-POOL-02", 2)
	if sumAfter1.Used != 1 || sumAfter1.Pending != 1 || sumAfter1.NextEntry == nil || sumAfter1.NextEntry.SN != "UMI0000000000102" {
		t.Fatalf("pool after 101 unexpected: %+v", sumAfter1)
	}

	// 4. 换新空板重提已用 101 -> 必须 409 阻断
	agent.status.SN = ""
	agent.status.Stage = ""
	agent.status.BootNonce = "nonce-pool-2"
	agent.status.Device.ChipSerial = "CHIP-POOL-02"
	provDup := `{"expected_ip":"192.168.10.20","expected_boot_nonce":"nonce-pool-2","expected_stage":"","expected_sn":"","sn":"UMI0000000000101","mac1":"02:aa:bb:cc:01:01","mac2":"02:aa:bb:cc:01:02","from_pool":true}`
	rrDup := httptest.NewRecorder()
	h.ServeHTTP(rrDup, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(provDup)))
	if rrDup.Code != http.StatusConflict {
		t.Fatalf("duplicate used SN expected 409, got %d: %s", rrDup.Code, rrDup.Body.String())
	}

	// 5. 若写号在落盘 SN 前即失败，保留号码 102 必须自动释放回 pending
	agent.provisionErr = context.DeadlineExceeded
	provFail := `{"expected_ip":"192.168.10.20","expected_boot_nonce":"nonce-pool-2","expected_stage":"","expected_sn":"","sn":"UMI0000000000102","mac1":"02:aa:bb:cc:02:01","mac2":"02:aa:bb:cc:02:02","from_pool":true}`
	rrFail := httptest.NewRecorder()
	h.ServeHTTP(rrFail, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(provFail)))
	if rrFail.Code != http.StatusUnprocessableEntity {
		t.Fatalf("failed provision expected 422, got %d: %s", rrFail.Code, rrFail.Body.String())
	}
	sumAfterFail := poolStore.Summary("", "CHIP-POOL-03", 2)
	if sumAfterFail.Pending != 1 || sumAfterFail.Reserved != 0 {
		t.Fatalf("unwritten SN should auto-release back to pending: %+v", sumAfterFail)
	}

	// 6. 模板与状态导出均可用
	rrTpl := httptest.NewRecorder()
	h.ServeHTTP(rrTpl, httptest.NewRequest(http.MethodGet, "/api/pool/export?template=1", nil))
	if rrTpl.Code != http.StatusOK || !strings.Contains(rrTpl.Body.String(), "sn,mac1,mac2") {
		t.Fatalf("template export failed: %d", rrTpl.Code)
	}
	rrExp := httptest.NewRecorder()
	h.ServeHTTP(rrExp, httptest.NewRequest(http.MethodGet, "/api/pool/export", nil))
	if rrExp.Code != http.StatusOK || !strings.Contains(rrExp.Body.String(), "CERT-POOL-01") {
		t.Fatalf("pool export failed: %d %s", rrExp.Code, rrExp.Body.String())
	}
}

func TestDedupeBoardsByBootNonce(t *testing.T) {
	ips := []string{
		"192.168.10.102",
		"192.168.10.101",
		"192.168.10.105",
		"192.168.10.110",
		"192.168.10.111",
	}
	boards := map[string]workflow.BoardSnapshot{
		"192.168.10.102": {IP: "192.168.10.102", BootNonce: "nonce-A", Connected: true},
		"192.168.10.101": {IP: "192.168.10.101", BootNonce: "nonce-A", Connected: true},
		"192.168.10.105": {IP: "192.168.10.105", BootNonce: "nonce-B", Connected: true},
		"192.168.10.110": {IP: "192.168.10.110", BootNonce: "", Connected: true},
		"192.168.10.111": {IP: "192.168.10.111", BootNonce: "", Connected: true},
	}

	gotIPs, gotBoards := dedupeBoardsByBootNonce(ips, boards, "")
	if len(gotIPs) != 4 || len(gotBoards) != 4 {
		t.Fatalf("expected 4 boards after dedupe, got ips=%v boards=%d", gotIPs, len(gotBoards))
	}
	if _, ok := gotBoards["192.168.10.101"]; !ok {
		t.Fatalf("expected lexicographically smaller IP 192.168.10.101, got %v", gotIPs)
	}
	if _, ok := gotBoards["192.168.10.102"]; ok {
		t.Fatalf("expected duplicate IP 192.168.10.102 to be dropped, got %v", gotIPs)
	}

	gotSelIPs, gotSelBoards := dedupeBoardsByBootNonce(ips, boards, "192.168.10.102")
	if len(gotSelIPs) != 4 || len(gotSelBoards) != 4 {
		t.Fatalf("expected 4 boards with selectedIP, got %v", gotSelIPs)
	}
	if _, ok := gotSelBoards["192.168.10.102"]; !ok {
		t.Fatalf("expected selectedIP 192.168.10.102 to win, got %v", gotSelIPs)
	}
}

func TestHandleDHCPStartGatewayBlockedReturns409(t *testing.T) {
	mgr := dhcpserver.NewManager(dhcpserver.Options{})
	mgr.ListNICsFn = func() ([]dhcpserver.NICInfo, error) {
		return []dhcpserver.NICInfo{
			{
				Name:       "Ethernet",
				Index:      7,
				IPv4s:      []string{"192.168.10.1"},
				HasGateway: true,
				Gateways:   []string{"192.168.1.1"},
				Up:         true,
			},
		}, nil
	}

	s := &Server{DHCP: mgr}
	raw, _ := json.Marshal(map[string]any{
		"interface":   "Ethernet",
		"server_ip":   "192.168.10.1",
		"subnet_mask": "255.255.255.0",
		"pool_start":  "192.168.10.100",
		"pool_end":    "192.168.10.200",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/dhcp/start", bytes.NewReader(raw))
	rec := httptest.NewRecorder()
	s.handleDHCPStart(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON response: %v", err)
	}
	if resp["code"] != "gateway_blocked" {
		t.Fatalf("expected code=gateway_blocked, got %+v", resp)
	}
}

func TestHandleDHCPSetupNICGatewayBlocked409(t *testing.T) {
	setupCalls := 0
	mgr := dhcpserver.NewManager(dhcpserver.Options{})
	mgr.ListNICsFn = func() ([]dhcpserver.NICInfo, error) {
		return []dhcpserver.NICInfo{
			{Name: "Wi-Fi", Index: 9, Up: true, IPv4s: []string{"10.0.0.5/24"}, HasGateway: true, Gateways: []string{"10.0.0.1"}},
		}, nil
	}
	mgr.SetupNICFn = func(nic, ip, mask string) dhcpserver.SetupResult {
		setupCalls++
		return dhcpserver.SetupResult{OK: true, Steps: []string{"ok"}}
	}
	s := &Server{DHCP: mgr}

	// 1. 未确认时必须 409 拦截且不得触发 SetupNICFn
	rawBlocked, _ := json.Marshal(map[string]any{
		"interface":   "Wi-Fi",
		"server_ip":   "192.168.10.1",
		"subnet_mask": "255.255.255.0",
	})
	rec1 := httptest.NewRecorder()
	s.handleDHCPSetupNIC(rec1, httptest.NewRequest(http.MethodPost, "/api/dhcp/setup-nic", bytes.NewReader(rawBlocked)))
	if rec1.Code != http.StatusConflict || setupCalls != 0 {
		t.Fatalf("expected 409 and 0 setup calls, got code=%d calls=%d body=%s", rec1.Code, setupCalls, rec1.Body.String())
	}
	if !strings.Contains(rec1.Body.String(), `"gateway_blocked"`) {
		t.Fatalf("expected gateway_blocked code, got %s", rec1.Body.String())
	}

	// 2. 显式 force_allow_gateway=true 时放行
	rawForce, _ := json.Marshal(map[string]any{
		"interface":           "Wi-Fi",
		"server_ip":           "192.168.10.1",
		"subnet_mask":         "255.255.255.0",
		"force_allow_gateway": true,
	})
	rec2 := httptest.NewRecorder()
	s.handleDHCPSetupNIC(rec2, httptest.NewRequest(http.MethodPost, "/api/dhcp/setup-nic", bytes.NewReader(rawForce)))
	if rec2.Code != http.StatusOK || setupCalls != 1 {
		t.Fatalf("expected 200 and 1 setup call with force_allow_gateway, got code=%d calls=%d body=%s", rec2.Code, setupCalls, rec2.Body.String())
	}
}

func TestUIPrefsConcurrentSafetyAndDHCPConnectGatewayGuard(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			on := i%2 == 0
			p := UIPrefs{
				Operator:      fmt.Sprintf("OP-%02d", i),
				InputMode:     "scan",
				SoundEnabled:  &on,
				DHCPAutoStart: true,
				DHCP: dhcpserver.Options{
					Interface:  "Ethernet 2",
					ServerIP:   "192.168.10.1",
					SubnetMask: "255.255.255.0",
					PoolStart:  "192.168.10.100",
					PoolEnd:    "192.168.10.200",
					LeaseSec:   3600,
				},
			}
			if err := SavePrefs(dir, p); err != nil {
				t.Errorf("concurrent SavePrefs(%d): %v", i, err)
			}
			_ = LoadPrefs(dir)
		}()
	}
	wg.Wait()

	out := LoadPrefs(dir)
	if out.InputMode != "scan" || out.DHCP.Interface != "Ethernet 2" || !strings.HasPrefix(out.Operator, "OP-") {
		t.Fatalf("LoadPrefs after concurrent writes invalid: %+v", out)
	}

	// 验证 /api/dhcp/connect 对含网关网卡先做 409 拦截，绝不先改 IP
	mgr := dhcpserver.NewManager(dhcpserver.Options{})
	mgr.ListNICsFn = func() ([]dhcpserver.NICInfo, error) {
		return []dhcpserver.NICInfo{
			{Name: "Wi-Fi", Index: 9, Up: true, IPv4s: []string{"10.0.0.5/24"}, HasGateway: true, Gateways: []string{"10.0.0.1"}},
		}, nil
	}
	s := &Server{DHCP: mgr}
	raw, _ := json.Marshal(map[string]any{
		"interface":   "Wi-Fi",
		"server_ip":   "192.168.10.1",
		"subnet_mask": "255.255.255.0",
		"pool_start":  "192.168.10.100",
		"pool_end":    "192.168.10.200",
	})
	rec := httptest.NewRecorder()
	s.handleDHCPConnect(rec, httptest.NewRequest(http.MethodPost, "/api/dhcp/connect", bytes.NewReader(raw)))
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 from /api/dhcp/connect on gateway NIC, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestPollOnceSlowAgingBoardDiscoveredOnce(t *testing.T) {
	var statusHits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proto.PathStatus {
			statusHits.Add(1)
			// 模拟老化满载板 1.1s 才返回 /api/v1/status（超过原 800ms 硬超时）
			time.Sleep(1100 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(proto.StatusResponse{
				OK:        true,
				OSFamily:  "nvr-os",
				Board:     "rv1126b-nvr-sata",
				MACCount:  2,
				Stage:     "pcba-pass",
				SN:        "UMI3026121800077",
				BootNonce: "nonce-aging-slow-1",
				UTCTime:   time.Now().UTC().Format(time.RFC3339),
				Aging:     proto.AgingStatus{Status: "running", ElapsedS: 600, TargetS: 7200, TempC: 62, MaxTempC: 65},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatalf("parse test server port: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("atoi port: %v", err)
	}

	cfg := config.Default()
	cfg.AgentPort = port
	cfg.ScanCIDRs = []string{"127.0.0.1/32"}
	srv := NewServer(cfg, &workflow.Engine{
		Agent: &spyAgent{},
	})
	srv.pollOnce(context.Background())

	srv.mu.RLock()
	snap := srv.snapshot
	srv.mu.RUnlock()
	if !snap.Connected || snap.Stage != "pcba-pass" || snap.SN != "UMI3026121800077" {
		t.Fatalf("slow aging board not discovered: %+v", snap)
	}
	if hits := statusHits.Load(); hits != 1 {
		t.Fatalf("expected exactly 1 /api/v1/status call per pollOnce, got %d", hits)
	}
}

func TestFaviconStaticAssetsServed200(t *testing.T) {
	srv := NewServer(config.Default(), &workflow.Engine{})
	h := srv.Handler()
	for _, path := range []string{"/favicon.png", "/favicon.ico"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK || rr.Body.Len() == 0 {
			t.Fatalf("GET %s expected 200 non-empty, got code=%d len=%d", path, rr.Code, rr.Body.Len())
		}
	}
}

func TestUIClosedGracePeriodAndRefreshCancel(t *testing.T) {
	shutCh := make(chan struct{}, 1)
	srv := NewServer(config.Default(), &workflow.Engine{})
	srv.uiCloseGrace = 80 * time.Millisecond
	srv.OnShutdown = func() {
		select {
		case shutCh <- struct{}{}:
		default:
		}
	}
	h := srv.Handler()

	// 1. 模拟 F5 刷新：/api/ui-closed 后紧接着 /api/state，宽限计时器必须取消、不退出
	rrClose := httptest.NewRecorder()
	h.ServeHTTP(rrClose, httptest.NewRequest(http.MethodPost, "/api/ui-closed", strings.NewReader("{}")))
	if rrClose.Code != http.StatusOK {
		t.Fatalf("ui-closed code=%d", rrClose.Code)
	}
	rrState := httptest.NewRecorder()
	h.ServeHTTP(rrState, httptest.NewRequest(http.MethodGet, "/api/state", nil))
	if rrState.Code != http.StatusOK {
		t.Fatalf("state code=%d", rrState.Code)
	}
	select {
	case <-shutCh:
		t.Fatal("F5 refresh (/api/state) should cancel pending ui-closed shutdown")
	case <-time.After(140 * time.Millisecond):
	}

	// 2. 模拟写号期间强行关窗：busy 期间不得中断，busy 结束后顺延自动退出
	srv.mu.Lock()
	srv.busy = true
	srv.mu.Unlock()
	rrBusyClose := httptest.NewRecorder()
	h.ServeHTTP(rrBusyClose, httptest.NewRequest(http.MethodPost, "/api/ui-closed", strings.NewReader("{}")))
	if rrBusyClose.Code != http.StatusOK {
		t.Fatalf("ui-closed busy code=%d", rrBusyClose.Code)
	}
	select {
	case <-shutCh:
		t.Fatal("must not shutdown while busy=true")
	case <-time.After(140 * time.Millisecond):
	}
	srv.mu.Lock()
	srv.busy = false
	srv.mu.Unlock()
	select {
	case <-shutCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected deferred OnShutdown after busy transitions to false")
	}

	// 3. 模拟空闲态真正关窗：/api/ui-closed 后无新请求，宽限到期自动触发 OnShutdown
	rrClose2 := httptest.NewRecorder()
	h.ServeHTTP(rrClose2, httptest.NewRequest(http.MethodPost, "/api/ui-closed", strings.NewReader("{}")))
	if rrClose2.Code != http.StatusOK {
		t.Fatalf("ui-closed 2 code=%d", rrClose2.Code)
	}
	select {
	case <-shutCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected OnShutdown after ui-closed grace period")
	}
}

func TestHandleOpenLogDir(t *testing.T) {
	cfg := config.Default()
	cfg.LogDir = t.TempDir()
	srv := NewServer(cfg, &workflow.Engine{})
	var opened string
	srv.OnOpenLogDir = func(dir string) error {
		opened = dir
		return nil
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/open-log-dir", nil))
	if rr.Code != http.StatusOK || opened != cfg.LogDir {
		t.Fatalf("open-log-dir failed: code=%d opened=%q want=%q body=%s", rr.Code, opened, cfg.LogDir, rr.Body.String())
	}
}

func TestScanModeBlocksUsedSNBeforeTouchingBoard(t *testing.T) {
	dir := t.TempDir()
	lw := &ledger.Writer{Dir: dir, Location: time.UTC, Now: func() time.Time { return time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC) }}
	if _, err := lw.Append(ledger.Record{
		Station: "pcba", DeviceSN: "UMI0000000000201", MAC1: "02:aa:bb:cc:20:01", CertSN: "CERT-OLD-201",
		StageAfter: "pcba-pass", Result: "PASS",
	}); err != nil {
		t.Fatalf("append ledger: %v", err)
	}
	poolStore, err := pool.Open(dir)
	if err != nil {
		t.Fatalf("pool.Open: %v", err)
	}
	agent := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 1,
			BootNonce: "nonce-scan-1", FullPass: true, Overall: "PASS",
			UTCTime: "2026-12-14T12:00:00Z",
			Device:  proto.DeviceInfo{ChipSerial: "CHIP-SCAN-02"},
		},
	}
	cfg := config.Default()
	cfg.FactoryToken = "tok-scan"
	cfg.LogDir = dir
	eng := &workflow.Engine{
		Agent:  agent,
		PKI:    fakePKISigner{certSN: "CERT-SCAN-01"},
		Ledger: &ledger.Writer{Dir: dir},
	}
	srv := NewServer(cfg, eng)
	srv.Pool = poolStore
	srv.snapshot = workflow.BoardSnapshot{
		IP: "192.168.10.30", Connected: true,
		Profile:   board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 1},
		BootNonce: "nonce-scan-1",
		Device:    proto.DeviceInfo{ChipSerial: "CHIP-SCAN-02"},
	}
	h := srv.Handler()

	// 扫码解析即提示重号，前端据此硬拦截
	rrParse := httptest.NewRecorder()
	h.ServeHTTP(rrParse, httptest.NewRequest(http.MethodPost, "/api/parse-barcode", strings.NewReader(`{"raw":"UMI0000000000201"}`)))
	var parsed struct {
		Duplicate       bool   `json:"duplicate"`
		DuplicateReason string `json:"duplicate_reason"`
	}
	if err := json.Unmarshal(rrParse.Body.Bytes(), &parsed); err != nil || !parsed.Duplicate || !strings.Contains(parsed.DuplicateReason, "CERT-OLD-201") {
		t.Fatalf("parse-barcode should flag duplicate: %d %s", rrParse.Code, rrParse.Body.String())
	}

	// 绕过前端直接提交也必须 409，且不得碰主板
	prov := `{"expected_ip":"192.168.10.30","expected_boot_nonce":"nonce-scan-1","expected_stage":"","expected_sn":"","sn":"UMI0000000000201","mac1":"02:aa:bb:cc:20:01"}`
	rrProv := httptest.NewRecorder()
	h.ServeHTTP(rrProv, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(prov)))
	if rrProv.Code != http.StatusConflict || !strings.Contains(rrProv.Body.String(), "sn_duplicate") {
		t.Fatalf("scan-mode duplicate SN expected 409 sn_duplicate, got %d: %s", rrProv.Code, rrProv.Body.String())
	}
	if agent.provisionCalls != 0 {
		t.Fatalf("board must not be touched on duplicate SN, provision calls=%d", agent.provisionCalls)
	}

	// 未用过的新号正常写入
	provNew := `{"expected_ip":"192.168.10.30","expected_boot_nonce":"nonce-scan-1","expected_stage":"","expected_sn":"","sn":"UMI0000000000202","mac1":"02:aa:bb:cc:20:02"}`
	rrNew := httptest.NewRecorder()
	h.ServeHTTP(rrNew, httptest.NewRequest(http.MethodPost, "/api/provision", strings.NewReader(provNew)))
	if rrNew.Code != http.StatusOK {
		t.Fatalf("fresh SN provision failed: %d %s", rrNew.Code, rrNew.Body.String())
	}

	// 同一块板已是 202 时再扫 202 属于续办，不算重号
	srv.mu.Lock()
	srv.snapshot.SN = "UMI0000000000202"
	srv.mu.Unlock()
	rrRetry := httptest.NewRecorder()
	h.ServeHTTP(rrRetry, httptest.NewRequest(http.MethodPost, "/api/parse-barcode", strings.NewReader(`{"raw":"UMI0000000000202"}`)))
	if strings.Contains(rrRetry.Body.String(), `"duplicate":true`) {
		t.Fatalf("same-board retry must not be flagged: %s", rrRetry.Body.String())
	}

	// P1-11：同板返修/断网续办第 2 步单独扫 MAC（02:aa:bb:cc:20:02 属于 UMI0000000000202），不得被历史 MAC 查重误拦截
	rrMACStep2 := httptest.NewRecorder()
	h.ServeHTTP(rrMACStep2, httptest.NewRequest(http.MethodPost, "/api/parse-barcode", strings.NewReader(`{"raw":"02:aa:bb:cc:20:02"}`)))
	if strings.Contains(rrMACStep2.Body.String(), `"duplicate":true`) {
		t.Fatalf("same-board 2-step MAC scan must not be flagged duplicate: %s", rrMACStep2.Body.String())
	}
	// 但若扫的是另一块板 201 的历史 MAC（02:aa:bb:cc:20:01），仍必须拦截为 duplicate
	rrMACOther := httptest.NewRecorder()
	h.ServeHTTP(rrMACOther, httptest.NewRequest(http.MethodPost, "/api/parse-barcode", strings.NewReader(`{"raw":"02:aa:bb:cc:20:01"}`)))
	if !strings.Contains(rrMACOther.Body.String(), `"duplicate":true`) {
		t.Fatalf("other-board historical MAC must still be flagged duplicate: %s", rrMACOther.Body.String())
	}
}

func TestHandlePoolReconcileConcurrencyAndLedgerFirstOrderAndSlowScanTargetGuard(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.LogDir = dir
	eng := &workflow.Engine{Ledger: &ledger.Writer{Dir: dir}}
	srv := NewServer(cfg, eng)
	st, err := pool.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ImportCSV("pool.csv", "sn,mac1,mac2\nSZNVRN0000000301,02:aa:bb:cc:31:01,02:aa:bb:cc:31:02\n"); err != nil {
		t.Fatal(err)
	}
	if err := st.ReserveWithCheck(pool.ReserveRequest{
		SN: "SZNVRN0000000301", MAC1: "02:aa:bb:cc:31:01", MAC2: "02:aa:bb:cc:31:02",
		MACCount: 2, ChipSerial: "chip-301", IP: "10.0.0.31", BootNonce: "n31",
	}); err != nil {
		t.Fatal(err)
	}
	srv.Pool = st
	srv.mu.Lock()
	srv.boards["10.0.0.31"] = workflow.BoardSnapshot{
		IP:           "10.0.0.31",
		Connected:    true,
		Stage:        "pcba-pass",
		SN:           "SZNVRN0000000301",
		CertVerified: true,
		Profile:      board.Profile{Board: "rv1126b-sata", OSFamily: "nvr-os", MACCount: 2},
	}
	srv.mu.Unlock()
	h := srv.Handler()

	// P2-4：busy 期间调用 reconcile 返回 409
	srv.mu.Lock()
	srv.busy = true
	srv.mu.Unlock()
	rrBusy := httptest.NewRecorder()
	h.ServeHTTP(rrBusy, httptest.NewRequest(http.MethodPost, "/api/pool/reconcile", strings.NewReader(`{"sn":"SZNVRN0000000301"}`)))
	if rrBusy.Code != http.StatusConflict {
		t.Fatalf("busy reconcile expected 409, got %d: %s", rrBusy.Code, rrBusy.Body.String())
	}
	srv.mu.Lock()
	srv.busy = false
	srv.mu.Unlock()

	// P2-4：先写台账再 MarkUsed —— 当台账目录不可写时号池必须维持 reserved
	if err := os.MkdirAll(eng.Ledger.TodayFilePath(), 0o755); err != nil {
		t.Fatal(err)
	}
	rrFail := httptest.NewRecorder()
	h.ServeHTTP(rrFail, httptest.NewRequest(http.MethodPost, "/api/pool/reconcile", strings.NewReader(`{"sn":"SZNVRN0000000301"}`)))
	if rrFail.Code == http.StatusOK {
		t.Fatalf("reconcile expected error when ledger locked/dir, got 200")
	}
	if _, stillReserved := st.FindReservedBySN("SZNVRN0000000301"); !stillReserved {
		t.Fatal("pool entry must remain reserved when ledger write fails")
	}
	_ = os.RemoveAll(eng.Ledger.TodayFilePath())

	// 正常核销成功：先写台账再 MarkUsed
	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, httptest.NewRequest(http.MethodPost, "/api/pool/reconcile", strings.NewReader(`{"sn":"SZNVRN0000000301"}`)))
	if rrOK.Code != http.StatusOK {
		t.Fatalf("reconcile expected 200, got %d: %s", rrOK.Code, rrOK.Body.String())
	}
	if _, stillReserved := st.FindReservedBySN("SZNVRN0000000301"); stillReserved {
		t.Fatal("pool entry should be marked used after successful reconcile")
	}

	// P2-4：设置手动 targetIP 后，异步慢扫描合并必须被忽略
	srv.mu.Lock()
	srv.targetIP = "10.0.0.31"
	srv.mu.Unlock()
	srv.mergeDiscoveredNewBoards(map[string]workflow.BoardSnapshot{
		"10.0.0.99": {IP: "10.0.0.99", Connected: true},
	}, "10.0.0.31")
	srv.mu.RLock()
	_, polluted := srv.boards["10.0.0.99"]
	srv.mu.RUnlock()
	if polluted {
		t.Fatal("mergeDiscoveredNewBoards must ignore async slow scan when targetIP is set")
	}

	// P1-12：多板快轮询必须跳过正在写操作的 busyIP（不向 busyIP 发 GET /api/v1/status），同时不阻塞其他板刷新
	var busyHits, idleHits atomic.Int32
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := busyLn.Addr().(*net.TCPAddr).Port
	idleLn, err := net.Listen("tcp", fmt.Sprintf("127.0.0.2:%d", port))
	if err != nil {
		_ = busyLn.Close()
		t.Skipf("127.0.0.2 loopback not available: %v", err)
	}
	busyAgent := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		busyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	busyAgent.Listener = busyLn
	busyAgent.Start()
	defer busyAgent.Close()

	idleAgent := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idleHits.Add(1)
		_ = json.NewEncoder(w).Encode(proto.StatusResponse{
			OK:           true,
			Board:        "rv1126b-sata",
			OSFamily:     "nvr-os",
			BootNonce:    "idle-nonce",
			Stage:        "pcba-pass",
			SN:           "SZNVRN0000000399",
			Capabilities: proto.Capabilities{MACCount: 2, QCTimeoutSec: 90},
		})
	}))
	idleAgent.Listener = idleLn
	idleAgent.Start()
	defer idleAgent.Close()

	cfgPoll := config.Default()
	cfgPoll.LogDir = dir
	cfgPoll.AgentPort = port
	cfgPoll.TargetIP = ""
	cfgPoll.ScanCIDRs = nil
	srvPoll := NewServer(cfgPoll, &workflow.Engine{Ledger: &ledger.Writer{Dir: dir}})
	srvPoll.mu.Lock()
	srvPoll.lastSlowScan = time.Now()
	srvPoll.boards["127.0.0.1"] = workflow.BoardSnapshot{IP: "127.0.0.1", Connected: true, BootNonce: "busy-nonce"}
	srvPoll.boards["127.0.0.2"] = workflow.BoardSnapshot{IP: "127.0.0.2", Connected: true, BootNonce: "idle-nonce"}
	srvPoll.busy = true
	srvPoll.busyIP = "127.0.0.1"
	srvPoll.mu.Unlock()
	srvPoll.pollOnce(context.Background())
	if busyHits.Load() != 0 {
		t.Fatalf("fast poll must skip busyIP 127.0.0.1, got %d requests", busyHits.Load())
	}
	if idleHits.Load() == 0 {
		t.Fatalf("fast poll must still refresh non-busy aging board 127.0.0.2 while another board is busy")
	}
}

func TestDHCPClearLeasesGuards(t *testing.T) {
	cfg := config.Default()
	srv := NewServer(cfg, &workflow.Engine{})
	h := srv.Handler()

	// 1. DHCP 未初始化返回 503
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/dhcp/clear-leases", nil))
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil DHCP expected 503, got %d: %s", rr.Code, rr.Body.String())
	}

	// 2. busy 期间返回 409
	srv.DHCP = dhcpserver.NewManager(dhcpserver.Options{})
	srv.mu.Lock()
	srv.busy = true
	srv.mu.Unlock()
	rrBusy := httptest.NewRecorder()
	h.ServeHTTP(rrBusy, httptest.NewRequest(http.MethodPost, "/api/dhcp/clear-leases", nil))
	if rrBusy.Code != http.StatusConflict {
		t.Fatalf("busy clear-leases expected 409, got %d: %s", rrBusy.Code, rrBusy.Body.String())
	}

	// 3. 空闲状态返回 200
	srv.mu.Lock()
	srv.busy = false
	srv.mu.Unlock()
	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, httptest.NewRequest(http.MethodPost, "/api/dhcp/clear-leases", nil))
	if rrOK.Code != http.StatusOK {
		t.Fatalf("idle clear-leases expected 200, got %d: %s", rrOK.Code, rrOK.Body.String())
	}
}

func TestUICloseProbeDoesNotCancelAndRequestUICloseRespectsBusy(t *testing.T) {
	cfg := config.Default()
	srv := NewServer(cfg, &workflow.Engine{})
	srv.uiCloseGrace = 60 * time.Millisecond
	closed := make(chan struct{}, 1)
	srv.OnShutdown = func() {
		select {
		case closed <- struct{}{}:
		default:
		}
	}
	h := srv.Handler()

	// 触发 /api/ui-closed 后，重复启动探测 /api/state?probe=1 不得取消退出定时器
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/ui-closed", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("ui-closed expected 200, got %d", rr.Code)
	}
	rrProbe := httptest.NewRecorder()
	h.ServeHTTP(rrProbe, httptest.NewRequest(http.MethodGet, "/api/state?probe=1", nil))
	if rrProbe.Code != http.StatusOK {
		t.Fatalf("state probe expected 200, got %d", rrProbe.Code)
	}
	select {
	case <-closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("probe=1 should NOT have cancelled ui-close timer")
	}

	// RequestUIClose 在 busy 期间必须顺延，busy 释放后才退出
	srv.mu.Lock()
	srv.busy = true
	srv.mu.Unlock()
	srv.RequestUIClose()
	select {
	case <-closed:
		t.Fatal("RequestUIClose must not shut down while busy")
	case <-time.After(100 * time.Millisecond):
	}
	srv.mu.Lock()
	srv.busy = false
	srv.mu.Unlock()
	select {
	case <-closed:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RequestUIClose should complete after busy clears")
	}
}

func TestHandleSelectOfflineAndDefaultPrefsInputMode(t *testing.T) {
	// P1-8: 默认 InputMode 为空字符串，兼容显式保存的 scan/pool
	if got := defaultPrefs().InputMode; got != "" {
		t.Fatalf("defaultPrefs().InputMode = %q, want empty", got)
	}
	dir := t.TempDir()
	if err := SavePrefs(dir, UIPrefs{InputMode: "scan"}); err != nil {
		t.Fatal(err)
	}
	if loaded := LoadPrefs(dir); loaded.InputMode != "scan" {
		t.Fatalf("LoadPrefs should preserve explicit scan, got %q", loaded.InputMode)
	}

	// P1-3: handleSelect 目标离线返回 404 且返回真实 selected_ip
	cfg := config.Default()
	srv := NewServer(cfg, &workflow.Engine{})
	srv.selectedIP = "192.168.10.10"
	srv.boards["192.168.10.10"] = workflow.BoardSnapshot{IP: "192.168.10.10", Connected: true}
	srv.boards["192.168.10.11"] = workflow.BoardSnapshot{IP: "192.168.10.11", Connected: false}
	h := srv.Handler()

	rr404 := httptest.NewRecorder()
	h.ServeHTTP(rr404, httptest.NewRequest(http.MethodPost, "/api/select", strings.NewReader(`{"ip":"192.168.10.11"}`)))
	if rr404.Code != http.StatusNotFound || !strings.Contains(rr404.Body.String(), `"selected_ip":"192.168.10.10"`) {
		t.Fatalf("offline select expected 404 with real selected_ip, got %d: %s", rr404.Code, rr404.Body.String())
	}

	rrOK := httptest.NewRecorder()
	h.ServeHTTP(rrOK, httptest.NewRequest(http.MethodPost, "/api/select", strings.NewReader(`{"ip":"192.168.10.10"}`)))
	if rrOK.Code != http.StatusOK {
		t.Fatalf("online select expected 200, got %d: %s", rrOK.Code, rrOK.Body.String())
	}
}

func TestHandleFinishMultiBoardNoSnapshotPollution(t *testing.T) {
	cfg := config.Default()
	cfg.LogDir = t.TempDir()
	cfg.FinishAction = "none"

	ag := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "aging-pass", SN: "UMI0000000000020", BootNonce: "nonce-20",
			UTCTime: "2026-12-23T06:00:00Z",
			QC:      proto.QCStatus{State: "pass", Passed: true, SNMatch: true},
		},
	}
	eng := &workflow.Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: cfg.LogDir},
		Now:    func() time.Time { return time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC) },
	}
	srv := NewServer(cfg, eng)
	// 当前选中板 A（192.168.10.10），并发收尾板 B（192.168.10.20）
	boardA := workflow.BoardSnapshot{IP: "192.168.10.10", Connected: true, Stage: "pcba-pass", SN: "UMI0000000000010", BootNonce: "nonce-10"}
	boardB := workflow.BoardSnapshot{IP: "192.168.10.20", Connected: true, Stage: "aging-pass", SN: "UMI0000000000020", BootNonce: "nonce-20"}
	srv.selectedIP = "192.168.10.10"
	srv.snapshot = boardA
	srv.boards["192.168.10.10"] = boardA
	srv.boards["192.168.10.20"] = boardB

	rr := httptest.NewRecorder()
	body := `{"expected_ip":"192.168.10.20","expected_boot_nonce":"nonce-20","expected_stage":"aging-pass","expected_sn":"UMI0000000000020"}`
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/finish", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("finish board B expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	srv.mu.RLock()
	gotA := srv.snapshot
	gotB := srv.boards["192.168.10.20"]
	srv.mu.RUnlock()
	if gotA.IP != "192.168.10.10" || gotA.Stage != "pcba-pass" {
		t.Fatalf("selected board A snapshot was polluted: %+v", gotA)
	}
	if gotB.IP != "192.168.10.20" || gotB.Stage != "shipped" {
		t.Fatalf("board B should be updated to shipped: %+v", gotB)
	}
}

func TestHandleFinishNeedsReconcilePassesWarning(t *testing.T) {
	cfg := config.Default()
	logDir := t.TempDir()
	cfg.LogDir = logDir
	cfg.FinishAction = "none"

	ag := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "aging-pass", SN: "UMI0000000000021", BootNonce: "nonce-21",
			UTCTime: "2026-12-23T06:00:00Z",
			QC:      proto.QCStatus{State: "pass", Passed: true, SNMatch: true, BootMatch: true},
		},
		// 模拟 CheckWritable 预检通过、板端 Finish 成功后，落盘瞬间目标 CSV 被占/损坏触发 NeedsReconcile
		finishHook: func() {
			_ = os.MkdirAll(filepath.Join(logDir, "factory-log-20261223.csv"), 0o755)
		},
	}
	eng := &workflow.Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: logDir, Now: func() time.Time { return time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC) }, Location: time.UTC},
		Now:    func() time.Time { return time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC) },
	}
	srv := NewServer(cfg, eng)
	srv.selectedIP = "192.168.10.21"
	srv.boards["192.168.10.21"] = workflow.BoardSnapshot{IP: "192.168.10.21", Connected: true, Stage: "aging-pass", SN: "UMI0000000000021", BootNonce: "nonce-21"}

	rr := httptest.NewRecorder()
	body := `{"expected_ip":"192.168.10.21","expected_boot_nonce":"nonce-21","expected_stage":"aging-pass","expected_sn":"UMI0000000000021"}`
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/finish", strings.NewReader(body)))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 with needs_reconcile, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["needs_reconcile"] != true || strings.TrimSpace(fmt.Sprint(resp["warning"])) == "" {
		t.Fatalf("expected needs_reconcile=true with warning, got: %s", rr.Body.String())
	}
}

func TestHandleQCRunAndFinishQCGate(t *testing.T) {
	cfg := config.Default()
	cfg.LogDir = t.TempDir()
	ag := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "aging-pass", SN: "UMI0000000000030", BootNonce: "nonce-30",
			UTCTime: "2026-12-26T06:00:00Z",
			QC:      proto.QCStatus{State: "fail", Passed: false, SNMatch: false},
		},
	}
	eng := &workflow.Engine{Agent: ag, Ledger: &ledger.Writer{Dir: cfg.LogDir}}
	srv := NewServer(cfg, eng)
	h := srv.Handler()

	// 1. QC 未通过时 /api/finish 必须拦截返回 422
	finBody := `{"expected_ip":"192.168.10.30","expected_boot_nonce":"nonce-30","expected_stage":"aging-pass","expected_sn":"UMI0000000000030"}`
	rrFin := httptest.NewRecorder()
	h.ServeHTTP(rrFin, httptest.NewRequest(http.MethodPost, "/api/finish", strings.NewReader(finBody)))
	if rrFin.Code != http.StatusUnprocessableEntity {
		t.Fatalf("finish without QC pass expected 422, got %d: %s", rrFin.Code, rrFin.Body.String())
	}

	// 2. /api/qc/run 触发重测成功并传 expected_stage="aging-pass"、响应含 state="running"
	qcBody := `{"expected_ip":"192.168.10.30","expected_boot_nonce":"nonce-30","expected_stage":"aging-pass","expected_sn":"UMI0000000000030"}`
	rrQC := httptest.NewRecorder()
	h.ServeHTTP(rrQC, httptest.NewRequest(http.MethodPost, "/api/qc/run", strings.NewReader(qcBody)))
	if rrQC.Code != http.StatusOK || ag.qcRunCalls != 1 || ag.qcRunLastReq.ExpectedStage != "aging-pass" || !strings.Contains(rrQC.Body.String(), `"state":"running"`) {
		t.Fatalf("qc/run expected 200 state=running expected_stage=aging-pass, got %d calls=%d req=%+v body=%s", rrQC.Code, ag.qcRunCalls, ag.qcRunLastReq, rrQC.Body.String())
	}
	srv.mu.RLock()
	st := srv.boards["192.168.10.30"].QC.State
	srv.mu.RUnlock()
	if st != "running" {
		t.Fatalf("expected board QC state running after /api/qc/run, got %q", st)
	}
}

func TestPollOnceActionGenPreventsStaleOverwrite(t *testing.T) {
	cfg := config.Default()
	cfg.LogDir = t.TempDir()
	cfg.TargetIP = "192.168.10.40"
	cfg.FinishAction = "none"

	pollEntered := make(chan struct{})
	pollRelease := make(chan struct{})
	var firstCall atomic.Bool

	ag := &spyAgent{
		status: proto.StatusResponse{
			OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
			Stage: "aging-pass", SN: "UMI0000000000040", BootNonce: "nonce-40",
			UTCTime: "2026-12-26T06:00:00Z",
			QC:      proto.QCStatus{State: "pass", Passed: true, SNMatch: true},
		},
		statusHook: func(_ context.Context, _ string) {
			if firstCall.CompareAndSwap(false, true) {
				close(pollEntered)
				<-pollRelease
			}
		},
	}
	eng := &workflow.Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: cfg.LogDir},
		Now:    func() time.Time { return time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC) },
	}
	srv := NewServer(cfg, eng)

	// 1. 后台发起一次慢 pollOnce，停在 Status 调用中（拿到的将是旧 aging-pass 状态）
	pollDone := make(chan struct{})
	go func() {
		srv.pollOnce(context.Background())
		close(pollDone)
	}()
	<-pollEntered

	// 2. 在慢 pollOnce 飞行期间完成 /api/finish，将状态推进至 shipped 并递增 actionGen
	finBody := `{"expected_ip":"192.168.10.40","expected_boot_nonce":"nonce-40","expected_stage":"aging-pass","expected_sn":"UMI0000000000040"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/finish", strings.NewReader(finBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("finish expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 3. 放行陈旧 pollOnce，验证其不会把刚完成的 shipped 回滚为 aging-pass
	close(pollRelease)
	<-pollDone

	srv.mu.RLock()
	gotStage := srv.snapshot.Stage
	srv.mu.RUnlock()
	if gotStage != "shipped" {
		t.Fatalf("stale pollOnce overwrote shipped state back to %q", gotStage)
	}
}

func TestMultiBoardDebounceBusyNonBlockingAndReconcileAndResignMarkUsed(t *testing.T) {
	t.Run("3 consecutive miss debounce keeps board online on 2 transient misses and evicts on 3rd", func(t *testing.T) {
		srv := NewServer(config.Default(), &workflow.Engine{})
		snapA := workflow.BoardSnapshot{IP: "192.168.10.11", Connected: true, Stage: "pcba-pass", SN: "SZNVRN0000000011", BootNonce: "n11"}
		snapB := workflow.BoardSnapshot{IP: "192.168.10.12", Connected: true, Stage: "pcba-pass", SN: "SZNVRN0000000012", BootNonce: "n12"}
		srv.boards[snapA.IP] = snapA
		srv.boards[snapB.IP] = snapB
		srv.selectedIP = snapA.IP
		srv.snapshot = snapA

		// 1st & 2nd miss for board A while board B stays responsive -> board A MUST stay online
		for i := 1; i <= 2; i++ {
			srv.mergePolledBoards(map[string]workflow.BoardSnapshot{snapB.IP: snapB}, snapA.IP, 0)
			if _, ok := srv.boards[snapA.IP]; !ok {
				t.Fatalf("board A evicted too early on miss %d", i)
			}
		}
		// 3rd consecutive miss -> board A evicted
		srv.mergePolledBoards(map[string]workflow.BoardSnapshot{snapB.IP: snapB}, snapA.IP, 0)
		if _, ok := srv.boards[snapA.IP]; ok {
			t.Fatal("board A should be evicted after 3 consecutive misses")
		}
	})

	t.Run("busy on board A does not block refresh of board B", func(t *testing.T) {
		srv := NewServer(config.Default(), &workflow.Engine{})
		srv.boards["192.168.10.11"] = workflow.BoardSnapshot{IP: "192.168.10.11", Connected: true, Stage: "pcba", BootNonce: "n11"}
		srv.boards["192.168.10.12"] = workflow.BoardSnapshot{IP: "192.168.10.12", Connected: true, Stage: "pcba-pass", BootNonce: "n12", Aging: proto.AgingStatus{ElapsedS: 100}}
		_, _, ok := srv.beginActionFor("192.168.10.11")
		if !ok {
			t.Fatal("beginActionFor failed")
		}
		defer srv.endAction()

		updatedB := workflow.BoardSnapshot{IP: "192.168.10.12", Connected: true, Stage: "pcba-pass", BootNonce: "n12", Aging: proto.AgingStatus{ElapsedS: 200}}
		srv.mergePolledBoards(map[string]workflow.BoardSnapshot{"192.168.10.12": updatedB}, "192.168.10.11", 0)
		if srv.boards["192.168.10.12"].Aging.ElapsedS != 200 {
			t.Fatalf("busy on board A must not block board B refresh: got %+v", srv.boards["192.168.10.12"].Aging)
		}
	})

	t.Run("pending_reconcile detected and one-click /api/pool/reconcile marks used and writes ledger", func(t *testing.T) {
		dir := t.TempDir()
		poolStore, err := pool.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := poolStore.ImportCSV("r.csv", "sn,mac1,mac2\nSZNVRN0000000077,02:aa:bb:cc:77:01,02:aa:bb:cc:77:02\n"); err != nil {
			t.Fatal(err)
		}
		if err := poolStore.Reserve("SZNVRN0000000077", "02:aa:bb:cc:77:01", "02:aa:bb:cc:77:02", "CHIP77", "192.168.10.77", "n77"); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		cfg.LogDir = dir
		lw := &ledger.Writer{Dir: dir}
		srv := NewServer(cfg, &workflow.Engine{Ledger: lw})
		srv.Pool = poolStore
		srv.boards["192.168.10.77"] = workflow.BoardSnapshot{
			IP: "192.168.10.77", Connected: true,
			Profile:      board.ProfileFromCapabilities("rv1126b-sata", "nvr-os", 2, ""),
			Stage:        "pcba-pass",
			SN:           "SZNVRN0000000077",
			MAC1:         "02:aa:bb:cc:77:01",
			MAC2:         "02:aa:bb:cc:77:02",
			CertVerified: true,
		}
		h := srv.Handler()

		// /api/state 上报 pending_reconcile
		rrState := httptest.NewRecorder()
		h.ServeHTTP(rrState, httptest.NewRequest(http.MethodGet, "/api/state", nil))
		if rrState.Code != http.StatusOK || !strings.Contains(rrState.Body.String(), "SZNVRN0000000077") {
			t.Fatalf("expected pending_reconcile in /api/state: %s", rrState.Body.String())
		}

		// POST /api/pool/reconcile 一键核销补账
		rrRec := httptest.NewRecorder()
		h.ServeHTTP(rrRec, httptest.NewRequest(http.MethodPost, "/api/pool/reconcile", strings.NewReader(`{"sn":"SZNVRN0000000077"}`)))
		if rrRec.Code != http.StatusOK {
			t.Fatalf("reconcile expected 200, got %d: %s", rrRec.Code, rrRec.Body.String())
		}
		if _, stillRes := poolStore.FindReservedBySN("SZNVRN0000000077"); stillRes {
			t.Fatal("entry should be marked used after reconcile")
		}
		if sum := lw.ReadTodaySummary(5); sum.PassCount != 1 {
			t.Fatalf("reconcile should append PASS ledger row, got %+v", sum)
		}
	})

	t.Run("handleResign calls Pool.MarkUsed", func(t *testing.T) {
		dir := t.TempDir()
		poolStore, _ := pool.Open(dir)
		_, _ = poolStore.ImportCSV("resign.csv", "sn,mac1,mac2\nSZNVRN0000000088,02:aa:bb:cc:88:01,02:aa:bb:cc:88:02\n")
		_ = poolStore.Reserve("SZNVRN0000000088", "02:aa:bb:cc:88:01", "02:aa:bb:cc:88:02", "CHIP88", "192.168.10.88", "n88")

		ag := &spyAgent{
			status: proto.StatusResponse{
				OK: true, OSFamily: "nvr-os", Board: "rv1126b-sata", MACCount: 2,
				Capabilities: proto.Capabilities{MACCount: 2},
				Stage:        "pcba-pass", SN: "SZNVRN0000000088", MAC1: "02:aa:bb:cc:88:01", MAC2: "02:aa:bb:cc:88:02",
				BootNonce: "n88", UTCTime: "2026-12-26T10:00:00Z",
			},
		}
		cfg := config.Default()
		cfg.FactoryToken = "tok-resign"
		cfg.LogDir = dir
		srv := NewServer(cfg, &workflow.Engine{
			Agent:  ag,
			PKI:    fakePKISigner{certSN: "CERT-R88"},
			Ledger: &ledger.Writer{Dir: dir},
		})
		srv.Pool = poolStore
		body := `{"expected_ip":"192.168.10.88","expected_boot_nonce":"n88","expected_stage":"pcba-pass","expected_sn":"SZNVRN0000000088"}`
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/resign", strings.NewReader(body)))
		if rr.Code != http.StatusOK {
			t.Fatalf("resign expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		if _, stillRes := poolStore.FindReservedBySN("SZNVRN0000000088"); stillRes {
			t.Fatal("handleResign must mark reserved pool entry as used")
		}
	})
}

func TestHandleAgingResetSuccessAndGuards(t *testing.T) {
	dir := t.TempDir()
	ag := &spyAgent{
		status: proto.StatusResponse{
			OK:           true,
			OSFamily:     "nvr-os",
			Board:        "rv1126b-sata",
			MACCount:     2,
			Capabilities: proto.Capabilities{MACCount: 2},
			Stage:        "pcba-pass",
			SN:           "SZNVRB1126001964",
			MAC1:         "c4:2a:fe:00:96:44",
			MAC2:         "c4:2a:fe:00:9e:14",
			BootNonce:    "nonce-aging-fail-1",
			UTCTime:      "2026-12-27T12:00:00Z",
			Aging:        proto.AgingStatus{Status: "fail", ElapsedS: 900, MaxTempC: 91, FailReason: "overheat 91C"},
			AgingFail:    "overheat 91C",
		},
		agingResetResp: proto.AgingResetResponse{
			OK:            true,
			Stage:         "pcba-pass",
			Action:        "reboot",
			ClearedReason: "overheat 91C",
		},
	}
	cfg := config.Default()
	cfg.LogDir = dir
	cfg.Operator = "OP99"
	srv := NewServer(cfg, &workflow.Engine{
		Agent:  ag,
		Ledger: &ledger.Writer{Dir: dir},
	})

	// 1. 乐观锁拦截（boot_nonce 不匹配 -> 409）
	wrongNonceBody := `{"expected_ip":"192.168.10.64","expected_boot_nonce":"stale-nonce","expected_stage":"pcba-pass","expected_sn":"SZNVRB1126001964"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/aging/reset", strings.NewReader(wrongNonceBody)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 on boot_nonce mismatch, got %d: %s", rr.Code, rr.Body.String())
	}
	if ag.agingResetCalls != 0 {
		t.Fatalf("ResetAging must not be called on 409 mismatch, got %d", ag.agingResetCalls)
	}

	// 2. 正常解锁成功 -> 200
	okBody := `{"expected_ip":"192.168.10.64","expected_boot_nonce":"nonce-aging-fail-1","expected_stage":"pcba-pass","expected_sn":"SZNVRB1126001964","reason":"重装散热片"}`
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/aging/reset", strings.NewReader(okBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["ok"] != true || resp["action"] != "reboot" || resp["cleared_reason"] != "overheat 91C" {
		t.Fatalf("unexpected response body: %v", resp)
	}
	if ag.agingResetCalls != 1 || !ag.agingResetReq.Reboot || ag.agingResetReq.Reason != "重装散热片" {
		t.Fatalf("unexpected agent ResetAging call: calls=%d req=%+v", ag.agingResetCalls, ag.agingResetReq)
	}

	// 3. 旧版板端 404 -> 422 且返回友好提示
	ag.agingResetErr = &agentclient.APIError{StatusCode: http.StatusNotFound, Message: "404 page not found"}
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/aging/reset", strings.NewReader(okBody)))
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on legacy 404, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "factory-ctl stage set pcba-pass") {
		t.Fatalf("expected legacy upgrade hint, got %s", rr.Body.String())
	}
}

func TestStaticUIClearsQCCheckOnRunQCAndSupportsNeedsReconcile(t *testing.T) {
	raw, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(raw)
	if !strings.Contains(html, `NEEDS_RECONCILE: "待核对"`) {
		t.Fatal("index.html RESULT_LABELS must map NEEDS_RECONCILE")
	}
	idx := strings.Index(html, "async function submitRunQC()")
	if idx < 0 {
		t.Fatal("submitRunQC not found in index.html")
	}
	snippet := html[idx : idx+400]
	if !strings.Contains(snippet, "qcCheckEl.checked = false") {
		t.Fatalf("submitRunQC must clear qcCheck before triggering retest, snippet=%s", snippet)
	}
	if !strings.Contains(html, "if (resp && resp.ok !== false)") {
		t.Fatal("submitFinish must guard justFinishedNonce with resp.ok !== false")
	}
}
