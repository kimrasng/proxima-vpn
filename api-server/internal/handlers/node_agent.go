package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proximavpn/proxima-vpn/api-server/internal/metrics"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
	"github.com/proximavpn/proxima-vpn/pkg/nodeprov"
	"github.com/redis/go-redis/v9"
)

type NodeAgentHandler struct {
	db            *pgxpool.Pool
	redis         *redis.Client
	xrayConfigSvc *services.XrayConfigService
	activity      *services.ActivityService
	managedDNS    services.ManagedEntryDNSIntentConfig
}

func NewNodeAgentHandler(db *pgxpool.Pool, rdb *redis.Client, managedDNS services.ManagedEntryDNSIntentConfig) *NodeAgentHandler {
	return &NodeAgentHandler{
		db:            db,
		redis:         rdb,
		xrayConfigSvc: services.NewXrayConfigService(db),
		activity:      services.NewActivityService(db),
		managedDNS:    managedDNS,
	}
}

type registerNodeRequest struct {
	RegToken    string `json:"reg_token"`
	IP          string `json:"ip"`
	Port        int    `json:"port"`
	XrayVersion string `json:"xray_version"`
	Name        string `json:"name"`
	Country     string `json:"country"`
	Region      string `json:"region"`
}

type registerNodeResponse struct {
	NodeID string `json:"node_id"`
	APIKey string `json:"api_key"`
}

