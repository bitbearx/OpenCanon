// Package discovery 直接发现 BJNP 设备并持久化经过身份确认的 E560 地址。
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bitbearx/opencanon/internal/bjnp"
)

// ErrScanInProgress 表示已有扫描正在运行。
var ErrScanInProgress = errors.New("打印机扫描正在进行。")

// State 描述最近确认的设备及当前扫描状态，地址缓存不证明设备在线。
type State struct {
	Name         string     `json:"name"`
	Address      string     `json:"address"`
	Hostname     string     `json:"hostname"`
	DeviceURI    string     `json:"deviceURI"`
	DiscoveredAt *time.Time `json:"discoveredAt,omitempty"`
	Scanning     bool       `json:"scanning"`
	LastError    string     `json:"lastError"`
}

// Service 管理配置地址、广播发现和原子持久化。
type Service struct {
	configured string
	path       string
	scanMu     sync.Mutex
	mu         sync.Mutex
	state      State
	detect     func(context.Context, string) (State, error)
}

type discoveryDeps struct {
	discoverBJNP func(context.Context) ([]bjnp.Device, error)
	discoverMDNS func(context.Context) ([]string, error)
	probe        func(context.Context, string) (bjnp.Info, error)
}

var (
	probeTimeout       = 2 * time.Second
	cachedProbeTimeout = 1200 * time.Millisecond
	probeRetryDelay    = 150 * time.Millisecond
	crossChannelGrace  = 250 * time.Millisecond
)

func defaultDeps() discoveryDeps {
	return discoveryDeps{
		discoverBJNP: bjnp.Discover,
		discoverMDNS: bjnp.DiscoverMDNS,
		probe: func(ctx context.Context, address string) (bjnp.Info, error) {
			return (bjnp.Client{Address: address, Timeout: probeTimeout}).Probe(ctx)
		},
	}
}

// NormalizeAddress 将管理员配置的主机或主机端口规范化为 BJNP 地址。
func NormalizeAddress(address string) (string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return "", nil
	}
	if strings.ContainsAny(address, "/\\?#@\x00 \t\r\n") {
		return "", errors.New("打印机地址必须是主机或主机:端口")
	}
	if ip := net.ParseIP(address); ip != nil {
		return net.JoinHostPort(address, "8611"), nil
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		if strings.Contains(address, ":") {
			return "", errors.New("打印机端口无效")
		}
		host, port = address, "8611"
	}
	n, err := strconv.Atoi(port)
	if host == "" || err != nil || n < 1 || n > 65535 {
		return "", errors.New("打印机地址或端口无效")
	}
	return net.JoinHostPort(host, strconv.Itoa(n)), nil
}

// New 加载 BJNP 地址记录；旧 CUPS 记录必须重新发现后才能使用。
func New(dataDir, address string) (*Service, error) {
	address, err := NormalizeAddress(address)
	if err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	s := &Service{configured: address, path: filepath.Join(dir, "printer-discovery.json")}
	s.detect = s.detectDefault
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	var state State
	if err != nil || json.Unmarshal(b, &state) != nil || !validSaved(state) {
		s.state.LastError = "已保存的设备记录不可用，请重新扫描。"
		return s, nil
	}
	state.Scanning, state.LastError = false, ""
	s.state = state
	return s, nil
}

// Snapshot 返回独立状态副本，避免并发修改发现时间。
func (s *Service) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	if state.DiscoveredAt != nil {
		t := *state.DiscoveredAt
		state.DiscoveredAt = &t
	}
	return state
}

// cachedEndpoint 返回最近一次有效持久化记录中的 BJNP 地址。
func (s *Service) cachedEndpoint() string {
	state := s.Snapshot()
	if !validSaved(state) {
		return ""
	}
	u, _ := url.Parse(state.DeviceURI)
	return u.Host
}

// Endpoint 优先使用管理员配置，否则返回上次确认的 BJNP 地址。
func (s *Service) Endpoint() string {
	if s.configured != "" {
		return s.configured
	}
	return s.cachedEndpoint()
}

// detectDefault 使用缓存地址单播唤醒并结合多通道局域网发现。
func (s *Service) detectDefault(ctx context.Context, configured string) (State, error) {
	return detectWithDeps(ctx, configured, s.cachedEndpoint(), defaultDeps())
}

