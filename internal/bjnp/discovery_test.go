package bjnp

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// discoveryReply 构造含 MAC 与 IPv4 的设备响应；负载 IP 故意不同于真实来源。
func discoveryReply() []byte {
	payload := []byte{0, 0, 0, 0, 6, 4, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 192, 0, 2, 99}
	return responsePacket(0x01, 0, 0, payload)
}

// TestDiscoveryCollectsAndDeduplicates 通过真实 UDP 服务验证畸形响应忽略、来源地址及 MAC 去重。
func TestDiscoveryCollectsAndDeduplicates(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	done := make(chan error, 1)
	go func() {
		var request [256]byte
		for range 2 {
			n, source, err := server.ReadFromUDP(request[:])
			if err != nil {
				done <- err
				return
			}
			if n != 16 || string(request[:4]) != "BJNP" || request[4] != 1 || request[5] != 1 || binary.BigEndian.Uint16(request[8:]) != 0 || binary.BigEndian.Uint16(request[10:]) != 0 {
				t.Errorf("invalid discovery request: %x", request[:n])
			}
			malformed := discoveryReply()
			malformed[20] = 8
			for _, response := range [][]byte{malformed, discoveryReply(), discoveryReply()} {
				if _, err := server.WriteToUDP(response, source); err != nil {
					done <- err
					return
				}
			}
		}
		done <- nil
	}()
	target := discoveryTarget{local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, broadcast: server.LocalAddr().(*net.UDPAddr)}
	devices, err := discoverTargets(context.Background(), []discoveryTarget{target, target})
	if err != nil || len(devices) != 1 {
		t.Fatalf("devices=%+v err=%v", devices, err)
	}
	if devices[0].Address != server.LocalAddr().String() || devices[0].MAC != "00:11:22:33:44:55" {
		t.Fatalf("unexpected device: %+v", devices[0])
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestDiscoveryRejectsMalformedResponses 校验发现解析边界，拒绝错误协议关联与地址布局。
func TestDiscoveryRejectsMalformedResponses(t *testing.T) {
	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"header", func(p []byte) []byte { return p[:15] }},
		{"magic", func(p []byte) []byte { p[0] = 'X'; return p }},
		{"type", func(p []byte) []byte { p[4] = 0x82; return p }},
		{"command", func(p []byte) []byte { p[5] = 0x20; return p }},
		{"sequence", func(p []byte) []byte { p[9]++; return p }},
		{"session", func(p []byte) []byte { p[11]++; return p }},
		{"length", func(p []byte) []byte { p[15]++; return p }},
		{"mac-size", func(p []byte) []byte { p[20] = 5; return p }},
		{"ip-size", func(p []byte) []byte { p[21] = 16; return p }},
		{"truncated", func(p []byte) []byte { return p[:len(p)-1] }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseDiscovery(test.mutate(discoveryReply()), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8611})
			if err == nil {
				t.Fatal("accepted malformed discovery response")
			}
		})
	}
}

// TestDiscoveryCancellation 验证广播收集窗口可取消，取消不会伪装为空设备列表。
func TestDiscoveryCancellation(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		var data [32]byte
		server.ReadFromUDP(data[:])
		cancel()
	}()
	start := time.Now()
	_, err = discoverTargets(ctx, []discoveryTarget{{local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, broadcast: server.LocalAddr().(*net.UDPAddr)}})
	if err != context.Canceled || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("err=%v elapsed=%v", err, time.Since(start))
	}
}

