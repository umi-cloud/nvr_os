package factoryctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// VendorInfo 为厂商区读写得到的设备身份与阶段信息。
type VendorInfo struct {
	Ready bool   `json:"ready"`
	Stage string `json:"stage"`
	SN    string `json:"sn"`
	MAC1  string `json:"mac1"`
	MAC2  string `json:"mac2"`
}

// VendorStore 抽象 Rockchip vendor_storage 读写与块设备刷盘校验，便于单测替换。
type VendorStore interface {
	Ready() bool
	ReadInfo(ctx context.Context) (VendorInfo, error)
	ReadStage(ctx context.Context) (string, error)
	WriteStage(ctx context.Context, stage string) error
	ReadSN(ctx context.Context) (string, error)
	ReadMACs(ctx context.Context) (mac1, mac2 string, err error)
	WriteIdentity(ctx context.Context, sn, mac1, mac2 string) error
}

// CmdRunner 抽象受限子命令执行（固定参数数组，绝不拼 shell）。
type CmdRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// OSRunner 使用独立进程组执行受限命令并在超时时 SIGTERM -> 5s -> SIGKILL 整组回收。
type OSRunner struct{}

func (OSRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return RunCommandWithPgid(ctx, name, args...)
}

// RealVendorStore 封装真实 /usr/local/sbin/vendor_storage + 原生 syscall.Sync/Fsync + 强回读校验。
type RealVendorStore struct {
	Cfg           VendorStorageConfig
	Runner        CmdRunner
	SyncFn        func()
	FsyncFn       func(path string) error
	StatFn        func(path string) (os.FileInfo, error)
	DiscoverMMCFn func() []string
	TempDir       string
}

func NewRealVendorStore(cfg VendorStorageConfig, runner CmdRunner) *RealVendorStore {
	if runner == nil {
		runner = OSRunner{}
	}
	if strings.TrimSpace(cfg.Bin) == "" {
		cfg.Bin = "/usr/local/sbin/vendor_storage"
	}
	if strings.TrimSpace(cfg.Device) == "" {
		cfg.Device = "/dev/vendor_storage"
	}
	if strings.TrimSpace(cfg.StageItemID) == "" {
		cfg.StageItemID = "VENDOR_CUSTOM_ID_20"
	}
	return &RealVendorStore{
		Cfg:     cfg,
		Runner:  runner,
		SyncFn:  SyncFS,
		FsyncFn: FsyncPath,
		StatFn:  os.Stat,
	}
}

func (v *RealVendorStore) Ready() bool {
	statFn := v.StatFn
	if statFn == nil {
		statFn = os.Stat
	}
	info, err := statFn(v.Cfg.Device)
	if err != nil {
		return false
	}
	return isCharDevice(info)
}

