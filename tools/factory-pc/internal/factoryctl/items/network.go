package items

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	reEthtoolSpeed  = regexp.MustCompile(`(?i)Speed:\s*(\d+)\s*(Mb/s|Gb/s)`)
	reEthtoolDuplex = regexp.MustCompile(`(?i)Duplex:\s*([A-Za-z]+)`)
	rePacketLoss    = regexp.MustCompile(`([0-9.]+%\s+packet\s+loss)`)
)

// NICSpeedDuplex 按 sysfs -> ethtool -> dmesg 三级回退读取链路速率与双工，特判 cdc_ether 双工。
func (e *Env) NICSpeedDuplex(ctx context.Context, iface string) (int, string) {
	netDir := e.sysPath(filepath.Join("/sys/class/net", iface))
	speed := 0
	if raw, err := e.readTrimmed(filepath.Join(netDir, "speed")); err == nil {
		if v, perr := strconv.Atoi(raw); perr == nil && v > 0 {
			speed = v
		}
	}
	duplex, _ := e.readTrimmed(filepath.Join(netDir, "duplex"))
	duplex = strings.ToLower(strings.TrimSpace(duplex))

	if speed <= 0 {
		ethCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, _, err := e.runner().Run(ethCtx, "ethtool", iface)
		cancel()
		if err == nil {
			if m := reEthtoolSpeed.FindStringSubmatch(out); len(m) == 3 {
				if v, perr := strconv.Atoi(m[1]); perr == nil && v > 0 {
					if strings.EqualFold(m[2], "Gb/s") {
						v *= 1000
					}
					speed = v
				}
			}
			if duplex == "" || duplex == "unknown" {
				if dm := reEthtoolDuplex.FindStringSubmatch(out); len(dm) == 2 {
					duplex = strings.ToLower(strings.TrimSpace(dm[1]))
				}
			}
		}
	}
	if speed <= 0 {
		dmCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, _, err := e.runner().Run(dmCtx, "dmesg")
		cancel()
		if err == nil {
			re := regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(iface) + `:\s+Link is Up\s*-\s*(\d+)\s*(G|M)bps(?:/([A-Za-z]+))?`)
			matches := re.FindAllStringSubmatch(out, -1)
			if len(matches) > 0 {
				last := matches[len(matches)-1]
				if v, perr := strconv.Atoi(last[1]); perr == nil && v > 0 {
					if strings.EqualFold(last[2], "G") {
						v *= 1000
					}
					speed = v
				}
				if (duplex == "" || duplex == "unknown") && len(last) >= 4 && last[3] != "" {
					duplex = strings.ToLower(strings.TrimSpace(last[3]))
				}
			}
		}
	}

	if drv := e.nicDriver(iface); drv == "cdc_ether" {
		duplex = "n/a"
	}
	if duplex == "" {
		duplex = "unknown"
	}
	return speed, duplex
}

func (e *Env) nicDriver(iface string) string {
	drvLink := e.sysPath(filepath.Join("/sys/class/net", iface, "device", "driver"))
	resolved, err := filepath.EvalSymlinks(drvLink)
	if err != nil {
		return ""
	}
	return filepath.Base(resolved)
}

func (e *Env) findSecondaryNIC(drivers []string) string {
	entries, err := filepath.Glob(e.sysPath("/sys/class/net/*"))
	if err != nil {
		return ""
	}
	primary := strings.TrimSpace(e.Spec.EthPrimary.Iface)
	want := make(map[string]struct{}, len(drivers))
	for _, d := range drivers {
		if s := strings.TrimSpace(d); s != "" {
			want[s] = struct{}{}
		}
	}
	for _, entry := range entries {
		name := filepath.Base(entry)
		if primary != "" && name == primary {
			continue
		}
		drv := e.nicDriver(name)
		if _, ok := want[drv]; ok {
			return name
		}
	}
	return ""
}

