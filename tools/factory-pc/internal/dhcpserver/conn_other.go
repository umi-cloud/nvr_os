//go:build !windows

package dhcpserver

import (
	"errors"
	"fmt"
	"net"
	"runtime"
)

// ErrUnsupportedPlatform 表示当前非 Windows 平台缺少单网卡 IP_PKTINFO 隔离能力，禁止启动内置 DHCP。
var ErrUnsupportedPlatform = errors.New("built-in isolated DHCP server is only supported on Windows")

func openPlatformConn(_ uint32, _ net.IP, _ net.IPMask) (PacketConn, error) {
	return nil, fmt.Errorf("%w (current platform: %s)", ErrUnsupportedPlatform, runtime.GOOS)
}
