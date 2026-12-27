package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"factory-pc/internal/factoryctl"
	"factory-pc/internal/proto"
)

type agingResetMockExec struct {
	stage      string
	sn         string
	setCalls   []string
	setErr     error
	onStageSet func()
}

func (m *agingResetMockExec) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) == 1 && args[0] == "stage" {
		return "stage: " + m.stage + "\nsn   : " + m.sn + "\n", "", nil
	}
	if len(args) == 3 && args[0] == "stage" && args[1] == "set" {
		m.setCalls = append(m.setCalls, args[2])
		if m.setErr != nil {
			return "", m.setErr.Error(), m.setErr
		}
		m.stage = args[2]
		if m.onStageSet != nil {
			m.onStageSet()
		}
		return "ok\n", "", nil
	}
	return "", "", nil
}

func TestHandleAgingResetSuccessAndReboot(t *testing.T) {
	failJSON := `{"finished_at":"2026-12-27T10:00:00Z","elapsed_s":1800,"target_s":7200,"reason":"overheat 92C >= 85C","max_temp_c":92,"limit_temp_c":85}`
	files := map[string]string{
		DefaultAgingFailFile: failJSON,
	}
	ex := &agingResetMockExec{
		stage: "pcba-pass",
		sn:    "SZNVRB1126001964",
		onStageSet: func() {
			delete(files, DefaultAgingFailFile)
		},
	}
	finishCh := make(chan string, 1)
	srv, err := NewServer(Options{
		FactoryKey: "secret-key",
		Exec:       ex,
		ReadFile: func(path string) ([]byte, error) {
			if v, ok := files[path]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		OnFinish: func(action string) {
			finishCh <- action
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. 鉴权失败返回 401
	badKeyReq := httptest.NewRequest(http.MethodPost, proto.PathAgingReset, strings.NewReader(`{}`))
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, badKeyReq)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without key, got %d", rr.Code)
	}

	// 2. 失败态正常解锁并触发异步重启
	payload, _ := json.Marshal(proto.AgingResetRequest{
		BootNonce:     srv.BootNonce(),
		ExpectedStage: "pcba-pass",
		Reboot:        true,
		Reason:        "已更换散热片",
	})
	req := httptest.NewRequest(http.MethodPost, proto.PathAgingReset, bytes.NewReader(payload))
	req.Header.Set(proto.HeaderFactoryKey, "secret-key")
	rr = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	var resp proto.AgingResetResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.OK || resp.Stage != "pcba-pass" || resp.Action != "reboot" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if !strings.Contains(resp.ClearedReason, "overheat 92C") {
		t.Fatalf("expected cleared_reason to contain overheat reason, got %q", resp.ClearedReason)
	}
	if len(ex.setCalls) != 1 || ex.setCalls[0] != "pcba-pass" {
		t.Fatalf("expected stage set pcba-pass called once, got %v", ex.setCalls)
	}

	select {
	case act := <-finishCh:
		if act != "reboot" {
			t.Fatalf("expected OnFinish(reboot), got %q", act)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected OnFinish(reboot) to be invoked asynchronously")
	}
}

func TestHandleAgingResetRejectsInvalidStates(t *testing.T) {
	cases := []struct {
		name     string
		stage    string
		files    map[string]string
		wantCode int
		wantErr  string
	}{
		{
			name:  "running aging rejected 409",
			stage: "pcba-pass",
			files: map[string]string{
				DefaultAgingProgressFile: `{"status":"running","elapsed_s":600,"target_s":7200,"temp_c":62,"max_temp_c":65,"limit_temp_c":85}`,
			},
			wantCode: http.StatusConflict,
			wantErr:  "aging_running",
		},
		{
			name:     "no failure record rejected 409",
			stage:    "pcba-pass",
			files:    map[string]string{},
			wantCode: http.StatusConflict,
			wantErr:  "aging_not_failed",
		},
		{
			name:     "aging-pass rejected 409",
			stage:    "aging-pass",
			files:    map[string]string{DefaultAgingFailFile: `{"reason":"stale"}`},
			wantCode: http.StatusConflict,
			wantErr:  "stage_mismatch",
		},
		{
			name:     "shipped rejected 403",
			stage:    "shipped",
			files:    map[string]string{DefaultAgingFailFile: `{"reason":"stale"}`},
			wantCode: http.StatusForbidden,
			wantErr:  "shipped",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ex := &agingResetMockExec{stage: tc.stage, sn: "SZNVRB1126001964"}
			finishCalled := false
			srv, err := NewServer(Options{
				Exec: ex,
				ReadFile: func(path string) ([]byte, error) {
					if v, ok := tc.files[path]; ok {
						return []byte(v), nil
					}
					return nil, os.ErrNotExist
				},
				OnFinish: func(_ string) { finishCalled = true },
			})
			if err != nil {
				t.Fatal(err)
			}
			payload, _ := json.Marshal(proto.AgingResetRequest{
				BootNonce:     srv.BootNonce(),
				ExpectedStage: "pcba-pass",
				Reboot:        true,
			})
			rr := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathAgingReset, bytes.NewReader(payload)))
			if rr.Code != tc.wantCode {
				t.Fatalf("want HTTP %d, got %d: %s", tc.wantCode, rr.Code, rr.Body.String())
			}
			var errResp proto.ErrorResponse
			_ = json.Unmarshal(rr.Body.Bytes(), &errResp)
			if errResp.Code != tc.wantErr {
				t.Fatalf("want error code %q, got %q", tc.wantErr, errResp.Code)
			}
			if len(ex.setCalls) != 0 {
				t.Fatalf("stage set must not be called, got %v", ex.setCalls)
			}
			if finishCalled {
				t.Fatal("OnFinish must not be called on rejected request")
			}
		})
	}
}

