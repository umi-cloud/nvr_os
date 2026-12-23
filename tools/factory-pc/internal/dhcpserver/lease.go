package dhcpserver

import (
	"encoding/hex"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

type leaseEntry struct {
	ip        uint32
	mac       string
	clientID  string
	clientKey string
	hostname  string
	expiresAt time.Time
	updatedAt time.Time
	committed bool
}

// LeaseTable 管理线程安全的粘性 IPv4 租约池。
type LeaseTable struct {
	mu       sync.Mutex
	serverIP uint32
	startIP  uint32
	endIP    uint32
	leaseDur time.Duration
	now      func() time.Time

	byClient map[string]*leaseEntry // clientKey -> lease
	byIP     map[uint32]*leaseEntry // ip -> lease
	declined map[uint32]time.Time   // 被客户端 DECLINE 的冲突 IP，短暂回避
}

// NewLeaseTable 创建租约表。
func NewLeaseTable(opts ParsedOptions) *LeaseTable {
	return &LeaseTable{
		serverIP: ipToUint32(opts.ServerIP),
		startIP:  ipToUint32(opts.PoolStart),
		endIP:    ipToUint32(opts.PoolEnd),
		leaseDur: opts.LeaseDur,
		now:      time.Now,
		byClient: make(map[string]*leaseEntry),
		byIP:     make(map[uint32]*leaseEntry),
		declined: make(map[uint32]time.Time),
	}
}

func makeClientKey(mac net.HardwareAddr, clientID []byte) (clientKey, macStr, cidStr string) {
	macStr = strings.ToLower(mac.String())
	if len(clientID) > 0 {
		cidStr = hex.EncodeToString(clientID)
		return "cid:" + cidStr, macStr, cidStr
	}
	return "mac:" + macStr, macStr, ""
}

func (t *LeaseTable) inPool(ip uint32) bool {
	return ip >= t.startIP && ip <= t.endIP && ip != t.serverIP
}

func (t *LeaseTable) isAvailableLocked(ip uint32, clientKey string, now time.Time) bool {
	if !t.inPool(ip) {
		return false
	}
	if until, ok := t.declined[ip]; ok && now.Before(until) {
		return false
	}
	if cur, ok := t.byIP[ip]; ok {
		if cur.clientKey == clientKey {
			return true
		}
		if now.Before(cur.expiresAt) {
			return false
		}
	}
	return true
}

// Offer 为 DISCOVER 分配候选 IP（同客户端粘性复用，否则优先空闲 IP，最后回收过期 IP）。
func (t *LeaseTable) Offer(mac net.HardwareAddr, clientID []byte, requestedIP net.IP, hostname string) (net.IP, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	ck, macStr, cidStr := makeClientKey(mac, clientID)

	// 1. 已有粘性租约优先返回原 IP
	if existing, ok := t.byClient[ck]; ok && t.inPool(existing.ip) {
		if until, dec := t.declined[existing.ip]; !dec || !now.Before(until) {
			existing.mac = macStr
			if hostname != "" {
				existing.hostname = hostname
			}
			existing.updatedAt = now
			if !existing.committed || !now.Before(existing.expiresAt) {
				existing.expiresAt = now.Add(60 * time.Second)
			}
			return uint32ToIP(existing.ip), true
		}
	}

	// 2. 若客户端指定了池内可用 IP，尽量满足
	if req4 := requestedIP.To4(); req4 != nil {
		reqU := ipToUint32(req4)
		if t.isAvailableLocked(reqU, ck, now) {
			t.assignLocked(reqU, ck, macStr, cidStr, hostname, now, now.Add(60*time.Second), false)
			return uint32ToIP(reqU), true
		}
	}

	// 3. 先找从未分配过的空闲 IP
	for ip := t.startIP; ip <= t.endIP; ip++ {
		if ip == t.serverIP {
			continue
		}
		if until, ok := t.declined[ip]; ok && now.Before(until) {
			continue
		}
		if _, used := t.byIP[ip]; !used {
			t.assignLocked(ip, ck, macStr, cidStr, hostname, now, now.Add(60*time.Second), false)
			return uint32ToIP(ip), true
		}
	}

	// 4. 回收已过期租约
	for ip := t.startIP; ip <= t.endIP; ip++ {
		if t.isAvailableLocked(ip, ck, now) {
			t.assignLocked(ip, ck, macStr, cidStr, hostname, now, now.Add(60*time.Second), false)
			return uint32ToIP(ip), true
		}
	}

	// 5. 产线高频换板兜底：地址池全满时按最老 updatedAt（LRU）淘汰旧租约，
	// 避免刚发出的 60s 未提交 OFFER 因 expiresAt 更早而被并发新板抢占
	var oldestIP uint32
	var oldestUpdated time.Time
	hasOldest := false
	for ip := t.startIP; ip <= t.endIP; ip++ {
		if ip == t.serverIP {
			continue
		}
		if until, ok := t.declined[ip]; ok && now.Before(until) {
			continue
		}
		cur, ok := t.byIP[ip]
		if !ok {
			continue
		}
		if !hasOldest || cur.updatedAt.Before(oldestUpdated) {
			oldestIP = ip
			oldestUpdated = cur.updatedAt
			hasOldest = true
		}
	}
	if hasOldest {
		t.assignLocked(oldestIP, ck, macStr, cidStr, hostname, now, now.Add(60*time.Second), false)
		return uint32ToIP(oldestIP), true
	}
	return nil, false
}

// Clear 清空当前所有租约与冲突回避记录（供产线手动重置地址池）。
func (t *LeaseTable) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byClient = make(map[string]*leaseEntry)
	t.byIP = make(map[uint32]*leaseEntry)
	t.declined = make(map[uint32]time.Time)
}

