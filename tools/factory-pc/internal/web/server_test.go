package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"factory-pc/internal/board"
	"factory-pc/internal/config"
	"factory-pc/internal/proto"
	"factory-pc/internal/workflow"
)

type spyAgent struct {
	status         proto.StatusResponse
	provisionCalls int
}

func (s *spyAgent) Status(_ context.Context, _ string) (proto.StatusResponse, error) {
	return s.status, nil
}
func (s *spyAgent) SyncTime(_ context.Context, _ string, _ proto.SyncTimeRequest) (proto.SyncTimeResponse, error) {
	return proto.SyncTimeResponse{OK: true}, nil
}
func (s *spyAgent) ProvisionCSR(_ context.Context, _ string, _ proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error) {
	s.provisionCalls++
	return proto.ProvisionCSRResponse{OK: true}, nil
}
func (s *spyAgent) CertInstall(_ context.Context, _ string, _ proto.CertInstallRequest) (proto.CertInstallResponse, error) {
	return proto.CertInstallResponse{OK: true}, nil
}
func (s *spyAgent) Finish(_ context.Context, _ string, _ proto.FinishRequest) (proto.FinishResponse, error) {
	return proto.FinishResponse{OK: true}, nil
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
