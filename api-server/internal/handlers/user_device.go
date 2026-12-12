package handlers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

// wgAddressPool is the /16 tunnel-IP pool devices are allocated from,
// carved into 254-address blocks (host octet 2-255) keyed by wg_ip_seq (see
// database/schema.go). Node-agent WireGuard interfaces are independent
// per-node networks, so every device can reuse the same address across nodes.
const wgAddressPoolBase = "10.66"

// wgAddressForIndex deterministically maps a wg_ip_seq value (>=1) to a
// tunnel address in wgAddressPoolBase/16, e.g. 1 -> "10.66.0.2/32".
func wgAddressForIndex(idx int64) string {
	n := idx - 1
	octet3 := n / 254
	octet4 := n%254 + 2
	return fmt.Sprintf("%s.%d.%d/32", wgAddressPoolBase, octet3, octet4)
}

// UserDeviceHandler handles user device management endpoints.
type UserDeviceHandler struct {
	db *pgxpool.Pool
}

// NewUserDeviceHandler creates a new UserDeviceHandler.
func NewUserDeviceHandler(db *pgxpool.Pool) *UserDeviceHandler {
	return &UserDeviceHandler{db: db}
}

type createDeviceRequest struct {
	Name          string `json:"name"`
	WireGuardOnly bool   `json:"wireguard_only,omitempty"`
}

// hidesConnectionSecrets reports whether the caller is a connected app without
// subscription:read. The subscription URL embeds the account-wide sub token and
// the xray UUID is the proxy credential itself, so devices:read must not hand
// either to an app the user did not allow to read the subscription.
func hidesConnectionSecrets(c *fiber.Ctx) bool {
	scopes, viaOAuth := c.Locals("oauth_scopes").([]string)
	return viaOAuth && !slices.Contains(scopes, services.ScopeSubscriptionRead)
}

