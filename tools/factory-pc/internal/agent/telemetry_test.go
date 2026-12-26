package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"factory-pc/internal/proto"
)

func TestParsePersistedAgingJSONDualOS(t *testing.T) {
	// nvr-os 格式
	nvrRaw := `{"aging":"PASS","seconds":7200,"max_temp":68,"time":"2026-12-13T05:00:00Z"}`
	ag, ok := ParsePersistedAgingJSON(nvrRaw)
	if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.MaxTempC != 68 || ag.FinishedAt != "2026-12-13T05:00:00Z" {
		t.Fatalf("unexpected nvr-os aging parse: ok=%v ag=%+v", ok, ag)
	}

	// ipc-os 格式
	ipcRaw := `{"status":"pass","minutes":120,"max_temp_c":64,"ddr_rounds":8,"npu_rounds":200,"finished_at":"2026-12-13T06:00:00Z"}`
	ag, ok = ParsePersistedAgingJSON(ipcRaw)
	if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.MaxTempC != 64 || len(ag.Loads) != 2 {
		t.Fatalf("unexpected ipc-os aging parse: ok=%v ag=%+v", ok, ag)
	}
}

func TestCollectAgingProgressAndDeviceTelemetry(t *testing.T) {
	files := map[string]string{
		"/proc/sys/kernel/osrelease": "6.1.172\n",
		"/etc/os-release":            "BOARD=\"rv1126b-sata\"\nFW_VERSION=\"3.0.1-rc.2\"\n",
		"/proc/cmdline":              "console=ttyFIQ0 android_slotsufix=_a rootwait\n",
		"/proc/uptime":               "1234.56 4567.89\n",
		"/proc/meminfo":              "MemTotal:        4045824 kB\n",
		DefaultAgingProgressFile:     `{"status":"running","elapsed_s":2700,"target_s":7200,"temp_c":61,"max_temp_c":65,"limit_temp_c":85,"loads":[{"name":"ddr1","rounds":3,"status":"running"},{"name":"npu","rounds":120,"status":"running"}]}`,
		DefaultQCFailFile:            "mic audio check failed\n",
		DefaultAutoLogFile:           "line1\nline2\nline3\n",
	}
	srv, err := NewServer(Options{
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	dev := srv.collectDeviceInfo(context.Background())
	if dev.Kernel != "6.1.172" || dev.FWVersion != "3.0.1-rc.2" || dev.Slot != "a" || dev.UptimeS != 1234 || dev.MemTotalMB != 3951 {
		t.Fatalf("unexpected DeviceInfo: %+v", dev)
	}
	ag := srv.collectAgingStatus("aging")
	if ag.Status != "running" || ag.ElapsedS != 2700 || ag.TargetS != 7200 || ag.TempC != 61 || ag.MaxTempC != 65 || len(ag.Loads) != 2 {
		t.Fatalf("unexpected AgingStatus: %+v", ag)
	}
	if logOut := srv.readRecentLog(); logOut != "line1\nline2\nline3" {
		t.Fatalf("unexpected recent_log: %q", logOut)
	}
}

type stubExec struct {
	stage string
	sn    string
}

func (s stubExec) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "stage" {
		return s.stage + "\n", "", nil
	}
	if len(args) > 0 && args[0] == "cert-verify" {
		return "ok\n", "", nil
	}
	return "", "", nil
}

func TestPCBAPassAgingFailStatus(t *testing.T) {
	files := map[string]string{
		DefaultBoardFile:     "rv1126b-sata\n",
		DefaultDTSerialFile:  "UMI0000000000074",
		DefaultAgingFailFile: "ddr1 FAILURE in round 2\nat 18:10 of 120:00, max 72C\n",
		DefaultAgingScrFile:  "ddr1|FAIL||FAILURE in round 2\n",
	}
	srv, err := NewServer(Options{
		Exec: stubExec{stage: "pcba-pass", sn: "UMI0000000000074"},
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return time.Date(2026, 12, 13, 6, 45, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var got proto.StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status failed: %v", err)
	}
	if got.Stage != "pcba-pass" || got.Aging.Status != "fail" || !strings.Contains(got.AgingFail, "ddr1 FAILURE in round 2") {
		t.Fatalf("F1 failed: stage=%q aging=%+v aging_fail=%q", got.Stage, got.Aging, got.AgingFail)
	}
}

// 回归测试：返修重老化失败时，若 /userdata/.factory-ctl-aging.json 残留旧 PASS，
// collectAgingStatus 必须优先按 aging-fail 判 fail，且 handleStatus 的 AgingScreen 回退读 .fail.screen。
func TestAgingFailOverridesStalePassAndFallsBackToFailScreen(t *testing.T) {
	files := map[string]string{
		DefaultBoardFile:                 "rv1126b-sata\n",
		DefaultAgingJSONFile:             `{"aging":"PASS","seconds":7200,"max_temp":68,"time":"2026-12-20T05:00:00Z"}`,
		DefaultAgingFailFile:             "thermal 85C >= 85C\nat 86:10 of 120:00, max 85C, 2026-12-22 20:09:05\n",
		DefaultAgingFailFile + ".screen": "ddr1|RUN||4 rounds\nddr2|FAIL||load exited (rounds=2) | detail\nthermal|FAIL||now 85C, max 85C, limit 85C\n",
	}
	srv, err := NewServer(Options{
		Exec: stubExec{stage: "pcba-pass", sn: "SZNVRB1126001948"},
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var got proto.StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status failed: %v", err)
	}
	if got.Aging.Status != "fail" || got.Aging.ElapsedS != 86*60+10 || got.Aging.TargetS != 120*60 || got.Aging.MaxTempC != 85 {
		t.Fatalf("stale PASS must not shadow aging-fail: %+v", got.Aging)
	}
	if len(got.Aging.Loads) != 2 || got.Aging.Loads[1].Rounds != 2 || !strings.Contains(got.Aging.Loads[1].Message, "| detail") {
		t.Fatalf("expected loads from .fail.screen: %+v", got.Aging.Loads)
	}
	if !strings.Contains(got.AgingScreen, "ddr2|FAIL||") {
		t.Fatalf("handleStatus AgingScreen should fall back to .fail.screen, got %q", got.AgingScreen)
	}
}

func TestCollectAgingStatusProgressPassShadowedByFailAndPCBAIdle(t *testing.T) {
	files := map[string]string{
		DefaultAgingProgressFile: `{"status":"pass","elapsed_s":7200,"target_s":7200,"max_temp_c":66}`,
		DefaultAgingFailFile:     "thermal 85C >= 85C\nat 10:00 of 120:00, max 85C\n",
	}
	srv, err := NewServer(Options{
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if ag := srv.collectAgingStatus("pcba-pass"); ag.Status != "fail" || ag.ElapsedS != 600 || ag.MaxTempC != 85 {
		t.Fatalf("stale pass in aging-progress.json must not shadow aging-fail: %+v", ag)
	}
	for _, st := range []string{"", "pcba"} {
		if ag := srv.collectAgingStatus(st); ag.Status != "idle" {
			t.Fatalf("stage=%q must return idle, got %+v", st, ag)
		}
	}
}

func TestHandleStatusMarksPCAttachedFile(t *testing.T) {
	marker := t.TempDir() + "/pc-attached"
	srv, err := NewServer(Options{
		Exec:           stubExec{stage: "aging-pass", sn: "SZNVRB1126001964"},
		PCAttachedFile: marker,
		ReadFile: func(p string) ([]byte, error) {
			if p == DefaultBoardFile {
				return []byte("rv1126b-sata\n"), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if data, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(data)) != "1" {
		t.Fatalf("expected pc-attached marker written, got err=%v data=%q", err, string(data))
	}
}

type multiLineStageExec struct {
	stageOut string
}

func (m multiLineStageExec) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "stage" {
		return m.stageOut, "", nil
	}
	return "", "", nil
}

// T1 回归：全新空板（vendor_storage stage/sn 均空）即使设备树有 16 位芯片序号，也绝不能被误杀拒启。
func TestT1EmptyBoardWithDeviceTreeChipSerialAllowed(t *testing.T) {
	files := map[string]string{
		DefaultBoardFile:    "rv1126b-sata\n",
		DefaultDTSerialFile: "da1e444d5dcccd01\n", // U-Boot 为全新空板生成的 16 位芯片序号
	}
	srv, err := NewServer(Options{
		Exec: multiLineStageExec{stageOut: "stage: <empty>\nsn   : <empty>\nmac1 : <empty>\nmac2 : <empty>\n"},
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return time.Date(2026, 12, 13, 7, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	st, sn, err := srv.CheckAllowed(context.Background())
	if err != nil || st != "" || sn != "" {
		t.Fatalf("T1 FAILED: empty board with DT chip serial was blocked: st=%q sn=%q err=%v", st, sn, err)
	}

	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("T1 status expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var got proto.StatusResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode failed: %v", err)
	}
	if got.SN != "" || got.Device.ChipSerial != "da1e444d5dcccd01" {
		t.Fatalf("T1 unexpected identity: sn=%q chip_serial=%q", got.SN, got.Device.ChipSerial)
	}

	// 老开发板（空 stage + vendor_storage 真实产品 SN）仍须硬拒启
	srvLegacy, _ := NewServer(Options{
		Exec:     multiLineStageExec{stageOut: "stage: <empty>\nsn   : LEGACY0000000001\nmac1 : 02:aa:bb:cc:dd:01\nmac2 : <empty>\n"},
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if _, _, err := srvLegacy.CheckAllowed(context.Background()); err != ErrShippedBlocked {
		t.Fatalf("legacy board with real vendor SN must be blocked, got %v", err)
	}
}

type certCacheSpyExec struct {
	certVerifyCalls int
}

func (c *certCacheSpyExec) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) == 0 {
		return "", "", nil
	}
	switch args[0] {
	case "stage":
		return "stage: pcba-pass\nsn   : UMI3026121800099\nmac1 : 02:aa:bb:cc:dd:01\nmac2 : 02:aa:bb:cc:dd:02\n", "", nil
	case "cert-verify":
		c.certVerifyCalls++
		return "cert valid", "", nil
	case "cert-install":
		return "installed", "", nil
	}
	return "", "", nil
}

func TestCertVerifyCacheHitAndInvalidatedByCertInstall(t *testing.T) {
	spy := &certCacheSpyExec{}
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	srv, err := NewServer(Options{
		Exec:     spy,
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	h := srv.Handler()

	// 连续两次 GET /api/v1/status：第二次必须命中缓存，cert-verify 仅执行 1 次
	for i := 0; i < 2; i++ {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status[%d] code=%d", i, rr.Code)
		}
	}
	if spy.certVerifyCalls != 1 {
		t.Fatalf("expected 1 cert-verify call (cache hit on 2nd status), got %d", spy.certVerifyCalls)
	}

	// 调用 cert-install 后缓存必须立即失效，下一次 status 重新执行 cert-verify
	body := `{"boot_nonce":"` + srv.bootNonce + `","expected_stage":"pcba-pass","sn":"UMI3026121800099","certificate_pem":"-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----"}`
	rrInst := httptest.NewRecorder()
	h.ServeHTTP(rrInst, httptest.NewRequest(http.MethodPost, proto.PathCertInstall, strings.NewReader(body)))
	if rrInst.Code != http.StatusOK {
		t.Fatalf("cert-install code=%d body=%s", rrInst.Code, rrInst.Body.String())
	}
	afterInstall := spy.certVerifyCalls

	rrAfter := httptest.NewRecorder()
	h.ServeHTTP(rrAfter, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	if rrAfter.Code != http.StatusOK {
		t.Fatalf("status after cert-install code=%d", rrAfter.Code)
	}
	if spy.certVerifyCalls != afterInstall+1 {
		t.Fatalf("expected cert-verify re-run after cert-install invalidation: before=%d after=%d", afterInstall, spy.certVerifyCalls)
	}
}

func TestOSExecutorProcessGroupCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := (OSExecutor{}).Run(ctx, "sh", "-c", "sleep 30 & wait")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if elapsed > 2500*time.Millisecond {
		t.Fatalf("process group cancel took too long: %v", elapsed)
	}
}

func TestCollectQCStatusStates(t *testing.T) {
	t.Run("missing files return safe empty state", func(t *testing.T) {
		srv, _ := NewServer(Options{ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist }})
		qc := srv.collectQCStatus("UMI0000000000001")
		if qc.State != "" || qc.Passed || qc.SNMatch || len(qc.Items) != 0 {
			t.Fatalf("expected empty safe QC state, got %+v", qc)
		}
	})

	t.Run("valid qc.json and matching qc-pass", func(t *testing.T) {
		files := map[string]string{
			DefaultQCReportFile: `{"schema_version":1,"board":"rv1126b-nvr-sata","sn":"UMI0000000000001","state":"pass","elapsed_ms":3420,"updated_at":"2026-12-26T18:20:00Z","items":[{"name":"sata","status":"pass","detail":"sda 112MB/s"},{"name":"rtc","status":"pass","detail":"2026-12-26"}]}`,
			DefaultQCPassFile:   `{"status":"PASS","sn":"UMI0000000000001","ts":"2026-12-26T18:20:00Z"}`,
		}
		srv, _ := NewServer(Options{ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		}})
		qc := srv.collectQCStatus("UMI0000000000001")
		if qc.State != "pass" || !qc.Passed || !qc.SNMatch || len(qc.Items) != 2 || qc.ElapsedMs != 3420 || qc.UpdatedAt != "2026-12-26T18:20:00Z" {
			t.Fatalf("unexpected passed QC: %+v", qc)
		}
	})

	t.Run("SN mismatch blocks passed", func(t *testing.T) {
		files := map[string]string{
			DefaultQCReportFile: `{"schema_version":1,"state":"pass","updated_at":"2026-12-26T18:20:00Z"}`,
			DefaultQCPassFile:   `{"status":"PASS","sn":"OTHER00000000001","ts":"2026-12-26T18:20:00Z"}`,
		}
		srv, _ := NewServer(Options{ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		}})
		qc := srv.collectQCStatus("UMI0000000000001")
		if qc.Passed || qc.SNMatch {
			t.Fatalf("SN mismatch must set passed=false sn_match=false, got %+v", qc)
		}
	})

	t.Run("qc.json fail overrides pass file", func(t *testing.T) {
		files := map[string]string{
			DefaultQCReportFile: `{"schema_version":1,"state":"fail","items":[{"name":"sata","status":"fail","detail":"no disk"}]}`,
			DefaultQCPassFile:   `{"status":"PASS","sn":"UMI0000000000001","ts":"2026-12-26T18:00:00Z"}`,
		}
		srv, _ := NewServer(Options{ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		}})
		qc := srv.collectQCStatus("UMI0000000000001")
		if qc.State != "fail" || qc.Passed {
			t.Fatalf("fail report must force passed=false, got %+v", qc)
		}
	})
}

type qcRunSpyExec struct {
	mu            sync.Mutex
	qcStarted     chan struct{}
	qcRelease     chan struct{}
	qcCalls       int
	qcArgs        []string
	finishStarted chan struct{}
	finishRelease chan struct{}
	finishCtxErr  error
	stageOverride string
	stageErr      error
	hwclockCalls  int
}

func (q *qcRunSpyExec) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if name == "date" {
		return "", "", nil
	}
	if name == "hwclock" {
		q.mu.Lock()
		q.hwclockCalls++
		q.mu.Unlock()
		return "", "", nil
	}
	if len(args) == 0 {
		return "", "", nil
	}
	switch args[0] {
	case "stage":
		q.mu.Lock()
		se := q.stageErr
		so := q.stageOverride
		q.mu.Unlock()
		if se != nil {
			return "", "io error", se
		}
		if so != "" {
			return so, "", nil
		}
		return "stage: aging-pass\nsn   : UMI0000000000099\nmac1 : 02:aa:bb:cc:dd:01\nmac2 : 02:aa:bb:cc:dd:02\n", "", nil
	case "qc":
		q.mu.Lock()
		q.qcCalls++
		q.qcArgs = append([]string(nil), args...)
		q.mu.Unlock()
		if q.qcStarted != nil {
			select {
			case q.qcStarted <- struct{}{}:
			default:
			}
		}
		if q.qcRelease != nil {
			select {
			case <-q.qcRelease:
			case <-ctx.Done():
				return "", "timed out", ctx.Err()
			}
		}
		return "qc pass", "", nil
	case "finish":
		if q.finishStarted != nil {
			select {
			case q.finishStarted <- struct{}{}:
			default:
			}
		}
		if q.finishRelease != nil {
			<-q.finishRelease
		}
		q.mu.Lock()
		q.finishCtxErr = ctx.Err()
		q.mu.Unlock()
		return "finished", "", nil
	case "cert-verify":
		return "ok", "", nil
	}
	return "", "", nil
}

func TestHandleQCRunConcurrencyAndDetachedContext(t *testing.T) {
	spy := &qcRunSpyExec{
		qcStarted: make(chan struct{}, 1),
		qcRelease: make(chan struct{}),
	}
	var filesMu sync.RWMutex
	files := map[string]string{
		DefaultBoardFile: "rv1126b-nvr-sata\n",
	}
	srv, err := NewServer(Options{
		Exec: spy,
		ReadFile: func(p string) ([]byte, error) {
			filesMu.RLock()
			v, ok := files[p]
			filesMu.RUnlock()
			if ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 0. expected_stage 不匹配返回 409 stage_mismatch
	badStageBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"pcba-pass"}`
	rrBad := httptest.NewRecorder()
	h.ServeHTTP(rrBad, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(badStageBody)))
	if rrBad.Code != http.StatusConflict || !strings.Contains(rrBad.Body.String(), `"stage_mismatch"`) {
		t.Fatalf("wrong expected_stage expected 409 stage_mismatch, got %d: %s", rrBad.Code, rrBad.Body.String())
	}

	// 1. 首次触发 POST /api/v1/qc/run -> 202 Accepted 非阻塞返回，含 state="running"
	body := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass"}`
	rr1 := httptest.NewRecorder()
	h.ServeHTTP(rr1, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(body)))
	if rr1.Code != http.StatusAccepted {
		t.Fatalf("first qc/run expected 202, got %d: %s", rr1.Code, rr1.Body.String())
	}
	var qcResp proto.QCRunResponse
	if err := json.Unmarshal(rr1.Body.Bytes(), &qcResp); err != nil || !qcResp.OK || qcResp.State != "running" || !qcResp.Started {
		t.Fatalf("unexpected qc/run response: err=%v resp=%+v", err, qcResp)
	}
	<-spy.qcStarted

	// 2. 运行期间并发重入 -> 409 Conflict
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(body)))
	if rr2.Code != http.StatusConflict || !strings.Contains(rr2.Body.String(), `"qc_running"`) {
		t.Fatalf("concurrent qc/run expected 409 qc_running, got %d: %s", rr2.Code, rr2.Body.String())
	}

	// 3. 运行期间 GET /api/v1/status 报告 qc.state="running", qc.passed=false
	rrSt := httptest.NewRecorder()
	h.ServeHTTP(rrSt, httptest.NewRequest(http.MethodGet, proto.PathStatus, nil))
	var st proto.StatusResponse
	if err := json.Unmarshal(rrSt.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.QC.State != "running" || st.QC.Passed || st.MAC1 != "02:aa:bb:cc:dd:01" || st.MAC2 != "02:aa:bb:cc:dd:02" {
		t.Fatalf("unexpected status during qc run: qc=%+v mac1=%q mac2=%q", st.QC, st.MAC1, st.MAC2)
	}

	// 4. 运行期间 POST /api/v1/finish -> 409 qc_running
	finBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass","action":"none"}`
	rrFinBusy := httptest.NewRecorder()
	h.ServeHTTP(rrFinBusy, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
	if rrFinBusy.Code != http.StatusConflict || !strings.Contains(rrFinBusy.Body.String(), `"qc_running"`) {
		t.Fatalf("finish during qc run expected 409 qc_running, got %d: %s", rrFinBusy.Code, rrFinBusy.Body.String())
	}

	// 释放后台 QC 并等待退出
	close(spy.qcRelease)
	srv.WaitQC()
	if len(spy.qcArgs) != 2 || spy.qcArgs[0] != "qc" || spy.qcArgs[1] != "--no-finish" {
		t.Fatalf("expected factory-ctl qc --no-finish, got %v", spy.qcArgs)
	}

	// 5a. 板端无 .factory-ctl-qc-pass 时 POST /api/v1/finish 必须拦截（422 qc_not_passed）
	rrNoQC := httptest.NewRecorder()
	h.ServeHTTP(rrNoQC, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
	if rrNoQC.Code != http.StatusUnprocessableEntity || !strings.Contains(rrNoQC.Body.String(), `"qc_not_passed"`) {
		t.Fatalf("finish without qc-pass expected 422 qc_not_passed, got %d: %s", rrNoQC.Code, rrNoQC.Body.String())
	}

	// 5b. 外部 cmd_auto 正在跑 qc（qc.json state=running）时必须返回 409 qc_running
	filesMu.Lock()
	files[DefaultQCReportFile] = `{"schema_version":1,"state":"running","items":[]}`
	filesMu.Unlock()
	rrExtRun := httptest.NewRecorder()
	h.ServeHTTP(rrExtRun, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
	if rrExtRun.Code != http.StatusConflict || !strings.Contains(rrExtRun.Body.String(), `"qc_running"`) {
		t.Fatalf("finish while external qc running expected 409 qc_running, got %d: %s", rrExtRun.Code, rrExtRun.Body.String())
	}

	// 5c. .factory-ctl-qc-pass SN 不匹配必须拦截（422 qc_not_passed）
	filesMu.Lock()
	files[DefaultQCReportFile] = `{"schema_version":1,"state":"pass","items":[]}`
	files[DefaultQCPassFile] = `{"status":"PASS","sn":"WRONG00000000001","ts":"2026-12-26T18:00:00Z"}`
	filesMu.Unlock()
	rrWrongSN := httptest.NewRecorder()
	h.ServeHTTP(rrWrongSN, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
	if rrWrongSN.Code != http.StatusUnprocessableEntity || !strings.Contains(rrWrongSN.Body.String(), `"qc_not_passed"`) {
		t.Fatalf("finish with mismatched qc-pass SN expected 422 qc_not_passed, got %d: %s", rrWrongSN.Code, rrWrongSN.Body.String())
	}

	// 5d. SN 匹配且通过后，即便请求 r.Context() 已取消，finish 仍以独立上下文成功（200 OK）
	filesMu.Lock()
	files[DefaultQCPassFile] = `{"status":"PASS","sn":"UMI0000000000099","ts":"2026-12-26T18:00:00Z"}`
	filesMu.Unlock()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)).WithContext(canceledCtx)
	rrFin := httptest.NewRecorder()
	h.ServeHTTP(rrFin, req)
	if rrFin.Code != http.StatusOK {
		t.Fatalf("detached finish expected 200 even with canceled r.Context(), got %d: %s", rrFin.Code, rrFin.Body.String())
	}
	if spy.finishCtxErr != nil {
		t.Fatalf("finish exec received canceled ctx: %v", spy.finishCtxErr)
	}
}

func TestHandleFinishAndQCRunBidirectionalExclusionAndTimeoutFallback(t *testing.T) {
	t.Run("qc/run blocked while finish is in progress and after finish succeeds", func(t *testing.T) {
		spy := &qcRunSpyExec{
			finishStarted: make(chan struct{}, 1),
			finishRelease: make(chan struct{}),
		}
		srv, err := NewServer(Options{
			Exec: spy,
			ReadFile: func(p string) ([]byte, error) {
				switch p {
				case DefaultBoardFile:
					return []byte("rv1126b-nvr-sata\n"), nil
				case DefaultQCPassFile:
					return []byte(`{"status":"PASS","sn":"UMI0000000000099","ts":"2026-12-26T18:00:00Z"}`), nil
				}
				return nil, os.ErrNotExist
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		h := srv.Handler()
		finBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass","action":"none"}`
		qcBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass"}`

		finDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
			finDone <- rr
		}()
		<-spy.finishStarted

		// finish 执行中并发调 qc/run 必须 409 finish_running
		rrQC := httptest.NewRecorder()
		h.ServeHTTP(rrQC, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(qcBody)))
		if rrQC.Code != http.StatusConflict || !strings.Contains(rrQC.Body.String(), `"finish_running"`) {
			t.Fatalf("qc/run during finish expected 409 finish_running, got %d: %s", rrQC.Code, rrQC.Body.String())
		}

		close(spy.finishRelease)
		rrFin := <-finDone
		if rrFin.Code != http.StatusOK {
			t.Fatalf("finish expected 200, got %d: %s", rrFin.Code, rrFin.Body.String())
		}

		// finish 成功后直到进程退出前，qc/run 仍保持 409 finish_running
		rrQCAfter := httptest.NewRecorder()
		h.ServeHTTP(rrQCAfter, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(qcBody)))
		if rrQCAfter.Code != http.StatusConflict || !strings.Contains(rrQCAfter.Body.String(), `"finish_running"`) {
			t.Fatalf("qc/run after finish expected 409 finish_running, got %d: %s", rrQCAfter.Code, rrQCAfter.Body.String())
		}
	})

	t.Run("qc/run timeout overwrites stale running qc.json to timeout", func(t *testing.T) {
		qcPath := t.TempDir() + "/qc.json"
		if err := os.WriteFile(qcPath, []byte(`{"schema_version":1,"board":"rv1126b-nvr-sata","sn":"UMI0000000000099","state":"running","items":[]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		spy := &qcRunSpyExec{
			qcRelease: make(chan struct{}), // 永不释放，触发 WriteTimeout 超时
		}
		srv, err := NewServer(Options{
			Exec:         spy,
			WriteTimeout: 60 * time.Millisecond,
			QCReportFile: qcPath,
			ReadFile: func(p string) ([]byte, error) {
				if p == DefaultBoardFile {
					return []byte("rv1126b-nvr-sata\n"), nil
				}
				return os.ReadFile(p)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		qcBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass"}`
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(qcBody)))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("qc/run expected 202, got %d: %s", rr.Code, rr.Body.String())
		}
		srv.WaitQC()
		raw, err := os.ReadFile(qcPath)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil || doc.State != "timeout" {
			t.Fatalf("expected fallback qc.json state=timeout, got raw=%s err=%v", string(raw), err)
		}
	})
}

func TestHandleSyncTimeSkipsHwclockInAgingPassAndCheckAllowed500(t *testing.T) {
	spy := &qcRunSpyExec{}
	srv, err := NewServer(Options{
		Exec:     spy,
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Now:      func() time.Time { return time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()

	// 1. aging-pass 下 sync-time 只设系统时钟，绝不调 hwclock -w
	syncBody := `{"boot_nonce":"` + srv.BootNonce() + `","utc_rfc3339":"2026-12-26T18:00:00Z"}`
	rrAging := httptest.NewRecorder()
	h.ServeHTTP(rrAging, httptest.NewRequest(http.MethodPost, proto.PathSyncTime, strings.NewReader(syncBody)))
	if rrAging.Code != http.StatusOK || spy.hwclockCalls != 0 {
		t.Fatalf("aging-pass sync-time must skip hwclock -w: code=%d hwclockCalls=%d body=%s", rrAging.Code, spy.hwclockCalls, rrAging.Body.String())
	}

	// 2. pcba 阶段 sync-time 正常调 hwclock -w
	spy.stageOverride = "stage: pcba\nsn   : <empty>\n"
	rrPCBA := httptest.NewRecorder()
	h.ServeHTTP(rrPCBA, httptest.NewRequest(http.MethodPost, proto.PathSyncTime, strings.NewReader(syncBody)))
	if rrPCBA.Code != http.StatusOK || spy.hwclockCalls != 1 {
		t.Fatalf("pcba sync-time must call hwclock -w: code=%d hwclockCalls=%d", rrPCBA.Code, spy.hwclockCalls)
	}

	// 3. 瞬时 stage 读取失败返回 500 stage_read_failed（而非 403 shipped）
	spy.stageErr = errors.New("vendor storage busy")
	rr500 := httptest.NewRecorder()
	h.ServeHTTP(rr500, httptest.NewRequest(http.MethodPost, proto.PathSyncTime, strings.NewReader(syncBody)))
	if rr500.Code != http.StatusInternalServerError || !strings.Contains(rr500.Body.String(), `"stage_read_failed"`) {
		t.Fatalf("transient stage error expected 500 stage_read_failed, got %d: %s", rr500.Code, rr500.Body.String())
	}
}

func TestMarkPCAttachedRefreshesAndRecreates(t *testing.T) {
	marker := t.TempDir() + "/pc-attached"
	srv, err := NewServer(Options{
		Exec:           stubExec{stage: "aging-pass", sn: "SZNVRB1126001964"},
		PCAttachedFile: marker,
		ReadFile:       func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.markPCAttached()
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("first markPCAttached failed: %v", err)
	}
	// 删除后再次探测应重新创建，不再受 sync.Once 限制
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	srv.markPCAttached()
	if data, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(data)) != "1" {
		t.Fatalf("markPCAttached did not recreate marker: err=%v data=%q", err, string(data))
	}
}

type speedFallbackExec struct {
	ethtoolOut string
	ethtoolErr error
	dmesgOut   string
	dmesgCalls int
}

func (s *speedFallbackExec) Run(_ context.Context, name string, _ ...string) (string, string, error) {
	switch name {
	case "ethtool":
		return s.ethtoolOut, "", s.ethtoolErr
	case "dmesg":
		s.dmesgCalls++
		return s.dmesgOut, "", nil
	}
	return "", "", errors.New("unexpected cmd")
}

func TestReadNICSpeedFallbackEthtoolAndDmesg(t *testing.T) {
	t.Run("falls back to ethtool on sysfs EINVAL", func(t *testing.T) {
		ex := &speedFallbackExec{ethtoolOut: "Settings for end0:\n\tSpeed: 1000Mb/s\n\tDuplex: Full\n"}
		srv, _ := NewServer(Options{
			Exec: ex,
			ReadFile: func(string) ([]byte, error) {
				return nil, syscall.EINVAL
			},
		})
		var dm string
		var loaded bool
		got := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", true, &dm, &loaded)
		if got != 1000 || ex.dmesgCalls != 0 {
			t.Fatalf("expected 1000 via ethtool without dmesg, got speed=%d dmesgCalls=%d", got, ex.dmesgCalls)
		}
	})

	t.Run("falls back to dmesg when ethtool missing", func(t *testing.T) {
		ex := &speedFallbackExec{
			ethtoolErr: errors.New("executable file not found"),
			dmesgOut:   "[    5.12] rk_gmac-dwmac end0: Link is Up - 100Mbps/Full\n[   12.34] rk_gmac-dwmac end0: Link is Up - 1Gbps/Full - flow control rx/tx\n",
		}
		srv, _ := NewServer(Options{
			Exec: ex,
			ReadFile: func(string) ([]byte, error) {
				return nil, syscall.EINVAL
			},
		})
		var dm string
		var loaded bool
		got := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", true, &dm, &loaded)
		if got != 1000 || ex.dmesgCalls != 1 {
			t.Fatalf("expected 1000 via dmesg latest link line, got speed=%d dmesgCalls=%d", got, ex.dmesgCalls)
		}
	})
}
