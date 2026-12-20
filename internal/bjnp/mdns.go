package bjnp

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	mdnsServiceName = "_canon-bjnp1._tcp.local"
	mdnsPort        = 5353
	dnsTypeA        = 1
	dnsTypePTR      = 12
	dnsTypeSRV      = 33
	dnsClassIN      = 1
	dnsClassQU      = 0x8001
)

var (
	mdnsMulticastAddr  = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}
	mdnsDiscoverWindow = 1400 * time.Millisecond
	mdnsRetryOffsets   = []time.Duration{0, 400 * time.Millisecond}
	mdnsSettleWindow   = 300 * time.Millisecond
)

type mdnsTarget struct {
	local, multicast *net.UDPAddr
}

// DiscoverMDNS 通过 mDNS 查询 _canon-bjnp1._tcp.local，作为 BJNP 广播的辅助发现通道。
// 返回的候选地址仍需由调用方通过 BJNP Probe 验证精确型号与状态。
func DiscoverMDNS(ctx context.Context) ([]string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var targets []mdnsTarget
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok || network.IP.To4() == nil || len(network.Mask) != net.IPv4len {
				continue
			}
			ip := network.IP.To4()
			if ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
				continue
			}
			targets = append(targets, mdnsTarget{
				local:     &net.UDPAddr{IP: ip, Port: 0},
				multicast: mdnsMulticastAddr,
			})
		}
	}
	return discoverMDNSTargets(ctx, targets)
}

type mdnsResult struct {
	addresses []string
	err       error
}

func discoverMDNSTargets(ctx context.Context, targets []mdnsTarget) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	settleCtx, cancelSettle := context.WithCancel(ctx)
	defer cancelSettle()

	var settleOnce sync.Once
	var settleMu sync.Mutex
	var settleTimer *time.Timer
	onFound := func() {
		settleOnce.Do(func() {
			settleMu.Lock()
			if settleCtx.Err() == nil {
				settleTimer = time.AfterFunc(mdnsSettleWindow, cancelSettle)
			}
			settleMu.Unlock()
		})
	}
	defer func() {
		settleMu.Lock()
		if settleTimer != nil {
			settleTimer.Stop()
		}
		settleMu.Unlock()
	}()

	results := make(chan mdnsResult, len(targets))
	for _, target := range targets {
		go func(target mdnsTarget) {
			addrs, err := discoverMDNSOn(ctx, settleCtx, target, onFound)
			results <- mdnsResult{addresses: addrs, err: err}
		}(target)
	}
	seen := make(map[string]struct{})
	var failures []error
	succeeded := 0
	for range targets {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-results:
			if result.err != nil {
				failures = append(failures, result.err)
			} else {
				succeeded++
			}
			for _, addr := range result.addresses {
				seen[addr] = struct{}{}
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if succeeded == 0 && len(failures) != 0 {
		return nil, errors.Join(failures...)
	}
	out := make([]string, 0, len(seen))
	for addr := range seen {
		out = append(out, addr)
	}
	sort.Strings(out)
	return out, nil
}

func configureMulticastInterface(conn *net.UDPConn, ip net.IP) {
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsLoopback() || ip4.IsUnspecified() {
		return
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	var iface [4]byte
	copy(iface[:], ip4)
	_ = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, iface)
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
	})
}

func discoverMDNSOn(parentCtx, settleCtx context.Context, target mdnsTarget, onFound func()) ([]string, error) {
	conn, err := net.ListenUDP("udp4", target.local)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(settleCtx, func() { conn.Close() })
	defer stop()

	if target.multicast != nil && target.multicast.IP.IsMulticast() && target.local != nil {
		configureMulticastInterface(conn, target.local.IP)
	}

	query := encodeMDNSQuery(mdnsServiceName, dnsTypePTR, true)
	start := time.Now()
	deadline := start.Add(mdnsDiscoverWindow)
	if d, ok := parentCtx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	retryTimes := make([]time.Time, 0, len(mdnsRetryOffsets))
	for _, offset := range mdnsRetryOffsets {
		retryTimes = append(retryTimes, start.Add(offset))
	}
	if len(retryTimes) == 0 {
		retryTimes = []time.Time{start}
	}
	if _, err := conn.WriteToUDP(query, target.multicast); err != nil {
		return nil, err
	}
	nextRetry := 1

	var buf [4096]byte
	var found []string
	for {
		if err := parentCtx.Err(); err != nil {
			return found, err
		}
		if settleCtx.Err() != nil {
			return found, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			return found, nil
		}
		readDeadline := deadline
		if len(found) == 0 && nextRetry < len(retryTimes) {
			if !now.Before(retryTimes[nextRetry]) {
				_, _ = conn.WriteToUDP(query, target.multicast)
				nextRetry++
				continue
			}
			if retryTimes[nextRetry].Before(readDeadline) {
				readDeadline = retryTimes[nextRetry]
			}
		}
		if err := conn.SetReadDeadline(readDeadline); err != nil {
			if parentCtx.Err() != nil {
				return found, parentCtx.Err()
			}
			if settleCtx.Err() != nil {
				return found, nil
			}
			return found, err
		}
		n, source, err := conn.ReadFromUDP(buf[:])
		if err != nil {
			if parentCtx.Err() != nil {
				return found, parentCtx.Err()
			}
			if settleCtx.Err() != nil {
				return found, nil
			}
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				continue
			}
			return found, err
		}
		if addr, ok := parseMDNSResponse(buf[:n], source); ok {
			if len(found) == 0 {
				if settle := time.Now().Add(mdnsSettleWindow); settle.Before(deadline) {
					deadline = settle
				}
				if onFound != nil {
					onFound()
				}
			}
			found = append(found, addr)
		}
	}
}

