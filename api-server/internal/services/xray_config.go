package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sort"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proximavpn/proxima-vpn/pkg/devicebandwidth"
	"github.com/proximavpn/proxima-vpn/pkg/speedtier"
)

type XrayConfigService struct {
	db *pgxpool.Pool
}

func NewXrayConfigService(db *pgxpool.Pool) *XrayConfigService {
	return &XrayConfigService{db: db}
}

type xrayClient struct {
	ID    string `json:"id"`
	Flow  string `json:"flow,omitempty"`
	Email string `json:"email"`
	Level int    `json:"level"`
}

type xrayTrojanClient struct {
	Password string `json:"password"`
	Email    string `json:"email"`
	Level    int    `json:"level"`
}

type xrayRealitySettings struct {
	Dest        string   `json:"dest"`
	ServerNames []string `json:"serverNames"`
	PrivateKey  string   `json:"privateKey"`
	ShortIds    []string `json:"shortIds"`
}

type xrayTLSCertificate struct {
	CertificateFile string `json:"certificateFile"`
	KeyFile         string `json:"keyFile"`
}

type xrayTLSSettings struct {
	Certificates []xrayTLSCertificate `json:"certificates"`
}

type xrayWSSettings struct {
	Path string `json:"path"`
}

type xrayStreamSettings struct {
	Network         string               `json:"network"`
	Security        string               `json:"security"`
	RealitySettings *xrayRealitySettings `json:"realitySettings,omitempty"`
	TLSSettings     *xrayTLSSettings     `json:"tlsSettings,omitempty"`
	WSSettings      *xrayWSSettings      `json:"wsSettings,omitempty"`
}

type xraySniffing struct {
	Enabled      bool     `json:"enabled"`
	DestOverride []string `json:"destOverride"`
}

type xrayInboundSettings struct {
	Clients    []xrayClient `json:"clients"`
	Decryption string       `json:"decryption"`
}

type xrayTrojanInboundSettings struct {
	Clients []xrayTrojanClient `json:"clients"`
}

type xrayShadowsocksSettings struct {
	Method   string `json:"method"`
	Password string `json:"password"`
	Network  string `json:"network"`
}

type xrayVmessInboundSettings struct {
	Clients []xrayClient `json:"clients"`
}

type xrayDokodemoSettings struct {
	Address string `json:"address"`
}

type xrayInbound struct {
	Listen         string              `json:"listen,omitempty"`
	Port           int                 `json:"port"`
	Protocol       string              `json:"protocol"`
	Tag            string              `json:"tag"`
	Settings       json.RawMessage     `json:"settings"`
	StreamSettings *xrayStreamSettings `json:"streamSettings,omitempty"`
	Sniffing       *xraySniffing       `json:"sniffing,omitempty"`
}

type xrayPolicyLevel struct {
	StatsUserUplink   bool `json:"statsUserUplink"`
	StatsUserDownlink bool `json:"statsUserDownlink"`
	// Makes the dispatcher keep a live per-email map of source IPs with
	// last-seen times, readable over the stats API. Without it the only
	// concurrency signal is a byte counter, which cannot tell an idle
	// connection from a closed one.
	StatsUserOnline bool `json:"statsUserOnline"`
}

type xraySystemPolicy struct {
	StatsInboundUplink   bool `json:"statsInboundUplink"`
	StatsInboundDownlink bool `json:"statsInboundDownlink"`
}

type xrayPolicy struct {
	Levels map[string]xrayPolicyLevel `json:"levels"`
	System xraySystemPolicy           `json:"system"`
}

type xrayAPI struct {
	Tag      string   `json:"tag"`
	Services []string `json:"services"`
}

type xrayOutbound struct {
	Protocol string          `json:"protocol"`
	Tag      string          `json:"tag"`
	Settings json.RawMessage `json:"settings,omitempty"`
}

type xrayRoutingRule struct {
	Type        string   `json:"type"`
	InboundTag  []string `json:"inboundTag,omitempty"`
	User        []string `json:"user,omitempty"`
	OutboundTag string   `json:"outboundTag"`
}

