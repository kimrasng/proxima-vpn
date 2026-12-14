package process

import (
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

// This exercises the manager and Linux kernel in a disposable, privileged
// container with iproute2, wireguard-tools, nftables, python3 and curl.
func TestWireGuardForwardsIPv4(t *testing.T) {
	if os.Getenv("PROXIMA_TEST_WIREGUARD_FORWARDING") != "1" {
		t.Skip("requires a disposable privileged Linux container")
	}
	testWireGuardIPv4(t, false)
}

func TestWireGuardPeerSpeedLimits(t *testing.T) {
	if os.Getenv("PROXIMA_TEST_WIREGUARD_SPEED") != "1" {
		t.Skip("requires a disposable privileged Linux container with iperf3")
	}
	testWireGuardIPv4(t, true)
}

func testWireGuardIPv4(t *testing.T, speed bool) {
	run := func(name string, args ...string) string {
		t.Helper()
		output, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, output)
		}
		return string(output)
	}
	for _, link := range []struct{ ns, server, remote, localAddress, remoteAddress string }{
		{"wg-client", "client-link", "client-peer", "198.18.0.1/30", "198.18.0.2/30"},
		{"wg-target", "target-link", "target-peer", "192.0.2.1/30", "192.0.2.2/30"},
	} {
		run("ip", "netns", "add", link.ns)
		t.Cleanup(func() { run("ip", "netns", "del", link.ns) })
		run("ip", "link", "add", link.server, "type", "veth", "peer", "name", link.remote)
		t.Cleanup(func() { run("ip", "link", "del", link.server) })
		run("ip", "link", "set", link.remote, "netns", link.ns)
		run("ip", "addr", "add", link.localAddress, "dev", link.server)
		run("ip", "link", "set", link.server, "up")
		run("ip", "-n", link.ns, "addr", "add", link.remoteAddress, "dev", link.remote)
		run("ip", "-n", link.ns, "link", "set", link.remote, "up")
	}
	serverKey, serverPublic, err := crypto.GenerateWireGuardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	clientKey, clientPublic, err := crypto.GenerateWireGuardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	manager := NewWireGuardManager("wgproof", 51820, filepath.Join(dir, "wgproof.conf"))
	if err := manager.GenerateConfig(WireGuardConfig{Address: "10.66.0.1/16", PrivateKey: serverKey, ListenPort: 51820}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Stop(); err != nil {
			t.Error(err)
		}
	})
	if err := manager.AddPeer(WireGuardPeer{PublicKey: clientPublic, AllowedIPs: "10.66.0.2/32"}); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "client.key")
	if err := os.WriteFile(keyFile, []byte(clientKey+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("ip", "-n", "wg-client", "link", "add", "wg-app", "type", "wireguard")
	run("ip", "netns", "exec", "wg-client", "wg", "set", "wg-app", "private-key", keyFile,
		"peer", serverPublic, "endpoint", "198.18.0.1:51820", "allowed-ips", "192.0.2.2/32")
	run("ip", "-n", "wg-client", "addr", "add", "10.66.0.2/32", "dev", "wg-app")
	run("ip", "-n", "wg-client", "link", "set", "wg-app", "up")
	run("ip", "-n", "wg-client", "route", "add", "192.0.2.2/32", "dev", "wg-app")
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("wireguard-ipv4-ok"), 0600); err != nil {
		t.Fatal(err)
	}
	server := exec.Command("ip", "netns", "exec", "wg-target", "python3", "-m", "http.server", "8080", "--bind", "192.0.2.2", "--directory", dir)
	server.Stderr = os.Stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Process.Kill(); _ = server.Wait() })
	var output []byte
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		output, err = exec.Command("ip", "netns", "exec", "wg-client", "curl", "--noproxy", "*", "-fsS", "--max-time", "2", "http://192.0.2.2:8080").CombinedOutput()
		if err == nil && strings.TrimSpace(string(output)) == "wireguard-ipv4-ok" {
			peers, err := manager.PeerTraffic(t.Context())
			if err != nil || peers[clientPublic].Upload == 0 || peers[clientPublic].Download == 0 {
				t.Fatalf("missing transfer counters for the active peer: %v", err)
			}
			if speed {
				verifyWireGuardSpeed(t, manager, run)
			}
			if err := manager.RemovePeer(clientPublic); err != nil {
				t.Fatal(err)
			}
			peers, err = manager.PeerTraffic(t.Context())
			if err != nil || len(peers) != 0 {
				t.Fatalf("removed peer still has active counters: %v", err)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("HTTP request through WireGuard failed: %v\n%s", err, output)
}

func verifyWireGuardSpeed(t *testing.T, manager *WireGuardManager, run func(string, ...string) string) {
	t.Helper()
	if err := manager.CheckSpeedLimits(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := manager.ApplySpeedLimits(t.Context(), map[netip.Addr]int{netip.MustParseAddr("10.66.0.2"): 1}); err != nil {
		t.Fatal(err)
	}
	measure := func(extra ...string) float64 {
		t.Helper()
		iperf := exec.Command("ip", "netns", "exec", "wg-target", "iperf3", "-s", "-1", "-B", "192.0.2.2")
		iperf.Stderr = os.Stderr
		if err := iperf.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = iperf.Process.Kill(); _ = iperf.Wait() }()
		for deadline := time.Now().Add(3 * time.Second); ; {
			if strings.Contains(run("ip", "netns", "exec", "wg-target", "ss", "-ltn"), ":5201") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("iperf3 did not open its listener")
			}
			time.Sleep(50 * time.Millisecond)
		}
		args := []string{"netns", "exec", "wg-client", "iperf3", "-c", "192.0.2.2", "-u", "-b", "8M", "-l", "1100", "-O", "2", "-t", "5", "-J"}
		var result struct {
			Error string `json:"error"`
			End   struct {
				SumReceived struct {
					Rate float64 `json:"bits_per_second"`
				} `json:"sum_received"`
			} `json:"end"`
		}
		output := run("ip", append(args, extra...)...)
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err)
		}
		if result.Error != "" || result.End.SumReceived.Rate <= 0 {
			t.Fatalf("iperf3 %v did not measure a UDP receiver rate:\n%s", extra, output)
		}
		return result.End.SumReceived.Rate
	}
	upload := measure()
	// Let the upload bucket refill before iperf3 sends the UDP setup packet
	// for the reverse test.
	time.Sleep(2 * time.Second)
	download := measure("-R")
	if upload < 650_000 || upload > 1_100_000 || download < 650_000 || download > 1_100_000 {
		t.Fatalf("1 Mbps per direction: upload %.0f bps, download %.0f bps", upload, download)
	}
	if err := manager.ApplySpeedLimits(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if unlimited := measure("-R"); unlimited < 4_000_000 {
		t.Fatalf("removed speed limit still constrained download to %.0f bps", unlimited)
	}
	t.Logf("WireGuard 1 Mbps policy received %.0f upload and %.0f download bps", upload, download)
}
