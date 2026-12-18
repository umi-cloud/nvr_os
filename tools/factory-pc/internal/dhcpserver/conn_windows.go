//go:build windows

package dhcpserver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"syscall"
	"unsafe"
)

var (
	modWS2_32    = syscall.NewLazyDLL("ws2_32.dll")
	procWSAIoctl = modWS2_32.NewProc("WSAIoctl")
)

const (
	winIPProtoIP     = 0
	winIP_PKTINFO    = 19 // ws2ipdef.h IP_PKTINFO
	winIP_UNICAST_IF = 31 // ws2ipdef.h IP_UNICAST_IF（要求网络字节序 htonl(ifIndex)）

	winSOL_SOCKET   = 0xffff
	winSO_BROADCAST = 0x0020
	winSO_RCVTIMEO  = 0x1006

	wsaEAddrInUse = syscall.Errno(10048)
	wsaETimedOut  = syscall.Errno(10060)
	wsaEIntr      = syscall.Errno(10004)
	wsaENotSock   = syscall.Errno(10038)
	wsaEConnReset = syscall.Errno(10054)

	sioGetExtensionFunctionPointer = 0xC8000006
)

// wsaGUID 与 Windows GUID 布局一致（16 字节）。
type wsaGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	wsaidWSARecvMsg = wsaGUID{0xf689d7c8, 0x6f1f, 0x436b, [8]byte{0x8a, 0x53, 0xe5, 0x4f, 0xe3, 0x51, 0xc3, 0x22}}
	wsaidWSASendMsg = wsaGUID{0xa441e712, 0x754f, 0x43ca, [8]byte{0x84, 0xa7, 0x0d, 0xee, 0x44, 0xcf, 0x60, 0x6d}}
)

// wsaBuf 对应 Windows WSABUF（amd64 下 16 字节：Len@0, Buf@8）。
type wsaBuf struct {
	Len uint32
	_   uint32
	Buf *byte
}

// wsaMsg 对应 Windows WSAMSG（amd64 下 56 字节）。
type wsaMsg struct {
	Name        uintptr
	NameLen     int32
	_           uint32
	Buffers     *wsaBuf
	BufferCount uint32
	_           uint32
	Control     wsaBuf
	Flags       uint32
	_           uint32
}

// wsaCMsgHdr 对应 Windows WSACMSGHDR（amd64 下 16 字节：Len 为 SIZE_T=uintptr）。
type wsaCMsgHdr struct {
	Len   uintptr
	Level int32
	Type  int32
}

// winInPktInfo 对应 Windows ws2ipdef.h IN_PKTINFO（8 字节：ipi_addr@0, ipi_ifindex@4）。
type winInPktInfo struct {
	Addr    [4]byte
	IfIndex uint32
}

func wsaCMsgAlign(n uintptr) uintptr {
	const align = unsafe.Sizeof(uintptr(0))
	return (n + align - 1) &^ (align - 1)
}

func wsaCMsgLen(dataLen uintptr) uintptr {
	return unsafe.Sizeof(wsaCMsgHdr{}) + dataLen
}

func wsaCMsgSpace(dataLen uintptr) uintptr {
	return unsafe.Sizeof(wsaCMsgHdr{}) + wsaCMsgAlign(dataLen)
}

type winDHCPConn struct {
	fd              syscall.Handle
	ifIndex         uint32
	serverIP        [4]byte
	subnetBroadcast [4]byte
	fnRecvMsg       uintptr
	fnSendMsg       uintptr
	closeOnce       sync.Once
	closed          bool
	mu              sync.Mutex
}

