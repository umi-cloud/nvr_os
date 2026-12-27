package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"factory-pc/internal/factoryctl"
	"factory-pc/internal/proto"
)

func TestCollectAgingProgressAndDeviceTelemetry(t *testing.T) {
	files := map[string]string{
		"/proc/sys/kernel/osrelease": "6.1.172\n",
		"/etc/os-release":            "BOARD=\"rv1126b-sata\"\nFW_VERSION=\"3.1.0\"\n",
		"/proc/cmdline":              "console=ttyFIQ0 android_slotsufix=_a rootwait\n",
		"/proc/uptime":               "1234.56 4567.89\n",
		"/proc/meminfo":              "MemTotal:        4045824 kB\n",
		DefaultAgingProgressFile:     `{"status":"running","elapsed_s":2700,"target_s":7200,"temp_c":61,"max_temp_c":65,"limit_temp_c":85,"loads":[{"name":"ddr1","rounds":3,"status":"running"},{"name":"npu","rounds":120,"status":"running"}]}`,
		DefaultQCFailFile:            `{"ts":"2026-12-26T00:00:00Z","reason":"mic audio check failed","failed_items":["audio"]}`,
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
	if dev.Kernel != "6.1.172" || dev.FWVersion != "3.1.0" || dev.Slot != "a" || dev.UptimeS != 1234 || dev.MemTotalMB != 3951 {
		t.Fatalf("unexpected DeviceInfo: %+v", dev)
	}
	ag, _ := srv.collectAgingStatus("aging")
	if ag.Status != "running" || ag.ElapsedS != 2700 || ag.TargetS != 7200 || ag.TempC != 61 || ag.MaxTempC != 65 || len(ag.Loads) != 2 {
		t.Fatalf("unexpected AgingStatus: %+v", ag)
	}
	if qcFail := srv.readQCFailSummary(); qcFail != "mic audio check failed" {
		t.Fatalf("unexpected qc_fail summary: %q", qcFail)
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
		return "stage: " + s.stage + "\nsn   : " + s.sn + "\n", "", nil
	}
	if len(args) > 0 && args[0] == "cert-verify" {
		return "ok\n", "", nil
	}
	return "", "", nil
}

func TestStructuredAgingFailJSONOverridesStalePass(t *testing.T) {
	files := map[string]string{
		DefaultBoardFile:         "rv1126b-sata\n",
		DefaultAgingProgressFile: `{"status":"pass","elapsed_s":7200,"target_s":7200,"max_temp_c":66}`,
		DefaultAgingJSONFile:     `{"status":"pass","elapsed_s":7200,"target_s":7200,"max_temp_c":66}`,
		DefaultAgingFailFile:     `{"finished_at":"2026-12-26T18:00:00Z","elapsed_s":1935,"target_s":7200,"reason":"thermal 86C >= 85C","max_temp_c":86,"limit_temp_c":85,"loads":{"ddr1":{"rounds":4,"status":"pass"},"npu":{"rounds":88,"status":"fail","err":"stalled"}}}`,
	}
	srv, err := NewServer(Options{
		Exec:       stubExec{stage: "pcba-pass", sn: "SZNVRB1126001948"},
		ReadBootID: func() string { return "boot-test-1" },
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		Now: func() time.Time { return time.Date(2026, 12, 26, 18, 5, 0, 0, time.UTC) },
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
	if got.BootID != "boot-test-1" || got.Capabilities.MACCount != 2 {
		t.Fatalf("expected boot_id and capabilities in status: %+v", got)
	}
	if got.Aging.Status != "fail" || got.Aging.ElapsedS != 1935 || got.Aging.MaxTempC != 86 || len(got.Aging.Loads) != 2 {
		t.Fatalf("structured aging-fail.json must override stale pass: %+v", got.Aging)
	}
	if !strings.Contains(got.AgingFail, "thermal 86C >= 85C") {
		t.Fatalf("expected AgingFail summary, got %q", got.AgingFail)
	}
	for _, st := range []string{"", "pcba"} {
		if ag, _ := srv.collectAgingStatus(st); ag.Status != "idle" {
			t.Fatalf("stage=%q must return idle, got %+v", st, ag)
		}
	}
}

func TestCertVerifyCacheSuccess60sAndFailure10s(t *testing.T) {
	var calls int
	failMode := true
	now := time.Date(2026, 12, 26, 6, 0, 0, 0, time.UTC)
	srv, err := NewServer(Options{
		Exec: execFunc(func(_ context.Context, _ string, args ...string) (string, string, error) {
			if len(args) > 0 && args[0] == "cert-verify" {
				calls++
				if failMode {
					return "", "cert missing", errors.New("verify failed")
				}
				return "cert valid", "", nil
			}
			return "", "", nil
		}),
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 失败缓存 10s：第 2 次在 5s 内命中缓存不重复 fork
	ok1, _ := srv.verifyCertCached(context.Background(), "UMI0000000000001")
	now = now.Add(5 * time.Second)
	ok2, _ := srv.verifyCertCached(context.Background(), "UMI0000000000001")
	if ok1 || ok2 || calls != 1 {
		t.Fatalf("expected 10s fail cache hit (1 call), got ok1=%v ok2=%v calls=%d", ok1, ok2, calls)
	}

	// 超过 10s 失败缓存过期，重新验签并切为成功缓存 60s
	failMode = false
	now = now.Add(6 * time.Second)
	ok3, _ := srv.verifyCertCached(context.Background(), "UMI0000000000001")
	now = now.Add(30 * time.Second)
	ok4, _ := srv.verifyCertCached(context.Background(), "UMI0000000000001")
	if !ok3 || !ok4 || calls != 2 {
		t.Fatalf("expected 60s pass cache hit (2 calls total), got ok3=%v ok4=%v calls=%d", ok3, ok4, calls)
	}
}

type execFunc func(ctx context.Context, name string, args ...string) (string, string, error)

func (f execFunc) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return f(ctx, name, args...)
}

func TestCertInstallEnforcesCurSNMatch409(t *testing.T) {
	srv, err := NewServer(Options{
		Exec: stubExec{stage: "pcba", sn: "SZNVRN0000000001"},
		ReadFile: func(string) ([]byte, error) {
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"pcba","sn":"SZNVRN0000009999","certificate_pem":"-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathCertInstall, strings.NewReader(body)))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"sn_mismatch"`) {
		t.Fatalf("cert-install SN mismatch expected 409 sn_mismatch, got %d: %s", rr.Code, rr.Body.String())
	}

	// 空板 curSN=="" 也必须 409 sn_mismatch
	srvEmpty, _ := NewServer(Options{
		Exec:     stubExec{stage: "pcba", sn: ""},
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
	})
	bodyEmpty := `{"boot_nonce":"` + srvEmpty.BootNonce() + `","expected_stage":"pcba","sn":"SZNVRN0000000001","certificate_pem":"-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----"}`
	rrEmpty := httptest.NewRecorder()
	srvEmpty.Handler().ServeHTTP(rrEmpty, httptest.NewRequest(http.MethodPost, proto.PathCertInstall, strings.NewReader(bodyEmpty)))
	if rrEmpty.Code != http.StatusConflict || !strings.Contains(rrEmpty.Body.String(), `"sn_mismatch"`) {
		t.Fatalf("cert-install on empty curSN expected 409 sn_mismatch, got %d: %s", rrEmpty.Code, rrEmpty.Body.String())
	}
}

func TestReadNICSpeedCarrierEdge30sCache(t *testing.T) {
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	var ethtoolCalls int
	srv, _ := NewServer(Options{
		Exec: execFunc(func(_ context.Context, name string, _ ...string) (string, string, error) {
			if name == "ethtool" {
				ethtoolCalls++
				return "Speed: 1000Mb/s\n", "", nil
			}
			return "", "", errors.New("unexpected")
		}),
		ReadFile: func(string) ([]byte, error) { return nil, syscall.EINVAL },
		Now:      func() time.Time { return now },
	})

	var dm string
	var loaded bool
	// 首次探测 carrier=true -> 调 1 次 ethtool，30s 内缓存命中
	sp1 := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", true, &dm, &loaded)
	now = now.Add(15 * time.Second)
	sp2 := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", true, &dm, &loaded)
	if sp1 != 1000 || sp2 != 1000 || ethtoolCalls != 1 {
		t.Fatalf("expected 30s NIC speed cache hit: sp1=%d sp2=%d calls=%d", sp1, sp2, ethtoolCalls)
	}

	// carrier 边沿变化 true -> false 立即失效缓存返回 0
	sp3 := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", false, &dm, &loaded)
	if sp3 != 0 {
		t.Fatalf("carrier=false edge must invalidate cache, got %d", sp3)
	}
	// carrier 再次恢复 false -> true 重新探测 ethtool
	sp4 := srv.readNICSpeed(context.Background(), "end0", "/sys/class/net/end0/speed", true, &dm, &loaded)
	if sp4 != 1000 || ethtoolCalls != 2 {
		t.Fatalf("carrier=true edge must reprobe ethtool: sp4=%d calls=%d", sp4, ethtoolCalls)
	}
}

func TestCollectQCStatusBootIDAndFinish422ManualConfirm(t *testing.T) {
	files := map[string]string{
		DefaultQCReportFile: `{"schema_version":1,"board":"rv1126b-ipc","sn":"SZNVRB0000000001","state":"pass","elapsed_ms":3420,"updated_at":"2026-12-26T18:20:00Z","items":[]}`,
		DefaultQCPassFile:   `{"status":"PASS","sn":"SZNVRB0000000001","boot_id":"boot-A","ts":"2026-12-26T18:20:00Z"}`,
	}
	curBoot := "boot-A"
	srv, err := NewServer(Options{
		Exec:         stubExec{stage: "aging-pass", sn: "SZNVRB0000000001"},
		Board:        "rv1126b-ipc",
		OSFamily:     "ipc-os",
		Capabilities: &proto.Capabilities{MACCount: 1, ManualQCConfirm: true, QCTimeoutSec: 330},
		ReadBootID:   func() string { return curBoot },
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// boot_id 匹配 -> Passed=true, BootMatch=true
	qcOK := srv.collectQCStatus("SZNVRB0000000001", "boot-A")
	if !qcOK.Passed || !qcOK.SNMatch || !qcOK.BootMatch || qcOK.BootID != "boot-A" {
		t.Fatalf("expected passed QC with matching boot_id, got %+v", qcOK)
	}

	// 重启后 boot_id 不匹配 -> Passed=false, BootMatch=false
	qcStale := srv.collectQCStatus("SZNVRB0000000001", "boot-B")
	if qcStale.Passed || qcStale.BootMatch {
		t.Fatalf("mismatched boot_id must block passed: %+v", qcStale)
	}

	// manual_qc_confirm=true 且 qc_confirmed=false -> 返回 422
	finBody := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass","action":"none","qc_confirmed":false}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathFinish, strings.NewReader(finBody)))
	if rr.Code != http.StatusUnprocessableEntity {
		t.Fatalf("manual_qc_confirm without qc_confirmed expected 422, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestQCRunExternalLockConflict409DoesNotOverwriteQCJSON(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	_ = os.MkdirAll(runDir, 0o755)
	qcJSONPath := filepath.Join(runDir, "qc.json")
	origContent := `{"schema_version":1,"state":"running","items":[{"name":"sata","status":"pass"}]}` + "\n"
	_ = os.WriteFile(qcJSONPath, []byte(origContent), 0o644)

	ctrl := &factoryctl.Controller{
		Paths: factoryctl.Paths{RunDir: runDir, UserdataDir: filepath.Join(dir, "userdata")},
		Cfg: &factoryctl.BoardConfig{
			Board:        "rv1126b-sata",
			OSFamily:     "nvr-os",
			Capabilities: factoryctl.CapabilitiesConfig{MACCount: 2, QCTimeoutSec: 90},
		},
	}
	extLock, err := factoryctl.AcquireLock(ctrl.Paths.QCLockFile())
	if err != nil {
		t.Fatal(err)
	}
	defer extLock.Release()

	srv, err := NewServer(Options{Controller: ctrl})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"boot_nonce":"` + srv.BootNonce() + `","expected_stage":"aging-pass"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathQCRun, strings.NewReader(body)))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"qc_running"`) {
		t.Fatalf("held qc.lock expected 409 qc_running, got %d: %s", rr.Code, rr.Body.String())
	}
	got, _ := os.ReadFile(qcJSONPath)
	if string(got) != origContent {
		t.Fatalf("qc.json must not be overwritten on lock conflict: %q", string(got))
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

type syncTimeSpy struct {
	mu           sync.Mutex
	stage        string
	hwclockCalls int
}

func (s *syncTimeSpy) Run(_ context.Context, name string, args ...string) (string, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "hwclock" {
		s.hwclockCalls++
		return "", "", nil
	}
	if len(args) > 0 && args[0] == "stage" {
		return "stage: " + s.stage + "\nsn   : <empty>\n", "", nil
	}
	return "", "", nil
}

func TestHandleSyncTimeSkipsHwclockInAgingPass(t *testing.T) {
	spy := &syncTimeSpy{stage: "aging-pass"}
	srv, _ := NewServer(Options{
		Exec:     spy,
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Now:      func() time.Time { return time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC) },
	})
	body := `{"boot_nonce":"` + srv.BootNonce() + `","utc_rfc3339":"2026-12-26T18:00:00Z"}`
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathSyncTime, strings.NewReader(body)))
	if rr.Code != http.StatusOK || spy.hwclockCalls != 0 {
		t.Fatalf("aging-pass sync-time must skip hwclock -w: code=%d calls=%d", rr.Code, spy.hwclockCalls)
	}

	spy.stage = "pcba"
	rr2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, proto.PathSyncTime, strings.NewReader(body)))
	if rr2.Code != http.StatusOK || spy.hwclockCalls != 1 {
		t.Fatalf("pcba sync-time must call hwclock -w: code=%d calls=%d", rr2.Code, spy.hwclockCalls)
	}
}

type blockingCertExec struct {
	mu      sync.Mutex
	calls   int
	started chan struct{}
	release chan struct{}
}

func (b *blockingCertExec) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "cert-verify" {
		b.mu.Lock()
		b.calls++
		callNo := b.calls
		b.mu.Unlock()
		if callNo == 1 {
			close(b.started)
			<-b.release
			return "", "stale verify fail", os.ErrNotExist
		}
		return "fresh verify ok", "", nil
	}
	return "", "", nil
}

func TestVerifyCertCachedGenerationPreventsStaleOverwrite(t *testing.T) {
	ex := &blockingCertExec{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	srv, err := NewServer(Options{
		Board:    "rv1126b-sata",
		OSFamily: "nvr-os",
		Exec:     ex,
	})
	if err != nil {
		t.Fatal(err)
	}

	done := make(chan bool, 1)
	go func() {
		ok, _ := srv.verifyCertCached(context.Background(), "SZNVRN0000000001")
		done <- ok
	}()
	<-ex.started
	// 并发 cert-install 使代际递增，旧读返回后绝不可污染缓存
	srv.invalidateCertCache()
	close(ex.release)
	if <-done {
		t.Fatal("first in-flight call expected false")
	}

	// 下一轮校验必须重新执行并命中新的有效结果（不能命中过期的 false 缓存）
	ok2, note2 := srv.verifyCertCached(context.Background(), "SZNVRN0000000001")
	if !ok2 || !strings.Contains(note2, "fresh verify ok") {
		t.Fatalf("expected fresh verify ok after generation bump, got ok=%v note=%q", ok2, note2)
	}
}

func TestProbeNICSpeedFallsBackToPHYRegistersWithoutExec(t *testing.T) {
	srv, err := NewServer(Options{
		Board:    "rv1126b-sata",
		OSFamily: "nvr-os",
		ReadFile: func(path string) ([]byte, error) {
			if strings.HasSuffix(path, "/phydev/phy_registers") {
				return []byte("0: 0x1040\n1: 0x79ad\n4: 0xde1\n5: 0xd1e1\n9: 0x200\n10: 0x3800\n"), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.exec = nil
	sp := srv.probeNICSpeedUncached(context.Background(), "end0", "/sys/class/net/end0/speed", true, nil, nil)
	if sp != 1000 {
		t.Fatalf("probeNICSpeedUncached via phy_registers expected 1000, got %d", sp)
	}
}

func TestCollectQCStatusSelfHealsStaleRunningWhenProcessDead(t *testing.T) {
	tmp := t.TempDir()
	qcReport := filepath.Join(tmp, "qc.json")
	qcLock := filepath.Join(tmp, "qc.lock")
	staleDoc := `{"schema_version":1,"board":"rv1126b-sata","sn":"SZNVRB1126001964","state":"running","elapsed_ms":1200,"updated_at":"2026-12-27T18:00:00Z","items":[]}`
	if err := os.WriteFile(qcReport, []byte(staleDoc), 0o644); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(Options{
		Board:        "rv1126b-sata",
		OSFamily:     "nvr-os",
		QCReportFile: qcReport,
		QCLockFile:   qcLock,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 外部进程仍持有 qc.lock 时，必须保持 running 不误收敛
	extLock, err := factoryctl.AcquireLock(qcLock)
	if err != nil {
		t.Fatalf("acquire qc.lock: %v", err)
	}
	stAlive := srv.collectQCStatus("SZNVRB1126001964", "boot-1")
	if stAlive.State != "running" || stAlive.Passed {
		extLock.Release()
		t.Fatalf("expected running while qc.lock held, got %+v", stAlive)
	}

	// 2. 释放 qc.lock 模拟快检进程崩溃退出 -> 自动收敛为 fail 并覆写 qc.json
	extLock.Release()
	stDead := srv.collectQCStatus("SZNVRB1126001964", "boot-1")
	if stDead.State != "fail" || stDead.Passed {
		t.Fatalf("expected self-healed fail state when qc.lock free, got %+v", stDead)
	}
	if len(stDead.Items) == 0 || !strings.Contains(stDead.Items[len(stDead.Items)-1].Detail, "异常退出") {
		t.Fatalf("expected failure detail explaining crashed process, got %+v", stDead.Items)
	}
	persisted, err := os.ReadFile(qcReport)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(persisted), `"state":"fail"`) {
		t.Fatalf("expected qc.json persisted as fail, got %s", string(persisted))
	}
}