func (h *NodeAgentHandler) Register(c *fiber.Ctx) error {
	var req registerNodeRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "invalid request body",
		})
	}

	if req.RegToken == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "reg_token is required",
		})
	}
	ctx := context.Background()
	apiKey := crypto.GenerateAPIKey()
	realityPrivateKey, realityPublicKey, err := crypto.GenerateRealityKeypair()
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to generate reality keys",
		})
	}
	realityShortID := crypto.GenerateRealityShortID()

	tx, err := h.db.Begin(ctx)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to start registration",
		})
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var nodeID string
	err = tx.QueryRow(ctx,
		`SELECT id::text
		 FROM nodes
		 WHERE reg_token = $1 AND status = 'pending'`,
		req.RegToken,
	).Scan(&nodeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": "invalid registration token",
		})
	}
	groupRows, err := tx.Query(ctx,
		`SELECT ng.id::text
		 FROM node_groups ng
		 JOIN node_group_nodes ngn ON ngn.node_group_id = ng.id
		 WHERE ngn.node_id = $1
		 ORDER BY ng.id
		 FOR UPDATE OF ng`,
		nodeID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to lock node groups",
		})
	}
	for groupRows.Next() {
		var groupID string
		if err := groupRows.Scan(&groupID); err != nil {
			groupRows.Close()
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "failed to lock node groups",
			})
		}
	}
	groupRows.Close()
	if err := groupRows.Err(); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to lock node groups",
		})
	}

	var provisionedName, provisionedCountry, provisionedRegion string
	err = tx.QueryRow(ctx,
		`SELECT name, country, region
		 FROM nodes
		 WHERE id = $1 AND reg_token = $2 AND status = 'pending'
		 FOR UPDATE`,
		nodeID, req.RegToken,
	).Scan(&provisionedName, &provisionedCountry, &provisionedRegion)
	if errors.Is(err, pgx.ErrNoRows) {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": "invalid registration token",
		})
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to validate registration token",
		})
	}

	// Operator intent beats agent autodetection; the agent value is the fallback.
	// "pending" is GenerateToken's marker for "no name chosen", not a real name.
	name := provisionedName
	if name == "" || name == "pending" {
		name = req.Name
	}
	country := provisionedCountry
	if country == "" {
		country = req.Country
	}
	region := provisionedRegion
	if region == "" {
		region = req.Region
	}

	_, err = tx.Exec(
		ctx,
		`UPDATE nodes
		 SET name = $1, ip = $2::inet, port = $3, xray_version = $4,
		     country = $5, region = $6, api_key = $7, reg_token = NULL, status = 'offline',
		     status_changed_at = NOW(),
		     reality_private_key = COALESCE(NULLIF(reality_private_key, ''), $8),
		     reality_public_key  = COALESCE(NULLIF(reality_public_key, ''), $9),
		     reality_short_id    = COALESCE(NULLIF(reality_short_id, ''), $10)
		 WHERE id = $11`,
		name, req.IP, req.Port, req.XrayVersion,
		country, region, apiKey,
		realityPrivateKey, realityPublicKey, realityShortID, nodeID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to register node",
		})
	}

	var chainID string
	err = tx.QueryRow(ctx,
		`SELECT id::text
		 FROM node_chains
		 WHERE exit_node_id = $1 AND relay_pool_id IS NULL AND entry_node_id IS NULL
		 ORDER BY created_at, id
		 LIMIT 1
		 FOR UPDATE`,
		nodeID,
	).Scan(&chainID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx,
			`INSERT INTO node_chains (name, relay_pool_id, exit_node_id, exit_port, transport)
			 VALUES ($1, NULL, $2, $3, 'tcp_udp')
			 RETURNING id::text`,
			name, nodeID, req.Port,
		).Scan(&chainID)
	} else if err == nil {
		_, err = tx.Exec(ctx,
			`UPDATE node_chains
			 SET name = $1, exit_port = $2, transport = 'tcp_udp'
			 WHERE id = $3`,
			name, req.Port, chainID,
		)
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to synchronize node chain",
		})
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM node_chains
		 WHERE exit_node_id = $1 AND relay_pool_id IS NULL AND entry_node_id IS NULL AND id <> $2`,
		nodeID, chainID,
	); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to synchronize node chain",
		})
	}

	// Groups the node already belongs to were pointed at nothing until the chain
	// existed, so attach it to them now.
	if _, err := tx.Exec(
		ctx,
		`INSERT INTO node_group_chains (node_group_id, chain_id)
		 SELECT ngn.node_group_id, $2
		 FROM node_group_nodes ngn
		 WHERE ngn.node_id = $1
		 ON CONFLICT DO NOTHING`,
		nodeID, chainID,
	); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to attach node chain to groups",
		})
	}
	if h.managedDNS.Enabled {
		locked, err := services.LockRealityNode(ctx, tx, nodeID)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to register node"})
		}
		if err := services.EnsureManagedEntryDNSIntent(ctx, tx, locked, h.managedDNS); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to register node"})
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to commit registration",
		})
	}

	h.activity.Log(ctx, services.Record{
		EventType:  services.EventNodeRegistered,
		Severity:   services.SeveritySuccess,
		ActorType:  "node",
		ActorID:    nodeID,
		ActorLabel: name,
		TargetType: "node",
		TargetID:   nodeID,
		Detail: map[string]any{
			"node":    name,
			"country": country,
			"region":  region,
		},
	})

	return c.JSON(registerNodeResponse{
		NodeID: nodeID,
		APIKey: apiKey,
	})
}

// Unregister deletes this node's own record from the panel database,
// authenticated with the node's own API key rather than an admin JWT. Called
// by `node-agent unregister` (node-agent/cmd/main.go), which
// scripts/uninstall.sh runs before removing the local install, so
// uninstalling a node from the server also removes it from the panel instead
// of leaving a stale entry that has to be deleted by hand. DELETE FROM nodes
// cascades to node_group_nodes/inbounds/traffic_logs (see
// database/schema.go), so this is a complete teardown, matching
// AdminNodeHandler.DeleteNode's admin-initiated equivalent.
func (h *NodeAgentHandler) Unregister(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	name, err := services.DeleteNodeWithManagedDNS(c.UserContext(), h.db, nodeID)
	if err != nil {
		var nodeError *services.RealitySNIError
		if (errors.As(err, &nodeError) && nodeError.Kind == services.RealitySNIMissingNode) || errors.Is(err, pgx.ErrNoRows) {
			return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
				"error": "node not found",
			})
		}
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to unregister node",
		})
	}

	h.activity.Log(context.Background(), services.Record{
		EventType:  services.EventNodeUnregistered,
		Severity:   services.SeverityWarning,
		ActorType:  "node",
		ActorID:    nodeID,
		ActorLabel: name,
		TargetType: "node",
		TargetID:   nodeID,
		Detail:     map[string]any{"node": name},
	})

	return c.JSON(fiber.Map{"message": "node unregistered"})
}

func (h *NodeAgentHandler) Config(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	configJSON, err := h.xrayConfigSvc.GenerateConfig(context.Background(), nodeID)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to generate config",
		})
	}

	c.Set("Content-Type", "application/json")
	return c.Send(configJSON)
}

// ConfigDigest returns a fingerprint of the node's config so an unchanged agent
// need not download the whole document every poll.
func (h *NodeAgentHandler) ConfigDigest(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	digest, err := h.xrayConfigSvc.GenerateDigest(context.Background(), nodeID)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to generate config digest",
		})
	}

	return c.JSON(digest)
}

// SyncConnectionHistoryBindings runs only on the authenticated private history
// config route. Labels come from actual generated clients, not suffix parsing.
// Credential generations are hashed; neither secrets nor manifests are logged.
func (h *NodeAgentHandler) SyncConnectionHistoryBindings(c *fiber.Ctx) error {
	nodeID, err := historyNode(c)
	if err != nil {
		return err
	}
	ctx := c.UserContext()
	service := services.NewConnectionHistoryService(h.db)
	cfg, err := service.Config(ctx, nodeID)
	if err != nil {
		return historyResponse(c, nil, err)
	}
	desired, err := h.connectionHistoryBindings(ctx, nodeID)
	if err != nil {
		return historyResponse(c, nil, err)
	}
	if _, err := service.ReconcileBindings(ctx, nodeID, cfg.Revision, desired); err != nil {
		return historyResponse(c, nil, err)
	}
	return c.Next()
}

func (h *NodeAgentHandler) connectionHistoryBindings(ctx context.Context, nodeID string) ([]services.ConnectionHistoryBindingSpec, error) {
	var role nodeprov.Role
	if err := h.db.QueryRow(ctx, `SELECT role FROM nodes WHERE id=$1`, nodeID).Scan(&role); err != nil {
		return nil, err
	}
	if !role.Exits() {
		return []services.ConnectionHistoryBindingSpec{}, nil
	}
	type device struct {
		id, user, name, email, uuid string
	}
	rows, err := h.db.Query(ctx, `SELECT d.id::text,d.user_id::text,d.name,u.email,d.xray_uuid
 FROM devices d JOIN users u ON u.id=d.user_id`)
	if err != nil {
		return nil, err
	}
	devices := map[string]device{}
	for rows.Next() {
		var d device
		if err := rows.Scan(&d.id, &d.user, &d.name, &d.email, &d.uuid); err != nil {
			rows.Close()
			return nil, err
		}
		devices[d.uuid] = d
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	desired := []services.ConnectionHistoryBindingSpec{}
	add := func(runtime, tag, kind, label, generation string, d *device) {
		b := services.ConnectionHistoryBindingSpec{Binding: nodeprov.HistoryBinding{
			Runtime: runtime, InboundTag: tag, LabelKind: kind, Label: label, Kind: "shared",
		}}
		digest := sha256.Sum256([]byte(generation))
		b.Generation = hex.EncodeToString(digest[:])
		if d != nil {
			b.Binding.Kind = "device"
			b.Owner = services.ConnectionHistoryBindingOwner{
				UserID: &d.user, DeviceID: &d.id, UserSnapshot: &d.email, DeviceSnapshot: &d.name,
			}
		}
		desired = append(desired, b)
	}
	raw, err := h.xrayConfigSvc.GenerateConfig(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	var generated struct {
		Inbounds []struct {
			Tag      string `json:"tag"`
			Protocol string `json:"protocol"`
			Settings struct {
				Method   string `json:"method"`
				Password string `json:"password"`
				Clients  []struct {
					ID       string `json:"id"`
					Password string `json:"password"`
					Email    string `json:"email"`
				} `json:"clients"`
			} `json:"settings"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(raw, &generated); err != nil {
		return nil, err
	}
	for _, ib := range generated.Inbounds {
		switch ib.Protocol {
		case "vless", "vmess", "trojan":
			for _, user := range ib.Settings.Clients {
				credential := user.ID
				if ib.Protocol == "trojan" {
					credential = user.Password
				}
				if d, ok := devices[credential]; ok && user.Email != "" {
					add("xray", ib.Tag, "xray_email", user.Email, credential, &d)
				}
			}
		case "shadowsocks":
			add("xray", ib.Tag, "shared_inbound", ib.Tag, ib.Settings.Method+"\x00"+ib.Settings.Password, nil)
		}
	}
	// Use the same device selection as the credential endpoints. The heartbeat
	// binds metering and shaping to the applied generation for this protocol.
	rows, err = h.db.Query(ctx, `SELECT DISTINCT ON (ib.protocol) ib.protocol,
 COALESCE(n.metered_inbounds->>ib.id::text = n.applied_inbounds->>ib.id::text, false),
 COALESCE(n.shaped_inbounds->>ib.id::text = n.applied_inbounds->>ib.id::text, false)
 FROM inbounds ib JOIN nodes n ON n.id=ib.node_id
 WHERE ib.node_id=$1 AND ib.enabled AND ib.protocol IN ('hysteria2','wireguard')
 ORDER BY ib.protocol, ib.created_at`, nodeID)
	if err != nil {
		return nil, err
	}
	type inboundPolicy struct {
		Protocol        string
		Metered, Shaped bool
	}
	policies, err := pgx.CollectRows(rows, pgx.RowToStructByPos[inboundPolicy])
	if err != nil {
		return nil, err
	}
	for _, policy := range policies {
		admission := auxiliaryAdmission{legacy: !policy.Metered, metering: policy.Metered, shaping: policy.Shaped}
		switch policy.Protocol {
		case "hysteria2":
			users, err := h.hysteria2Users(ctx, nodeID, admission)
			if err != nil {
				return nil, err
			}
			for _, user := range users {
				if d, ok := devices[user.UUID]; ok {
					add("hysteria2", "hysteria2", "hysteria_auth_id", d.uuid, d.uuid, &d)
				}
			}
		case "wireguard":
			peers, err := h.wireGuardPeers(ctx, nodeID, admission)
			if err != nil {
				return nil, err
			}
			for _, peer := range peers {
				if d, ok := devices[peer.UUID]; ok {
					add("wireguard", "wg0", "wg_public_key", peer.PublicKey, peer.PublicKey, &d)
				}
			}
		}
	}
	// The legacy node-wide Hysteria password has no proven per-device owner.
	// Without an authenticated public label it deliberately remains unknown.
	return desired, nil
}

