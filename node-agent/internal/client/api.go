package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/proximavpn/proxima-vpn/node-agent/internal/config"
	"github.com/proximavpn/proxima-vpn/pkg/nodeprov"
)

// APIClient communicates with the main server API.
type APIClient struct {
	serverURL  string
	apiKey     string
	nodeID     string
	httpClient *http.Client
}

// NewAPIClient creates a new API client from the agent config.
func NewAPIClient(cfg *config.AgentConfig) *APIClient {
	return &APIClient{
		serverURL: cfg.ServerURL,
		apiKey:    cfg.APIKey,
		nodeID:    cfg.NodeID,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// RegisterRequest is the payload for node registration.
type RegisterRequest struct {
	Token       string `json:"reg_token"`
	IP          string `json:"ip"`
	Port        int    `json:"port"`
	XrayVersion string `json:"xray_version"`
	Name        string `json:"name"`
	Country     string `json:"country"`
	Region      string `json:"region"`
}

// RegisterResponse is the response from node registration.
type RegisterResponse struct {
	NodeID string `json:"node_id"`
	APIKey string `json:"api_key"`
}

// TrafficStat represents per-user traffic data. The json names deliberately
// differ from the Go field names: they must match handlers.statEntry, which
// parses this payload. They did not, so every field decoded as zero.
type TrafficStat struct {
	UUID     string `json:"xray_uuid"`
	Upload   int64  `json:"up_bytes"`
	Download int64  `json:"dn_bytes"`
}

// StatsPayload is the payload for sending stats.
// OnlineIP is one live source address under a device UUID, as Xray's online
// map reports it.
type OnlineIP struct {
	IP       string `json:"ip"`
	LastSeen int64  `json:"last_seen"`
}

type StatsPayload struct {
	BatchID     string                `json:"batch_id,omitempty"`
	Traffic     []TrafficStat         `json:"stats"`
	OnlineUUIDs []string              `json:"online_uuids"`
	OnlineIPs   map[string][]OnlineIP `json:"online_ips,omitempty"`
}

// HeartbeatPayload is the payload for heartbeat. ConfigHash and XrayRunning let
// the panel tell "agent alive" apart from "Xray actually serving the config we
// published".
type HeartbeatPayload struct {
	CPU             float64           `json:"cpu_usage"`
	Memory          float64           `json:"memory_usage"`
	Disk            float64           `json:"disk_usage"`
	LoadAvg         float64           `json:"load_avg"`
	NetworkIn       float64           `json:"network_in"`
	NetworkOut      float64           `json:"network_out"`
	XrayVersion     string            `json:"xray_version,omitempty"`
	ConfigHash      string            `json:"config_hash,omitempty"`
	XrayRunning     bool              `json:"xray_running"`
	AppliedInbounds map[string]string `json:"applied_inbounds,omitempty"`
	MeteredInbounds map[string]string `json:"metered_inbounds,omitempty"`
	ShapedInbounds  map[string]string `json:"shaped_inbounds,omitempty"`
	// Reports whether tc shaping is in force. Without this a node that cannot
	// run tc serves speed-limited users at full rate and nothing says so.
	ShapingMode  string `json:"shaping_mode,omitempty"`
	ShapingOK    bool   `json:"shaping_ok"`
	ShapingTiers int    `json:"shaping_tiers"`
	ShapingError string `json:"shaping_error,omitempty"`
	// The forwarding policy (nftables relay/exit rules) actually installed,
	// as nodeprov.PolicyFingerprint, and the last reconciliation error. The
	// panel compares the fingerprint with its own to show per-route apply
	// status. Absent from older agents, which the panel reads as unknown.
	PolicyFingerprint string `json:"policy_fingerprint,omitempty"`
	PolicyError       string `json:"policy_error,omitempty"`
	// Bytes each relay route forwarded since the previous heartbeat, read
	// from the Entry's nftables counters. Omitted when nothing moved and by
	// older agents.
	RouteTraffic      []nodeprov.RouteTraffic   `json:"route_traffic,omitempty"`
	RelayFlows        *nodeprov.RelayFlowReport `json:"relay_flows,omitempty"`
	TunnelReport      *nodeprov.TunnelReport    `json:"tunnel_report,omitempty"`
	ConnectionLogging json.RawMessage           `json:"connection_logging,omitempty"`
}

type NodeStatus struct {
	ShapingMode       string
	XrayVersion       string
	ConfigHash        string
	XrayRunning       bool
	AppliedInbounds   map[string]string
	MeteredInbounds   map[string]string
	ShapedInbounds    map[string]string
	ShapingOK         bool
	ShapingTiers      int
	ShapingError      string
	PolicyFingerprint string
	PolicyError       string
	RouteTraffic      []nodeprov.RouteTraffic
	RelayFlows        *nodeprov.RelayFlowReport
	TunnelReport      *nodeprov.TunnelReport
	ConnectionLogging json.RawMessage
}

// Register registers this node with the main server.
func (c *APIClient) Register(ctx context.Context, serverURL, token, ip string, port int, xrayVersion, name, country, region string) (*RegisterResponse, error) {
	payload := RegisterRequest{
		Token:       token,
		IP:          ip,
		Port:        port,
		XrayVersion: xrayVersion,
		Name:        name,
		Country:     country,
		Region:      region,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal register request: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/nodes/register", serverURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create register request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("register request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("register failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var result RegisterResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode register response: %w", err)
	}

	return &result, nil
}

// Unregister deletes this node's own record from the panel, authenticated
// with its own API key. Used by `node-agent unregister` (cmd/main.go),
// typically run from scripts/uninstall.sh, so uninstalling a node also
// removes it from the admin panel.
func (c *APIClient) Unregister(ctx context.Context) error {
	url := fmt.Sprintf("%s/api/v1/nodes/%s", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("create unregister request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("unregister request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("unregister failed (status %d): %s", resp.StatusCode, string(body))
	}
	return nil
}

// GetConfig fetches the Xray configuration from the server.
func (c *APIClient) GetConfig(ctx context.Context) ([]byte, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/config", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create config request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get config request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get config failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	return io.ReadAll(resp.Body)
}

type ConfigDigest struct {
	Hash          string             `json:"hash"`
	StructureHash string             `json:"structure_hash"`
	UsersHash     string             `json:"users_hash"`
	Users         []ConfigDigestUser `json:"users"`
}

type ConfigDigestUser struct {
	InboundTag string `json:"inbound_tag"`
	UUID       string `json:"uuid"`
	Email      string `json:"email"`
	Flow       string `json:"flow"`
	Level      uint32 `json:"level"`
}

// GetConfigDigest fetches the config fingerprint instead of the whole config,
// so an unchanged node costs a few hundred bytes per poll. StructureHash tells
// a users-only change apart from one needing a restart.
func (c *APIClient) GetConfigDigest(ctx context.Context) (ConfigDigest, error) {
	var digest ConfigDigest

	url := fmt.Sprintf("%s/api/v1/nodes/%s/config/digest", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return digest, fmt.Errorf("create config digest request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return digest, fmt.Errorf("get config digest request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return digest, fmt.Errorf("get config digest failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	if err := json.NewDecoder(resp.Body).Decode(&digest); err != nil {
		return digest, fmt.Errorf("decode config digest: %w", err)
	}
	return digest, nil
}

// SendHeartbeat sends system metrics to the server.
func (c *APIClient) SendHeartbeat(ctx context.Context, cpu, memory, disk, loadAvg, networkIn, networkOut float64, status NodeStatus) error {
	_, err := c.SendHeartbeatWithClosures(ctx, cpu, memory, disk, loadAvg, networkIn, networkOut, status)
	return err
}

func (c *APIClient) SendHeartbeatWithClosures(ctx context.Context, cpu, memory, disk, loadAvg, networkIn, networkOut float64, status NodeStatus) ([]nodeprov.TransportClosure, error) {
	payload := HeartbeatPayload{
		CPU:             cpu,
		Memory:          memory,
		Disk:            disk,
		LoadAvg:         loadAvg,
		NetworkIn:       networkIn,
		NetworkOut:      networkOut,
		XrayVersion:     status.XrayVersion,
		ConfigHash:      status.ConfigHash,
		XrayRunning:     status.XrayRunning,
		AppliedInbounds: status.AppliedInbounds,
		MeteredInbounds: status.MeteredInbounds,
		ShapedInbounds:  status.ShapedInbounds,
		ShapingMode:     status.ShapingMode,
		ShapingOK:       status.ShapingOK,
		ShapingTiers:    status.ShapingTiers,
		ShapingError:    status.ShapingError,

		PolicyFingerprint: status.PolicyFingerprint,
		PolicyError:       status.PolicyError,
		RouteTraffic:      status.RouteTraffic,
		RelayFlows:        status.RelayFlows,
		TunnelReport:      status.TunnelReport,
		ConnectionLogging: status.ConnectionLogging,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal heartbeat: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/nodes/%s/heartbeat", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create heartbeat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("heartbeat request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("heartbeat failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	var reply struct {
		Closures []nodeprov.TransportClosure `json:"transport_closures"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return nil, fmt.Errorf("decode heartbeat response: %w", err)
	}
	return reply.Closures, nil
}

type InboundConfig struct {
	ID       string          `json:"id"`
	Protocol string          `json:"protocol"`
	Port     int             `json:"port"`
	Tag      string          `json:"tag"`
	Settings json.RawMessage `json:"settings"`
	Enabled  bool            `json:"enabled"`
}

func (c *APIClient) GetInbounds(ctx context.Context) ([]InboundConfig, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/inbounds", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create inbounds request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get inbounds request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get inbounds failed (status %d): %s", resp.StatusCode, string(body))
	}

	var inbounds []InboundConfig
	if err := json.NewDecoder(resp.Body).Decode(&inbounds); err != nil {
		return nil, fmt.Errorf("decode inbounds: %w", err)
	}
	return inbounds, nil
}

// XrayUpdateInfo is the response from the server's xray update-check endpoint.
type XrayUpdateInfo struct {
	TargetVersion string `json:"target_version"`
}

// CheckXrayUpdate asks the server whether a newer Xray-core version is
// targeted for this node. Returns ("", false, nil) when up to date.
func (c *APIClient) CheckXrayUpdate(ctx context.Context, currentVersion string) (string, bool, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/xray-update", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", false, fmt.Errorf("create xray update check request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)
	req.Header.Set("X-Xray-Version", currentVersion)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("xray update check request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNoContent {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", false, fmt.Errorf("xray update check failed (status %d): %s", resp.StatusCode, string(body))
	}

	var info XrayUpdateInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", false, fmt.Errorf("decode xray update response: %w", err)
	}
	if info.TargetVersion == "" || info.TargetVersion == currentVersion {
		return "", false, nil
	}
	return info.TargetVersion, true, nil
}

// WireGuardPeer is a peer that should currently be admitted on this node's
// WireGuard interface.
type WireGuardPeer struct {
	PublicKey  string `json:"public_key"`
	AllowedIPs string `json:"allowed_ips"`
	UUID       string `json:"xray_uuid,omitempty"`
	Metered    bool   `json:"metered,omitempty"`
	SpeedMbps  int    `json:"speed_mbps,omitempty"`
}

// GetWireGuardPeers fetches the current set of eligible WireGuard peers from
// the server.
func (c *APIClient) GetWireGuardPeers(ctx context.Context, meteringReady, shapingReady bool) ([]WireGuardPeer, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/wireguard/peers?metering_ready=%t&shaping_ready=%t", c.serverURL, c.nodeID, meteringReady, shapingReady)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create wireguard peers request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get wireguard peers request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get wireguard peers failed (status %d): %s", resp.StatusCode, string(body))
	}

	var peers []WireGuardPeer
	if err := json.NewDecoder(resp.Body).Decode(&peers); err != nil {
		return nil, fmt.Errorf("decode wireguard peers: %w", err)
	}
	return peers, nil
}

// GetRole fetches this node's role, which decides whether the agent brings up
// the tunnel services at all: a relay forwards packets in the kernel and runs
// none of them.
func (c *APIClient) GetRole(ctx context.Context) (nodeprov.Role, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/role", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("create role request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("get role request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("get role failed (status %d): %s", resp.StatusCode, string(body))
	}

	var payload struct {
		Role nodeprov.Role `json:"role"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("decode role: %w", err)
	}
	return payload.Role, nil
}

// GetRelayRules fetches the forwarding rules this node should have applied as a
// relay. The rules come from the pools this node belongs to, so a relay that has
// just joined a pool picks up its whole rule set on the next poll.
func (c *APIClient) GetRelayRules(ctx context.Context) ([]nodeprov.RelayRule, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/relay-rules", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create relay rules request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get relay rules request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get relay rules failed (status %d): %s", resp.StatusCode, string(body))
	}

	var rules []nodeprov.RelayRule
	if err := json.NewDecoder(resp.Body).Decode(&rules); err != nil {
		return nil, fmt.Errorf("decode relay rules: %w", err)
	}
	return rules, nil
}

func (c *APIClient) GetExitRules(ctx context.Context) ([]nodeprov.ExitRule, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/exit-rules", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create exit rules request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get exit rules request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get exit rules failed (status %d): %s", resp.StatusCode, string(body))
	}
	var rules []nodeprov.ExitRule
	if err := json.NewDecoder(resp.Body).Decode(&rules); err != nil {
		return nil, fmt.Errorf("decode exit rules: %w", err)
	}
	return rules, nil
}

type Hysteria2User struct {
	UUID      string `json:"xray_uuid"`
	Metered   bool   `json:"metered,omitempty"`
	SpeedMbps int    `json:"speed_mbps,omitempty"`
}

// GetHysteria2Users fetches the current devices eligible to
// authenticate against this node's Hysteria2 server.
func (c *APIClient) GetHysteria2Users(ctx context.Context, meteringReady, shapingReady bool) ([]Hysteria2User, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/hysteria2/users?metering_ready=%t&shaping_ready=%t", c.serverURL, c.nodeID, meteringReady, shapingReady)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create hysteria2 users request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get hysteria2 users request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("get hysteria2 users failed (status %d): %s", resp.StatusCode, string(body))
	}

	var payload json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode hysteria2 users: %w", err)
	}
	var users []Hysteria2User
	if err := json.Unmarshal(payload, &users); err == nil {
		return users, nil
	}
	// A control plane deployed before metering ignores the query parameter
	// and still returns an array of credential strings.
	var legacy []string
	if err := json.Unmarshal(payload, &legacy); err != nil {
		return nil, fmt.Errorf("decode legacy hysteria2 users: %w", err)
	}
	users = make([]Hysteria2User, 0, len(legacy))
	for _, id := range legacy {
		users = append(users, Hysteria2User{UUID: id})
	}
	return users, nil
}