func (v *RealVendorStore) flush() error {
	if v.SyncFn != nil {
		v.SyncFn()
	} else {
		SyncFS()
	}
	fsyncFn := v.FsyncFn
	if fsyncFn == nil {
		fsyncFn = FsyncPath
	}
	statFn := v.StatFn
	if statFn == nil {
		statFn = os.Stat
	}
	discoverFn := v.DiscoverMMCFn
	if discoverFn == nil {
		discoverFn = discoverMMCBlockDevices
	}

	fsyncList := func(devs []string) (flushed int, firstErr error) {
		for _, dev := range devs {
			dev = strings.TrimSpace(dev)
			if dev == "" {
				continue
			}
			if _, err := statFn(dev); err != nil {
				continue
			}
			if err := fsyncFn(dev); err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			flushed++
		}
		return flushed, firstErr
	}

	flushed, firstErr := fsyncList(v.Cfg.FlushBlockDevices)
	if flushed == 0 {
		// 配置路径全缺失或为空时，回退自动探测 eMMC 块设备 /dev/mmcblk[0-9]
		fbFlushed, fbErr := fsyncList(discoverFn())
		flushed += fbFlushed
		if firstErr == nil {
			firstErr = fbErr
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if flushed == 0 {
		return fmt.Errorf("no block device flushed for vendor storage (configured=%v)", v.Cfg.FlushBlockDevices)
	}
	return nil
}

func discoverMMCBlockDevices() []string {
	entries, err := filepath.Glob("/sys/block/mmcblk*")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		typ, err := os.ReadFile(filepath.Join(e, "device", "type"))
		if err != nil {
			continue
		}
		if strings.TrimSpace(string(typ)) == "MMC" {
			out = append(out, filepath.Join("/dev", filepath.Base(e)))
		}
	}
	return out
}

var (
	reAlphaNumToken = regexp.MustCompile(`[0-9A-Za-z]+`)
	reVendorHexRow  = regexp.MustCompile(`(?m)^\s*0000-000f:\s*(.+)$`)
	reMulticastMAC  = regexp.MustCompile(`^[0-9a-f][13579bdf]:`)
)

func vendorOpenOrFatalStderr(stderr string) bool {
	ls := strings.ToLower(stderr)
	return strings.Contains(ls, "open fail") || strings.Contains(ls, "failed to save")
}

func (v *RealVendorStore) readRawItem(ctx context.Context, itemID string) (string, error) {
	tmp, err := os.CreateTemp(v.TempDir, "vendor-read-*")
	if err != nil {
		return "", fmt.Errorf("create vendor temp file: %w", err)
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, stderr, err := v.Runner.Run(runCtx, v.Cfg.Bin, "-r", itemID, "-t", "file", "-i", tmpPath)
	if err != nil {
		return "", fmt.Errorf("vendor_storage read %s failed: %w (%s)", itemID, err, strings.TrimSpace(stderr))
	}
	if vendorOpenOrFatalStderr(stderr) {
		return "", fmt.Errorf("vendor_storage read %s device error: %s", itemID, strings.TrimSpace(stderr))
	}
	raw, err := os.ReadFile(tmpPath)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", "")), nil
}

func (v *RealVendorStore) ReadStage(ctx context.Context) (string, error) {
	if !v.Ready() {
		return "", fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	return v.readRawItem(ctx, v.Cfg.StageItemID)
}

func (v *RealVendorStore) WriteStage(ctx context.Context, stage string) error {
	if !v.Ready() {
		return fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, stderr, err := v.Runner.Run(runCtx, v.Cfg.Bin, "-w", v.Cfg.StageItemID, "-t", "string", "-i", stage)
	if err != nil || vendorOpenOrFatalStderr(stderr) || strings.Contains(strings.ToLower(stderr), "vendor write error") {
		return fmt.Errorf("vendor_storage write stage=%q failed: %v (%s)", stage, err, strings.TrimSpace(stderr))
	}
	if ferr := v.flush(); ferr != nil {
		return fmt.Errorf("flush vendor storage after stage=%q: %w", stage, ferr)
	}
	got, err := v.ReadStage(ctx)
	if err != nil {
		return fmt.Errorf("readback stage=%q failed: %w", stage, err)
	}
	if got != stage {
		return fmt.Errorf("vendor stage readback mismatch: want %q, got %q", stage, got)
	}
	return nil
}

func (v *RealVendorStore) ReadSN(ctx context.Context) (string, error) {
	if !v.Ready() {
		return "", fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	raw, err := v.readRawItem(ctx, "VENDOR_SN_ID")
	if err != nil {
		return "", err
	}
	tok := reAlphaNumToken.FindString(raw)
	return strings.TrimSpace(tok), nil
}

func (v *RealVendorStore) ReadMACs(ctx context.Context) (string, string, error) {
	if !v.Ready() {
		return "", "", fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, stderr, err := v.Runner.Run(runCtx, v.Cfg.Bin, "-r", "VENDOR_LAN_MAC_ID", "-t", "hex")
	if err != nil {
		return "", "", fmt.Errorf("vendor_storage read VENDOR_LAN_MAC_ID failed: %w (%s)", err, strings.TrimSpace(stderr))
	}
	if vendorOpenOrFatalStderr(stderr) {
		return "", "", fmt.Errorf("vendor_storage read VENDOR_LAN_MAC_ID device error: %s", strings.TrimSpace(stderr))
	}
	hexStr := parseVendorMACHex(out)
	var m1, m2 string
	if len(hexStr) >= 12 {
		cand := formatHexMAC(hexStr[:12])
		if !reMulticastMAC.MatchString(cand) && cand != "00:00:00:00:00:00" {
			m1 = cand
		}
	}
	if len(hexStr) >= 24 {
		cand := formatHexMAC(hexStr[12:24])
		if !reMulticastMAC.MatchString(cand) && cand != "00:00:00:00:00:00" {
			m2 = cand
		}
	}
	return m1, m2, nil
}

func parseVendorMACHex(out string) string {
	m := reVendorHexRow.FindStringSubmatch(out)
	if len(m) != 2 {
		return ""
	}
	cleaned := strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "").Replace(m[1])
	cleaned = strings.ToLower(cleaned)
	var b strings.Builder
	for i := 0; i < len(cleaned); i++ {
		ch := cleaned[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') {
			b.WriteByte(ch)
		} else {
			break
		}
	}
	return b.String()
}

func formatHexMAC(hex12 string) string {
	h := strings.ToLower(hex12)
	return fmt.Sprintf("%s:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10], h[10:12])
}

func (v *RealVendorStore) WriteIdentity(ctx context.Context, sn, mac1, mac2 string) error {
	if !v.Ready() {
		return fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	sn = strings.ToUpper(strings.TrimSpace(sn))
	mac1 = strings.ToLower(strings.TrimSpace(mac1))
	mac2 = strings.ToLower(strings.TrimSpace(mac2))
	hexPayload := strings.ReplaceAll(mac1, ":", "")
	if mac2 != "" {
		hexPayload += strings.ReplaceAll(mac2, ":", "")
	}

	runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, stderr, err := v.Runner.Run(runCtx, v.Cfg.Bin, "-w", "VENDOR_SN_ID", "-t", "string", "-i", sn); err != nil || vendorOpenOrFatalStderr(stderr) || strings.Contains(strings.ToLower(stderr), "vendor write error") {
		return fmt.Errorf("write VENDOR_SN_ID failed: %v (%s)", err, strings.TrimSpace(stderr))
	}
	if _, stderr, err := v.Runner.Run(runCtx, v.Cfg.Bin, "-w", "VENDOR_LAN_MAC_ID", "-t", "hex", "-i", hexPayload); err != nil || vendorOpenOrFatalStderr(stderr) || strings.Contains(strings.ToLower(stderr), "vendor write error") {
		return fmt.Errorf("write VENDOR_LAN_MAC_ID failed: %v (%s)", err, strings.TrimSpace(stderr))
	}
	if ferr := v.flush(); ferr != nil {
		return fmt.Errorf("flush vendor storage after identity write: %w", ferr)
	}

	gotSN, err := v.ReadSN(ctx)
	if err != nil {
		return fmt.Errorf("readback SN failed: %w", err)
	}
	gotM1, gotM2, err := v.ReadMACs(ctx)
	if err != nil {
		return fmt.Errorf("readback MAC failed: %w", err)
	}
	if gotSN != sn {
		return fmt.Errorf("vendor verify failed, SN: want %q, got %q", sn, gotSN)
	}
	if gotM1 != mac1 {
		return fmt.Errorf("vendor verify failed, MAC1: want %q, got %q", mac1, gotM1)
	}
	if gotM2 != mac2 {
		return fmt.Errorf("vendor verify failed, MAC2: want %q, got %q", mac2, gotM2)
	}
	return nil
}

func (v *RealVendorStore) ReadInfo(ctx context.Context) (VendorInfo, error) {
	if !v.Ready() {
		return VendorInfo{Ready: false}, fmt.Errorf("vendor storage %s not ready", v.Cfg.Device)
	}
	st, err := v.ReadStage(ctx)
	if err != nil {
		return VendorInfo{Ready: true}, err
	}
	sn, err := v.ReadSN(ctx)
	if err != nil {
		return VendorInfo{Ready: true, Stage: st}, err
	}
	m1, m2, err := v.ReadMACs(ctx)
	if err != nil {
		return VendorInfo{Ready: true, Stage: st, SN: sn}, err
	}
	return VendorInfo{
		Ready: true,
		Stage: st,
		SN:    sn,
		MAC1:  m1,
		MAC2:  m2,
	}, nil
}
