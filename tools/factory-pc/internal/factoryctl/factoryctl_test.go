package factoryctl

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"factory-pc/internal/proto"
)

type memVendor struct {
	mu          sync.Mutex
	ready       bool
	stage       string
	sn          string
	mac1        string
	mac2        string
	writeStageE error
	writeIDE    error
	stageWrites []string
}

func (m *memVendor) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ready
}

func (m *memVendor) ReadInfo(_ context.Context) (VendorInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return VendorInfo{}, errors.New("not ready")
	}
	return VendorInfo{Ready: true, Stage: m.stage, SN: m.sn, MAC1: m.mac1, MAC2: m.mac2}, nil
}

func (m *memVendor) ReadStage(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return "", errors.New("not ready")
	}
	return m.stage, nil
}

func (m *memVendor) WriteStage(_ context.Context, stage string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return errors.New("not ready")
	}
	if m.writeStageE != nil {
		return m.writeStageE
	}
	m.stage = stage
	m.stageWrites = append(m.stageWrites, stage)
	return nil
}

func (m *memVendor) ReadSN(_ context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return "", errors.New("not ready")
	}
	return m.sn, nil
}

func (m *memVendor) ReadMACs(_ context.Context) (string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return "", "", errors.New("not ready")
	}
	return m.mac1, m.mac2, nil
}

func (m *memVendor) WriteIdentity(_ context.Context, sn, mac1, mac2 string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.ready {
		return errors.New("not ready")
	}
	if m.writeIDE != nil {
		return m.writeIDE
	}
	m.sn = sn
	m.mac1 = mac1
	m.mac2 = mac2
	return nil
}

type mockRunner struct {
	mu    sync.Mutex
	calls [][]string
	fn    func(ctx context.Context, name string, args ...string) (string, string, error)
}

func (r *mockRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string{name}, args...))
	fn := r.fn
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, args...)
	}
	return "", "", nil
}

