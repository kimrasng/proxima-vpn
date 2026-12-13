package handlers

import (
	"encoding/json"
	"errors"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services/subscription"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
	"github.com/proximavpn/proxima-vpn/pkg/nodeprov"
)

type auxiliaryInbound struct {
	ID       string
	Settings json.RawMessage
}

func (i auxiliaryInbound) applied(protocol string, port int, tlsDomain string, hashes map[string]string) bool {
	if i.ID == "" || hashes[i.ID] == "" {
		return false
	}
	expected, err := nodeprov.AuxiliaryInboundHash(protocol, port, i.Settings, tlsDomain)
	return err == nil && hashes[i.ID] == expected
}

type auxiliaryPlanLimits struct {
	traffic bool
	speed   bool
}

func (u subscriptionUser) auxiliaryLimits() auxiliaryPlanLimits {
	return auxiliaryPlanLimits{traffic: u.TrafficLimit != nil, speed: u.SpeedLimit != nil && *u.SpeedLimit > 0}
}

func (n subscriptionNode) auxiliaryEndpoint(protocol string, limits auxiliaryPlanLimits) (subscription.NodeInfo, bool) {
	var inbound auxiliaryInbound
	var port *int
	var serverName string
	switch protocol {
	case "wireguard":
		inbound, port = n.WireGuardInbound, n.WGPort
		if n.WGServerPrivateKey == nil {
			return subscription.NodeInfo{}, false
		}
	case "hysteria2":
		inbound, port = n.Hysteria2Inbound, n.HY2Port
		if n.TLSCertFile == nil || *n.TLSCertFile == "" || n.TLSKeyFile == nil || *n.TLSKeyFile == "" {
			return subscription.NodeInfo{}, false
		}
		var err error
		serverName, err = parseSubscriptionHostname(n.TLSDomain)
		if err != nil {
			return subscription.NodeInfo{}, false
		}
	default:
		return subscription.NodeInfo{}, false
	}
	if port == nil || n.Status != "online" || !n.HeartbeatFresh || !inbound.applied(protocol, *port, serverName, n.AppliedInbounds) {
		return subscription.NodeInfo{}, false
	}
	appliedHash := n.AppliedInbounds[inbound.ID]
	if (limits.traffic && n.MeteredInbounds[inbound.ID] != appliedHash) ||
		(limits.speed && n.ShapedInbounds[inbound.ID] != appliedHash) {
		return subscription.NodeInfo{}, false
	}
	host := n.dialHost()
	if host == "" {
		return subscription.NodeInfo{}, false
	}
	publicPort := *port
	if n.relayed() {
		if n.ChainExitPort != *port || !nodeprov.Transport(n.ChainTransport).Covers(nodeprov.TransportUDP) {
			return subscription.NodeInfo{}, false
		}
		publicPort = *n.EntryPort
	} else if n.Port == *port && n.PublicPort != nil {
		publicPort = *n.PublicPort
	}
	info := subscription.NodeInfo{Name: n.Name, IP: host, Port: publicPort, Protocol: protocol, ServerName: serverName}
	if protocol == "wireguard" {
		key, err := crypto.DeriveWireGuardPublicKey(*n.WGServerPrivateKey)
		if err != nil {
			return subscription.NodeInfo{}, false
		}
		info.WGPeerPublicKey = key
	}
	return info, true
}

type wireGuardRouteOption struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type connectionOptionsResponse struct {
	WireGuard []wireGuardRouteOption `json:"wireguard"`
	Hysteria2 bool                   `json:"hysteria2"`
}