func TestHandleAgingResetFinishingBlocksRebootWindowWrites(t *testing.T) {
	failJSON := `{"finished_at":"2026-12-27T10:00:00Z","elapsed_s":1800,"target_s":7200,"reason":"overheat 92C","max_temp_c":92}`
	files := map[string]string{DefaultAgingFailFile: failJSON}
	ex := &agingResetMockExec{
		stage: "pcba-pass",
		sn:    "SZNVRB1126001964",
		onStageSet: func() {
			delete(files, DefaultAgingFailFile)
		},
	}
	srv, err := NewServer(Options{
		Exec: ex,
		ReadFile: func(path string) ([]byte, error) {
			if v, ok := files[path]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		OnFinish: func(string) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(proto.AgingResetRequest{
		BootNonce:     srv.BootNonce(),
		ExpectedStage: "pcba-pass",
		Reboot:        true,
	})
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathAgingReset, bytes.NewReader(payload)))
	if rr.Code != http.StatusOK {
		t.Fatalf("first reset expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 重启窗口期内（s.finishing=true），后续写接口必须返回 409 finish_running
	for _, tc := range []struct {
		path string
		body any
	}{
		{proto.PathAgingReset, proto.AgingResetRequest{BootNonce: srv.BootNonce(), ExpectedStage: "pcba-pass", Reboot: true}},
		{proto.PathQCRun, proto.QCRunRequest{BootNonce: srv.BootNonce(), ExpectedStage: "aging-pass"}},
		{proto.PathFinish, proto.FinishRequest{BootNonce: srv.BootNonce(), ExpectedStage: "aging-pass", Action: "poweroff"}},
	} {
		b, _ := json.Marshal(tc.body)
		r2 := httptest.NewRecorder()
		srv.Handler().ServeHTTP(r2, httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader(b)))
		if r2.Code != http.StatusConflict {
			t.Fatalf("%s during reboot window expected 409, got %d: %s", tc.path, r2.Code, r2.Body.String())
		}
		var errResp proto.ErrorResponse
		_ = json.Unmarshal(r2.Body.Bytes(), &errResp)
		if errResp.Code != "finish_running" {
			t.Fatalf("%s expected code finish_running, got %q", tc.path, errResp.Code)
		}
	}
}

type stubVendor struct {
	stage string
	sn    string
}

func (v *stubVendor) Ready() bool { return true }
func (v *stubVendor) ReadInfo(context.Context) (factoryctl.VendorInfo, error) {
	return factoryctl.VendorInfo{Ready: true, Stage: v.stage, SN: v.sn}, nil
}
func (v *stubVendor) ReadStage(context.Context) (string, error) { return v.stage, nil }
func (v *stubVendor) WriteStage(_ context.Context, stage string) error {
	v.stage = stage
	return nil
}
func (v *stubVendor) ReadSN(context.Context) (string, error)               { return v.sn, nil }
func (v *stubVendor) ReadMACs(context.Context) (string, string, error)     { return "", "", nil }
func (v *stubVendor) WriteIdentity(context.Context, string, string, string) error { return nil }

func TestHandleAgingResetBlockedWhenAgingLockHeld(t *testing.T) {
	tmp := t.TempDir()
	paths := factoryctl.Paths{
		RunDir:      filepath.Join(tmp, "run"),
		UserdataDir: filepath.Join(tmp, "userdata"),
		RootDir:     tmp,
	}
	if err := os.MkdirAll(paths.RunDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.UserdataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	failJSON := `{"finished_at":"2026-12-27T10:00:00Z","elapsed_s":1200,"target_s":7200,"reason":"npu fail","max_temp_c":78}`
	if err := os.WriteFile(paths.AgingFailFile(), []byte(failJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	ctrl := &factoryctl.Controller{
		Paths:  paths,
		Vendor: &stubVendor{stage: "pcba-pass", sn: "SZNVRB1126001964"},
	}
	srv, err := NewServer(Options{
		Controller: ctrl,
		OnFinish:   func(string) {},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 外部持有 aging.lock 模拟老化进程正在运行
	lock, err := factoryctl.AcquireLock(paths.AgingLockFile())
	if err != nil {
		t.Fatalf("acquire aging lock: %v", err)
	}

	payload, _ := json.Marshal(proto.AgingResetRequest{
		BootNonce:     srv.BootNonce(),
		ExpectedStage: "pcba-pass",
		Reboot:        true,
	})
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, proto.PathAgingReset, bytes.NewReader(payload)))
	if rr.Code != http.StatusConflict {
		lock.Release()
		t.Fatalf("expected 409 when aging.lock held, got %d: %s", rr.Code, rr.Body.String())
	}
	var errResp proto.ErrorResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &errResp)
	if errResp.Code != "aging_running" {
		lock.Release()
		t.Fatalf("expected error code aging_running, got %q", errResp.Code)
	}
	if _, statErr := os.Stat(paths.AgingFailFile()); statErr != nil {
		lock.Release()
		t.Fatalf("aging fail file must remain intact when rejected: %v", statErr)
	}

	// 释放锁后（此前失败未锁死 finishing），再次请求应成功清理
	lock.Release()
	rr2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, proto.PathAgingReset, bytes.NewReader(payload)))
	if rr2.Code != http.StatusOK {
		t.Fatalf("expected 200 after lock released, got %d: %s", rr2.Code, rr2.Body.String())
	}
	if _, statErr := os.Stat(paths.AgingFailFile()); !os.IsNotExist(statErr) {
		t.Fatalf("expected aging fail file removed, stat err=%v", statErr)
	}
}