func writeTestFixture(t *testing.T, boardName, osFamily, yamlBody string) (Paths, string) {
	t.Helper()
	base := t.TempDir()
	rootDir := filepath.Join(base, "root")
	runDir := filepath.Join(base, "run")
	userdataDir := filepath.Join(base, "userdata")
	vcacheDir := filepath.Join(base, "vcache")
	pluginDir := filepath.Join(base, "plugins")
	for _, d := range []string{
		filepath.Join(rootDir, "etc", "nvr"),
		filepath.Join(rootDir, "etc", "ssh", "sshd_config.d"),
		filepath.Join(rootDir, "etc", "init.d"),
		filepath.Join(rootDir, "etc", "ssl", "local"),
		filepath.Join(rootDir, "root", ".ssh"),
		filepath.Join(rootDir, "sys", "class", "leds", "work-led"),
		filepath.Join(rootDir, "sys", "class", "rtc", "rtc0"),
		filepath.Join(rootDir, "usr", "local", "lib", "nvr"),
		filepath.Join(rootDir, "usr", "local", "sbin"),
		filepath.Join(rootDir, "dev", "disk", "by-partlabel"),
		runDir,
		filepath.Join(userdataDir, "nvr", "certs"),
		filepath.Join(userdataDir, "nvr", "secrets", "pki"),
		filepath.Join(userdataDir, "nvr", "config"),
		filepath.Join(userdataDir, "nvr", "cache"),
		filepath.Join(userdataDir, "nvr", "logs"),
		filepath.Join(vcacheDir, "recordings"),
		filepath.Join(vcacheDir, "lost+found"),
		pluginDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	boardFile := filepath.Join(rootDir, "etc", "nvr", "board")
	cfgFile := filepath.Join(rootDir, "etc", "nvr", "factory-board.yaml")
	if err := os.WriteFile(boardFile, []byte(boardName+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgFile, []byte(yamlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	// 默认安全基线（root:! + authorized_keys + 10-key-only.conf / S50dropbear + root-ca + nvr-edge）
	_ = os.WriteFile(filepath.Join(rootDir, "etc", "shadow"), []byte("root:!:19900:0:99999:7:::\n"), 0o600)
	_ = os.WriteFile(filepath.Join(rootDir, "root", ".ssh", "authorized_keys"), []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey ops@umi\n"), 0o600)
	_ = os.WriteFile(filepath.Join(rootDir, "etc", "ssh", "sshd_config.d", "10-key-only.conf"), []byte("PermitRootLogin prohibit-password\nPasswordAuthentication no\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "etc", "init.d", "S50dropbear"), []byte("#!/bin/sh\n/usr/sbin/dropbear -s -g -R\n"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "etc", "ssl", "local", "root-ca.pem"), []byte("-----BEGIN CERTIFICATE-----\nFAKE\n-----END CERTIFICATE-----\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "usr", "local", "lib", "nvr", "nvr-edge"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "usr", "local", "sbin", "bootctl"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(rootDir, "dev", "disk", "by-partlabel", "misc"), []byte(""), 0o644)
	_ = os.WriteFile(filepath.Join(rootDir, "etc", "machine-id"), []byte("0123456789abcdef0123456789abcdef\n"), 0o444)
	_ = os.WriteFile(filepath.Join(rootDir, "sys", "class", "rtc", "rtc0", "since_epoch"), []byte("1767300000\n"), 0o644)

	_ = osFamily
	return Paths{
		BoardConfig: cfgFile,
		BoardFile:   boardFile,
		RunDir:      runDir,
		UserdataDir: userdataDir,
		VCacheDir:   vcacheDir,
		RootDir:     rootDir,
		PluginDir:   pluginDir,
	}, base
}

const sampleNVRYAML = `
schema_version: 1
board: rv1126b-sata
os_family: nvr-os
init_system: auto
capabilities:
  mac_count: 2
  sn_prefix: "SZNVRN"
  manual_qc_confirm: false
  qc_timeout_sec: 90
  auto_finish: false
  has_display: false
  has_rtc_battery: true
  has_vcache: true
  require_cert: true
  require_tee: true
  require_qc: true
vendor_storage:
  bin: /usr/local/sbin/vendor_storage
  device: /dev/vendor_storage
  stage_item_id: VENDOR_CUSTOM_ID_20
  flush_block_devices: [/dev/mmcblk0]
led:
  sysfs_dir: /sys/class/leds/work-led
hardware:
  ddr_min_mb: 3800
  emmc_min_gb: 56
  thermal_max_c: 80
  eth_primary:
    iface: end0
    min_speed_mbps: 1000
aging:
  minutes: 1
  max_temp_c: 85
  checkpoint_first_sec: 60
  checkpoint_interval_sec: 300
  max_short_reboots: 3
  loads:
    - name: ddr
      cmd: ["/bin/true"]
      workers: 3
      round_timeout_sec: 10
      stall_timeout_sec: 20
    - name: npu
      cmd: ["/bin/true"]
      workers: 1
      round_timeout_sec: 10
      stall_timeout_sec: 20
qc:
  mode: builtin_items
  item_timeout_sec: 5
  items: [cert, led]
finish:
  verify_root_locked: true
  require_ssh_key_only: true
  require_vcache_mount: true
  reset_machine_id: true
  vacuum_journal: false
  clean_ssh_host_keys: true
  clean_paths:
    - /userdata/nvr/config/nvr.db*
    - /userdata/nvr/cache
    - /userdata/nvr/logs
    - /vcache/recordings
  preserve_paths:
    - /userdata/nvr/certs
    - /userdata/nvr/secrets/pki
    - /root/.ssh/authorized_keys
`

func writeValidLeafCert(t *testing.T, path string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "SZNVRN0000000001"},
		NotBefore:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		IsCA:         false,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pemBytes, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestConfigLoadBoardMatchAndOverride(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	cfg, err := LoadBoardConfig(paths)
	if err != nil {
		t.Fatalf("LoadBoardConfig failed: %v", err)
	}
	if cfg.Board != "rv1126b-sata" || cfg.Capabilities.MACCount != 2 || cfg.Capabilities.SNPrefix != "SZNVRN" || cfg.HasOverride {
		t.Fatalf("unexpected config: %+v", cfg)
	}

	// override.yaml 叠加且标记 HasOverride=true
	if err := os.WriteFile(paths.OverrideFile(), []byte("skip_items: [sata]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgOv, err := LoadBoardConfig(paths)
	if err != nil || !cfgOv.HasOverride || !cfgOv.IsSkipped("sata") {
		t.Fatalf("override.yaml not detected: err=%v hasOv=%v skip=%v", err, cfgOv.HasOverride, cfgOv.SkipItems)
	}

	// 板型不匹配必须报错
	_ = os.Remove(paths.OverrideFile())
	_ = os.WriteFile(paths.BoardFile, []byte("rv1126b-ipc\n"), 0o644)
	if _, err := LoadBoardConfig(paths); err == nil {
		t.Fatal("expected error on board mismatch")
	}
}

func TestVendorStoreFsyncAndReadbackVerify(t *testing.T) {
	devFile := filepath.Join(t.TempDir(), "mmcblk0")
	if err := os.WriteFile(devFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var synced bool
	var fsynced []string
	stored := map[string]string{}

	runner := &mockRunner{
		fn: func(_ context.Context, _ string, args ...string) (string, string, error) {
			if len(args) >= 6 && args[0] == "-w" {
				stored[args[1]] = args[5]
				return "", "", nil
			}
			if len(args) >= 6 && args[0] == "-r" && args[3] == "file" {
				_ = os.WriteFile(args[5], []byte(stored[args[1]]), 0o644)
				return "", "", nil
			}
			if len(args) >= 4 && args[0] == "-r" && args[3] == "hex" {
				h := stored[args[1]]
				if len(h) >= 24 {
					return "0000-000f: " + h[:24] + "\n", "", nil
				}
				return "", "", nil
			}
			return "", "", nil
		},
	}

	vs := NewRealVendorStore(VendorStorageConfig{
		Bin:               "/usr/local/sbin/vendor_storage",
		Device:            "/dev/vendor_storage",
		StageItemID:       "VENDOR_CUSTOM_ID_20",
		FlushBlockDevices: []string{devFile},
	}, runner)
	vs.StatFn = func(string) (os.FileInfo, error) { return fakeCharFileInfo{}, nil }
	vs.SyncFn = func() { synced = true }
	vs.FsyncFn = func(p string) error { fsynced = append(fsynced, p); return nil }

	if err := vs.WriteStage(context.Background(), "pcba-pass"); err != nil {
		t.Fatalf("WriteStage failed: %v", err)
	}
	if !synced || len(fsynced) != 1 || fsynced[0] != devFile {
		t.Fatalf("expected SyncFS + Fsync(%s), got synced=%v fsynced=%v", devFile, synced, fsynced)
	}
	if err := vs.WriteIdentity(context.Background(), "SZNVRN0000000001", "02:aa:bb:cc:dd:01", "02:aa:bb:cc:dd:02"); err != nil {
		t.Fatalf("WriteIdentity failed: %v", err)
	}

	// 模拟 vendor_storage 静默丢写（写命令退出 0 但回读为空）-> 必须报错阻断
	stored["VENDOR_CUSTOM_ID_20"] = "stale"
	runner.fn = func(_ context.Context, _ string, args ...string) (string, string, error) {
		if len(args) >= 6 && args[0] == "-r" && args[3] == "file" {
			_ = os.WriteFile(args[5], []byte("stale"), 0o644)
		}
		return "", "", nil
	}
	if err := vs.WriteStage(context.Background(), "shipped"); err == nil {
		t.Fatal("WriteStage must fail on readback mismatch")
	}
}

type fakeCharFileInfo struct{}

func (fakeCharFileInfo) Name() string       { return "vendor_storage" }
func (fakeCharFileInfo) Size() int64        { return 0 }
func (fakeCharFileInfo) Mode() os.FileMode  { return os.ModeCharDevice | 0o600 }
func (fakeCharFileInfo) ModTime() time.Time { return time.Now() }
func (fakeCharFileInfo) IsDir() bool        { return false }
func (fakeCharFileInfo) Sys() any           { return nil }

func TestLEDAlwaysClearsTriggerNoneFirst(t *testing.T) {
	dir := t.TempDir()
	led := LEDController{SysfsDir: dir}
	if err := led.Set("aging"); err != nil {
		t.Fatalf("Set aging: %v", err)
	}
	if err := led.Set("off"); err != nil {
		t.Fatalf("Set off: %v", err)
	}
	trig, _ := os.ReadFile(filepath.Join(dir, "trigger"))
	bri, _ := os.ReadFile(filepath.Join(dir, "brightness"))
	if strings.TrimSpace(string(trig)) != "none" || strings.TrimSpace(string(bri)) != "0" {
		t.Fatalf("expected trigger=none brightness=0, got trig=%q bri=%q", string(trig), string(bri))
	}
}

func TestBootRoutingAllBranches(t *testing.T) {
	t.Run("shipped sweeps residuals fast without active or agent-enabled", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		residual := filepath.Join(paths.UserdataDir, ".factory-ctl-aging.json")
		_ = os.WriteFile(residual, []byte(`{"status":"pass"}`), 0o644)
		ctrl, err := NewController(paths)
		if err != nil {
			t.Fatal(err)
		}
		ctrl.Vendor = &memVendor{ready: true, stage: "shipped", sn: "SZNVRN0000000001"}
		start := time.Now()
		res, err := ctrl.Boot(context.Background(), nil)
		elapsed := time.Since(start)
		if err != nil || res.Mode != "normal" || res.Active || res.AgentEnabled {
			t.Fatalf("unexpected shipped boot result: err=%v res=%+v", err, res)
		}
		if elapsed > 200*time.Millisecond {
			t.Fatalf("shipped boot too slow: %v", elapsed)
		}
		if _, err := os.Stat(residual); !os.IsNotExist(err) {
			t.Fatal("shipped boot did not sweep residual /userdata/.factory-ctl-*")
		}
		if _, err := os.Stat(paths.ActiveFile()); !os.IsNotExist(err) {
			t.Fatal("shipped boot must not create active")
		}
		if _, err := os.Stat(paths.AgentEnabledFile()); !os.IsNotExist(err) {
			t.Fatal("shipped boot must not create agent-enabled")
		}
		if ep, err := os.ReadFile(paths.RTCBootEpochFile()); err != nil || strings.TrimSpace(string(ep)) != "1767300000" {
			t.Fatalf("rtc-boot-epoch not sampled: err=%v data=%q", err, string(ep))
		}
	})

	t.Run("novendor with valid cert allows normal boot; without cert blocks without agent-enabled", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		ctrl.Vendor = &memVendor{ready: false}
		ctrl.VendorWaitMax = 20 * time.Millisecond
		ctrl.VendorPollInterval = 5 * time.Millisecond

		// 无证书 -> novendor + active，绝不写 agent-enabled
		res1, err := ctrl.Boot(context.Background(), nil)
		if err != nil || res1.Mode != "novendor" || !res1.Active || res1.AgentEnabled {
			t.Fatalf("novendor without cert unexpected: err=%v res=%+v", err, res1)
		}
		if _, err := os.Stat(paths.AgentEnabledFile()); !os.IsNotExist(err) {
			t.Fatal("novendor must NOT create agent-enabled")
		}

		// 有合法设备证书 -> 告警放行正常业务
		writeValidLeafCert(t, filepath.Join(paths.CertsDir(), "slot-a", "device.crt"))
		res2, err := ctrl.Boot(context.Background(), nil)
		if err != nil || res2.Mode != "normal" || res2.Active || res2.AgentEnabled || res2.Warning == "" {
			t.Fatalf("novendor with valid cert should allow normal boot with warning: err=%v res=%+v", err, res2)
		}
	})

	t.Run("config mismatch enters unknown without agent-enabled", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		_ = os.WriteFile(paths.BoardFile, []byte("wrong-board\n"), 0o644)
		ctrl, cfgErr := NewController(paths)
		if cfgErr == nil {
			t.Fatal("expected cfgErr on board mismatch")
		}
		ctrl.Vendor = &memVendor{ready: true, stage: ""}
		res, err := ctrl.Boot(context.Background(), cfgErr)
		if err != nil || res.Mode != "unknown" || !res.Active || res.AgentEnabled {
			t.Fatalf("config mismatch must enter unknown without agent-enabled: err=%v res=%+v", err, res)
		}
		if _, err := os.Stat(paths.AgentEnabledFile()); !os.IsNotExist(err) {
			t.Fatal("unknown mode must NOT create agent-enabled")
		}
	})

	t.Run("factory stages create active and agent-enabled", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		ctrl.IsMountedFn = func(string) bool { return true }
		for stage, wantMode := range map[string]string{"": "pcba", "pcba": "pcba", "pcba-pass": "aging", "aging-pass": "finish"} {
			ctrl.Vendor = &memVendor{ready: true, stage: stage}
			res, err := ctrl.Boot(context.Background(), nil)
			if err != nil || res.Mode != wantMode || !res.Active || !res.AgentEnabled {
				t.Fatalf("stage=%q: err=%v res=%+v want mode=%q", stage, err, res, wantMode)
			}
		}
	})
}

func TestSetStageWritesVendorFirstBeforeClearingEvidence(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	ctrl, _ := NewController(paths)
	ev := paths.AgingFailFile()
	_ = os.WriteFile(ev, []byte(`{"reason":"overheat"}`), 0o644)

	// 写 vendor 失败时绝不能清旧证据
	ctrl.Vendor = &memVendor{ready: true, stage: "pcba-pass", writeStageE: errors.New("io error")}
	if err := ctrl.SetStage(context.Background(), "pcba"); err == nil {
		t.Fatal("expected SetStage to fail when vendor write fails")
	}
	if _, err := os.Stat(ev); err != nil {
		t.Fatal("evidence must be preserved when vendor write fails")
	}

	// 写 vendor 成功后清除旧证据与 /run 缓存
	ctrl.Vendor = &memVendor{ready: true, stage: "pcba-pass"}
	_ = os.WriteFile(paths.QCPassFile(), []byte(`{"status":"PASS"}`), 0o644)
	if err := ctrl.SetStage(context.Background(), "pcba"); err != nil {
		t.Fatalf("SetStage failed: %v", err)
	}
	if _, err := os.Stat(ev); !os.IsNotExist(err) {
		t.Fatal("aging-fail.json should be removed after SetStage")
	}
	if _, err := os.Stat(paths.QCPassFile()); !os.IsNotExist(err) {
		t.Fatal("qc-pass.json should be removed after SetStage")
	}
}

func TestProvisionStrictChecksAndRequireCertGate(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	ctrl, _ := NewController(paths)
	v := &memVendor{ready: true, stage: ""}
	ctrl.Vendor = v
	ctrl.Runner = &mockRunner{}
	_ = ctrl.writeSummary("", "", "PASS", true, nil)

	// 1. require_cert=true 且未带 --defer-pass 时绝不能无证推进 pcba-pass
	if _, err := ctrl.Provision(context.Background(), ProvisionOptions{
		DeferPass: false, SN: "SZNVRN0000000001", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	}); err == nil {
		t.Fatal("provision without --defer-pass when require_cert=true must fail")
	}
	// 2. 前缀不匹配拦截
	if _, err := ctrl.Provision(context.Background(), ProvisionOptions{
		DeferPass: true, SN: "WRONGP0000000001", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	}); err == nil {
		t.Fatal("sn_prefix mismatch must fail")
	}
	// 3. 合法 --defer-pass 写入成功并停在 stage=pcba
	res, err := ctrl.Provision(context.Background(), ProvisionOptions{
		DeferPass: true, SN: "SZNVRN0000000001", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	})
	if err != nil || !res.Provisioned || res.Stage != "pcba" || v.stage != "pcba" {
		t.Fatalf("unexpected provision result: err=%v res=%+v vendor=%+v", err, res, v)
	}
	// 4. 已有 curSN 时尝试覆写不同 SN 或不同 MAC2 必须拒绝
	if _, err := ctrl.Provision(context.Background(), ProvisionOptions{
		DeferPass: true, SN: "SZNVRN0000000002", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:02",
	}); err == nil {
		t.Fatal("overwriting different SN must fail")
	}
	if _, err := ctrl.Provision(context.Background(), ProvisionOptions{
		DeferPass: true, SN: "SZNVRN0000000001", MAC1: "02:aa:bb:cc:dd:01", MAC2: "02:aa:bb:cc:dd:ff",
	}); err == nil {
		t.Fatal("mismatched MAC2 on existing SN must fail")
	}
}

func TestAgingNormalPassNoFalseFailAndSignalsAndFaults(t *testing.T) {
	t.Run("multi-worker normal pass sets stopping before teardown (0 false FAIL)", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		v := &memVendor{ready: true, stage: "pcba-pass", sn: "SZNVRN0000000001"}
		ctrl.Vendor = v
		ctrl.IsMountedFn = func(string) bool { return true }
		ctrl.ReadMaxTempFn = func() (int, error) { return 58, nil }
		// 模拟每轮跑 25ms，被 cancel 时返回 error（验证 stopping 标志彻底阻断误判 FAIL）
		ctrl.Runner = &mockRunner{
			fn: func(ctx context.Context, _ string, _ ...string) (string, string, error) {
				select {
				case <-time.After(25 * time.Millisecond):
					return "ok", "", nil
				case <-ctx.Done():
					return "", "killed", ctx.Err()
				}
			},
		}

		err := ctrl.Aging(context.Background(), AgingRunOptions{
			TargetDuration:     180 * time.Millisecond,
			CheckpointFirst:    80 * time.Millisecond,
			CheckpointInterval: 80 * time.Millisecond,
			PollInterval:       30 * time.Millisecond,
			KillGrace:          50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("healthy aging must PASS without false FAIL, got: %v", err)
		}
		if v.stage != "aging-pass" {
			t.Fatalf("expected stage=aging-pass, got %q", v.stage)
		}
		if _, err := os.Stat(paths.AgingFailFile()); !os.IsNotExist(err) {
			t.Fatal("healthy aging must not leave aging-fail.json")
		}
		if _, err := os.Stat(paths.AgingCheckpointFile()); !os.IsNotExist(err) {
			t.Fatal("healthy aging must clean checkpoint.json")
		}
		raw, err := os.ReadFile(paths.AgingResultFile())
		if err != nil {
			t.Fatalf("read aging.json: %v", err)
		}
		ag, ok := proto.ParsePersistedAgingJSON(string(raw))
		if !ok || ag.Status != "pass" || len(ag.Loads) != 4 { // ddr1, ddr2, ddr3, npu
			t.Fatalf("expected 4 passed loads (3 ddr + 1 npu), got ok=%v ag=%+v", ok, ag)
		}
	})

	t.Run("graceful SIGTERM cleans checkpoint without locking FAIL", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		ctrl.Vendor = &memVendor{ready: true, stage: "pcba-pass"}
		ctrl.IsMountedFn = func(string) bool { return true }
		ctrl.ReadMaxTempFn = func() (int, error) { return 55, nil }
		ctrl.Runner = &mockRunner{
			fn: func(ctx context.Context, _ string, _ ...string) (string, string, error) {
				select {
				case <-time.After(20 * time.Millisecond):
					return "ok", "", nil
				case <-ctx.Done():
					return "", "", ctx.Err()
				}
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(110 * time.Millisecond)
			cancel()
		}()
		err := ctrl.Aging(ctx, AgingRunOptions{
			TargetDuration:     5 * time.Second,
			CheckpointFirst:    40 * time.Millisecond,
			CheckpointInterval: 40 * time.Millisecond,
			PollInterval:       20 * time.Millisecond,
		})
		if ExitCode(err) != ExitSigTerm {
			t.Fatalf("expected ExitSigTerm(143), got code=%d err=%v", ExitCode(err), err)
		}
		if _, err := os.Stat(paths.AgingCheckpointFile()); !os.IsNotExist(err) {
			t.Fatal("graceful SIGTERM must remove checkpoint.json")
		}
		if _, err := os.Stat(paths.AgingFailFile()); !os.IsNotExist(err) {
			t.Fatal("graceful SIGTERM must NOT write aging-fail.json")
		}
	})

	t.Run("stalled worker triggers structured aging-fail.json", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		ctrl.Cfg.Aging.Loads = []AgingLoadConfig{{
			Name: "npu", Cmd: []string{"/bin/sleep", "10"}, Workers: 1, RoundTimeoutSec: 5, StallTimeoutSec: 1,
		}}
		ctrl.Vendor = &memVendor{ready: true, stage: "pcba-pass"}
		ctrl.IsMountedFn = func(string) bool { return true }
		ctrl.ReadMaxTempFn = func() (int, error) { return 50, nil }
		ctrl.Runner = &mockRunner{
			fn: func(ctx context.Context, _ string, _ ...string) (string, string, error) {
				<-ctx.Done()
				return "", "", ctx.Err()
			},
		}
		err := ctrl.Aging(context.Background(), AgingRunOptions{
			TargetDuration:  5 * time.Second,
			CheckpointFirst: 10 * time.Second,
			PollInterval:    50 * time.Millisecond,
		})
		if ExitCode(err) != ExitFail {
			t.Fatalf("stalled aging must exit fail, got err=%v", err)
		}
		raw, rerr := os.ReadFile(paths.AgingFailFile())
		if rerr != nil {
			t.Fatalf("missing aging-fail.json: %v", rerr)
		}
		ag, doc, ok := proto.ParseAgingFailJSON(string(raw))
		if !ok || ag.Status != "fail" || !strings.Contains(doc.Reason, "stalled") {
			t.Fatalf("expected stalled aging-fail.json, got ok=%v doc=%+v", ok, doc)
		}
	})

	t.Run("3 consecutive short reboots (<60s) lock AGING_FAIL", func(t *testing.T) {
		paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
		ctrl, _ := NewController(paths)
		ctrl.Vendor = &memVendor{ready: true, stage: "pcba-pass"}
		ctrl.IsMountedFn = func(string) bool { return true }
		// 模拟此前已发生 3 次 <60s 异常掉电（in_progress 残留 + count=2 -> 本次启动累加为 3）
		_ = AtomicWriteFile(paths.AgingShortRebootsFile(), []byte(`{"count":2,"in_progress":true}`), 0o644)
		err := ctrl.Aging(context.Background(), AgingRunOptions{
			TargetDuration:  2 * time.Second,
			CheckpointFirst: 60 * time.Second,
			PollInterval:    20 * time.Millisecond,
		})
		if ExitCode(err) != ExitFail {
			t.Fatalf("3 short reboots must lock AGING_FAIL, got err=%v", err)
		}
		raw, rerr := os.ReadFile(paths.AgingFailFile())
		if rerr != nil || !strings.Contains(string(raw), "short reboots") {
			t.Fatalf("expected short reboots failure in aging-fail.json, got err=%v raw=%s", rerr, string(raw))
		}
	})
}

func TestQCLockBusyAndBootIDAndFinish10Steps(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	ctrl, err := NewController(paths)
	if err != nil {
		t.Fatal(err)
	}
	v := &memVendor{ready: true, stage: "aging-pass", sn: "SZNVRN0000000001", mac1: "02:aa:bb:cc:dd:01", mac2: "02:aa:bb:cc:dd:02"}
	ctrl.Vendor = v
	ctrl.IsMountedFn = func(string) bool { return true }
	curBootID := "boot-uuid-1111"
	ctrl.ReadBootIDFn = func() string { return curBootID }

	var certVerifyCalls int
	var bootctlGoodCalled bool
	ctrl.Runner = &mockRunner{
		fn: func(_ context.Context, name string, args ...string) (string, string, error) {
			if strings.HasSuffix(name, "nvr-edge") && len(args) >= 2 && args[0] == "cert" && args[1] == "verify" {
				certVerifyCalls++
				return "cert ok", "", nil
			}
			if strings.HasSuffix(name, "bootctl") {
				if len(args) >= 1 && args[0] == "get-current" {
					return "A\n", "", nil
				}
				if len(args) >= 3 && args[0] == "set-state" && args[2] == "good" {
					bootctlGoodCalled = true
					return "", "", nil
				}
			}
			return "", "", nil
		},
	}

	// 1. 持 qc.lock 时再次调 RunQC 必须返回 ExitLockBusy(11) 且绝不覆写 qc.json
	existingQC := `{"schema_version":1,"state":"running","items":[]}` + "\n"
	_ = os.WriteFile(paths.QCReportFile(), []byte(existingQC), 0o644)
	extLock, err := AcquireLock(paths.QCLockFile())
	if err != nil {
		t.Fatal(err)
	}
	if qerr := ctrl.RunQC(context.Background(), false); ExitCode(qerr) != ExitLockBusy {
		t.Fatalf("expected ExitLockBusy(11) when qc.lock held, got %d (%v)", ExitCode(qerr), qerr)
	}
	gotQC, _ := os.ReadFile(paths.QCReportFile())
	if string(gotQC) != existingQC {
		t.Fatalf("qc.json was overwritten on lock conflict: %q", string(gotQC))
	}
	extLock.Release()

	// 2. 正常执行 RunQC -> 写入 tmpfs qc-pass.json（含 sn + boot_id）
	if err := ctrl.RunQC(context.Background(), false); err != nil {
		t.Fatalf("RunQC failed: %v", err)
	}
	passRaw, err := os.ReadFile(paths.QCPassFile())
	if err != nil {
		t.Fatalf("missing qc-pass.json: %v", err)
	}
	var passDoc proto.QCPassDoc
	if err := json.Unmarshal(passRaw, &passDoc); err != nil || passDoc.Status != "PASS" || passDoc.SN != v.sn || passDoc.BootID != curBootID {
		t.Fatalf("unexpected qc-pass.json: err=%v doc=%+v", err, passDoc)
	}

	// 3. 重启后 boot_id 变化 -> finish 必须拒绝（防旧 QC 逃逸）
	curBootID = "boot-uuid-2222"
	if err := ctrl.Finish(context.Background(), FinishOptions{Action: "none", SkipAgentStop: true}); err == nil || !strings.Contains(err.Error(), "boot_id") {
		t.Fatalf("finish must reject mismatched boot_id, got: %v", err)
	}
	curBootID = "boot-uuid-1111"

	// 4. 安全门禁：未锁 root 密码（/etc/shadow 含明文/哈希口令）必须拦下 finish
	shadowPath := filepath.Join(paths.RootDir, "etc", "shadow")
	_ = os.WriteFile(shadowPath, []byte("root:$6$weakhash:19900:0:99999:7:::\n"), 0o600)
	if err := ctrl.Finish(context.Background(), FinishOptions{Action: "none", SkipAgentStop: true}); err == nil || !strings.Contains(err.Error(), "root password") {
		t.Fatalf("finish must block unlocked root password, got: %v", err)
	}
	_ = os.WriteFile(shadowPath, []byte("root:!:19900:0:99999:7:::\n"), 0o600)

	// 5. 安全门禁：override.yaml 存在必须拦下 finish
	_ = os.WriteFile(paths.OverrideFile(), []byte("skip_items: []\n"), 0o644)
	if err := ctrl.Finish(context.Background(), FinishOptions{Action: "none", SkipAgentStop: true}); err == nil || !strings.Contains(err.Error(), "override") {
		t.Fatalf("finish must block when override.yaml exists, got: %v", err)
	}
	_ = os.Remove(paths.OverrideFile())

	// 6. 布置脏数据与保留红线文件，验证 10 步清理完整无误伤
	_ = os.WriteFile(filepath.Join(paths.UserdataDir, "nvr", "config", "nvr.db"), []byte("dirty"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.UserdataDir, "nvr", "cache", ".hidden"), []byte("dirty"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.VCacheDir, "recordings", "rec1.mp4"), []byte("dirty"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.VCacheDir, "lost+found", "keep"), []byte("fsck"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.UserdataDir, ".factory-ctl-aging.json"), []byte(`{"status":"pass"}`), 0o644)
	_ = os.WriteFile(paths.TokenFile(), []byte("secret-tok"), 0o600)
	certKeep := filepath.Join(paths.CertsDir(), "device.crt")
	_ = os.WriteFile(certKeep, []byte("cert-keep"), 0o644)
	_ = os.WriteFile(filepath.Join(paths.RootDir, "etc", "ssh", "ssh_host_ed25519_key"), []byte("hostkey"), 0o600)

	certVerifyCalls = 0
	if err := ctrl.Finish(context.Background(), FinishOptions{Action: "none", SkipAgentStop: true}); err != nil {
		t.Fatalf("Finish failed: %v", err)
	}
	if v.stage != "shipped" {
		t.Fatalf("expected stage=shipped, got %q", v.stage)
	}
	if certVerifyCalls != 2 {
		t.Fatalf("expected pre + post cleanup cert-verify (2 calls), got %d", certVerifyCalls)
	}
	if !bootctlGoodCalled {
		t.Fatal("expected bootctl set-state A good called")
	}
	// 脏数据与产测残留已清
	for _, gone := range []string{
		filepath.Join(paths.UserdataDir, "nvr", "config", "nvr.db"),
		filepath.Join(paths.UserdataDir, "nvr", "cache", ".hidden"),
		filepath.Join(paths.VCacheDir, "recordings", "rec1.mp4"),
		filepath.Join(paths.UserdataDir, ".factory-ctl-aging.json"),
		paths.TokenFile(),
		paths.QCPassFile(),
		paths.ActiveFile(),
		paths.AgentEnabledFile(),
		filepath.Join(paths.RootDir, "etc", "ssh", "ssh_host_ed25519_key"),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be cleaned", gone)
		}
	}
	// 目录本身、lost+found、证书与 authorized_keys 保留完好
	for _, kept := range []string{
		filepath.Join(paths.UserdataDir, "nvr", "cache"),
		filepath.Join(paths.VCacheDir, "recordings"),
		filepath.Join(paths.VCacheDir, "lost+found", "keep"),
		certKeep,
		filepath.Join(paths.RootDir, "root", ".ssh", "authorized_keys"),
	} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to be preserved, err=%v", kept, err)
		}
	}
	// machine-id 已清空为 0 字节
	mid, _ := os.ReadFile(filepath.Join(paths.RootDir, "etc", "machine-id"))
	if len(mid) != 0 {
		t.Fatalf("expected /etc/machine-id truncated to 0 bytes, got %q", string(mid))
	}
}

func TestFinishIPCSecurityGateChecksDropbearFlags(t *testing.T) {
	ipcYAML := strings.ReplaceAll(sampleNVRYAML, "board: rv1126b-sata", "board: rv1126b-ipc")
	ipcYAML = strings.ReplaceAll(ipcYAML, "os_family: nvr-os", "os_family: ipc-os")
	paths, _ := writeTestFixture(t, "rv1126b-ipc", "ipc-os", ipcYAML)
	ctrl, err := NewController(paths)
	if err != nil {
		t.Fatal(err)
	}
	ctrl.Vendor = &memVendor{ready: true, stage: "aging-pass", sn: "SZNVRN0000000001"}
	ctrl.IsMountedFn = func(string) bool { return true }
	ctrl.ReadBootIDFn = func() string { return "ipc-boot-1" }
	_ = AtomicWriteFile(paths.QCPassFile(), []byte(`{"status":"PASS","sn":"SZNVRN0000000001","boot_id":"ipc-boot-1","ts":"2026-12-26T00:00:00Z"}`), 0o644)

	// 缺少 -g 的 S50dropbear 必须被 finish 安全门禁拦截
	_ = os.WriteFile(filepath.Join(paths.RootDir, "etc", "init.d", "S50dropbear"), []byte("#!/bin/sh\n/usr/sbin/dropbear -s -R\n"), 0o755)
	if err := ctrl.Finish(context.Background(), FinishOptions{Action: "none", SkipAgentStop: true}); err == nil || !strings.Contains(err.Error(), "dropbear") {
		t.Fatalf("finish must reject S50dropbear missing -g, got: %v", err)
	}
}

func TestFinishRejectsCleanPreserveOverlap(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	ctrl, _ := NewController(paths)
	ctrl.Cfg.Finish.CleanPaths = append(ctrl.Cfg.Finish.CleanPaths, "/userdata/nvr/certs")
	if err := ctrl.validateCleanPreserveDisjoint(); err == nil {
		t.Fatal("expected clean_paths overlapping preserve_paths to fail")
	}
}

func TestExternalQCModePassesIPCQCParamsAndWritesBootIDPass(t *testing.T) {
	const ipcYAML = `
schema_version: 1
board: rv1126b-ipc
os_family: ipc-os
capabilities:
  mac_count: 1
  manual_qc_confirm: true
  qc_timeout_sec: 10
  has_display: true
  require_qc: true
hardware:
  ipc_qc:
    bin: /usr/local/lib/factory-ctl/factory-qc
    timeout_sec: 10
    has_display: true
    rotate_deg: 270
    has_sensor: true
    sensor_driver: gc4693
    sensor_width: 2560
    sensor_height: 1440
    sensor_format: SGRBG10
    has_audio: true
    audio_rms_min: 200
    has_motor: true
    motor_pan_gpios: [192, 193, 194, 195]
    motor_tilt_gpios: [196, 197, 198, 199]
    has_ircut: true
    ircut_gpios: [186, 187]
    has_leds: true
    led_names: [blue, green, red, ir]
    key_mode: dual
qc:
  mode: external_qc
  item_timeout_sec: 10
`
	paths, _ := writeTestFixture(t, "rv1126b-ipc", "ipc-os", ipcYAML)
	ctrl, err := NewController(paths)
	if err != nil {
		t.Fatal(err)
	}
	ctrl.Vendor = &memVendor{ready: true, stage: "aging-pass", sn: "SZNVRB0000000008", mac1: "02:aa:bb:cc:08:01"}
	ctrl.IsMountedFn = func(string) bool { return true }
	ctrl.ReadBootIDFn = func() string { return "ipc-boot-8" }

	var gotBin string
	var gotArgs []string
	ctrl.Runner = &mockRunner{
		fn: func(_ context.Context, name string, args ...string) (string, string, error) {
			gotBin = name
			gotArgs = append([]string(nil), args...)
			// 模拟 factory-qc 写出 pass 的 qc.json
			rep := `{"schema_version":1,"board":"rv1126b-ipc","sn":"SZNVRB0000000008","state":"pass","elapsed_ms":1200,"updated_at":"2026-12-26T00:00:00Z","items":[{"name":"sensor","status":"pass"}]}`
			_ = os.WriteFile(paths.QCReportFile(), []byte(rep), 0o644)
			return "pass", "", nil
		},
	}

	if err := ctrl.RunQC(context.Background(), false); err != nil {
		t.Fatalf("external_qc RunQC failed: %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	for _, want := range []string{"--mode all", "--sn SZNVRB0000000008", "--rotate 270", "--sensor-driver gc4693", "--pan-gpios 192,193,194,195", "--key-mode dual"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("external_qc missing arg %q in %q (bin=%s)", want, joined, gotBin)
		}
	}
	passRaw, err := os.ReadFile(paths.QCPassFile())
	if err != nil || !strings.Contains(string(passRaw), `"boot_id":"ipc-boot-8"`) {
		t.Fatalf("expected qc-pass.json with boot_id=ipc-boot-8, got err=%v raw=%s", err, string(passRaw))
	}
}
