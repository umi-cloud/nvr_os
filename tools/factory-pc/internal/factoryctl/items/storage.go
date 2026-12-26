package items

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (e *Env) usbSpeedOf(blkName string) int {
	devLink := e.sysPath(filepath.Join("/sys/block", blkName, "device"))
	cur, err := filepath.EvalSymlinks(devLink)
	if err != nil {
		return 0
	}
	root := filepath.Clean(e.sysPath("/"))
	for cur != "" && cur != "/" && cur != root && cur != "." {
		if raw, err := e.readTrimmed(filepath.Join(cur, "speed")); err == nil {
			if v, perr := strconv.Atoi(raw); perr == nil && v > 0 {
				return v
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return 0
}

func (e *Env) usbBridgeDriverOf(blkName string) string {
	devLink := e.sysPath(filepath.Join("/sys/block", blkName, "device"))
	cur, err := filepath.EvalSymlinks(devLink)
	if err != nil {
		return ""
	}
	root := filepath.Clean(e.sysPath("/"))
	for cur != "" && cur != "/" && cur != root && cur != "." {
		if target, err := filepath.EvalSymlinks(filepath.Join(cur, "driver")); err == nil {
			base := filepath.Base(target)
			if base == "uas" || base == "usb-storage" {
				return base
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return ""
}

func (e *Env) runEMMC(ctx context.Context) Result {
	entries, _ := filepath.Glob(e.sysPath("/sys/block/mmcblk*"))
	sort.Strings(entries)
	var devName string
	var devDir string
	for _, entry := range entries {
		typ, err := e.readTrimmed(filepath.Join(entry, "device", "type"))
		if err == nil && typ == "MMC" {
			devName = filepath.Base(entry)
			devDir = entry
			break
		}
	}
	if devName == "" {
		return Result{Pass: false, Msg: "no eMMC found"}
	}
	sectorsRaw, err := e.readTrimmed(filepath.Join(devDir, "size"))
	if err != nil {
		return Result{Pass: false, Msg: devName + " size unreadable"}
	}
	sectors, err := strconv.ParseInt(sectorsRaw, 10, 64)
	if err != nil || sectors <= 0 {
		return Result{Pass: false, Msg: devName + " invalid sector count"}
	}
	gb := int(sectors * 512 / 1_000_000_000)
	if e.Spec.EMMCMinGB > 0 && gb < e.Spec.EMMCMinGB {
		return Result{Pass: false, Msg: fmt.Sprintf("size %dGB < %dGB", gb, e.Spec.EMMCMinGB)}
	}
	if !e.isMounted(e.UserdataDir) {
		return Result{Pass: false, Msg: e.UserdataDir + " not mounted"}
	}
	if e.Spec.HasVCache && !e.isMounted(e.VCacheDir) {
		return Result{Pass: false, Msg: e.VCacheDir + " not mounted"}
	}
	if e.Spec.RequireTEE {
		secPath := e.sysPath("/dev/block/by-name/security")
		info, serr := os.Stat(secPath)
		if serr != nil || !isBlockDev(info) {
			return Result{Pass: false, Msg: "security partition missing"}
		}
	}

	rwMB := e.Spec.EMMCRWTestMB
	if rwMB <= 0 {
		rwMB = 32
	}
	tmp, err := os.CreateTemp(e.UserdataDir, ".factory-ctl-emmc.*")
	if err != nil {
		return Result{Pass: false, Msg: "mktemp in userdata failed: " + err.Error()}
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmpPath) }()

	wantSum, err := writeRandomSyncFile(ctx, tmpPath, rwMB)
	if err != nil {
		return Result{Pass: false, Msg: "write failed: " + err.Error()}
	}
	_, gotSum, err := directReadBytes(ctx, tmpPath, rwMB)
	if err != nil {
		return Result{Pass: false, Msg: "direct read-back failed: " + err.Error()}
	}
	if wantSum != gotSum {
		return Result{Pass: false, Msg: "read-back SHA256 mismatch"}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%s %dGB, %dMB write/read SHA256 ok", devName, gb, rwMB)}
}

func (e *Env) runSATA(ctx context.Context, fastQC bool) Result {
	if e.Spec.SATA == nil || e.Spec.SATA.Mode == "" || e.Spec.SATA.Mode == "none" {
		return Result{Pass: true, Skip: true, Msg: "no SATA configured"}
	}
	var dev, link string
	switch e.Spec.SATA.Mode {
	case "jms578_uas":
		entries, _ := filepath.Glob(e.sysPath("/sys/block/sd*"))
		sort.Strings(entries)
		for _, entry := range entries {
			name := filepath.Base(entry)
			if spd := e.usbSpeedOf(name); spd >= 5000 {
				dev = name
				link = fmt.Sprintf("usb %dMbps", spd)
				if drv := e.usbBridgeDriverOf(name); drv != "" {
					link += " " + drv
				}
				break
			}
		}
		if dev == "" {
			return Result{Pass: false, Msg: "no disk behind USB3-SATA bridge (no 5Gbps USB disk)"}
		}
	case "native_ahci":
		entries, _ := filepath.Glob(e.sysPath("/sys/block/sd*"))
		sort.Strings(entries)
		for _, entry := range entries {
			resolved, err := filepath.EvalSymlinks(entry)
			if err == nil && strings.Contains(resolved, "/ata") {
				dev = filepath.Base(entry)
				break
			}
		}
		if dev == "" {
			return Result{Pass: false, Msg: "no native SATA disk found"}
		}
		spdFiles, _ := filepath.Glob(e.sysPath("/sys/class/ata_link/link*/sata_spd"))
		for _, sf := range spdFiles {
			if raw, err := e.readTrimmed(sf); err == nil && raw != "" && !strings.Contains(raw, "<unknown>") {
				link = raw
				break
			}
		}
	case "nvme":
		entries, _ := filepath.Glob(e.sysPath("/sys/block/nvme*n1"))
		sort.Strings(entries)
		if len(entries) == 0 {
			return Result{Pass: false, Msg: "no NVMe disk found"}
		}
		dev = filepath.Base(entries[0])
		link = "nvme"
	default:
		return Result{Pass: false, Msg: "unsupported sata.mode: " + e.Spec.SATA.Mode}
	}

	devPath := e.sysPath(filepath.Join("/dev", dev))
	if fastQC {
		rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		mbps, err := e.readBlockMB(rctx, devPath, 4)
		cancel()
		if err != nil {
			return Result{Pass: false, Msg: fmt.Sprintf("%s 4MB read failed/timeout (link %s)", dev, nonEmptyOr(link, "?"))}
		}
		return Result{Pass: true, Msg: fmt.Sprintf("%s link %s, 4MB read %dMB/s", dev, nonEmptyOr(link, "?"), mbps)}
	}

	// 预热 32MB 后正式顺序读 256MB（避开机械盘首次起转抖动）
	warmCtx, cancelWarm := context.WithTimeout(ctx, 30*time.Second)
	_, err := e.readBlockMB(warmCtx, devPath, 32)
	cancelWarm()
	if err != nil {
		return Result{Pass: false, Msg: fmt.Sprintf("%s warmup read failed: %v", dev, err)}
	}
	readCtx, cancelRead := context.WithTimeout(ctx, 30*time.Second)
	mbps, err := e.readBlockMB(readCtx, devPath, 256)
	cancelRead()
	if err != nil {
		return Result{Pass: false, Msg: fmt.Sprintf("%s read failed: %v", dev, err)}
	}
	if e.Spec.SATA.MinReadMbps > 0 && mbps < e.Spec.SATA.MinReadMbps {
		return Result{Pass: false, Msg: fmt.Sprintf("%s read %dMB/s < %dMB/s (link %s)", dev, mbps, e.Spec.SATA.MinReadMbps, nonEmptyOr(link, "?"))}
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%s link %s, read %dMB/s", dev, nonEmptyOr(link, "?"), mbps)}
}

// runUSB2 逐口核验 USB2 端口数量（min_ports）与每一块 U 盘的顺序读速率，根治双口漏测坏口。
func (e *Env) runUSB2(ctx context.Context, fastQC bool) Result {
	minPorts := 1
	minRead := 15
	if e.Spec.USB2 != nil {
		if e.Spec.USB2.MinPorts > 0 {
			minPorts = e.Spec.USB2.MinPorts
		}
		if e.Spec.USB2.MinReadMbps > 0 {
			minRead = e.Spec.USB2.MinReadMbps
		}
	}

	entries, _ := filepath.Glob(e.sysPath("/sys/block/sd*"))
	sort.Strings(entries)
	var usb2Devs []string
	for _, entry := range entries {
		name := filepath.Base(entry)
		if e.usbSpeedOf(name) == 480 {
			usb2Devs = append(usb2Devs, name)
		}
	}

	if fastQC {
		// QC 阶段允许块设备或普通前置 USB 外设枚举，但若配置了 min_ports>1 且检测到多个盘则全量上报
		if len(usb2Devs) >= minPorts {
			return Result{Pass: true, Msg: fmt.Sprintf("%d USB2 disks (%s) 480Mbps", len(usb2Devs), strings.Join(usb2Devs, ","))}
		}
		// 统计非 hub/usbeth/sata 桥的前置 USB 外设数
		extDevs := e.enumerateFrontUSBDevices()
		if len(extDevs) >= minPorts {
			return Result{Pass: true, Msg: fmt.Sprintf("%d front USB devices (%s)", len(extDevs), strings.Join(extDevs, ","))}
		}
		if len(usb2Devs) == 0 && len(extDevs) == 0 {
			return Result{Pass: false, Msg: "no front USB device enumerated"}
		}
		return Result{Pass: false, Msg: fmt.Sprintf("found %d USB2/front devices, require %d ports", maxInt(len(usb2Devs), len(extDevs)), minPorts)}
	}

	if len(usb2Devs) < minPorts {
		return Result{Pass: false, Msg: fmt.Sprintf("found %d USB2 disks (%s), require %d ports", len(usb2Devs), nonEmptyOr(strings.Join(usb2Devs, ","), "none"), minPorts)}
	}

	details := make([]string, 0, len(usb2Devs))
	for _, dev := range usb2Devs {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mbps, err := e.readBlockMB(rctx, e.sysPath(filepath.Join("/dev", dev)), 64)
		cancel()
		if err != nil {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read failed: %v", dev, err)}
		}
		if mbps < minRead {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read %dMB/s < %dMB/s", dev, mbps, minRead)}
		}
		details = append(details, fmt.Sprintf("%s=%dMB/s", dev, mbps))
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%d/%d USB2 480Mbps ok (%s)", len(usb2Devs), minPorts, strings.Join(details, ", "))}
}

func (e *Env) enumerateFrontUSBDevices() []string {
	entries, _ := filepath.Glob(e.sysPath("/sys/bus/usb/devices/*"))
	sort.Strings(entries)
	excludeDrv := map[string]bool{"hub": true, "r8152": true, "cdc_ether": true}
	if e.Spec.EthSecondary != nil {
		for _, d := range e.Spec.EthSecondary.Drivers {
			excludeDrv[strings.TrimSpace(d)] = true
		}
	}
	sataBridge := e.Spec.SATA != nil && e.Spec.SATA.Mode == "jms578_uas"

	var out []string
	for _, udev := range entries {
		vid, err1 := e.readTrimmed(filepath.Join(udev, "idVendor"))
		pid, err2 := e.readTrimmed(filepath.Join(udev, "idProduct"))
		if err1 != nil || err2 != nil || vid == "" || pid == "" {
			continue
		}
		if cls, err := e.readTrimmed(filepath.Join(udev, "bDeviceClass")); err == nil && cls == "09" {
			continue
		}
		spdRaw, _ := e.readTrimmed(filepath.Join(udev, "speed"))
		spd, _ := strconv.Atoi(spdRaw)
		if sataBridge && spd >= 5000 {
			continue
		}
		skip := false
		intfs, _ := filepath.Glob(filepath.Join(udev, "*:*"))
		for _, intf := range intfs {
			if target, err := filepath.EvalSymlinks(filepath.Join(intf, "driver")); err == nil {
				if excludeDrv[filepath.Base(target)] {
					skip = true
					break
				}
			}
		}
		if skip {
			continue
		}
		out = append(out, fmt.Sprintf("%s:%s(%dM)", vid, pid, spd))
	}
	return out
}

func (e *Env) runUSB3(ctx context.Context) Result {
	minPorts := 1
	minRead := 30
	if e.Spec.USB3 != nil {
		if e.Spec.USB3.MinPorts > 0 {
			minPorts = e.Spec.USB3.MinPorts
		}
		if e.Spec.USB3.MinReadMbps > 0 {
			minRead = e.Spec.USB3.MinReadMbps
		}
	}
	entries, _ := filepath.Glob(e.sysPath("/sys/block/sd*"))
	sort.Strings(entries)
	var devs []string
	for _, entry := range entries {
		name := filepath.Base(entry)
		if e.usbSpeedOf(name) >= 5000 {
			devs = append(devs, name)
		}
	}
	if len(devs) < minPorts {
		return Result{Pass: false, Msg: fmt.Sprintf("found %d USB3 (>=5Gbps) disks, require %d", len(devs), minPorts)}
	}
	details := make([]string, 0, len(devs))
	for _, dev := range devs {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mbps, err := e.readBlockMB(rctx, e.sysPath(filepath.Join("/dev", dev)), 128)
		cancel()
		if err != nil {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read failed: %v", dev, err)}
		}
		if mbps < minRead {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read %dMB/s < %dMB/s", dev, mbps, minRead)}
		}
		details = append(details, fmt.Sprintf("%s=%dMB/s", dev, mbps))
	}
	return Result{Pass: true, Msg: fmt.Sprintf("%d USB3 ok (%s)", len(devs), strings.Join(details, ", "))}
}

func (e *Env) runTF(ctx context.Context) Result {
	required := false
	minRead := 0
	if e.Spec.TF != nil {
		required = e.Spec.TF.Required
		minRead = e.Spec.TF.MinReadMbps
	}
	entries, _ := filepath.Glob(e.sysPath("/sys/block/mmcblk*"))
	sort.Strings(entries)
	for _, entry := range entries {
		typ, err := e.readTrimmed(filepath.Join(entry, "device", "type"))
		if err != nil || typ != "SD" {
			continue
		}
		dev := filepath.Base(entry)
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		mbps, err := e.readBlockMB(rctx, e.sysPath(filepath.Join("/dev", dev)), 32)
		cancel()
		if err != nil {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read failed: %v", dev, err)}
		}
		if minRead > 0 && mbps < minRead {
			return Result{Pass: false, Msg: fmt.Sprintf("%s read %dMB/s < %dMB/s", dev, mbps, minRead)}
		}
		return Result{Pass: true, Msg: fmt.Sprintf("%s read %dMB/s", dev, mbps)}
	}
	if !required {
		return Result{Pass: true, Skip: true, Msg: "no TF card (not required)"}
	}
	return Result{Pass: false, Msg: "no TF card found"}
}

func nonEmptyOr(vals ...string) string {
	for _, s := range vals {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