func openPlatformConn(ifIndex uint32, serverIP net.IP, subnetMask net.IPMask) (PacketConn, error) {
	ip4 := serverIP.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("无效 IPv4 server_ip: %v", serverIP)
	}
	var bcast [4]byte
	if len(subnetMask) == 4 {
		for i := 0; i < 4; i++ {
			bcast[i] = ip4[i] | ^subnetMask[i]
		}
	} else {
		bcast = [4]byte{255, 255, 255, 255}
	}
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	if err != nil {
		return nil, fmt.Errorf("创建 UDP socket 失败: %w", err)
	}
	cleanup := func() { _ = syscall.Closesocket(fd) }

	// 严禁设置 SO_REUSEADDR：若 Windows ICS（SharedAccess）或其他 DHCP 占用了 UDP:67，立刻报错提示冲突
	if err := syscall.SetsockoptInt(fd, winSOL_SOCKET, winSO_BROADCAST, 1); err != nil {
		cleanup()
		return nil, fmt.Errorf("设置 SO_BROADCAST 失败: %w", err)
	}
	if err := syscall.SetsockoptInt(fd, winIPProtoIP, winIP_PKTINFO, 1); err != nil {
		cleanup()
		return nil, fmt.Errorf("设置 IP_PKTINFO 失败: %w", err)
	}
	// Windows IP_UNICAST_IF 要求网络字节序（big-endian）的 ifIndex
	var ifIdxBE [4]byte
	binary.BigEndian.PutUint32(ifIdxBE[:], ifIndex)
	if err := syscall.Setsockopt(fd, winIPProtoIP, winIP_UNICAST_IF, &ifIdxBE[0], 4); err != nil {
		cleanup()
		return nil, fmt.Errorf("绑定网卡索引 IP_UNICAST_IF(%d) 失败: %w", ifIndex, err)
	}
	// 500ms 接收超时，确保 Stop() 可迅速唤醒退出
	var rcvTimeout uint32 = 500
	if err := syscall.Setsockopt(fd, winSOL_SOCKET, winSO_RCVTIMEO, (*byte)(unsafe.Pointer(&rcvTimeout)), 4); err != nil {
		cleanup()
		return nil, fmt.Errorf("设置 SO_RCVTIMEO 失败: %w", err)
	}

	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 67}); err != nil {
		cleanup()
		if errors.Is(err, wsaEAddrInUse) {
			return nil, fmt.Errorf("%w：本机 UDP 67 端口已被占用（常见原因：Windows Internet 连接共享 ICS / SharedAccess 或其他 DHCP 服务正在运行），请先关闭冲突服务后重试", ErrPortConflict)
		}
		return nil, fmt.Errorf("绑定 UDP 0.0.0.0:67 失败: %w", err)
	}

	fnRecv, err := getWSAExtFunc(fd, &wsaidWSARecvMsg)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("获取 WSARecvMsg 指针失败: %w", err)
	}
	fnSend, err := getWSAExtFunc(fd, &wsaidWSASendMsg)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("获取 WSASendMsg 指针失败: %w", err)
	}

	c := &winDHCPConn{
		fd:              fd,
		ifIndex:         ifIndex,
		subnetBroadcast: bcast,
		fnRecvMsg:       fnRecv,
		fnSendMsg:       fnSend,
	}
	copy(c.serverIP[:], ip4)
	return c, nil
}

func getWSAExtFunc(fd syscall.Handle, guid *wsaGUID) (uintptr, error) {
	var fnPtr uintptr
	var returned uint32
	r1, _, e1 := procWSAIoctl.Call(
		uintptr(fd),
		uintptr(sioGetExtensionFunctionPointer),
		uintptr(unsafe.Pointer(guid)),
		unsafe.Sizeof(*guid),
		uintptr(unsafe.Pointer(&fnPtr)),
		unsafe.Sizeof(fnPtr),
		uintptr(unsafe.Pointer(&returned)),
		0,
		0,
	)
	if r1 != 0 || fnPtr == 0 {
		if e1 != nil && e1 != syscall.Errno(0) {
			return 0, e1
		}
		return 0, fmt.Errorf("WSAIoctl returned %d", r1)
	}
	return fnPtr, nil
}

func (c *winDHCPConn) Recv(ctx context.Context) ([]byte, uint32, net.IP, error) {
	dataBuf := make([]byte, 1500)
	ctrlBuf := make([]byte, 256)
	var srcAddr syscall.RawSockaddrInet4

	for {
		if ctx.Err() != nil {
			return nil, 0, nil, ctx.Err()
		}
		iob := wsaBuf{Len: uint32(len(dataBuf)), Buf: &dataBuf[0]}
		msg := wsaMsg{
			Name:        uintptr(unsafe.Pointer(&srcAddr)),
			NameLen:     int32(unsafe.Sizeof(srcAddr)),
			Buffers:     &iob,
			BufferCount: 1,
			Control:     wsaBuf{Len: uint32(len(ctrlBuf)), Buf: &ctrlBuf[0]},
		}
		var nRecv uint32
		r1, _, e1 := syscall.SyscallN(
			c.fnRecvMsg,
			uintptr(c.fd),
			uintptr(unsafe.Pointer(&msg)),
			uintptr(unsafe.Pointer(&nRecv)),
			0,
			0,
		)
		if r1 != 0 {
			if errors.Is(e1, wsaETimedOut) || errors.Is(e1, wsaEConnReset) {
				continue
			}
			if errors.Is(e1, wsaEIntr) || errors.Is(e1, wsaENotSock) {
				return nil, 0, nil, net.ErrClosed
			}
			c.mu.Lock()
			closed := c.closed
			c.mu.Unlock()
			if closed {
				return nil, 0, nil, net.ErrClosed
			}
			return nil, 0, nil, e1
		}

		recvIfIndex := parseWinPktInfoIfIndex(ctrlBuf[:msg.Control.Len])
		srcIP := net.IPv4(srcAddr.Addr[0], srcAddr.Addr[1], srcAddr.Addr[2], srcAddr.Addr[3]).To4()
		out := make([]byte, nRecv)
		copy(out, dataBuf[:nRecv])
		return out, recvIfIndex, srcIP, nil
	}
}

