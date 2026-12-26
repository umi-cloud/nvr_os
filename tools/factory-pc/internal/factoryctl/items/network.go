package items

import (
	"context"
	"fmt"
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
	want := make(map[string]struct{}, len(drivers))
	for _, d := range drivers {
		if s := strings.TrimSpace(d); s != "" {
			want[s] = struct{}{}
		}
	}
	for _, entry := range entries {
		name := filepath.Base(entry)
		drv := e.nicDriver(name)
		if _, ok := want[drv]; ok {
			return name
		}
	}
	return ""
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
		out, _, err := e.runner().Run(ctx, "ip", "-4", "-o", "addr", "show", "dev", iface)
		if err == nil && strings.Contains(out, " inet ") {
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
		out, _, err := e.runner().Run(ctx, "ip", "-4", "route", "show", "default", "dev", iface)
		if err == nil {
			fields := strings.Fields(out)
			for i := 0; i < len(fields)-1; i++ {
				if fields[i] == "via" {
					target = fields[i+1]
					break
				}
			}
		}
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
		out, serr, _ := e.runner().Run(ctx, "ping", "-c", strconv.Itoa(pingCount), "-i", "0.2", "-W", "1", "-I", iface, target)
		combined := out + "\n" + serr
		if strings.Contains(combined, " 0% packet loss") {
			return Result{Pass: true, Msg: fmt.Sprintf("%s %dM/%s, ping %s 0%% loss (try %d)", iface, speed, duplex, target, try)}
		}
		if m := rePacketLoss.FindStringSubmatch(combined); len(m) == 2 {
			lastLoss = m[1]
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
		return Result{Pass: true, Skip: true, Msg: "no secondary NIC configured"}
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