// Request 处理 REQUEST，成功提交租约并返回分配 IP；若请求 IP 非法或被他人占用则返回 false（应回 NAK）。
func (t *LeaseTable) Request(mac net.HardwareAddr, clientID []byte, requestedIP net.IP, hostname string) (net.IP, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	ck, macStr, cidStr := makeClientKey(mac, clientID)

	req4 := requestedIP.To4()
	if req4 == nil || req4.IsUnspecified() {
		if existing, ok := t.byClient[ck]; ok && t.inPool(existing.ip) {
			req4 = uint32ToIP(existing.ip)
		} else {
			return nil, false
		}
	}
	reqU := ipToUint32(req4)
	if !t.isAvailableLocked(reqU, ck, now) {
		return nil, false
	}
	t.assignLocked(reqU, ck, macStr, cidStr, hostname, now, now.Add(t.leaseDur), true)
	return uint32ToIP(reqU), true
}

func (t *LeaseTable) assignLocked(ip uint32, ck, macStr, cidStr, hostname string, now, exp time.Time, committed bool) {
	if old, ok := t.byIP[ip]; ok && old.clientKey != ck {
		delete(t.byClient, old.clientKey)
	}
	if prev, ok := t.byClient[ck]; ok && prev.ip != ip {
		delete(t.byIP, prev.ip)
	}
	if hostname == "" {
		if prev, ok := t.byClient[ck]; ok {
			hostname = prev.hostname
		}
	}
	entry := &leaseEntry{
		ip:        ip,
		mac:       macStr,
		clientID:  cidStr,
		clientKey: ck,
		hostname:  hostname,
		expiresAt: exp,
		updatedAt: now,
		committed: committed,
	}
	t.byClient[ck] = entry
	t.byIP[ip] = entry
}

// Release 释放客户端主动归还的租约。
func (t *LeaseTable) Release(mac net.HardwareAddr, clientID []byte, ciaddr net.IP) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ck, _, _ := makeClientKey(mac, clientID)
	if cur, ok := t.byClient[ck]; ok {
		if ci4 := ciaddr.To4(); ci4 == nil || ci4.IsUnspecified() || ipToUint32(ci4) == cur.ip {
			delete(t.byIP, cur.ip)
			delete(t.byClient, ck)
		}
	}
}

// Decline 标记客户端报告冲突的 IP（10 分钟内不再次分配）。
func (t *LeaseTable) Decline(mac net.HardwareAddr, clientID []byte, declinedIP net.IP) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if ip4 := declinedIP.To4(); ip4 != nil && !ip4.IsUnspecified() {
		ipU := ipToUint32(ip4)
		t.declined[ipU] = now.Add(10 * time.Minute)
		if cur, ok := t.byIP[ipU]; ok {
			delete(t.byClient, cur.clientKey)
			delete(t.byIP, ipU)
		}
	}
}

// Leases 返回当前未过期的已提交租约列表（按 IP 升序）。
func (t *LeaseTable) Leases() []LeaseInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	out := make([]LeaseInfo, 0, len(t.byIP))
	for _, e := range t.byIP {
		if !e.committed || !now.Before(e.expiresAt) {
			continue
		}
		rem := int64(e.expiresAt.Sub(now).Seconds())
		if rem < 0 {
			rem = 0
		}
		out = append(out, LeaseInfo{
			IP:           uint32ToIP(e.ip).String(),
			MAC:          e.mac,
			ClientID:     e.clientID,
			Hostname:     e.hostname,
			ExpiresAt:    e.expiresAt.UTC(),
			RemainingSec: rem,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return ipToUint32(net.ParseIP(out[i].IP)) < ipToUint32(net.ParseIP(out[j].IP))
	})
	return out
}

// ActiveIPs 返回当前活跃租约 IP 列表（按 IP 升序），供主板秒级优先发现。
func (t *LeaseTable) ActiveIPs() []string {
	leases := t.Leases()
	ips := make([]string, 0, len(leases))
	for _, l := range leases {
		ips = append(ips, l.IP)
	}
	return ips
}