// encodeMDNSQuery 构造标准 DNS/mDNS 查询报文。
func encodeMDNSQuery(name string, qtype uint16, unicastResponse bool) []byte {
	var pkt []byte
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[4:6], 1) // QDCOUNT = 1
	pkt = append(pkt, hdr...)
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		if label == "" || len(label) > 63 {
			continue
		}
		pkt = append(pkt, byte(len(label)))
		pkt = append(pkt, label...)
	}
	pkt = append(pkt, 0)
	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	qclass := uint16(dnsClassIN)
	if unicastResponse {
		qclass = dnsClassQU
	}
	binary.BigEndian.PutUint16(tail[2:4], qclass)
	return append(pkt, tail[:]...)
}

// decodeDNSName 带指针跳转上限地解码 DNS 域名，防止畸形报文死循环或越界。
func decodeDNSName(msg []byte, offset int) (string, int, error) {
	if offset < 0 || offset >= len(msg) {
		return "", 0, errors.New("dns name out of bounds")
	}
	var labels []string
	cur := offset
	next := -1
	jumped := 0
	for {
		if cur >= len(msg) {
			return "", 0, errors.New("dns name truncated")
		}
		length := int(msg[cur])
		if length == 0 {
			if next < 0 {
				next = cur + 1
			}
			break
		}
		switch length & 0xc0 {
		case 0xc0:
			if cur+1 >= len(msg) {
				return "", 0, errors.New("dns pointer truncated")
			}
			ptr := int(binary.BigEndian.Uint16(msg[cur:cur+2]) & 0x3fff)
			if ptr >= len(msg) {
				return "", 0, errors.New("dns pointer out of bounds")
			}
			if next < 0 {
				next = cur + 2
			}
			cur = ptr
			jumped++
			if jumped > 16 {
				return "", 0, errors.New("dns pointer loop")
			}
		case 0:
			cur++
			if cur+length > len(msg) {
				return "", 0, errors.New("dns label truncated")
			}
			labels = append(labels, string(msg[cur:cur+length]))
			cur += length
		default:
			return "", 0, errors.New("dns invalid label type")
		}
	}
	return strings.ToLower(strings.Join(labels, ".")), next, nil
}

// parseMDNSResponse 从合法的 _canon-bjnp1._tcp.local 响应中提取候选 BJNP 地址。
func parseMDNSResponse(packet []byte, source *net.UDPAddr) (string, bool) {
	if len(packet) < 12 {
		return "", false
	}
	flags := binary.BigEndian.Uint16(packet[2:4])
	if flags&0x8000 == 0 || flags&0x000f != 0 {
		return "", false
	}
	qdcount := int(binary.BigEndian.Uint16(packet[4:6]))
	ancount := int(binary.BigEndian.Uint16(packet[6:8]))
	nscount := int(binary.BigEndian.Uint16(packet[8:10]))
	arcount := int(binary.BigEndian.Uint16(packet[10:12]))
	if ancount+arcount == 0 {
		return "", false
	}

	off := 12
	for range qdcount {
		_, next, err := decodeDNSName(packet, off)
		if err != nil || next+4 > len(packet) {
			return "", false
		}
		off = next + 4
	}

	matchedService := false
	port := 8611
	srvTarget := ""
	aRecords := make(map[string]net.IP)

	totalRR := ancount + nscount + arcount
	for range totalRR {
		owner, next, err := decodeDNSName(packet, off)
		if err != nil || next+10 > len(packet) {
			return "", false
		}
		rtype := binary.BigEndian.Uint16(packet[next : next+2])
		rdlen := int(binary.BigEndian.Uint16(packet[next+8 : next+10]))
		rdata := next + 10
		if rdata+rdlen > len(packet) {
			return "", false
		}
		switch rtype {
		case dnsTypePTR:
			if owner == mdnsServiceName {
				if target, _, err := decodeDNSName(packet, rdata); err == nil && strings.HasSuffix(target, "."+mdnsServiceName) {
					matchedService = true
				}
			}
		case dnsTypeSRV:
			if strings.HasSuffix(owner, "."+mdnsServiceName) && rdlen >= 6 {
				matchedService = true
				if p := int(binary.BigEndian.Uint16(packet[rdata+4 : rdata+6])); p > 0 {
					port = p
				}
				if target, _, err := decodeDNSName(packet, rdata+6); err == nil {
					srvTarget = target
				}
			}
		case dnsTypeA:
			if rdlen == net.IPv4len {
				ip := net.IPv4(packet[rdata], packet[rdata+1], packet[rdata+2], packet[rdata+3])
				if !ip.IsUnspecified() && !ip.IsMulticast() && !ip.IsLoopback() {
					aRecords[owner] = ip
				}
			}
		}
		off = rdata + rdlen
	}
	if !matchedService {
		return "", false
	}
	if srvTarget != "" {
		if ip, ok := aRecords[srvTarget]; ok {
			return net.JoinHostPort(ip.String(), strconv.Itoa(port)), true
		}
	}
	if source != nil {
		if ip := source.IP.To4(); ip != nil && !ip.IsUnspecified() && !ip.IsMulticast() {
			return net.JoinHostPort(ip.String(), strconv.Itoa(port)), true
		}
	}
	return "", false
}
