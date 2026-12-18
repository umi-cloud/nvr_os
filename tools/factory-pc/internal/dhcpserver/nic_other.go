//go:build !windows

package dhcpserver

import (
	"net"
	"sort"
	"strings"
)

// ListNICs 非 Windows 平台兜底实现（供 Linux 本地开发与单测使用）。
func ListNICs() ([]NICInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]NICInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		var ipv4s []string
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if ip4 := ipNet.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
					ones, _ := ipNet.Mask.Size()
					ipv4s = append(ipv4s, ip4.String()+"/"+itoa(ones))
				}
			}
		}
		out = append(out, NICInfo{
			Name:        iface.Name,
			Description: iface.Name,
			Index:       uint32(iface.Index),
			MAC:         strings.ToLower(iface.HardwareAddr.String()),
			Up:          iface.Flags&net.FlagUp != 0,
			IPv4s:       ipv4s,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