// IsUsableGlobalIPv4 过滤 loopback、169.254.0.0/16 link-local、未指定地址与组播地址，仅放行可用单播 IPv4。
func IsUsableGlobalIPv4(ip net.IP) bool {
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() || ip4.IsUnspecified() || ip4.IsMulticast() {
		return false
	}
	return true
}

// InterfaceHasUsableIPv4 纯 Go 标准库查询指定网口是否存在可用 IPv4（不依赖外部 ip 命令）。
func InterfaceHasUsableIPv4(iface string) bool {
	ifc, err := net.InterfaceByName(iface)
	if err != nil {
		return false
	}
	addrs, err := ifc.Addrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if IsUsableGlobalIPv4(ip) {
			return true
		}
	}
	return false
}

// HasAnyGlobalIPv4 纯 Go 标准库查询本机是否已获取任意可用全局 IPv4（供 auto_finish 等网，不依赖外部 ip 命令）。
func HasAnyGlobalIPv4() bool {
	ifcs, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, ifc := range ifcs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if IsUsableGlobalIPv4(ip) {
				return true
			}
		}
	}
	return false
}

// DefaultGatewayForIface 直接解析 /proc/net/route，返回指定网口 Metric 最小的默认路由网关 IPv4（无外部 ip 命令依赖）。
func DefaultGatewayForIface(routeData, iface string) string {
	const (
		rtfUp      = 0x0001
		rtfGateway = 0x0002
	)
	bestMetric := 0
	bestGW := ""
	for idx, line := range strings.Split(routeData, "\n") {
		if idx == 0 {
			continue // 跳过表头 Iface Destination Gateway Flags ...
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		if fields[0] != iface {
			continue
		}
		if !strings.EqualFold(fields[1], "00000000") || !strings.EqualFold(fields[7], "00000000") {
			continue
		}
		if strings.EqualFold(fields[2], "00000000") {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || (flags&(rtfUp|rtfGateway)) != (rtfUp|rtfGateway) {
			continue
		}
		gwVal, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || gwVal == 0 {
			continue
		}
		metric, err := strconv.Atoi(fields[6])
		if err != nil {
			metric = 0
		}
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], uint32(gwVal))
		gwIP := net.IPv4(b[0], b[1], b[2], b[3]).String()
		if bestGW == "" || metric < bestMetric {
			bestMetric = metric
			bestGW = gwIP
		}
	}
	return bestGW
}

func (e *Env) ifaceHasIPv4(iface string) bool {
	if e.InterfaceHasIPv4 != nil {
		return e.InterfaceHasIPv4(iface)
	}
	return InterfaceHasUsableIPv4(iface)
}

func (e *Env) defaultGateway(iface string) string {
	raw, err := e.readFile(e.sysPath("/proc/net/route"))
	if err != nil {
		return ""
	}
	return DefaultGatewayForIface(string(raw), iface)
}

