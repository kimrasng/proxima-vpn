package process

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// AppliedPeers reads the kernel result, including after a partially failed
// reconciliation. Desired API peers are not proof of what the interface uses.
func (m *WireGuardManager) AppliedPeers(ctx context.Context) (int, []WireGuardPeer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	iface, err := net.InterfaceByName(m.interfaceName)
	if err != nil {
		return 0, nil, fmt.Errorf("find WireGuard interface: %w", err)
	}
	output, err := exec.CommandContext(ctx, "wg", "show", m.interfaceName, "allowed-ips").Output()
	if err != nil {
		return 0, nil, fmt.Errorf("read applied WireGuard peers: %w", err)
	}
	peers := []WireGuardPeer{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return 0, nil, fmt.Errorf("WireGuard peer has no applied map entry")
		}
		var prefixes []string
		for _, field := range fields[1:] {
			for _, prefix := range strings.Split(field, ",") {
				if prefix != "" && prefix != "(none)" {
					prefixes = append(prefixes, prefix)
				}
			}
		}
		peers = append(peers, WireGuardPeer{PublicKey: fields[0], AllowedIPs: strings.Join(prefixes, ",")})
	}
	return iface.Index, peers, nil
}

// WireGuardConfig represents the full configuration for a WireGuard interface.
type WireGuardConfig struct {
	PrivateKey string          `json:"private_key"`
	ListenPort int             `json:"listen_port"`
	Address    string          `json:"address"` // e.g., "10.0.0.1/24"
	DNS        string          `json:"dns,omitempty"`
	Peers      []WireGuardPeer `json:"peers"`
}

// WireGuardPeer represents a single WireGuard peer entry.
type WireGuardPeer struct {
	PublicKey    string `json:"public_key"`
	AllowedIPs   string `json:"allowed_ips"` // e.g., "10.0.0.2/32"
	PresharedKey string `json:"preshared_key,omitempty"`
}

// WireGuardManager manages a WireGuard interface lifecycle.
type WireGuardManager struct {
	interfaceName string // e.g., "wg0"
	configPath    string // e.g., "/etc/wireguard/wg0.conf"
	listenPort    int
	privateKey    string
	mu            sync.Mutex
	running       bool
	speedLimits   map[netip.Addr]int
}

// NewWireGuardManager creates a new WireGuardManager instance.
func NewWireGuardManager(ifName string, listenPort int, configPath string) *WireGuardManager {
	if configPath == "" {
		configPath = filepath.Join("/etc/wireguard", ifName+".conf")
	}
	return &WireGuardManager{
		interfaceName: ifName,
		configPath:    configPath,
		listenPort:    listenPort,
	}
}

// Start brings up the WireGuard interface using wg-quick.
func (m *WireGuardManager) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		if m.interfaceExists() {
			return fmt.Errorf("wireguard interface %s is already running", m.interfaceName)
		}
		m.running = false
	}
	if err := m.enableForwarding(); err != nil {
		return err
	}

	cmd := exec.Command("wg-quick", "up", m.configPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		_ = m.clearForwarding()
		return fmt.Errorf("wg-quick up %s: %w", m.interfaceName, err)
	}

	m.running = true
	m.speedLimits = nil
	return nil
}

// Stop tears down the WireGuard interface using wg-quick.
func (m *WireGuardManager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.running {
		return nil
	}

	if m.interfaceExists() {
		cmd := exec.Command("wg-quick", "down", m.configPath)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("wg-quick down %s: %w", m.interfaceName, err)
		}
	}

	m.running = false
	m.speedLimits = nil
	return m.clearForwarding()
}

// IsRunning checks if the WireGuard interface exists by querying wg show.
func (m *WireGuardManager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running && m.interfaceExists()
}

func (m *WireGuardManager) interfaceExists() bool {
	cmd := exec.Command("wg", "show", m.interfaceName)
	return cmd.Run() == nil
}