type xrayRouting struct {
	Rules []xrayRoutingRule `json:"rules"`
}

type xrayLog struct {
	LogLevel string `json:"loglevel"`
}

type xrayConfig struct {
	Log         xrayLog          `json:"log"`
	Stats       struct{}         `json:"stats"`
	API         xrayAPI          `json:"api"`
	Policy      xrayPolicy       `json:"policy"`
	Inbounds    []xrayInbound    `json:"inbounds"`
	Outbounds   []xrayOutbound   `json:"outbounds"`
	Routing     xrayRouting      `json:"routing"`
	DeviceRates map[string]int64 `json:"proxima_device_rates,omitempty"`
}

type inboundRow struct {
	ID       string
	Protocol string
	Port     int
	Tag      string
	Settings json.RawMessage
	Enabled  bool
}

// ConfigUser is one client admitted by a node's generated config, tagged with
// the inbound it belongs to.
type ConfigUser struct {
	InboundTag string `json:"inbound_tag"`
	UUID       string `json:"uuid"`
	Email      string `json:"email"`
	Flow       string `json:"flow"`
	Level      uint32 `json:"level"`
}

// ConfigDigest fingerprints a node's config without transferring it.
// StructureHash covers the config with client lists emptied. Device egress
// declarations remain structural, forcing a full reload when admitted VLESS
// identities change; legacy non-VLESS client-only edits can still avoid one.
type ConfigDigest struct {
	Hash          string       `json:"hash"`
	StructureHash string       `json:"structure_hash"`
	UsersHash     string       `json:"users_hash"`
	Users         []ConfigUser `json:"users"`
}

// GenerateDigest builds the same config GenerateConfig would and returns only
// its fingerprint plus the user set it admits.
func (s *XrayConfigService) GenerateDigest(ctx context.Context, nodeID string) (ConfigDigest, error) {
	cfg, users, err := s.generate(ctx, nodeID)
	if err != nil {
		return ConfigDigest{}, err
	}

	sort.Slice(users, func(i, j int) bool {
		if users[i].InboundTag != users[j].InboundTag {
			return users[i].InboundTag < users[j].InboundTag
		}
		return users[i].Email < users[j].Email
	})

	configSum := sha256.Sum256(cfg)

	structure, err := stripClients(cfg)
	if err != nil {
		return ConfigDigest{}, fmt.Errorf("derive config structure: %w", err)
	}
	structureSum := sha256.Sum256(structure)

	// Hash the user set from its canonical (sorted) form so an unchanged set
	// always produces the same digest regardless of DB row order.
	userHasher := sha256.New()
	for _, u := range users {
		// hash.Hash.Write is documented never to return an error.
		_, _ = fmt.Fprintf(userHasher, "%s\x00%s\x00%s\x00%s\x00%d\n", u.InboundTag, u.UUID, u.Email, u.Flow, u.Level)
	}

	return ConfigDigest{
		Hash:          hex.EncodeToString(configSum[:]),
		StructureHash: hex.EncodeToString(structureSum[:]),
		UsersHash:     hex.EncodeToString(userHasher.Sum(nil)),
		Users:         users,
	}, nil
}

// stripClients re-renders a config with every inbound's client list emptied
// and the per-device egress topology removed. A device's SOCKS outbound and its
// exact user rule exist only because that device is admitted, so the agent
// installs them live with the user; Hash and UsersHash still cover them.
func stripClients(cfg []byte) ([]byte, error) {
	var full map[string]json.RawMessage
	if err := json.Unmarshal(cfg, &full); err != nil {
		return nil, err
	}
	if err := devicebandwidth.StripDeviceTopology(full); err != nil {
		return nil, err
	}

	raw, ok := full["inbounds"]
	if !ok {
		return json.Marshal(full)
	}

	var inbounds []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &inbounds); err != nil {
		return nil, err
	}

	for _, ib := range inbounds {
		settingsRaw, ok := ib["settings"]
		if !ok {
			continue
		}
		var settings map[string]json.RawMessage
		if err := json.Unmarshal(settingsRaw, &settings); err != nil {
			continue
		}
		if _, has := settings["clients"]; !has {
			continue
		}
		settings["clients"] = json.RawMessage(`[]`)
		cleaned, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		ib["settings"] = cleaned
	}

	stripped, err := json.Marshal(inbounds)
	if err != nil {
		return nil, err
	}
	full["inbounds"] = stripped

	return json.Marshal(full)
}