// TestDiscoveryRetriesAfterPacketLoss 验证首轮广播丢包后能通过补发重传发现设备，并在收到后提前收敛。
func TestDiscoveryRetriesAfterPacketLoss(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	done := make(chan error, 1)
	go func() {
		var request [64]byte
		for attempt := range 2 {
			_, source, err := server.ReadFromUDP(request[:])
			if err != nil {
				done <- err
				return
			}
			if attempt == 0 {
				continue // 模拟首包在 Wi-Fi 中丢失。
			}
			if _, err := server.WriteToUDP(discoveryReply(), source); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	start := time.Now()
	target := discoveryTarget{local: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, broadcast: server.LocalAddr().(*net.UDPAddr)}
	devices, err := discoverTargets(context.Background(), []discoveryTarget{target})
	elapsed := time.Since(start)
	if err != nil || len(devices) != 1 {
		t.Fatalf("devices=%+v err=%v", devices, err)
	}
	if elapsed > 1200*time.Millisecond {
		t.Fatalf("expected early settle after retry, elapsed=%v", elapsed)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestDiscoveryPortFallback 验证固定端口被占用时自动回退临时端口继续发现。
func TestDiscoveryPortFallback(t *testing.T) {
	occupied, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	busyPort := occupied.LocalAddr().(*net.UDPAddr).Port

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		var req [64]byte
		if _, src, err := server.ReadFromUDP(req[:]); err == nil {
			_, _ = server.WriteToUDP(discoveryReply(), src)
		}
	}()

	target := discoveryTarget{
		local:     &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: busyPort},
		broadcast: server.LocalAddr().(*net.UDPAddr),
	}
	devices, err := discoverTargets(context.Background(), []discoveryTarget{target})
	if err != nil || len(devices) != 1 {
		t.Fatalf("fallback failed: devices=%+v err=%v", devices, err)
	}
}

// TestMDNSResponseParsing 验证实机 PTR 响应、SRV+A 组合响应以及畸形/指针循环报文拒绝。
func TestMDNSResponseParsing(t *testing.T) {
	// 实测 Canon E560 返回的 _canon-bjnp1._tcp.local PTR 响应报文。
	realPTR := []byte{
		0x00, 0x00, 0x84, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		0x0c, '_', 'c', 'a', 'n', 'o', 'n', '-', 'b', 'j', 'n', 'p', '1',
		0x04, '_', 't', 'c', 'p', 0x05, 'l', 'o', 'c', 'a', 'l', 0x00,
		0x00, 0x0c, 0x00, 0x01,
		0xc0, 0x0c, 0x00, 0x0c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x0a, 0x00, 0x14,
		0x11, 'C', 'a', 'n', 'o', 'n', ' ', 'E', '5', '6', '0', ' ', 's', 'e', 'r', 'i', 'e', 's',
		0xc0, 0x0c,
	}
	addr, ok := parseMDNSResponse(realPTR, &net.UDPAddr{IP: net.IPv4(192, 168, 50, 24), Port: 5353})
	if !ok || addr != "192.168.50.24:8611" {
		t.Fatalf("realPTR: addr=%q ok=%v", addr, ok)
	}

	// 含 SRV + A 的代理响应应采用 A 记录 IP 与 SRV 端口。
	var srvAndA []byte
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[2:4], 0x8400)
	binary.BigEndian.PutUint16(hdr[6:8], 2) // 2 answers: SRV + A
	srvAndA = append(srvAndA, hdr...)
	// SRV owner: e560._canon-bjnp1._tcp.local.
	srvAndA = append(srvAndA,
		4, 'e', '5', '6', '0',
		12, '_', 'c', 'a', 'n', 'o', 'n', '-', 'b', 'j', 'n', 'p', '1',
		4, '_', 't', 'c', 'p', 5, 'l', 'o', 'c', 'a', 'l', 0,
		0, dnsTypeSRV, 0, 1, 0, 0, 0, 60,
	)
	targetHost := []byte{4, 'e', '5', '6', '0', 5, 'l', 'o', 'c', 'a', 'l', 0}
	var rdlen [2]byte
	binary.BigEndian.PutUint16(rdlen[:], uint16(6+len(targetHost)))
	srvAndA = append(srvAndA, rdlen[:]...)
	srvAndA = append(srvAndA, 0, 0, 0, 0, 0x21, 0xa4) // port 8612
	srvAndA = append(srvAndA, targetHost...)
	// A record for e560.local -> 192.168.50.99
	srvAndA = append(srvAndA, targetHost...)
	srvAndA = append(srvAndA, 0, dnsTypeA, 0, 1, 0, 0, 0, 60, 0, 4, 192, 168, 50, 99)
	addr, ok = parseMDNSResponse(srvAndA, &net.UDPAddr{IP: net.IPv4(192, 168, 50, 1), Port: 5353})
	if !ok || addr != "192.168.50.99:8612" {
		t.Fatalf("srvAndA: addr=%q ok=%v", addr, ok)
	}

	// 畸形与指针死循环报文必须安全拒绝。
	loopPkt := []byte{0, 0, 0x84, 0, 0, 1, 0, 1, 0, 0, 0, 0, 0xc0, 0x0c, 0, 12, 0, 1}
	for _, bad := range [][]byte{nil, {0, 1, 2}, loopPkt} {
		if got, ok := parseMDNSResponse(bad, &net.UDPAddr{IP: net.IPv4(192, 168, 50, 24), Port: 5353}); ok {
			t.Fatalf("accepted malformed mDNS packet: %q", got)
		}
	}
}

// TestDiscoverMDNSTargets 验证 mDNS 辅助通道可收包并在收到后快速收敛。
func TestDiscoverMDNSTargets(t *testing.T) {
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	realPTR := []byte{
		0x00, 0x00, 0x84, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
		0x0c, '_', 'c', 'a', 'n', 'o', 'n', '-', 'b', 'j', 'n', 'p', '1',
		0x04, '_', 't', 'c', 'p', 0x05, 'l', 'o', 'c', 'a', 'l', 0x00,
		0x00, 0x0c, 0x00, 0x01,
		0xc0, 0x0c, 0x00, 0x0c, 0x00, 0x01, 0x00, 0x00, 0x00, 0x0a, 0x00, 0x14,
		0x11, 'C', 'a', 'n', 'o', 'n', ' ', 'E', '5', '6', '0', ' ', 's', 'e', 'r', 'i', 'e', 's',
		0xc0, 0x0c,
	}
	go func() {
		var buf [512]byte
		if _, src, err := server.ReadFromUDP(buf[:]); err == nil {
			_, _ = server.WriteToUDP(realPTR, src)
		}
	}()
	addrs, err := discoverMDNSTargets(context.Background(), []mdnsTarget{{
		local:     &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0},
		multicast: server.LocalAddr().(*net.UDPAddr),
	}})
	if err != nil || len(addrs) != 1 || addrs[0] != "127.0.0.1:8611" {
		t.Fatalf("addrs=%v err=%v", addrs, err)
	}
}