func (h *SubscriptionHandler) connectionOptionsNodes(c *fiber.Ctx) ([]subscriptionNode, auxiliaryPlanLimits, error) {
	userID := c.Locals("user_id").(string)
	var user subscriptionUser
	err := h.db.QueryRow(c.UserContext(), `SELECT COALESCE(u.plan_id::text, ''), u.is_active, u.status, u.traffic_used,
		p.traffic_limit, p.speed_limit, u.plan_expires_at, u.language
		FROM users u LEFT JOIN plans p ON p.id = u.plan_id WHERE u.id = $1`, userID).Scan(
		&user.PlanID, &user.IsActive, &user.Status, &user.TrafficUsed, &user.TrafficLimit, &user.SpeedLimit, &user.PlanExpiresAt, &user.Language)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, auxiliaryPlanLimits{}, nil
	}
	if err != nil {
		return nil, auxiliaryPlanLimits{}, err
	}
	if status, _ := subscriptionEligibility(user); status != 0 {
		return nil, auxiliaryPlanLimits{}, nil
	}
	nodes, err := h.subscriptionNodes(c.UserContext(), user.PlanID, user.Language)
	return nodes, user.auxiliaryLimits(), err
}

// @Summary List available native WireGuard routes and sing-box Hysteria2 support
// @Description Lists applied, permitted routes for the authenticated subscriber. Routes must support the plan's traffic allowance and per-device speed limit.
// @Tags user-portal
// @Produce json
// @Success 200 {object} connectionOptionsResponse
// @Failure 500 {object} map[string]string
// @Security BearerAuth
// @Router /user/connection-options [get]
func (h *SubscriptionHandler) ConnectionOptions(c *fiber.Ctx) error {
	nodes, limits, err := h.connectionOptionsNodes(c)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to fetch connection options"})
	}
	options := connectionOptionsResponse{WireGuard: []wireGuardRouteOption{}}
	for _, node := range nodes {
		if _, ok := node.auxiliaryEndpoint("wireguard", limits); ok {
			options.WireGuard = append(options.WireGuard, wireGuardRouteOption{ID: node.RouteID, Name: node.Name})
		}
		if _, ok := node.auxiliaryEndpoint("hysteria2", limits); ok {
			options.Hysteria2 = true
		}
	}
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.JSON(options)
}

// @Summary Download a native WireGuard profile for one device and route
// @Tags user-portal
// @Produce plain
// @Param id path string true "WireGuard device ID"
// @Param route_id query string true "WireGuard route ID from connection options"
// @Success 200 {string} string "WireGuard configuration"
// @Header 200 {string} Cache-Control "no-store"
// @Failure 400 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Security BearerAuth
// @Router /user/devices/{id}/wireguard [get]
func (h *SubscriptionHandler) WireGuardProfile(c *fiber.Ctx) error {
	deviceID, deviceErr := uuid.Parse(c.Params("id"))
	routeID, routeErr := uuid.Parse(c.Query("route_id"))
	if deviceErr != nil || routeErr != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid device or route id"})
	}
	userID := c.Locals("user_id").(string)
	var privateKey, address string
	err := h.db.QueryRow(c.UserContext(), `SELECT wg_private_key, wg_address
		FROM devices WHERE id = $1 AND user_id = $2 AND wireguard_only AND retired_at IS NULL
		AND (evicted_until IS NULL OR evicted_until <= NOW()) AND wg_private_key <> '' AND wg_address <> ''`,
		deviceID, userID).Scan(&privateKey, &address)
	if errors.Is(err, pgx.ErrNoRows) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "wireguard device not found"})
	}
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to read wireguard device"})
	}
	nodes, limits, err := h.connectionOptionsNodes(c)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to fetch connection options"})
	}
	for _, node := range nodes {
		if node.RouteID != routeID.String() {
			continue
		}
		info, ok := node.auxiliaryEndpoint("wireguard", limits)
		if !ok {
			break
		}
		info.WGPrivateKey, info.WGAddress = privateKey, address
		info.WGDNS = "1.1.1.1"
		body, err := subscription.GenerateWireGuardConf(info)
		if err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "failed to generate wireguard config"})
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		c.Attachment("proxima-wireguard.conf")
		c.Set(fiber.HeaderContentType, "text/plain; charset=utf-8")
		return c.Send(body)
	}
	return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "wireguard route unavailable"})
}
