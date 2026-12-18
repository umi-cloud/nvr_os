package dhcpserver

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
)

const (
	opBootRequest byte = 1
	opBootReply   byte = 2

	htypeEthernet byte = 1
	hlenEthernet  byte = 6

	flagBroadcast uint16 = 0x8000

	// RFC 2131 DHCPv4 消息类型（Option 53）
	MsgDiscover byte = 1
	MsgOffer    byte = 2
	MsgRequest  byte = 3
	MsgDecline  byte = 4
	MsgAck      byte = 5
	MsgNak      byte = 6
	MsgRelease  byte = 7
	MsgInform   byte = 8

	// 标准 DHCP 选项码
	optPad         byte = 0
	optSubnetMask  byte = 1
	optRouter      byte = 3
	optHostName    byte = 12
	optRequestedIP byte = 50
	optLeaseTime   byte = 51
	optMessageType byte = 53
	optServerID    byte = 54
	optRenewalTime byte = 58
	optRebindTime  byte = 59
	optClientID    byte = 61
	optEnd         byte = 255
)

var dhcpMagicCookie = [4]byte{99, 130, 83, 99}

// Packet 表示解析后的 DHCPv4 报文。
type Packet struct {
	Op      byte
	HType   byte
	HLen    byte
	Hops    byte
	XID     uint32
	Secs    uint16
	Flags   uint16
	CIAddr  net.IP
	YIAddr  net.IP
	SIAddr  net.IP
	GIAddr  net.IP
	CHAddr  net.HardwareAddr
	Options map[byte][]byte
}

// ParsePacket 解析原始 UDP 载荷为 DHCPv4 报文。
func ParsePacket(raw []byte) (*Packet, error) {
	if len(raw) < 240 {
		return nil, fmt.Errorf("DHCP 报文过短（%d 字节）", len(raw))
	}
	if !bytes.Equal(raw[236:240], dhcpMagicCookie[:]) {
		return nil, errors.New("DHCP magic cookie 无效")
	}
	hlen := raw[2]
	if hlen > 16 {
		hlen = 16
	}
	p := &Packet{
		Op:      raw[0],
		HType:   raw[1],
		HLen:    hlen,
		Hops:    raw[3],
		XID:     binary.BigEndian.Uint32(raw[4:8]),
		Secs:    binary.BigEndian.Uint16(raw[8:10]),
		Flags:   binary.BigEndian.Uint16(raw[10:12]),
		CIAddr:  net.IP(append([]byte(nil), raw[12:16]...)),
		YIAddr:  net.IP(append([]byte(nil), raw[16:20]...)),
		SIAddr:  net.IP(append([]byte(nil), raw[20:24]...)),
		GIAddr:  net.IP(append([]byte(nil), raw[24:28]...)),
		CHAddr:  net.HardwareAddr(append([]byte(nil), raw[28:28+int(hlen)]...)),
		Options: make(map[byte][]byte),
	}

	i := 240
	for i < len(raw) {
		code := raw[i]
		i++
		if code == optPad {
			continue
		}
		if code == optEnd {
			break
		}
		if i >= len(raw) {
			break
		}
		optLen := int(raw[i])
		i++
		if i+optLen > len(raw) {
			break
		}
		val := make([]byte, optLen)
		copy(val, raw[i:i+optLen])
		p.Options[code] = val
		i += optLen
	}
	return p, nil
}

func (p *Packet) MessageType() byte {
	if v, ok := p.Options[optMessageType]; ok && len(v) == 1 {
		return v[0]
	}
	return 0
}

func (p *Packet) RequestedIP() net.IP {
	if v, ok := p.Options[optRequestedIP]; ok && len(v) == 4 {
		return net.IP(append([]byte(nil), v...))
	}
	return nil
}

func (p *Packet) ServerID() net.IP {
	if v, ok := p.Options[optServerID]; ok && len(v) == 4 {
		return net.IP(append([]byte(nil), v...))
	}
	return nil
}