// GenerateConfig builds a full Xray JSON config for the given node.
func (s *XrayConfigService) GenerateConfig(ctx context.Context, nodeID string) ([]byte, error) {
	cfg, _, err := s.generate(ctx, nodeID)
	return cfg, err
}

// generate builds a node's Xray config and, alongside it, the flattened set of
// clients that config admits.
func (s *XrayConfigService) generate(ctx context.Context, nodeID string) ([]byte, []ConfigUser, error) {
	var realityPrivateKey, realityShortID string
	var tlsCertFile, tlsKeyFile *string
	var ssPassword *string
	var nodePort int
	var tierPort *int
	err := s.db.QueryRow(ctx,
		`SELECT port, tier_port, reality_private_key, reality_short_id, tls_cert_file, tls_key_file, ss_password FROM nodes WHERE id = $1`,
		nodeID,
	).Scan(&nodePort, &tierPort, &realityPrivateKey, &realityShortID, &tlsCertFile, &tlsKeyFile, &ssPassword)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch node details: %w", err)
	}

	ibRows, err := s.db.Query(ctx,
		`SELECT id, protocol, port, tag, settings, enabled FROM inbounds WHERE node_id = $1 AND enabled = true ORDER BY created_at`,
		nodeID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch inbounds: %w", err)
	}
	defer ibRows.Close()

	var dbInbounds []inboundRow
	for ibRows.Next() {
		var ib inboundRow
		if err := ibRows.Scan(&ib.ID, &ib.Protocol, &ib.Port, &ib.Tag, &ib.Settings, &ib.Enabled); err != nil {
			continue
		}
		dbInbounds = append(dbInbounds, ib)
	}

	rows, err := s.db.Query(ctx,
		`SELECT d.xray_uuid, p.speed_limit
		 FROM devices d
		 JOIN users u ON d.user_id = u.id
		 JOIN plans p ON u.plan_id = p.id
		 JOIN node_groups ng ON p.node_group_id = ng.id
		 JOIN node_group_nodes ngn ON ng.id = ngn.node_group_id
		 WHERE ngn.node_id = $1
		   AND u.is_active = true
		   AND u.status = 'active'
		   AND (u.plan_expires_at IS NULL OR u.plan_expires_at > NOW())
		   AND (p.traffic_limit IS NULL OR u.traffic_used < p.traffic_limit)
		   AND d.retired_at IS NULL AND NOT d.wireguard_only
		   AND (d.evicted_until IS NULL OR d.evicted_until <= NOW())
		 ORDER BY d.xray_uuid`,
		nodeID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch clients: %w", err)
	}
	defer rows.Close()

	// All devices are admitted on the main VLESS Reality inbounds, including
	// fixed-chain relays that use the main port. Limited devices also keep their
	// tier-specific endpoints for saved subscription compatibility. Every VLESS
	// identity routes through local device egress, even while unlimited, so live
	// sessions cannot bypass a later plan downgrade. Limited devices never
	// receive shared vmess/trojan/ss credentials.
	var vlessClients []xrayClient
	var vmessClients []xrayClient
	var trojanClients []xrayTrojanClient
	tierVless := map[int][]xrayClient{}
	deviceRates := map[string]int64{}
	policyLevels := map[string]xrayPolicyLevel{
		"0": {StatsUserUplink: true, StatsUserDownlink: true, StatsUserOnline: true},
	}

	for rows.Next() {
		var uuid string
		var speedLimit *int64

		if err := rows.Scan(&uuid, &speedLimit); err != nil {
			return nil, nil, fmt.Errorf("scan client: %w", err)
		}

		client := xrayClient{
			ID:    uuid,
			Flow:  "xtls-rprx-vision",
			Email: uuid + "@proxima",
			Level: 0,
		}
		vlessClients = append(vlessClients, client)
		if speedLimit != nil && *speedLimit > 0 {
			deviceRates[uuid] = *speedLimit
			addCompatibilityTierClient(tierVless, *speedLimit, client)
			continue
		}
		deviceRates[uuid] = 0

		vmessClients = append(vmessClients, xrayClient{
			ID:    uuid,
			Email: uuid + "@proxima-vmess",
			Level: 0,
		})

		trojanClients = append(trojanClients, xrayTrojanClient{
			Password: uuid,
			Email:    uuid + "@proxima-trojan",
			Level:    0,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read clients: %w", err)
	}

	if vlessClients == nil {
		vlessClients = []xrayClient{}
	}
	if vmessClients == nil {
		vmessClients = []xrayClient{}
	}
	if trojanClients == nil {
		trojanClients = []xrayTrojanClient{}
	}

	// Reality parameters for the speed-tier inbounds mirror the main VLESS
	// Reality inbound (falling back to sane defaults).
	tierDest, tierServerNames := tierRealityParameters(dbInbounds)

	apiSettings, _ := json.Marshal(xrayDokodemoSettings{
		Address: "127.0.0.1",
	})
	inbounds := []xrayInbound{
		{
			Listen:   "127.0.0.1",
			Port:     10085,
			Protocol: "dokodemo-door",
			Tag:      "api",
			Settings: apiSettings,
		},
	}

	if len(dbInbounds) > 0 {
		for _, ib := range dbInbounds {
			xrayIb, err := s.buildInbound(ib, vlessClients, vmessClients, trojanClients, realityPrivateKey, realityShortID, tlsCertFile, tlsKeyFile)
			if err != nil {
				// Most commonly a vmess_ws/trojan_tls inbound waiting on a TLS
				// cert the admin hasn't issued yet (see IssueCertificate in
				// handlers/admin_node.go and the node-agent tls poll loop) -
				// log it instead of dropping it silently, so a misconfigured
				// inbound doesn't just vanish from the running config with no
				// trace.
				log.Printf("xray config: skipping inbound %s (%s) on node %s: %v", ib.Tag, ib.Protocol, nodeID, err)
				continue
			}
			inbounds = append(inbounds, *xrayIb)
		}
	} else {
		inbounds = append(inbounds, s.buildLegacyInbounds(nodePort, vlessClients, vmessClients, trojanClients, realityPrivateKey, realityShortID, tlsCertFile, tlsKeyFile, ssPassword)...)
	}

	// Native WireGuard and Hysteria2 enforce their own plan rates. An Exit
	// dedicated to them must not open a VLESS port just because a plan has a cap.
	if len(dbInbounds) > 0 && !slices.ContainsFunc(dbInbounds, func(ib inboundRow) bool {
		return ib.Protocol != "wireguard" && ib.Protocol != "hysteria2"
	}) {
		tierVless, deviceRates = nil, nil
	}

	// Append one dedicated VLESS Reality inbound per speed tier. Iterate in a
	// stable (sorted) order so the generated config is deterministic and the
	// node agent does not needlessly restart Xray on every poll.
	tierMbps := make([]int, 0, len(tierVless))
	for mbps := range tierVless {
		tierMbps = append(tierMbps, mbps)
	}
	sort.Ints(tierMbps)
	for _, mbps := range tierMbps {
		tier := s.buildTierVlessInbound(
			speedtier.TierPort(nodePort, tierPort, mbps),
			speedtier.Tag(mbps),
			tierVless[mbps],
			realityPrivateKey, realityShortID, tierDest, tierServerNames,
		)
		inbounds, err = appendCompatibilityTierInbound(inbounds, tier)
		if err != nil {
			return nil, nil, fmt.Errorf("compatibility tier %d: %w", mbps, err)
		}
	}

	cfg := xrayConfig{
		Log:   xrayLog{LogLevel: "warning"},
		Stats: struct{}{},
		API: xrayAPI{
			Tag: "api",
			// RoutingService lets the agent replace routing rules in place when
			// a device is admitted or revoked, alongside HandlerService's live
			// user and outbound edits, so admissions never restart Xray.
			Services: []string{"StatsService", "HandlerService", "RoutingService"},
		},
		Policy: xrayPolicy{
			Levels: policyLevels,
			System: xraySystemPolicy{
				StatsInboundUplink:   true,
				StatsInboundDownlink: true,
			},
		},
		Inbounds:    inbounds,
		DeviceRates: deviceRates,
	}

	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal xray config: %w", err)
	}
	out, err = WithDeviceEgressRouting(out)
	if err != nil {
		return nil, nil, fmt.Errorf("declare device egress: %w", err)
	}
	return out, vlessUsersOf(inbounds), nil
}