func (c *APIClient) SendStats(ctx context.Context, batchID string, stats []TrafficStat, onlineUUIDs []string, onlineIPs map[string][]OnlineIP) error {
	if len(stats) > 0 && batchID == "" {
		return fmt.Errorf("stats with traffic require batch ID")
	}
	payload := StatsPayload{
		BatchID:     batchID,
		Traffic:     stats,
		OnlineUUIDs: onlineUUIDs,
		OnlineIPs:   onlineIPs,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal stats: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/nodes/%s/stats", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create stats request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("stats request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("stats failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	return nil
}

// TLSDomain is the domain/email an admin requested for this node via the
// panel's "Issue Certificate" action.
type TLSDomain struct {
	Domain   string `json:"domain"`
	Email    string `json:"email"`
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// GetTLSDomain fetches the TLS domain/email currently requested for this
// node, if any.
func (c *APIClient) GetTLSDomain(ctx context.Context) (TLSDomain, error) {
	url := fmt.Sprintf("%s/api/v1/nodes/%s/tls-domain", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return TLSDomain{}, fmt.Errorf("create tls domain request: %w", err)
	}
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TLSDomain{}, fmt.Errorf("get tls domain request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return TLSDomain{}, fmt.Errorf("get tls domain failed (status %d): %s", resp.StatusCode, string(body))
	}

	var td TLSDomain
	if err := json.NewDecoder(resp.Body).Decode(&td); err != nil {
		return TLSDomain{}, fmt.Errorf("decode tls domain: %w", err)
	}
	return td, nil
}

// ReportTLSCert reports the local file paths of a certificate this node-agent
// just obtained via ACME, so the server can wire them into this node's
// vmess_ws/trojan_tls inbounds.
func (c *APIClient) ReportTLSCert(ctx context.Context, certFile, keyFile string) error {
	body, err := json.Marshal(struct {
		CertFile string `json:"cert_file"`
		KeyFile  string `json:"key_file"`
	}{CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		return fmt.Errorf("marshal tls cert report: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/nodes/%s/tls-cert", c.serverURL, c.nodeID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create tls cert report request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Node-Key", c.apiKey)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("tls cert report request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("tls cert report failed (status %d): %s", resp.StatusCode, string(respBody))
	}

	return nil
}