func (e *Env) checkNIC(ctx context.Context, iface string, minSpeed int, pingTarget string, pingCount, pingTries, dhcpWait int, fastOnly bool) Result {
	netDir := e.sysPath(filepath.Join("/sys/class/net", iface))
	if _, err := os.Stat(netDir); err != nil {
		return Result{Pass: false, Msg: "no " + iface}
	}

	carrierTries := 10
	carrierInterval := time.Second
	if fastOnly {
		carrierTries = 3
		carrierInterval = 500 * time.Millisecond
	}
	carrier := false
	for i := 0; i < carrierTries; i++ {
		if v, err := e.readTrimmed(filepath.Join(netDir, "carrier")); err == nil && v == "1" {
			carrier = true
			break
		}
		if i < carrierTries-1 {
			if err := e.sleep(ctx, carrierInterval); err != nil {
				return Result{Pass: false, Msg: iface + " interrupted"}
			}
		}
	}
	if !carrier {
		return Result{Pass: false, Msg: iface + " no link"}
	}

	speed, duplex := e.NICSpeedDuplex(ctx, iface)
	if speed < minSpeed || (duplex != "full" && duplex != "n/a") {
		return Result{Pass: false, Msg: fmt.Sprintf("%s link %dM/%s, need >=%dM/full", iface, speed, duplex, minSpeed)}
	}
	if fastOnly {
		return Result{Pass: true, Msg: fmt.Sprintf("%s %dM/%s", iface, speed, duplex)}
	}

	if dhcpWait <= 0 {
		dhcpWait = 60
	}
	hasIP := false
	for i := 0; i < dhcpWait; i++ {
		if e.ifaceHasIPv4(iface) {
			hasIP = true
			break
		}
		if i < dhcpWait-1 {
			if err := e.sleep(ctx, time.Second); err != nil {
				return Result{Pass: false, Msg: iface + " dhcp wait interrupted"}
			}
		}
	}
	if !hasIP {
		return Result{Pass: false, Msg: fmt.Sprintf("%s no DHCP address in %ds", iface, dhcpWait)}
	}

	target := strings.TrimSpace(pingTarget)
	if target == "" {
		target = e.defaultGateway(iface)
	}
	if target == "" {
		return Result{Pass: false, Msg: iface + " no default gateway and ping_target unset"}
	}

	if pingCount <= 0 {
		pingCount = 20
	}
	if pingTries <= 0 {
		pingTries = 3
	}
	lastLoss := "failed"
	for try := 1; try <= pingTries; try++ {
		out, serr, perr := e.runner().Run(ctx, "ping", "-c", strconv.Itoa(pingCount), "-i", "0.2", "-W", "1", "-I", iface, target)
		combined := out + "\n" + serr
		if perr == nil && strings.Contains(combined, " 0% packet loss") && !strings.Contains(combined, "0 packets transmitted") {
			return Result{Pass: true, Msg: fmt.Sprintf("%s %dM/%s, ping %s 0%% loss (try %d)", iface, speed, duplex, target, try)}
		}
		if m := rePacketLoss.FindStringSubmatch(combined); len(m) == 2 {
			lastLoss = m[1]
		} else if perr != nil {
			lastLoss = perr.Error()
		}
		if try < pingTries {
			_ = e.sleep(ctx, time.Second)
		}
	}
	return Result{Pass: false, Msg: fmt.Sprintf("%s ping %s %s in all %d tries", iface, target, lastLoss, pingTries)}
}

func (e *Env) runEth(ctx context.Context, fastOnly bool) Result {
	cfg := e.Spec.EthPrimary
	iface := strings.TrimSpace(cfg.Iface)
	if iface == "" {
		iface = "eth0"
	}
	minSpeed := cfg.MinSpeedMbps
	if minSpeed <= 0 {
		minSpeed = 100
	}
	return e.checkNIC(ctx, iface, minSpeed, cfg.PingTarget, cfg.PingCount, cfg.PingTries, cfg.DHCPWaitSec, fastOnly)
}

func (e *Env) runUSBEth(ctx context.Context, fastOnly bool) Result {
	if e.Spec.EthSecondary == nil || len(e.Spec.EthSecondary.Drivers) == 0 {
		return Result{Pass: true, Msg: "no secondary NIC configured (optional)"}
	}
	nic := e.findSecondaryNIC(e.Spec.EthSecondary.Drivers)
	if nic == "" {
		return Result{Pass: false, Msg: fmt.Sprintf("no secondary USB NIC (%s) found", strings.Join(e.Spec.EthSecondary.Drivers, "/"))}
	}
	minSpeed := e.Spec.EthSecondary.MinSpeedMbps
	if minSpeed <= 0 {
		minSpeed = 100
	}
	return e.checkNIC(ctx, nic, minSpeed, e.Spec.EthSecondary.PingTarget, e.Spec.EthSecondary.PingCount, e.Spec.EthSecondary.PingTries, e.Spec.EthSecondary.DHCPWaitSec, fastOnly)
}
