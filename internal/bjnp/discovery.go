package bjnp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync"
	"time"
)

var (
	discoverWindow       = 1800 * time.Millisecond
	discoverRetryOffsets = []time.Duration{0, 350 * time.Millisecond, 900 * time.Millisecond}
	discoverSettleWindow = 300 * time.Millisecond
)

// discoveryTarget 记录可用 IPv4 网卡地址及其定向/受限广播地址。
type discoveryTarget struct {
	local, broadcast *net.UDPAddr
	extra            []*net.UDPAddr
}

// Discover 向每个活动 IPv4 网卡多轮发送发现请求，在短收敛窗口内按 MAC 去重收集设备。
func Discover(ctx context.Context) ([]Device, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var targets []discoveryTarget
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagLoopback != 0 {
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
			broadcast := make(net.IP, net.IPv4len)
			for i := range broadcast {
				broadcast[i] = ip[i] | ^network.Mask[i]
			}
			target := discoveryTarget{
				local:     &net.UDPAddr{IP: ip, Port: 8611},
				broadcast: &net.UDPAddr{IP: broadcast, Port: 8611},
			}
			if !broadcast.Equal(net.IPv4bcast) {
				target.extra = []*net.UDPAddr{{IP: net.IPv4bcast, Port: 8611}}
			}
			targets = append(targets, target)
		}
	}
	return discoverTargets(ctx, targets)
}

// discoveryResult 将各网卡独立收集的结果交给调用协程合并。
type discoveryResult struct {
	devices []Device
	err     error
}

// discoverTargets 同时收集各接口；首个设备响应后统一启动短收敛窗口以尽快返回。
func discoverTargets(ctx context.Context, targets []discoveryTarget) ([]Device, error) {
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
				settleTimer = time.AfterFunc(discoverSettleWindow, cancelSettle)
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

	results := make(chan discoveryResult, len(targets))
	for _, target := range targets {
		go func(target discoveryTarget) {
			devices, err := discoverOn(ctx, settleCtx, target, onFound)
			results <- discoveryResult{devices: devices, err: err}
		}(target)
	}
	devices := make(map[string]Device)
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
			for _, device := range result.devices {
				if previous, ok := devices[device.MAC]; !ok || device.Address < previous.Address {
					devices[device.MAC] = device
				}
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if succeeded == 0 && len(failures) != 0 {
		return nil, errors.Join(failures...)
	}
	result := make([]Device, 0, len(devices))
	for _, device := range devices {
		result = append(result, device)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].MAC < result[j].MAC })
	return result, nil
}

// listenDiscoveryUDP 优先绑定指定端口；端口被占用时回退到临时端口。
func listenDiscoveryUDP(local *net.UDPAddr) (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", local)
	if err == nil || local == nil || local.Port == 0 {
		return conn, err
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: local.IP, Port: 0})
}

// sendDiscoveryRound 向目标主广播地址与补充广播地址发送一轮发现报文。
func sendDiscoveryRound(conn *net.UDPConn, request []byte, target discoveryTarget) error {
	var firstErr error
	sent := 0
	destinations := make([]*net.UDPAddr, 0, 1+len(target.extra))
	if target.broadcast != nil {
		destinations = append(destinations, target.broadcast)
	}
	destinations = append(destinations, target.extra...)
	for _, dst := range destinations {
		n, err := conn.WriteToUDP(request, dst)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if n != len(request) {
			if firstErr == nil {
				firstErr = errors.New("BJNP 发现请求写入不完整")
			}
			continue
		}
		sent++
	}
	if sent == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// discoverOn 在单个接口上按退避节奏发送多轮发现报文，并在收到首个设备后缩短等待窗口。
func discoverOn(parentCtx, settleCtx context.Context, target discoveryTarget, onFound func()) ([]Device, error) {
	conn, err := listenDiscoveryUDP(target.local)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(settleCtx, func() { conn.Close() })
	defer stop()

	start := time.Now()
	deadline := start.Add(discoverWindow)
	if d, ok := parentCtx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	var request [headerSize]byte
	encodeHeader(request[:], cmdDiscover, 0, 0, 0)

	retryTimes := make([]time.Time, 0, len(discoverRetryOffsets))
	for _, offset := range discoverRetryOffsets {
		retryTimes = append(retryTimes, start.Add(offset))
	}
	if len(retryTimes) == 0 {
		retryTimes = []time.Time{start}
	}
	if err := sendDiscoveryRound(conn, request[:], target); err != nil {
		return nil, err
	}
	nextRetry := 1

	var response [headerSize + maxResponse + 1]byte
	var devices []Device
	for {
		if err := parentCtx.Err(); err != nil {
			return devices, err
		}
		if settleCtx.Err() != nil {
			return devices, nil
		}
		now := time.Now()
		if !now.Before(deadline) {
			return devices, nil
		}
		readDeadline := deadline
		if len(devices) == 0 && nextRetry < len(retryTimes) {
			if !now.Before(retryTimes[nextRetry]) {
				_ = sendDiscoveryRound(conn, request[:], target)
				nextRetry++
				continue
			}
			if retryTimes[nextRetry].Before(readDeadline) {
				readDeadline = retryTimes[nextRetry]
			}
		}
		if err := conn.SetReadDeadline(readDeadline); err != nil {
			if parentCtx.Err() != nil {
				return devices, parentCtx.Err()
			}
			if settleCtx.Err() != nil {
				return devices, nil
			}
			return devices, err
		}
		n, source, err := conn.ReadFromUDP(response[:])
		if err != nil {
			if parentCtx.Err() != nil {
				return devices, parentCtx.Err()
			}
			if settleCtx.Err() != nil {
				return devices, nil
			}
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				continue
			}
			return devices, err
		}
		device, err := parseDiscovery(response[:n], source)
		if err == nil {
			if len(devices) == 0 {
				if settle := time.Now().Add(discoverSettleWindow); settle.Before(deadline) {
					deadline = settle
				}
				if onFound != nil {
					onFound()
				}
			}
			devices = append(devices, device)
		}
	}
}

// parseDiscovery 验证发现响应布局，使用实际报文来源而非未经验证的负载地址。
func parseDiscovery(data []byte, source *net.UDPAddr) (Device, error) {
	if len(data) < headerSize {
		return Device{}, errors.New("BJNP 发现响应不完整")
	}
	response, length, err := decodeHeader(data[:headerSize], maxResponse)
	if err != nil {
		return Device{}, err
	}
	if err := response.match(cmdDiscover, 0, 0); err != nil {
		return Device{}, err
	}
	if length != len(data)-headerSize || length < 6 {
		return Device{}, errors.New("BJNP 发现响应长度无效")
	}
	payload := data[headerSize:]
	if payload[4] != 6 || payload[5] != 4 || length != 6+int(payload[4])+int(payload[5]) {
		return Device{}, errors.New("BJNP 发现响应 MAC/IP 长度无效")
	}
	if source == nil || source.IP.To4() == nil || source.IP.IsUnspecified() || source.IP.IsMulticast() {
		return Device{}, fmt.Errorf("BJNP 发现响应来源无效: %v", source)
	}
	return Device{Address: source.String(), MAC: net.HardwareAddr(payload[6:12]).String()}, nil
}
