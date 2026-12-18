package dhcpserver

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	DefaultServerIP   = "192.168.10.1"
	DefaultSubnetMask = "255.255.255.0"
	DefaultPoolStart  = "192.168.10.100"
	DefaultPoolEnd    = "192.168.10.200"
	DefaultLeaseSec   = 3600
)

// NICInfo 描述本机单个非回环网卡状态。
type NICInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Index       uint32   `json:"index"`
	MAC         string   `json:"mac"`
	Up          bool     `json:"up"`
	IPv4s       []string `json:"ipv4s"`
	DHCPEnabled bool     `json:"dhcp_enabled"`
	HasGateway  bool     `json:"has_gateway"`
	Gateways    []string `json:"gateways"`
}

// HasIPv4 判断网卡当前是否已配置指定 IPv4 地址（忽略掩码位数后缀）。
func (n NICInfo) HasIPv4(target string) bool {
	want := strings.TrimSpace(target)
	for _, entry := range n.IPv4s {
		ip := entry
		if idx := strings.IndexByte(entry, '/'); idx >= 0 {
			ip = entry[:idx]
		}
		if ip == want {
			return true
		}
	}
	return false
}

// Options 为内置 DHCPv4 服务运行参数。
type Options struct {
	Interface         string `json:"interface"`
	ServerIP          string `json:"server_ip"`
	SubnetMask        string `json:"subnet_mask"`
	PoolStart         string `json:"pool_start"`
	PoolEnd           string `json:"pool_end"`
	LeaseSec          int    `json:"lease_sec"`
	ForceAllowGateway bool   `json:"force_allow_gateway,omitempty"`
}

// LeaseInfo 为对外展示的单条 DHCP 租约。
type LeaseInfo struct {
	IP           string    `json:"ip"`
	MAC          string    `json:"mac"`
	ClientID     string    `json:"client_id,omitempty"`
	Hostname     string    `json:"hostname,omitempty"`
	ExpiresAt    time.Time `json:"expires_at"`
	RemainingSec int64     `json:"remaining_sec"`
}

// Status 为内置 DHCPv4 服务的实时状态快照。
type Status struct {
	Running    bool        `json:"running"`
	Interface  string      `json:"interface"`
	IfIndex    uint32      `json:"if_index,omitempty"`
	ServerIP   string      `json:"server_ip"`
	SubnetMask string      `json:"subnet_mask"`
	SubnetCIDR string      `json:"subnet_cidr,omitempty"`
	PoolStart  string      `json:"pool_start"`
	PoolEnd    string      `json:"pool_end"`
	LeaseSec   int         `json:"lease_sec"`
	HasGateway bool        `json:"has_gateway,omitempty"`
	Gateways   []string    `json:"gateways,omitempty"`
	LeaseCount int         `json:"lease_count"`
	Leases     []LeaseInfo `json:"leases"`
	LastError  string      `json:"last_error,omitempty"`
	StartedAt  string      `json:"started_at,omitempty"`
	IsAdmin    bool        `json:"is_admin"`
	Platform   string      `json:"platform"`
}

// SetupResult 为一键配置网卡与防火墙的执行结果。
type SetupResult struct {
	OK    bool     `json:"ok"`
	Error string   `json:"error,omitempty"`
	Steps []string `json:"steps,omitempty"`
}

// GatewayBlockedError 表示所选网卡存在上游默认网关且未显式强制放行（应返回 HTTP 409）。
type GatewayBlockedError struct {
	Interface string
	Gateways  []string
}

func (e *GatewayBlockedError) Error() string {
	return fmt.Sprintf("网卡 %q 存在默认网关（%s），可能连接公司网/外网；为防止向公司网下发 DHCP，已拒绝启动。如确认继续请二次确认强制放行。", e.Interface, strings.Join(e.Gateways, ", "))
}

// ErrPortConflict 表示 UDP 67 端口被其他服务占用（常见于 Windows ICS / SharedAccess）。
var ErrPortConflict = errors.New("UDP 67 端口被占用")

// ParsedOptions 为校验后的强类型参数。
type ParsedOptions struct {
	Interface  string
	ServerIP   net.IP
	SubnetMask net.IPMask
	SubnetNet  *net.IPNet
	PoolStart  net.IP
	PoolEnd    net.IP
	LeaseDur   time.Duration
}