// Scan 对配置地址直接查询或广播发现，失败时保留原记录。
func (s *Service) Scan(ctx context.Context) (State, error) {
	if !s.scanMu.TryLock() {
		return s.Snapshot(), ErrScanInProgress
	}
	defer s.scanMu.Unlock()
	s.mu.Lock()
	s.state.Scanning = true
	s.state.LastError = ""
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	state, err := s.detect(ctx, s.configured)
	if err == nil && !validSaved(state) {
		err = errors.New("设备发现结果无效。")
	}
	if err == nil {
		err = s.save(ctx, state)
	}
	s.mu.Lock()
	if err != nil {
		s.state.Scanning = false
		s.state.LastError = err.Error()
	} else {
		s.state = state
	}
	s.mu.Unlock()
	return s.Snapshot(), err
}

func isE560Model(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	model = strings.TrimPrefix(strings.TrimPrefix(model, "canon "), "pixma ")
	return model == "e560" || model == "e560 series"
}

func probeWithRetry(ctx context.Context, address string, probe func(context.Context, string) (bjnp.Info, error)) (bjnp.Info, error) {
	info, err := probe(ctx, address)
	if err == nil || ctx.Err() != nil {
		return info, err
	}
	timer := time.NewTimer(probeRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return bjnp.Info{}, ctx.Err()
	case <-timer.C:
	}
	return probe(ctx, address)
}

func probeE560State(ctx context.Context, address string, probe func(context.Context, string) (bjnp.Info, error)) (State, bool) {
	info, err := probeWithRetry(ctx, address, probe)
	if err != nil || !isE560Model(info.Model) {
		return State{}, false
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return State{}, false
	}
	now := time.Now().UTC()
	return State{
		Name:         "Canon E560 series",
		Address:      host,
		Hostname:     host,
		DeviceURI:    "bjnp://" + address,
		DiscoveredAt: &now,
	}, true
}

// detect 用 BJNP 身份查询筛选精确型号，多个 E560 时要求明确配置地址。
func detect(ctx context.Context, configured string) (State, error) {
	return detectWithDeps(ctx, configured, "", defaultDeps())
}