type heartbeatRequest struct {
	CPUUsage        float64           `json:"cpu_usage"`
	MemoryUsage     float64           `json:"memory_usage"`
	DiskUsage       float64           `json:"disk_usage"`
	LoadAvg         float64           `json:"load_avg"`
	NetworkIn       float64           `json:"network_in"`
	NetworkOut      float64           `json:"network_out"`
	XrayVersion     string            `json:"xray_version"`
	ConfigHash      string            `json:"config_hash"`
	XrayRunning     bool              `json:"xray_running"`
	AppliedInbounds map[string]string `json:"applied_inbounds"`
	MeteredInbounds map[string]string `json:"metered_inbounds"`
	ShapedInbounds  map[string]string `json:"shaped_inbounds"`
	// A node that cannot run tc serves speed-limited users at full rate. It
	// stays otherwise healthy, so the panel has to carry the bad news.
	ShapingMode  string `json:"shaping_mode"`
	ShapingOK    bool   `json:"shaping_ok"`
	ShapingTiers int    `json:"shaping_tiers"`
	ShapingError string `json:"shaping_error"`
	// The forwarding policy the agent has installed and its last
	// reconciliation error. Empty from agents that predate policy reporting;
	// those keep whatever was stored (NULL), which the panel shows as unknown.
	PolicyFingerprint string `json:"policy_fingerprint"`
	PolicyError       string `json:"policy_error"`
	// Per-route forwarded bytes since the previous heartbeat (Entries only).
	RouteTraffic      []nodeprov.RouteTraffic   `json:"route_traffic"`
	RelayFlows        *nodeprov.RelayFlowReport `json:"relay_flows"`
	TunnelReport      *nodeprov.TunnelReport    `json:"tunnel_report"`
	ConnectionLogging json.RawMessage           `json:"connection_logging"`
}