func (m *WireGuardManager) enableForwarding() error {
	if output, err := exec.Command("sysctl", "-w", "net.ipv4.ip_forward=1").CombinedOutput(); err != nil {
		return fmt.Errorf("enable WireGuard forwarding: %w: %s", err, output)
	}
	// WireGuard allowed-ips validates peer sources. Block forwarding between peers
	// and allow established return traffic from their IPv4 egress.
	rules := fmt.Sprintf(`add table ip proxima_wireguard
flush table ip proxima_wireguard
add chain ip proxima_wireguard input { type filter hook input priority filter; policy accept; }
add rule ip proxima_wireguard input iifname %[1]q drop
add chain ip proxima_wireguard forward { type filter hook forward priority filter; policy accept; }
add rule ip proxima_wireguard forward iifname %[1]q oifname %[1]q drop
add rule ip proxima_wireguard forward iifname %[1]q ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4 } drop
add rule ip proxima_wireguard forward oifname %[1]q ct state established,related accept
add rule ip proxima_wireguard forward oifname %[1]q drop
add chain ip proxima_wireguard speed_limit { type filter hook forward priority filter + 10; policy accept; }
add chain ip proxima_wireguard postrouting { type nat hook postrouting priority srcnat; policy accept; }
add rule ip proxima_wireguard postrouting iifname %[1]q oifname != %[1]q masquerade
`, m.interfaceName)
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if output, err := cmd.CombinedOutput(); err != nil || len(output) != 0 {
		return fmt.Errorf("apply WireGuard forwarding: %v: %s", err, output)
	}
	return nil
}

func (m *WireGuardManager) clearForwarding() error {
	if output, err := exec.Command("nft", "delete", "table", "ip", "proxima_wireguard").CombinedOutput(); err != nil {
		return fmt.Errorf("remove WireGuard forwarding: %w: %s", err, output)
	}
	return nil
}

// AddPeer adds a peer to the running WireGuard interface via wg set.
func (m *WireGuardManager) AddPeer(peer WireGuardPeer) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	args := []string{"set", m.interfaceName, "peer", peer.PublicKey, "allowed-ips", peer.AllowedIPs}
	if peer.PresharedKey != "" {
		args = append(args, "preshared-key", "/dev/stdin")
	}

	cmd := exec.Command("wg", args...)
	if peer.PresharedKey != "" {
		cmd.Stdin = strings.NewReader(peer.PresharedKey)
	}

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wg set add peer %s: %s: %w", peer.PublicKey, string(output), err)
	}

	return nil
}

// RemovePeer removes a peer from the running WireGuard interface via wg set.
func (m *WireGuardManager) RemovePeer(publicKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cmd := exec.Command("wg", "set", m.interfaceName, "peer", publicKey, "remove")
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("wg set remove peer %s: %s: %w", publicKey, string(output), err)
	}

	return nil
}

// GenerateConfig writes a WireGuard configuration file in standard INI format.
func (m *WireGuardManager) GenerateConfig(cfg WireGuardConfig) error {
	var sb strings.Builder

	sb.WriteString("[Interface]\n")
	fmt.Fprintf(&sb, "PrivateKey = %s\n", cfg.PrivateKey)
	fmt.Fprintf(&sb, "ListenPort = %d\n", cfg.ListenPort)
	if cfg.Address != "" {
		fmt.Fprintf(&sb, "Address = %s\n", cfg.Address)
	}
	if cfg.DNS != "" {
		fmt.Fprintf(&sb, "DNS = %s\n", cfg.DNS)
	}

	for _, peer := range cfg.Peers {
		sb.WriteString("\n[Peer]\n")
		fmt.Fprintf(&sb, "PublicKey = %s\n", peer.PublicKey)
		fmt.Fprintf(&sb, "AllowedIPs = %s\n", peer.AllowedIPs)
		if peer.PresharedKey != "" {
			fmt.Fprintf(&sb, "PresharedKey = %s\n", peer.PresharedKey)
		}
	}

	dir := filepath.Dir(m.configPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	if err := os.WriteFile(m.configPath, []byte(sb.String()), 0o600); err != nil {
		return fmt.Errorf("write config file: %w", err)
	}

	m.privateKey = cfg.PrivateKey
	m.listenPort = cfg.ListenPort
	return nil
}

// GenerateKeyPair generates a new WireGuard private/public key pair.
func (m *WireGuardManager) GenerateKeyPair() (privateKey, publicKey string, err error) {
	genCmd := exec.Command("wg", "genkey")
	privBytes, err := genCmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("wg genkey: %w", err)
	}
	privateKey = strings.TrimSpace(string(privBytes))

	pubCmd := exec.Command("wg", "pubkey")
	pubCmd.Stdin = strings.NewReader(privateKey)
	pubBytes, err := pubCmd.Output()
	if err != nil {
		return "", "", fmt.Errorf("wg pubkey: %w", err)
	}
	publicKey = strings.TrimSpace(string(pubBytes))

	return privateKey, publicKey, nil
}
