package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"umi-factory-pc/internal/board"
	"umi-factory-pc/internal/config"
	"umi-factory-pc/internal/proto"
	"umi-factory-pc/internal/workflow"
)

func TestReportExportJSONAndTXTNoTokenLeak(t *testing.T) {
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
}