func (h *NodeAgentHandler) Heartbeat(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	var req heartbeatRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "invalid request body",
		})
	}

	if len(req.ConnectionLogging) > 0 && string(req.ConnectionLogging) != "null" {
		status, err := services.DecodeConnectionHistoryStatus(req.ConnectionLogging)
		if err == nil {
			err = services.NewConnectionHistoryService(h.db).RecordStatus(c.UserContext(), nodeID, status)
		}
		if err != nil {
			return historyResponse(c, nil, err)
		}
	}

	_, err := h.db.Exec(
		context.Background(),
		`UPDATE nodes
		 SET cpu_usage = $1, memory_usage = $2, disk_usage = $3, load_avg = $4,
		     network_in = $5, network_out = $6, last_seen = NOW(), status = 'online',
		     xray_version = COALESCE(NULLIF($7, ''), xray_version),
		     config_hash = $8, xray_running = $9,
		     applied_inbounds = CASE WHEN jsonb_typeof($17::jsonb) = 'object' THEN $17::jsonb ELSE '{}'::jsonb END,
		     metered_inbounds = CASE WHEN jsonb_typeof($18::jsonb) = 'object' THEN $18::jsonb ELSE '{}'::jsonb END,
		     shaped_inbounds = CASE WHEN jsonb_typeof($19::jsonb) = 'object' THEN $19::jsonb ELSE '{}'::jsonb END,
		     shaping_ok = $10, shaping_tiers = $11, shaping_error = $12, shaping_mode = $14,
		     policy_fingerprint = COALESCE(NULLIF($15, ''), policy_fingerprint),
		     policy_error = CASE WHEN $15 = '' AND $16 = '' THEN policy_error ELSE NULLIF($16, '') END,
		     policy_reported_at = CASE WHEN $15 = '' AND $16 = '' THEN policy_reported_at ELSE NOW() END,
		     -- Only on the offline -> online edge: stamping every heartbeat
		     -- would make the age of the current state always read as seconds.
		     status_changed_at = CASE
		       WHEN status <> 'online' THEN NOW() ELSE status_changed_at
		     END
		 WHERE id = $13`,
		req.CPUUsage, req.MemoryUsage, req.DiskUsage, req.LoadAvg,
		req.NetworkIn, req.NetworkOut, req.XrayVersion,
		req.ConfigHash, req.XrayRunning,
		req.ShapingOK, req.ShapingTiers, req.ShapingError, nodeID, req.ShapingMode,
		req.PolicyFingerprint, req.PolicyError, req.AppliedInbounds, req.MeteredInbounds, req.ShapedInbounds,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to update heartbeat",
		})
	}

	_, err = h.db.Exec(
		context.Background(),
		`INSERT INTO node_metrics_history
		 (node_id, cpu_usage, memory_usage, disk_usage, load_avg, network_in, network_out)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		nodeID, req.CPUUsage, req.MemoryUsage, req.DiskUsage, req.LoadAvg,
		req.NetworkIn, req.NetworkOut,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to record metrics history",
		})
	}

	metrics.NodeCPUUsage.WithLabelValues(nodeID).Set(req.CPUUsage)
	metrics.NodeMemoryUsage.WithLabelValues(nodeID).Set(req.MemoryUsage)

	// Per-route traffic is diagnostic. Failing the heartbeat over it would
	// make the agent retry while the node already counts as online, and
	// replaying the same deltas would double them, so a storage error is
	// only logged.
	if len(req.RouteTraffic) > 0 {
		if err := services.RecordRouteTraffic(context.Background(), h.db, nodeID, req.RouteTraffic); err != nil {
			log.Printf("node %s: %v", nodeID, err)
		}
	}

	if req.TunnelReport != nil {
		if err := services.PublishTunnelReport(c.UserContext(), h.redis, nodeID, *req.TunnelReport); err != nil {
			log.Printf("node %s tunnel observation unavailable: %v", nodeID, err)
		}
	}

	if req.RelayFlows != nil {
		if err := services.PublishRelayFlows(c.UserContext(), h.redis, nodeID, *req.RelayFlows); err != nil {
			log.Printf("node %s relay flow observation unavailable: %v", nodeID, err)
		}
	}

	closures, closureErr := services.PendingTransportClosures(c.UserContext(), h.redis, nodeID)
	if closureErr != nil {
		log.Printf("node %s transport closure delivery unavailable: %v", nodeID, closureErr)
	}
	return c.JSON(fiber.Map{"status": "ok", "transport_closures": closures})
}

type inboundConfigEntry struct {
	ID       string          `json:"id"`
	Protocol string          `json:"protocol"`
	Port     int             `json:"port"`
	Tag      string          `json:"tag"`
	Settings json.RawMessage `json:"settings"`
	Enabled  bool            `json:"enabled"`
}

func (h *NodeAgentHandler) GetInbounds(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	rows, err := h.db.Query(
		context.Background(),
		`SELECT id, protocol, port, tag, settings, enabled
		 FROM inbounds WHERE node_id = $1 ORDER BY created_at`,
		nodeID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to fetch inbounds",
		})
	}
	defer rows.Close()

	inbounds := make([]inboundConfigEntry, 0)
	for rows.Next() {
		var ib inboundConfigEntry
		if err := rows.Scan(&ib.ID, &ib.Protocol, &ib.Port, &ib.Tag, &ib.Settings, &ib.Enabled); err != nil {
			continue
		}
		inbounds = append(inbounds, ib)
	}

	return c.JSON(inbounds)
}

type wireGuardPeerEntry struct {
	PublicKey  string `json:"public_key"`
	AllowedIPs string `json:"allowed_ips"`
	UUID       string `json:"xray_uuid,omitempty"`
	Metered    bool   `json:"metered,omitempty"`
	SpeedMbps  int    `json:"speed_mbps,omitempty"`
}

type auxiliaryAdmission struct {
	legacy, metering, shaping bool
}

func auxiliaryAdmissionRequest(c *fiber.Ctx) auxiliaryAdmission {
	metering := c.Query("metering_ready")
	return auxiliaryAdmission{
		legacy:   metering == "",
		metering: metering == "true",
		shaping:  metering != "" && c.Query("shaping_ready") == "true",
	}
}

const hasAuxiliaryRoute = `EXISTS (
	SELECT 1 FROM node_group_chains ngc JOIN node_chains c ON c.id = ngc.chain_id
	JOIN nodes n ON n.id = c.exit_node_id
	JOIN inbounds ib ON ib.node_id = n.id AND ib.protocol = $2 AND ib.enabled
	WHERE ngc.node_group_id = p.node_group_id AND c.exit_node_id = $1 AND c.enabled
	  AND ((c.entry_node_id IS NULL AND c.relay_pool_id IS NULL AND n.publish_direct)
	    OR ((c.entry_node_id IS NOT NULL OR c.relay_pool_id IS NOT NULL)
	      AND c.transport IN ('udp', 'tcp_udp') AND c.exit_port = ib.port))
)`

// GetWireGuardPeers returns the WireGuard peers (device public key + tunnel
// address) that should currently be admitted on this node's wg0 interface.
// The eligibility predicate mirrors XrayConfigService.GenerateConfig's active-
// client join (services/xray_config.go) so WireGuard access is revoked on the
// same conditions as every other protocol. Agents that can enforce a speed
// limit also receive dedicated WireGuard peers with their plan rate.
// Older agents omit metering_ready and continue using the legacy peer contract.
func (h *NodeAgentHandler) GetWireGuardPeers(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)
	admission := auxiliaryAdmissionRequest(c)
	peers, err := h.wireGuardPeers(c.UserContext(), nodeID, admission)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to fetch wireguard peers"})
	}
	if admission.legacy {
		for i := range peers {
			peers[i].UUID, peers[i].Metered = "", false
		}
	}
	return c.JSON(peers)
}

func (h *NodeAgentHandler) wireGuardPeers(ctx context.Context, nodeID string, admission auxiliaryAdmission) ([]wireGuardPeerEntry, error) {
	rows, err := h.db.Query(
		ctx,
		`SELECT d.wg_public_key, d.wg_address, d.xray_uuid,
		        p.traffic_limit IS NOT NULL, COALESCE(p.speed_limit, 0)
		 FROM devices d
		 JOIN users u ON d.user_id = u.id
		 JOIN plans p ON u.plan_id = p.id
		 WHERE u.is_active = true
		   AND u.status = 'active'
		   AND (u.plan_expires_at IS NULL OR u.plan_expires_at > NOW())
		   AND (p.traffic_limit IS NULL OR u.traffic_used < p.traffic_limit)
		   AND (COALESCE(p.speed_limit, 0) <= 0 OR ($5 AND d.wireguard_only))
		   AND d.retired_at IS NULL AND (d.evicted_until IS NULL OR d.evicted_until <= NOW())
		   AND d.wg_public_key IS NOT NULL AND d.wg_public_key != '' AND d.wg_address IS NOT NULL
		   AND (p.traffic_limit IS NULL OR $3 OR ($4 AND NOT d.wireguard_only))
		   AND ((d.wireguard_only AND `+hasAuxiliaryRoute+`) OR (NOT d.wireguard_only AND EXISTS (
		       SELECT 1 FROM node_group_nodes ngn WHERE ngn.node_group_id = p.node_group_id AND ngn.node_id = $1
		   )))`,
		nodeID, "wireguard", admission.metering, admission.legacy, admission.shaping,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	peers := make([]wireGuardPeerEntry, 0)
	for rows.Next() {
		var p wireGuardPeerEntry
		if err := rows.Scan(&p.PublicKey, &p.AllowedIPs, &p.UUID, &p.Metered, &p.SpeedMbps); err != nil {
			return nil, err
		}
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

type hysteria2UserEntry struct {
	UUID      string `json:"xray_uuid"`
	Metered   bool   `json:"metered,omitempty"`
	SpeedMbps int    `json:"speed_mbps,omitempty"`
}

// GetHysteria2Users returns the device xray_uuids currently eligible to
// authenticate against this node's Hysteria2 server. Each uuid is used as
// both username and password (see buildHysteria2Config in node-agent/cmd/
// main.go), matching subscription/singbox.go:singboxHysteria2's existing
// `password: userUUID:userUUID` expectation. Eligibility mirrors GetWireGuardPeers and
// XrayConfigService.GenerateConfig so Hysteria2 access is revoked on the same
// conditions as every other protocol. Agents that report metering readiness
// receive the per-device accounting policy alongside the credential.
func (h *NodeAgentHandler) GetHysteria2Users(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)
	admission := auxiliaryAdmissionRequest(c)
	users, err := h.hysteria2Users(c.UserContext(), nodeID, admission)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to fetch hysteria2 users"})
	}
	if !admission.legacy {
		return c.JSON(users)
	}
	uuids := make([]string, 0, len(users))
	for _, user := range users {
		uuids = append(uuids, user.UUID)
	}
	return c.JSON(uuids)
}

func (h *NodeAgentHandler) hysteria2Users(ctx context.Context, nodeID string, admission auxiliaryAdmission) ([]hysteria2UserEntry, error) {
	rows, err := h.db.Query(
		ctx,
		`SELECT d.xray_uuid, p.traffic_limit IS NOT NULL, COALESCE(p.speed_limit, 0)
		 FROM devices d
		 JOIN users u ON d.user_id = u.id
		 JOIN plans p ON u.plan_id = p.id
		 WHERE u.is_active = true
		   AND u.status = 'active'
		   AND (u.plan_expires_at IS NULL OR u.plan_expires_at > NOW())
		   AND (p.traffic_limit IS NULL OR u.traffic_used < p.traffic_limit)
		   AND (COALESCE(p.speed_limit, 0) <= 0 OR ($5 AND NOT EXISTS (
		       SELECT 1 FROM inbounds WHERE node_id=$1 AND enabled AND protocol NOT IN ('wireguard','hysteria2')
		   )))
		   AND d.retired_at IS NULL AND NOT d.wireguard_only
		   AND (d.evicted_until IS NULL OR d.evicted_until <= NOW())
		   AND ((COALESCE(p.speed_limit, 0) <= 0 AND ($4 OR $3 OR p.traffic_limit IS NULL) AND EXISTS (
		       SELECT 1 FROM node_group_nodes ngn WHERE ngn.node_group_id = p.node_group_id AND ngn.node_id = $1
		   )) OR (($3 OR p.traffic_limit IS NULL) AND `+hasAuxiliaryRoute+`))`,
		nodeID, "hysteria2", admission.metering, admission.legacy, admission.shaping,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := make([]hysteria2UserEntry, 0)
	for rows.Next() {
		var user hysteria2UserEntry
		if err := rows.Scan(&user.UUID, &user.Metered, &user.SpeedMbps); err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

type tlsDomainResponse struct {
	Domain   string `json:"domain"`
	Email    string `json:"email"`
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
}

// GetTLSDomain returns the TLS domain/email an admin requested for this node
// via AdminNodeHandler.IssueCertificate (admin_node.go), if any. The
// node-agent polls this and, when it sees a non-empty domain, obtains the
// certificate itself via ACME (node-agent/internal/cert) and reports the
// resulting file paths back through ReportTLSCert below.
func (h *NodeAgentHandler) GetTLSDomain(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	var result tlsDomainResponse
	err := h.db.QueryRow(
		context.Background(),
		`SELECT tls_domain, tls_email, COALESCE(tls_cert_file, ''), COALESCE(tls_key_file, '') FROM nodes WHERE id = $1`,
		nodeID,
	).Scan(&result.Domain, &result.Email, &result.CertFile, &result.KeyFile)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to fetch node",
		})
	}

	return c.JSON(result)
}

type nodeRoleResponse struct {
	Role string `json:"role"`
}

// GetRole tells the agent what this node is for. A relay-only node has no
// inbounds and no clients, so starting Xray there would fail on an empty config
// and leave the agent restarting forever; the agent therefore has to know its
// role before it brings anything up, and role lives in the control plane so an
// operator can change it without touching the host.
func (h *NodeAgentHandler) GetRole(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	var role string
	if err := h.db.QueryRow(
		context.Background(),
		`SELECT role FROM nodes WHERE id = $1`,
		nodeID,
	).Scan(&role); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to fetch node role",
		})
	}

	return c.JSON(nodeRoleResponse{Role: role})
}

type reportTLSCertRequest struct {
	CertFile string `json:"cert_file"`
	KeyFile  string `json:"key_file"`
}

// ReportTLSCert records the local file paths of a certificate the node-agent
// just obtained via ACME, so XrayConfigService.GenerateConfig can wire them
// into vmess_ws/trojan_tls inbounds (see buildVmessWS/buildTrojanTLS in
// services/xray_config.go). Paths are node-local: Xray and the node-agent
// that obtained the cert run on the same host.
func (h *NodeAgentHandler) ReportTLSCert(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	var req reportTLSCertRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "invalid request body",
		})
	}
	if req.CertFile == "" || req.KeyFile == "" {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "cert_file and key_file are required",
		})
	}

	_, err := h.db.Exec(
		context.Background(),
		`UPDATE nodes SET tls_cert_file = $1, tls_key_file = $2, updated_at = NOW() WHERE id = $3`,
		req.CertFile, req.KeyFile, nodeID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "failed to update node",
		})
	}

	return c.JSON(fiber.Map{"status": "ok"})
}

type statEntry struct {
	XrayUUID string `json:"xray_uuid"`
	UpBytes  int64  `json:"up_bytes"`
	DnBytes  int64  `json:"dn_bytes"`
}

type onlineIPEntry struct {
	IP       string `json:"ip"`
	LastSeen int64  `json:"last_seen"`
}

type statsRequest struct {
	BatchID     string                     `json:"batch_id,omitempty"`
	Stats       []statEntry                `json:"stats"`
	OnlineUUIDs []string                   `json:"online_uuids"`
	OnlineIPs   map[string][]onlineIPEntry `json:"online_ips"`
}

// defaultTrafficMultiplier bills a node at face value, and is what an
// unreadable multiplier falls back to: overcharging on a failed lookup would
// silently eat quota the user never spent.
const defaultTrafficMultiplier = 1.0

func chargedBytes(total int64, multiplier float64) int64 {
	if multiplier == defaultTrafficMultiplier {
		return total
	}
	return int64(math.Round(float64(total) * multiplier))
}

func (h *NodeAgentHandler) Stats(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)

	var req statsRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "invalid request body",
		})
	}

	ctx := context.Background()
	if len(req.Stats) > 10000 || (len(req.Stats) == 0 && req.BatchID != "") {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid traffic batch"})
	}
	if len(req.Stats) > 0 {
		duplicate, err := accountStats(ctx, h.db, nodeID, req.BatchID, req.Stats)
		if err != nil {
			if errors.Is(err, errInvalidStats) {
				return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid traffic batch"})
			}
			if errors.Is(err, errBatchConflict) {
				return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "traffic batch ID conflict"})
			}
			if errors.Is(err, errUnknownDevice) {
				return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "unknown traffic device; batch not acknowledged"})
			}
			log.Printf("node %s traffic batch %s failed: %v", nodeID, req.BatchID, err)
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "traffic batch not committed"})
		}
		if !duplicate {
			for _, stat := range req.Stats {
				metrics.TrafficBytesTotal.WithLabelValues("up").Add(float64(stat.UpBytes))
				metrics.TrafficBytesTotal.WithLabelValues("down").Add(float64(stat.DnBytes))
			}
		}
	}

	if err := services.NewOnlineTracker(h.redis).PublishOnlineReport(ctx, nodeID, req.OnlineUUIDs, req.OnlineIPs); err != nil {
		// Traffic has already been charged above. Returning 500 would cause the
		// agent to resend destructive counters and bill the same bytes twice.
		// The missing report expires and is treated as unknown by the scheduler.
		log.Printf("node %s online report unavailable: %v", nodeID, err)
		return c.JSON(fiber.Map{"status": "ok", "online_report": "unavailable"})
	}

	return c.JSON(fiber.Map{"status": "ok"})
}

// GetRelayRules returns the forwarding rules this node should have applied as a
// relay: every enabled chain whose relay pool this node belongs to.
//
// A chain names a pool rather than a relay, so the same rule set is handed to
// every relay in that pool. That is what makes a relay interchangeable - adding
// one is a pool membership row and removing one is a DNS change, neither of which
// touches a chain or any client config issued from it.
//
// Only l4_dnat chains are returned. The other modes terminate traffic in
// userspace and are not driven by this endpoint.
//
// Rules carry no credentials: under l4_dnat the relay rewrites a destination and
// never decrypts, which is precisely why one rule shape carries Reality,
// Hysteria2 and WireGuard alike.
func (h *NodeAgentHandler) GetRelayRules(c *fiber.Ctx) error {
	nodeID := c.Locals("node_id").(string)
	rules, err := services.RelayRulesForNode(c.UserContext(), h.db, nodeID)
	if err != nil {
		return policyRulesError(c, err, "relay")
	}
	return c.JSON(rules)
}