type deviceResponse struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	XrayUUID        string    `json:"xray_uuid,omitempty"`
	WGPublicKey     string    `json:"wg_public_key,omitempty"`
	WGAddress       string    `json:"wg_address,omitempty"`
	WireGuardOnly   bool      `json:"wireguard_only,omitempty"`
	SubscriptionURL string    `json:"subscription_url,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// Create handles POST /api/v1/user/devices.
// @Summary Create device
// @Description Registers a new device for the authenticated user. A WireGuard-only device is independent of the account subscription and requires an unlimited plan.
// @Tags user-portal
// @Accept json
// @Produce json
// @Param body body createDeviceRequest true "Device name"
// @Success 201 {object} deviceResponse
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Security BearerAuth
// @Router /user/devices [post]
func (h *UserDeviceHandler) Create(c *fiber.Ctx) error {
	userID := c.Locals("user_id").(string)

	var req createDeviceRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "invalid request body",
		})
	}

	if strings.TrimSpace(req.Name) == "" {
		req.Name = "Device"
	}
	if req.WireGuardOnly && len(req.Name) > 100 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "device name is too long"})
	}

	ctx := c.UserContext()
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var user subscriptionUser
	var maxDevices int
	err = tx.QueryRow(ctx, `SELECT COALESCE(u.plan_id::text, ''), u.is_active, u.status, u.traffic_used,
		p.traffic_limit, p.speed_limit, u.plan_expires_at, COALESCE(p.max_devices, 0)
		FROM users u LEFT JOIN plans p ON p.id = u.plan_id WHERE u.id = $1 FOR UPDATE OF u`, userID).Scan(
		&user.PlanID, &user.IsActive, &user.Status, &user.TrafficUsed, &user.TrafficLimit, &user.SpeedLimit, &user.PlanExpiresAt, &maxDevices)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal server error"})
	}
	if user.Status != "active" || user.PlanID == "" {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": "active plan required to add devices",
		})
	}
	if req.WireGuardOnly {
		if status, message := subscriptionEligibility(user); status != 0 {
			return c.Status(status).JSON(fiber.Map{"error": message})
		}
		if !auxiliaryPlanEligible(user) {
			return c.Status(fiber.StatusForbidden).JSON(fiber.Map{"error": "wireguard profiles require a plan without speed or traffic limits"})
		}
	}

	var deviceCount int
	err = tx.QueryRow(
		ctx,
		`SELECT COUNT(*) FROM devices WHERE user_id = $1 AND retired_at IS NULL AND wireguard_only = $2`,
		userID, req.WireGuardOnly,
	).Scan(&deviceCount)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}

	if deviceCount >= maxDevices {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "device limit reached",
		})
	}

	xrayUUID := crypto.NewUUID()

	wgPrivateKey, wgPublicKey, err := crypto.GenerateWireGuardKeypair()
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}

	var wgIPIndex int64
	if err := tx.QueryRow(ctx, `SELECT nextval('wg_ip_seq')`).Scan(&wgIPIndex); err != nil || wgIPIndex > 254*256 {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}
	wgAddress := wgAddressForIndex(wgIPIndex)

	var resp deviceResponse
	err = tx.QueryRow(
		ctx,
		`INSERT INTO devices (user_id, name, xray_uuid, wg_private_key, wg_public_key, wg_address, wireguard_only)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING id, name, xray_uuid, wg_public_key, wg_address, wireguard_only, created_at`,
		userID, req.Name, xrayUUID, wgPrivateKey, wgPublicKey, wgAddress, req.WireGuardOnly,
	).Scan(&resp.ID, &resp.Name, &resp.XrayUUID, &resp.WGPublicKey, &resp.WGAddress, &resp.WireGuardOnly, &resp.CreatedAt)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}
	if err := tx.Commit(ctx); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal server error"})
	}

	if hidesConnectionSecrets(c) {
		resp.XrayUUID = ""
	}
	return c.Status(fiber.StatusCreated).JSON(resp)
}

// List handles GET /api/v1/user/devices.
// @Summary List devices
// @Description Returns all devices for the authenticated user
// @Tags user-portal
// @Produce json
// @Success 200 {array} deviceResponse
// @Failure 500 {object} map[string]string
// @Security BearerAuth
// @Router /user/devices [get]
func (h *UserDeviceHandler) List(c *fiber.Ctx) error {
	userID := c.Locals("user_id").(string)

	var subToken string
	err := h.db.QueryRow(
		context.Background(),
		`SELECT COALESCE(sub_token, '') FROM users WHERE id = $1`,
		userID,
	).Scan(&subToken)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}

	rows, err := h.db.Query(
		context.Background(),
		`SELECT id, name, xray_uuid, COALESCE(wg_public_key, ''), COALESCE(wg_address, ''), wireguard_only, created_at
		 FROM devices WHERE user_id = $1 AND retired_at IS NULL ORDER BY created_at`,
		userID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}
	defer rows.Close()

	var results []deviceResponse
	for rows.Next() {
		var d deviceResponse
		if err := rows.Scan(&d.ID, &d.Name, &d.XrayUUID, &d.WGPublicKey, &d.WGAddress, &d.WireGuardOnly, &d.CreatedAt); err != nil {
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "internal server error",
			})
		}
		if subToken != "" && !d.WireGuardOnly {
			d.SubscriptionURL = fmt.Sprintf("/sub/%s/%s", subToken, d.ID)
		}
		if hidesConnectionSecrets(c) {
			d.SubscriptionURL, d.XrayUUID = "", ""
		}
		results = append(results, d)
	}
	if err := rows.Err(); err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal server error"})
	}

	if results == nil {
		results = []deviceResponse{}
	}

	return c.JSON(results)
}

// Delete handles DELETE /api/v1/user/devices/:id.
// @Summary Delete device
// @Description Removes a device belonging to the authenticated user
// @Tags user-portal
// @Param id path string true "Device ID"
// @Success 204
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Security BearerAuth
// @Router /user/devices/{id} [delete]
func (h *UserDeviceHandler) Delete(c *fiber.Ctx) error {
	userID := c.Locals("user_id").(string)
	deviceID := c.Params("id")

	// Keep a tombstone for every UUID so old Exit sessions cannot become
	// indistinguishable from an active credential after physical deletion.
	tag, err := h.db.Exec(
		context.Background(),
		`UPDATE devices SET retired_at=NOW(), evicted_until='9999-12-31'::timestamptz
		 WHERE id=$1 AND user_id=$2 AND retired_at IS NULL`,
		deviceID, userID,
	)
	if err != nil {
		return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
			"error": "internal server error",
		})
	}

	if tag.RowsAffected() == 0 {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": "device not found",
		})
	}

	return c.SendStatus(fiber.StatusNoContent)
}
