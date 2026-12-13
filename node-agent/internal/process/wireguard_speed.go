package process

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"os/exec"
	"slices"
	"strings"

	"github.com/proximavpn/proxima-vpn/pkg/devicebandwidth"
)

// CheckSpeedLimits validates a byte-rate rule against this running kernel
// without changing the ruleset. An interface alone is not proof of support.
func (m *WireGuardManager) CheckSpeedLimits(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var script strings.Builder
	probe := netip.IPv4Unspecified()
	writeSpeedLimits(&script, probe, 1)
	m.writeSpeedRules(&script, probe, 1)
	return runWireGuardSpeed(ctx, script.String(), "--check", "-f", "-")
}

// ApplySpeedLimits installs both directions as one nftables transaction. The
// kernel binds a peer's tunnel source address to its WireGuard AllowedIPs.
// Rates apply to forwarded inner IP traffic, after the existing filter.
func (m *WireGuardManager) ApplySpeedLimits(ctx context.Context, rates map[netip.Addr]int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if maps.Equal(m.speedLimits, rates) {
		return nil
	}
	var script strings.Builder
	script.WriteString("flush chain ip proxima_wireguard speed_limit\n")
	for addr, previous := range m.speedLimits {
		if rates[addr] == previous {
			continue
		}
		upload, download := wireGuardLimitNames(addr, previous)
		fmt.Fprintf(&script, "delete limit ip proxima_wireguard %s\ndelete limit ip proxima_wireguard %s\n", upload, download)
	}
	addrs := slices.SortedFunc(maps.Keys(rates), netip.Addr.Compare)
	for _, addr := range addrs {
		rate := rates[addr]
		if !addr.Is4() || addr.IsUnspecified() || rate <= 0 {
			return fmt.Errorf("invalid WireGuard per-peer speed policy")
		}
		if m.speedLimits[addr] != rate {
			writeSpeedLimits(&script, addr, rate)
		}
		m.writeSpeedRules(&script, addr, rate)
	}
	if err := runWireGuardSpeed(ctx, script.String(), "-f", "-"); err != nil {
		return err
	}
	m.speedLimits = maps.Clone(rates)
	return nil
}

func wireGuardLimitNames(addr netip.Addr, mbps int) (upload, download string) {
	prefix := fmt.Sprintf("peer_%s_%d", strings.ReplaceAll(addr.String(), ".", "_"), mbps)
	return prefix + "_upload", prefix + "_download"
}

// Named limits keep unchanged peers' buckets intact when other peer rules
// change. The kernel multiplies the byte rate and burst by a nanosecond unit.
func writeSpeedLimits(script *strings.Builder, addr netip.Addr, mbps int) {
	upload, download := wireGuardLimitNames(addr, mbps)
	burst := devicebandwidth.BurstBytes(mbps)
	rate := min(devicebandwidth.BytesPerSecond(mbps), int64(math.MaxUint64/1_000_000_000)-burst)
	for _, limit := range []string{upload, download} {
		fmt.Fprintf(script, "add limit ip proxima_wireguard %s { rate over %d bytes/second burst %d bytes; }\n", limit, rate, burst)
	}
}

func (m *WireGuardManager) writeSpeedRules(script *strings.Builder, addr netip.Addr, mbps int) {
	upload, download := wireGuardLimitNames(addr, mbps)
	fmt.Fprintf(script, "add rule ip proxima_wireguard speed_limit iifname %q ip saddr %s limit name %q drop\n",
		m.interfaceName, addr, upload)
	fmt.Fprintf(script, "add rule ip proxima_wireguard speed_limit oifname %q ip daddr %s limit name %q drop\n",
		m.interfaceName, addr, download)
}

func runWireGuardSpeed(ctx context.Context, script string, args ...string) error {
	cmd := exec.CommandContext(ctx, "nft", args...)
	cmd.Stdin = strings.NewReader(script)
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		return fmt.Errorf("WireGuard speed rules: %v: %s", err, output)
	}
	return nil
}