// ValidateOptions 校验 DHCP 地址池、网关 IP 与子网掩码合法性。
func ValidateOptions(opts Options) (ParsedOptions, error) {
	if strings.TrimSpace(opts.ServerIP) == "" {
		opts.ServerIP = DefaultServerIP
	}
	if strings.TrimSpace(opts.SubnetMask) == "" {
		opts.SubnetMask = DefaultSubnetMask
	}
	if strings.TrimSpace(opts.PoolStart) == "" {
		opts.PoolStart = DefaultPoolStart
	}
	if strings.TrimSpace(opts.PoolEnd) == "" {
		opts.PoolEnd = DefaultPoolEnd
	}
	if opts.LeaseSec <= 0 {
		opts.LeaseSec = DefaultLeaseSec
	}

	serverIP := net.ParseIP(strings.TrimSpace(opts.ServerIP)).To4()
	if serverIP == nil || serverIP.IsLoopback() || serverIP.IsUnspecified() {
		return ParsedOptions{}, fmt.Errorf("无效 server_ip %q（必须为非回环 IPv4）", opts.ServerIP)
	}
	maskIP := net.ParseIP(strings.TrimSpace(opts.SubnetMask)).To4()
	if maskIP == nil {
		return ParsedOptions{}, fmt.Errorf("无效 subnet_mask %q", opts.SubnetMask)
	}
	mask := net.IPMask(maskIP)
	ones, bits := mask.Size()
	if bits != 32 || ones < 16 || ones > 30 {
		return ParsedOptions{}, fmt.Errorf("无效 subnet_mask %q（需为连续掩码且在 /16~/30 之间）", opts.SubnetMask)
	}
	ipNet := &net.IPNet{IP: serverIP.Mask(mask), Mask: mask}

	poolStart := net.ParseIP(strings.TrimSpace(opts.PoolStart)).To4()
	if poolStart == nil {
		return ParsedOptions{}, fmt.Errorf("无效 pool_start %q", opts.PoolStart)
	}
	poolEnd := net.ParseIP(strings.TrimSpace(opts.PoolEnd)).To4()
	if poolEnd == nil {
		return ParsedOptions{}, fmt.Errorf("无效 pool_end %q", opts.PoolEnd)
	}
	if !ipNet.Contains(poolStart) || !ipNet.Contains(poolEnd) {
		return ParsedOptions{}, fmt.Errorf("地址池 %s–%s 必须与 server_ip %s 处于同一子网 %s", poolStart, poolEnd, serverIP, ipNet.String())
	}
	startU := ipToUint32(poolStart)
	endU := ipToUint32(poolEnd)
	srvU := ipToUint32(serverIP)
	netU := ipToUint32(ipNet.IP)
	bcastU := netU | ^binary.BigEndian.Uint32(mask)

	if startU > endU {
		return ParsedOptions{}, fmt.Errorf("pool_start (%s) 不能大于 pool_end (%s)", poolStart, poolEnd)
	}
	if startU <= netU || endU >= bcastU {
		return ParsedOptions{}, fmt.Errorf("地址池不能包含网络地址或广播地址（%s–%s）", poolStart, poolEnd)
	}
	if srvU >= startU && srvU <= endU {
		return ParsedOptions{}, fmt.Errorf("server_ip (%s) 不能落在地址池 %s–%s 范围内", serverIP, poolStart, poolEnd)
	}
	if srvU == netU || srvU == bcastU {
		return ParsedOptions{}, fmt.Errorf("server_ip (%s) 不能为网络地址或广播地址", serverIP)
	}
	if opts.LeaseSec < 60 || opts.LeaseSec > 86400*7 {
		return ParsedOptions{}, fmt.Errorf("lease_sec 需在 60–604800 秒之间，当前为 %d", opts.LeaseSec)
	}

	return ParsedOptions{
		Interface:  strings.TrimSpace(opts.Interface),
		ServerIP:   append(net.IP(nil), serverIP...),
		SubnetMask: mask,
		SubnetNet:  ipNet,
		PoolStart:  append(net.IP(nil), poolStart...),
		PoolEnd:    append(net.IP(nil), poolEnd...),
		LeaseDur:   time.Duration(opts.LeaseSec) * time.Second,
	}, nil
}

func ipToUint32(ip net.IP) uint32 {
	ip4 := ip.To4()
	if ip4 == nil {
		return 0
	}
	return binary.BigEndian.Uint32(ip4)
}

func uint32ToIP(v uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}