// vlessUsersOf flattens the clients of every VLESS inbound in a generated
// config, deriving the digest's user set from the config itself so the two
// cannot drift. VLESS only, because it is the sole protocol the agent can
// provision incrementally; every admitted device lands on some VLESS inbound,
// and a node with none yields an empty set so user changes read as structural
// and fall back to a restart.
func vlessUsersOf(inbounds []xrayInbound) []ConfigUser {
	users := make([]ConfigUser, 0)
	for _, ib := range inbounds {
		if ib.Protocol != "vless" {
			continue
		}
		var settings xrayInboundSettings
		if err := json.Unmarshal(ib.Settings, &settings); err != nil {
			continue
		}
		for _, c := range settings.Clients {
			users = append(users, ConfigUser{
				InboundTag: ib.Tag,
				UUID:       c.ID,
				Email:      c.Email,
				Flow:       c.Flow,
				Level:      uint32(c.Level),
			})
		}
	}
	return users
}

func (s *XrayConfigService) buildInbound(
	ib inboundRow,
	vlessClients []xrayClient,
	vmessClients []xrayClient,
	trojanClients []xrayTrojanClient,
	realityPrivateKey, realityShortID string,
	tlsCertFile, tlsKeyFile *string,
) (*xrayInbound, error) {
	switch ib.Protocol {
	case "vless_reality":
		return s.buildVlessReality(ib, vlessClients, realityPrivateKey, realityShortID)
	case "vmess_ws":
		return s.buildVmessWS(ib, vmessClients, tlsCertFile, tlsKeyFile)
	case "trojan_tls":
		return s.buildTrojanTLS(ib, trojanClients, tlsCertFile, tlsKeyFile)
	case "shadowsocks":
		return s.buildShadowsocks(ib)
	default:
		return nil, fmt.Errorf("unsupported protocol: %s", ib.Protocol)
	}
}