func parseWinPktInfoIfIndex(ctrl []byte) uint32 {
	hdrSize := unsafe.Sizeof(wsaCMsgHdr{})
	infoSize := unsafe.Sizeof(winInPktInfo{})
	var off uintptr
	for off+hdrSize <= uintptr(len(ctrl)) {
		hdr := (*wsaCMsgHdr)(unsafe.Pointer(&ctrl[off]))
		if hdr.Len < hdrSize || off+hdr.Len > uintptr(len(ctrl)) {
			break
		}
		if hdr.Level == winIPProtoIP && hdr.Type == winIP_PKTINFO && hdr.Len >= hdrSize+infoSize {
			info := (*winInPktInfo)(unsafe.Pointer(&ctrl[off+hdrSize]))
			return info.IfIndex
		}
		step := wsaCMsgAlign(hdr.Len)
		if step == 0 {
			break
		}
		off += step
	}
	return 0
}

func (c *winDHCPConn) Send(pkt []byte, dstIP net.IP, dstPort int) error {
	ip4 := dstIP.To4()
	if ip4 == nil {
		return fmt.Errorf("无效目标 IPv4: %v", dstIP)
	}
	var sendAddr [4]byte
	if ip4.Equal(net.IPv4bcast) {
		// 多网卡 Windows 上向 255.255.255.255 发包易触发 WSAEINVAL 或按默认 metric 走外网口，
		// 改走定向子网广播（如 192.168.10.255:68），严格命中直通网卡直连路由且 L2 仍为 ff:ff:ff:ff:ff:ff
		sendAddr = c.subnetBroadcast
	} else {
		copy(sendAddr[:], ip4)
	}

	var dst syscall.RawSockaddrInet4
	dst.Family = syscall.AF_INET
	dst.Port = htons(uint16(dstPort))
	dst.Addr = sendAddr

	ctrlLen := wsaCMsgSpace(unsafe.Sizeof(winInPktInfo{}))
	ctrlBuf := make([]byte, ctrlLen)
	hdr := (*wsaCMsgHdr)(unsafe.Pointer(&ctrlBuf[0]))
	hdr.Len = wsaCMsgLen(unsafe.Sizeof(winInPktInfo{}))
	hdr.Level = winIPProtoIP
	hdr.Type = winIP_PKTINFO
	info := (*winInPktInfo)(unsafe.Pointer(&ctrlBuf[unsafe.Sizeof(wsaCMsgHdr{})]))
	info.Addr = c.serverIP
	info.IfIndex = c.ifIndex

	iob := wsaBuf{Len: uint32(len(pkt)), Buf: &pkt[0]}
	msg := wsaMsg{
		Name:        uintptr(unsafe.Pointer(&dst)),
		NameLen:     int32(unsafe.Sizeof(dst)),
		Buffers:     &iob,
		BufferCount: 1,
		Control:     wsaBuf{Len: uint32(len(ctrlBuf)), Buf: &ctrlBuf[0]},
	}
	var nSent uint32
	r1, _, e1 := syscall.SyscallN(
		c.fnSendMsg,
		uintptr(c.fd),
		uintptr(unsafe.Pointer(&msg)),
		0,
		uintptr(unsafe.Pointer(&nSent)),
		0,
		0,
	)
	if r1 != 0 {
		// WSASendMsg 带 IP_PKTINFO 失败时回退 syscall.Sendto 到定向子网广播/单播（已设 IP_UNICAST_IF 且路由严格命中直通网卡）
		sa := &syscall.SockaddrInet4{Port: dstPort, Addr: sendAddr}
		if err := syscall.Sendto(c.fd, pkt, 0, sa); err != nil {
			return fmt.Errorf("WSASendMsg 失败(%v) 且 Sendto(%d.%d.%d.%d:%d) 兜底失败: %w",
				e1, sendAddr[0], sendAddr[1], sendAddr[2], sendAddr[3], dstPort, err)
		}
	}
	return nil
}

func (c *winDHCPConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		err = syscall.Closesocket(c.fd)
	})
	return err
}

func htons(v uint16) uint16 {
	return (v<<8)&0xff00 | (v>>8)&0x00ff
}
