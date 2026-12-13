package process

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

type TrafficCounters struct {
	Upload   uint64 `json:"tx"`
	Download uint64 `json:"rx"`
}

// PeerTraffic uses the transfer view so the server's private key is never read.
func (m *WireGuardManager) PeerTraffic(ctx context.Context) (map[string]TrafficCounters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	output, err := exec.CommandContext(ctx, "wg", "show", m.interfaceName, "transfer").Output()
	if err != nil {
		return nil, fmt.Errorf("read WireGuard transfer counters: %w", err)
	}
	return parseWireGuardTransfer(string(output))
}

func parseWireGuardTransfer(output string) (map[string]TrafficCounters, error) {
	peers := make(map[string]TrafficCounters)
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid WireGuard transfer row")
		}
		upload, upErr := strconv.ParseUint(fields[1], 10, 64)
		download, downErr := strconv.ParseUint(fields[2], 10, 64)
		if upErr != nil || downErr != nil {
			return nil, fmt.Errorf("invalid WireGuard transfer counter")
		}
		peers[fields[0]] = TrafficCounters{Upload: upload, Download: download}
	}
	return peers, nil
}

type Hysteria2TrafficStats struct {
	Listen string `json:"listen"`
	Secret string `json:"secret"`
}

// NewHysteria2TrafficStats chooses a loopback port and a new credential for
// this runtime generation. The authenticated read also detects port reuse.
func NewHysteria2TrafficStats() (*Hysteria2TrafficStats, error) {
	listen, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("allocate Hysteria2 traffic stats port: %w", err)
	}
	addr := listen.Addr().String()
	if err := listen.Close(); err != nil {
		return nil, err
	}
	return &Hysteria2TrafficStats{Listen: addr, Secret: crypto.GenerateAPIKey()}, nil
}

var hysteriaTrafficClient = &http.Client{
	Timeout:       3 * time.Second,
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Snapshot reads the pinned runtime's cumulative per-credential stats.
// Hysteria reports tx toward the proxy target, so tx is subscriber upload.
func (s *Hysteria2TrafficStats) Snapshot(ctx context.Context) (map[string]TrafficCounters, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.Listen+"/traffic", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", s.Secret)
	res, err := hysteriaTrafficClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Hysteria2 traffic stats returned HTTP %d", res.StatusCode)
	}
	var counters map[string]TrafficCounters
	if err := json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&counters); err != nil {
		return nil, fmt.Errorf("decode Hysteria2 traffic stats: %w", err)
	}
	if counters == nil {
		return nil, fmt.Errorf("Hysteria2 returned no traffic snapshot")
	}
	return counters, nil
}