func (s *XrayConfigService) buildVlessReality(ib inboundRow, clients []xrayClient, privateKey, shortID string) (*xrayInbound, error) {
	dest, serverNames := realityParameters(ib.Settings)

	inboundSettings, _ := json.Marshal(xrayInboundSettings{
		Clients:    clients,
		Decryption: "none",
	})

	return &xrayInbound{
		Port:     ib.Port,
		Protocol: "vless",
		Tag:      ib.Tag,
		Settings: inboundSettings,
		StreamSettings: &xrayStreamSettings{
			Network:         "tcp",
			Security:        "reality",
			RealitySettings: newXrayRealitySettings(dest, serverNames, realityKeys{privateKey, shortID}),
		},
		Sniffing: &xraySniffing{
			Enabled:      true,
			DestOverride: []string{"http", "tls"},
		},
	}, nil
}

// buildTierVlessInbound preserves the dedicated VLESS Reality endpoint for a
// speed tier. Routing uses each client's authenticated email to select its own
// device egress limiter; the tier's port is no longer the enforcement boundary.
func (s *XrayConfigService) buildTierVlessInbound(
	port int,
	tag string,
	clients []xrayClient,
	privateKey, shortID, dest string,
	serverNames []string,
) xrayInbound {
	if clients == nil {
		clients = []xrayClient{}
	}
	settings, _ := json.Marshal(xrayInboundSettings{
		Clients:    clients,
		Decryption: "none",
	})

	return xrayInbound{
		Port:     port,
		Protocol: "vless",
		Tag:      tag,
		Settings: settings,
		StreamSettings: &xrayStreamSettings{
			Network:         "tcp",
			Security:        "reality",
			RealitySettings: newXrayRealitySettings(dest, serverNames, realityKeys{privateKey, shortID}),
		},
		Sniffing: &xraySniffing{
			Enabled:      true,
			DestOverride: []string{"http", "tls"},
		},
	}
}