func detectWithDeps(ctx context.Context, configured, cached string, deps discoveryDeps) (State, error) {
	if configured != "" {
		state, ok := probeE560State(ctx, configured, deps.probe)
		if ctx.Err() != nil {
			return State{}, errors.New("打印机扫描已取消或超时。")
		}
		if !ok {
			return State{}, errors.New("未发现可读取身份和状态的 E560，请检查电源、网络或设置 printer-address。")
		}
		return state, nil
	}

	type cachedOutcome struct {
		state State
		ok    bool
	}
	var cachedCh chan cachedOutcome
	if cached != "" {
		cachedCh = make(chan cachedOutcome, 1)
		go func() {
			cctx, cancel := context.WithTimeout(ctx, cachedProbeTimeout)
			defer cancel()
			info, err := deps.probe(cctx, cached)
			if err != nil || !isE560Model(info.Model) {
				cachedCh <- cachedOutcome{}
				return
			}
			host, _, err := net.SplitHostPort(cached)
			if err != nil {
				cachedCh <- cachedOutcome{}
				return
			}
			now := time.Now().UTC()
			cachedCh <- cachedOutcome{
				state: State{
					Name:         "Canon E560 series",
					Address:      host,
					Hostname:     host,
					DeviceURI:    "bjnp://" + cached,
					DiscoveredAt: &now,
				},
				ok: true,
			}
		}()
	}

	lanCtx, cancelLAN := context.WithCancel(ctx)
	defer cancelLAN()
	var graceOnce sync.Once
	var graceMu sync.Mutex
	var graceTimer *time.Timer
	triggerGrace := func() {
		graceOnce.Do(func() {
			graceMu.Lock()
			if lanCtx.Err() == nil {
				graceTimer = time.AfterFunc(crossChannelGrace, cancelLAN)
			}
			graceMu.Unlock()
		})
	}
	defer func() {
		graceMu.Lock()
		if graceTimer != nil {
			graceTimer.Stop()
		}
		graceMu.Unlock()
	}()

	type bjnpOutcome struct {
		devices []bjnp.Device
		err     error
	}
	type mdnsOutcome struct {
		addrs []string
		err   error
	}
	bjnpCh := make(chan bjnpOutcome, 1)
	go func() {
		devices, err := deps.discoverBJNP(lanCtx)
		if len(devices) > 0 {
			triggerGrace()
		}
		bjnpCh <- bjnpOutcome{devices: devices, err: err}
	}()
	mdnsCh := make(chan mdnsOutcome, 1)
	if deps.discoverMDNS != nil {
		go func() {
			addrs, err := deps.discoverMDNS(lanCtx)
			if len(addrs) > 0 {
				triggerGrace()
			}
			mdnsCh <- mdnsOutcome{addrs: addrs, err: err}
		}()
	} else {
		mdnsCh <- mdnsOutcome{}
	}

	bjnpRes := <-bjnpCh
	mdnsRes := <-mdnsCh
	var cachedRes cachedOutcome
	if cachedCh != nil {
		cachedRes = <-cachedCh
	}
	if ctx.Err() != nil {
		return State{}, errors.New("打印机扫描已取消或超时。")
	}

	seen := make(map[string]struct{})
	var candidates []string
	addCandidate := func(raw string) {
		norm, err := NormalizeAddress(raw)
		if err != nil || norm == "" || norm == cached {
			return
		}
		if _, exists := seen[norm]; !exists {
			seen[norm] = struct{}{}
			candidates = append(candidates, norm)
		}
	}
	for _, d := range bjnpRes.devices {
		addCandidate(d.Address)
	}
	for _, addr := range mdnsRes.addrs {
		addCandidate(addr)
	}

	matchesByAddr := make(map[string]State)
	if cachedRes.ok {
		matchesByAddr[cached] = cachedRes.state
	}

	if len(candidates) > 0 {
		type probeOutcome struct {
			addr  string
			state State
			ok    bool
		}
		probeCh := make(chan probeOutcome, len(candidates))
		for _, addr := range candidates {
			go func(addr string) {
				st, ok := probeE560State(ctx, addr, deps.probe)
				probeCh <- probeOutcome{addr: addr, state: st, ok: ok}
			}(addr)
		}
		for range candidates {
			res := <-probeCh
			if res.ok {
				matchesByAddr[res.addr] = res.state
			}
		}
	}

	if ctx.Err() != nil {
		return State{}, errors.New("打印机扫描已取消或超时。")
	}
	if len(matchesByAddr) == 0 {
		if bjnpRes.err != nil && (deps.discoverMDNS == nil || mdnsRes.err != nil) {
			return State{}, errors.New("BJNP 发现失败，请检查网络或设置 printer-address。")
		}
		return State{}, errors.New("未发现可读取身份和状态的 E560，请检查电源、网络或设置 printer-address。")
	}
	if len(matchesByAddr) != 1 {
		return State{}, errors.New("发现多个 E560，请通过 printer-address 指定设备。")
	}
	addrs := make([]string, 0, len(matchesByAddr))
	for addr := range matchesByAddr {
		addrs = append(addrs, addr)
	}
	sort.Strings(addrs)
	return matchesByAddr[addrs[0]], nil
}

// validSaved 仅恢复完整且使用 BJNP 的精确型号记录。
func validSaved(s State) bool {
	u, err := url.Parse(s.DeviceURI)
	if err != nil || u.Scheme != "bjnp" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	address, err := NormalizeAddress(u.Host)
	host, _, splitErr := net.SplitHostPort(address)
	return err == nil && splitErr == nil && address == u.Host && s.Address == host && s.Name == "Canon E560 series" && s.DiscoveredAt != nil && !s.DiscoveredAt.IsZero()
}

// save 在同目录以私有权限原子替换已确认设备记录。
func (s *Service) save(ctx context.Context, state State) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".printer-discovery-*")
	if err != nil {
		return errors.New("无法保存设备发现结果。")
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.New("无法保存设备发现结果。")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return errors.New("无法保存设备发现结果。")
	}
	return nil
}
