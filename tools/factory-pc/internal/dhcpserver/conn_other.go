//go:build !windows

package dhcpserver

import (
	"context"
	"fmt"
	"net"
	"time"
)

type otherDHCPConn struct {
	pc      *net.UDPConn
	ifIndex uint32
}

func openPlatformConn(ifIndex uint32, _ net.IP, _ net.IPMask) (PacketConn, error) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 67})
	if err != nil {
		return nil, fmt.Errorf("绑定 UDP 0.0.0.0:67 失败: %w", err)
	}
	return &otherDHCPConn{pc: pc, ifIndex: ifIndex}, nil
}

func (c *otherDHCPConn) Recv(ctx context.Context) ([]byte, uint32, net.IP, error) {
	buf := make([]byte, 1500)
	for {
		if ctx.Err() != nil {
			return nil, 0, nil, ctx.Err()
		}
		_ = c.pc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, addr, err := c.pc.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return nil, 0, nil, err
		}
		out := make([]byte, n)
		copy(out, buf[:n])
		return out, c.ifIndex, addr.IP.To4(), nil
	}
}

func (c *otherDHCPConn) Send(pkt []byte, dstIP net.IP, dstPort int) error {
	_, err := c.pc.WriteToUDP(pkt, &net.UDPAddr{IP: dstIP, Port: dstPort})
	return err
}

func (c *otherDHCPConn) Close() error {
	return c.pc.Close()
}