// Defaults for inbounds saved without these settings. Subscriptions publish
// the values below, so clients always match what the server runs.
const (
	DefaultVmessWSPath       = "/vmess"
	DefaultShadowsocksMethod = "2022-blake3-aes-128-gcm"
)

// VmessWSPath is the WebSocket path a vmess_ws inbound serves.
func VmessWSPath(settings json.RawMessage) string {
	var s struct {
		WSPath string `json:"ws_path"`
	}
	if err := json.Unmarshal(settings, &s); err != nil || s.WSPath == "" {
		return DefaultVmessWSPath
	}
	return s.WSPath
}

// ShadowsocksMethod is the cipher a shadowsocks inbound serves.
func ShadowsocksMethod(settings json.RawMessage) string {
	var s struct {
		Method string `json:"method"`
	}
	if err := json.Unmarshal(settings, &s); err != nil || s.Method == "" {
		return DefaultShadowsocksMethod
	}
	return s.Method
}

func (s *XrayConfigService) buildVmessWS(ib inboundRow, clients []xrayClient, tlsCertFile, tlsKeyFile *string) (*xrayInbound, error) {
	if tlsCertFile == nil || tlsKeyFile == nil || *tlsCertFile == "" || *tlsKeyFile == "" {
		return nil, fmt.Errorf("vmess_ws requires TLS certificates")
	}

	vmessSettings, _ := json.Marshal(xrayVmessInboundSettings{
		Clients: clients,
	})

	return &xrayInbound{
		Port:     ib.Port,
		Protocol: "vmess",
		Tag:      ib.Tag,
		Settings: vmessSettings,
		StreamSettings: &xrayStreamSettings{
			Network:  "ws",
			Security: "tls",
			TLSSettings: &xrayTLSSettings{
				Certificates: []xrayTLSCertificate{
					{CertificateFile: *tlsCertFile, KeyFile: *tlsKeyFile},
				},
			},
			WSSettings: &xrayWSSettings{
				Path: VmessWSPath(ib.Settings),
			},
		},
		Sniffing: &xraySniffing{
			Enabled:      true,
			DestOverride: []string{"http", "tls"},
		},
	}, nil
}

func (s *XrayConfigService) buildTrojanTLS(ib inboundRow, clients []xrayTrojanClient, tlsCertFile, tlsKeyFile *string) (*xrayInbound, error) {
	if tlsCertFile == nil || tlsKeyFile == nil || *tlsCertFile == "" || *tlsKeyFile == "" {
		return nil, fmt.Errorf("trojan_tls requires TLS certificates")
	}

	trojanSettings, _ := json.Marshal(xrayTrojanInboundSettings{
		Clients: clients,
	})

	return &xrayInbound{
		Port:     ib.Port,
		Protocol: "trojan",
		Tag:      ib.Tag,
		Settings: trojanSettings,
		StreamSettings: &xrayStreamSettings{
			Network:  "tcp",
			Security: "tls",
			TLSSettings: &xrayTLSSettings{
				Certificates: []xrayTLSCertificate{
					{CertificateFile: *tlsCertFile, KeyFile: *tlsKeyFile},
				},
			},
		},
		Sniffing: &xraySniffing{
			Enabled:      true,
			DestOverride: []string{"http", "tls"},
		},
	}, nil
}

