//go:build windows

package dhcpserver

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modIPHlpAPI              = syscall.NewLazyDLL("iphlpapi.dll")
	procGetAdaptersAddresses = modIPHlpAPI.NewProc("GetAdaptersAddresses")
)

const (
	gaaFlagIncludePrefix   = 0x0010
	gaaFlagIncludeGateways = 0x0080

	ipAdapterDHCPEnabled = 0x0004
	ifTypeLoopback       = 24
	ifOperStatusUp       = 1
	errBufferOverflow    = 111
)

type socketAddress struct {
	Sockaddr       *syscall.RawSockaddrAny
	SockaddrLength int32
}

type ipAdapterUnicastAddressLH struct {
	Length             uint32
	Flags              uint32
	Next               *ipAdapterUnicastAddressLH
	Address            socketAddress
	PrefixOrigin       int32
	SuffixOrigin       int32
	DadState           int32
	ValidLifetime      uint32
	PreferredLifetime  uint32
	LeaseLifetime      uint32
	OnLinkPrefixLength uint8
}

type ipAdapterGatewayAddressLH struct {
	Length   uint32
	Reserved uint32
	Next     *ipAdapterGatewayAddressLH
	Address  socketAddress
}

// ipAdapterAddressesLH 对应 Windows Vista+ 64-bit IP_ADAPTER_ADDRESSES_LH（截至 FirstGatewayAddress）。
type ipAdapterAddressesLH struct {
	Length                uint32
	IfIndex               uint32
	Next                  *ipAdapterAddressesLH
	AdapterName           *byte
	FirstUnicastAddress   *ipAdapterUnicastAddressLH
	FirstAnycastAddress   uintptr
	FirstMulticastAddress uintptr
	FirstDnsServerAddress uintptr
	DnsSuffix             *uint16
	Description           *uint16
	FriendlyName          *uint16
	PhysicalAddress       [8]byte
	PhysicalAddressLength uint32
	Flags                 uint32
	Mtu                   uint32
	IfType                uint32
	OperStatus            uint32
	Ipv6IfIndex           uint32
	ZoneIndices           [16]uint32
	FirstPrefix           uintptr
	TransmitLinkSpeed     uint64
	ReceiveLinkSpeed      uint64
	FirstWinsServerAddr   uintptr
	FirstGatewayAddress   *ipAdapterGatewayAddressLH
}

// ListNICs 通过 Windows iphlpapi.dll GetAdaptersAddresses 枚举本机非回环 IPv4 网卡。
func ListNICs() ([]NICInfo, error) {
	flags := uint32(gaaFlagIncludePrefix | gaaFlagIncludeGateways)
	size := uint32(32 * 1024)
	var buf []byte
	var lastErr uintptr

	for i := 0; i < 4; i++ {
		if size == 0 {
			return nil, nil
		}
		buf = make([]byte, size)
		r1, _, _ := procGetAdaptersAddresses.Call(
			uintptr(syscall.AF_INET),
			uintptr(flags),
			0,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&size)),
		)
		lastErr = r1
		if r1 == 0 {
			break
		}
		if r1 == errBufferOverflow {
			continue
		}
		return nil, fmt.Errorf("GetAdaptersAddresses 失败: error %d", r1)
	}
	if lastErr != 0 {
		return nil, fmt.Errorf("GetAdaptersAddresses 缓冲区重试耗尽: error %d", lastErr)
	}
	if size == 0 || len(buf) == 0 {
		return nil, nil
	}

	var out []NICInfo
	for cur := (*ipAdapterAddressesLH)(unsafe.Pointer(&buf[0])); cur != nil; cur = cur.Next {
		if cur.IfType == ifTypeLoopback {
			continue
		}
		name := utf16PtrToString(cur.FriendlyName)
		if name == "" {
			continue
		}
		desc := utf16PtrToString(cur.Description)
		var mac string
		if cur.PhysicalAddressLength > 0 && cur.PhysicalAddressLength <= 8 {
			mac = net.HardwareAddr(cur.PhysicalAddress[:cur.PhysicalAddressLength]).String()
		}

		var ipv4s []string
		for ua := cur.FirstUnicastAddress; ua != nil; ua = ua.Next {
			if ip := rawSockaddrIPv4(ua.Address.Sockaddr); ip != nil && !ip.IsLoopback() {
				if ua.OnLinkPrefixLength > 0 && ua.OnLinkPrefixLength <= 32 {
					ipv4s = append(ipv4s, fmt.Sprintf("%s/%d", ip.String(), ua.OnLinkPrefixLength))
				} else {
					ipv4s = append(ipv4s, ip.String())
				}
			}
		}

		var gateways []string
		for gw := cur.FirstGatewayAddress; gw != nil; gw = gw.Next {
			if ip := rawSockaddrIPv4(gw.Address.Sockaddr); ip != nil && !ip.IsUnspecified() {
				gateways = append(gateways, ip.String())
			}
		}

		out = append(out, NICInfo{
			Name:        name,
			Description: desc,
			Index:       cur.IfIndex,
			MAC:         strings.ToLower(mac),
			Up:          cur.OperStatus == ifOperStatusUp,
			IPv4s:       ipv4s,
			DHCPEnabled: cur.Flags&ipAdapterDHCPEnabled != 0,
			HasGateway:  len(gateways) > 0,
			Gateways:    gateways,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].HasGateway != out[j].HasGateway {
			return !out[i].HasGateway // 无网关的直通网卡排在前面，减少误选公司网风险
		}
		if out[i].Up != out[j].Up {
			return out[i].Up
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func rawSockaddrIPv4(sa *syscall.RawSockaddrAny) net.IP {
	if sa == nil || sa.Addr.Family != syscall.AF_INET {
		return nil
	}
	in := (*syscall.RawSockaddrInet4)(unsafe.Pointer(sa))
	return net.IPv4(in.Addr[0], in.Addr[1], in.Addr[2], in.Addr[3]).To4()
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	s := unsafe.Slice(p, 512)
	for i, v := range s {
		if v == 0 {
			return syscall.UTF16ToString(s[:i])
		}
	}
	return syscall.UTF16ToString(s)
}