func (p *Packet) ClientIDBytes() []byte {
	if v, ok := p.Options[optClientID]; ok && len(v) > 0 {
		return v
	}
	return nil
}

func (p *Packet) Hostname() string {
	if v, ok := p.Options[optHostName]; ok && len(v) > 0 {
		return string(bytes.TrimRight(v, "\x00"))
	}
	return ""
}

type dhcpOption struct {
	code byte
	val  []byte
}

// MarshalReply 构造标准 RFC 2131 DHCPv4 回复报文（保证最小 300 字节 BOOTP 长度）。
func MarshalReply(req *Packet, msgType byte, yiaddr, serverIP net.IP, mask net.IPMask, leaseSec uint32, includeLease bool) []byte {
	buf := make([]byte, 240, 320)
	buf[0] = opBootReply
	buf[1] = req.HType
	if buf[1] == 0 {
		buf[1] = htypeEthernet
	}
	buf[2] = req.HLen
	if buf[2] == 0 {
		buf[2] = hlenEthernet
	}
	buf[3] = 0
	binary.BigEndian.PutUint32(buf[4:8], req.XID)
	binary.BigEndian.PutUint16(buf[8:10], 0)
	binary.BigEndian.PutUint16(buf[10:12], req.Flags)
	if msgType == MsgInform && req.CIAddr != nil && !req.CIAddr.IsUnspecified() {
		copy(buf[12:16], req.CIAddr.To4())
	}
	if yiaddr != nil && !yiaddr.IsUnspecified() && msgType != MsgNak {
		copy(buf[16:20], yiaddr.To4())
	}
	if serverIP != nil && msgType != MsgNak {
		copy(buf[20:24], serverIP.To4())
	}
	if req.GIAddr != nil {
		copy(buf[24:28], req.GIAddr.To4())
	}
	copy(buf[28:44], req.CHAddr)
	copy(buf[236:240], dhcpMagicCookie[:])

	opts := []dhcpOption{
		{code: optMessageType, val: []byte{msgType}},
		{code: optServerID, val: serverIP.To4()},
	}
	if msgType != MsgNak {
		if includeLease {
			tLease := make([]byte, 4)
			binary.BigEndian.PutUint32(tLease, leaseSec)
			t1 := make([]byte, 4)
			binary.BigEndian.PutUint32(t1, leaseSec/2)
			t2 := make([]byte, 4)
			binary.BigEndian.PutUint32(t2, leaseSec*7/8)
			opts = append(opts,
				dhcpOption{code: optLeaseTime, val: tLease},
				dhcpOption{code: optRenewalTime, val: t1},
				dhcpOption{code: optRebindTime, val: t2},
			)
		}
		// 下发 Subnet Mask 与 Router（板端 eth/usbeth 产测 ping <gateway> 必用），故意不下发 Option 6 DNS
		opts = append(opts,
			dhcpOption{code: optSubnetMask, val: []byte(mask[:4])},
			dhcpOption{code: optRouter, val: serverIP.To4()},
		)
	}

	for _, o := range opts {
		if len(o.val) == 0 || len(o.val) > 255 {
			continue
		}
		buf = append(buf, o.code, byte(len(o.val)))
		buf = append(buf, o.val...)
	}
	buf = append(buf, optEnd)
	if len(buf) < 300 {
		buf = append(buf, make([]byte, 300-len(buf))...)
	}
	return buf
}

// replyDestination 按 RFC 2131 §4.1 决定回复目标 IP（单播或 255.255.255.255 广播）。
func replyDestination(req *Packet, msgType byte) net.IP {
	if msgType == MsgNak {
		return net.IPv4bcast
	}
	if req.Flags&flagBroadcast != 0 {
		return net.IPv4bcast
	}
	if req.CIAddr != nil && !req.CIAddr.IsUnspecified() {
		return req.CIAddr.To4()
	}
	return net.IPv4bcast
}