func (s *XrayConfigService) buildShadowsocks(ib inboundRow) (*xrayInbound, error) {
	var settings struct {
		Method   string `json:"method"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(ib.Settings, &settings); err != nil {
		return nil, fmt.Errorf("invalid shadowsocks settings: %w", err)
	}
	settings.Method = ShadowsocksMethod(ib.Settings)
	if settings.Password == "" {
		return nil, fmt.Errorf("shadowsocks requires a password in settings")
	}

	ssSettings, _ := json.Marshal(xrayShadowsocksSettings{
		Method:   settings.Method,
		Password: settings.Password,
		Network:  "tcp,udp",
	})

	return &xrayInbound{
		Port:     ib.Port,
		Protocol: "shadowsocks",
		Tag:      ib.Tag,
		Settings: ssSettings,
		Sniffing: &xraySniffing{
			Enabled:      true,
			DestOverride: []string{"http", "tls"},
		},
	}, nil
}

func (s *XrayConfigService) buildLegacyInbounds(
	port int,
	vlessClients []xrayClient,
	vmessClients []xrayClient,
	trojanClients []xrayTrojanClient,
	realityPrivateKey, realityShortID string,
	tlsCertFile, tlsKeyFile *string,
	ssPassword *string,
) []xrayInbound {
	vlessSettings, _ := json.Marshal(xrayInboundSettings{
		Clients:    vlessClients,
		Decryption: "none",
	})

	result := []xrayInbound{
		{
			Port:     port,
			Protocol: "vless",
			Tag:      "vless-reality",
			Settings: vlessSettings,
			StreamSettings: &xrayStreamSettings{
				Network:         "tcp",
				Security:        "reality",
				RealitySettings: newXrayRealitySettings(defaultRealityDest, []string{"www.cloudflare.com"}, realityKeys{realityPrivateKey, realityShortID}),
			},
			Sniffing: &xraySniffing{
				Enabled:      true,
				DestOverride: []string{"http", "tls"},
			},
		},
	}

	hasTLS := tlsCertFile != nil && tlsKeyFile != nil && *tlsCertFile != "" && *tlsKeyFile != ""
	if hasTLS {
		tlsCerts := []xrayTLSCertificate{
			{CertificateFile: *tlsCertFile, KeyFile: *tlsKeyFile},
		}

		vmessSettings, _ := json.Marshal(xrayVmessInboundSettings{
			Clients: vmessClients,
		})
		result = append(result, xrayInbound{
			Port:     8443,
			Protocol: "vmess",
			Tag:      "vmess-ws-tls",
			Settings: vmessSettings,
			StreamSettings: &xrayStreamSettings{
				Network:  "ws",
				Security: "tls",
				TLSSettings: &xrayTLSSettings{
					Certificates: tlsCerts,
				},
				WSSettings: &xrayWSSettings{
					Path: "/vmess",
				},
			},
			Sniffing: &xraySniffing{
				Enabled:      true,
				DestOverride: []string{"http", "tls"},
			},
		})

		trojanSettings, _ := json.Marshal(xrayTrojanInboundSettings{
			Clients: trojanClients,
		})
		result = append(result, xrayInbound{
			Port:     2083,
			Protocol: "trojan",
			Tag:      "trojan-tls",
			Settings: trojanSettings,
			StreamSettings: &xrayStreamSettings{
				Network:  "tcp",
				Security: "tls",
				TLSSettings: &xrayTLSSettings{
					Certificates: tlsCerts,
				},
			},
			Sniffing: &xraySniffing{
				Enabled:      true,
				DestOverride: []string{"http", "tls"},
			},
		})
	}

	if ssPassword != nil && *ssPassword != "" {
		ssSettings, _ := json.Marshal(xrayShadowsocksSettings{
			Method:   "2022-blake3-aes-128-gcm",
			Password: *ssPassword,
			Network:  "tcp,udp",
		})
		result = append(result, xrayInbound{
			Port:     8388,
			Protocol: "shadowsocks",
			Tag:      "ss",
			Settings: ssSettings,
			Sniffing: &xraySniffing{
				Enabled:      true,
				DestOverride: []string{"http", "tls"},
			},
		})
	}

	return result
}
