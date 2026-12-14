package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
	"github.com/proximavpn/proxima-vpn/pkg/nodeprov"
)

func TestWireGuardPortalProfiles(t *testing.T) {
	f := newSubscriptionHTTPFixture(t, chainTestDB(t))
	serverKey, _, err := crypto.GenerateWireGuardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]string{"private_key": serverKey})
	if err != nil {
		t.Fatal(err)
	}
	seedAuxiliarySubscription(t, f, "wireguard", settings, "")

	handler := NewSubscriptionHandler(f.pool, 3600)
	deviceHandler := NewUserDeviceHandler(f.pool)
	nodeHandler := NewNodeAgentHandler(f.pool, nil, services.ManagedEntryDNSIntentConfig{})
	userID := auxiliaryTestUser(t, f)
	f.app.Use(func(c *fiber.Ctx) error {
		c.Locals("user_id", userID)
		c.Locals("node_id", f.exitID)
		return c.Next()
	})
	f.app.Get("/options", handler.ConnectionOptions)
	f.app.Get("/wireguard/:id", handler.WireGuardProfile)
	f.app.Post("/devices", deviceHandler.Create)
	f.app.Delete("/devices/:id", deviceHandler.Delete)
	f.app.Get("/peers", nodeHandler.GetWireGuardPeers)

	var options connectionOptionsResponse
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/options", "", 200), &options); err != nil {
		t.Fatal(err)
	}
	if len(options.WireGuard) != 1 || options.WireGuard[0].ID != f.chainID {
		t.Fatalf("expected the applied WireGuard route, got %+v", options)
	}

	var device deviceResponse
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "POST", "/devices", `{"name":"Laptop","wireguard_only":true}`, 201), &device); err != nil {
		t.Fatal(err)
	}
	if !device.WireGuardOnly || device.WGPublicKey == "" {
		t.Fatal("expected a dedicated WireGuard credential")
	}
	auxiliaryRequest(t, f.app, "POST", "/devices", `{"name":"Second laptop","wireguard_only":true}`, 400)
	profile := "/wireguard/" + device.ID + "?route_id=" + f.chainID
	config := string(auxiliaryRequest(t, f.app, "GET", profile, "", 200))
	if !strings.Contains(config, "PrivateKey = ") || strings.Contains(config, serverKey) ||
		!strings.Contains(config, fmt.Sprintf("Endpoint = %s:%d\n", f.entryHost, f.entryPort)) {
		t.Fatal("expected client credentials and the correct relay endpoint")
	}
	if peers := string(auxiliaryRequest(t, f.app, "GET", "/peers", "", 200)); !strings.Contains(peers, device.WGPublicKey) {
		t.Fatal("the device key was not provisioned for its plan's route")
	}
	auxiliaryRequest(t, f.app, "GET", f.path[:strings.LastIndex(f.path, "/")+1]+device.ID+"?format=wireguard", "", 404)
	auxiliaryRequest(t, f.app, "GET", "/wireguard/"+device.ID+"?route_id="+crypto.NewUUID(), "", 404)

	setAuxiliaryTestQuota(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 404)
	for _, path := range []string{"/peers", "/peers?metering_ready=false"} {
		if peers := string(auxiliaryRequest(t, f.app, "GET", path, "", 200)); peers != "[]" {
			t.Fatalf("unmetered agent admitted the capped peer: %s", peers)
		}
	}
	markAuxiliaryTestMetered(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 200)
	var meteredPeers []wireGuardPeerEntry
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/peers?metering_ready=true", "", 200), &meteredPeers); err != nil {
		t.Fatal(err)
	}
	if len(meteredPeers) != 1 || !meteredPeers[0].Metered || meteredPeers[0].PublicKey != device.WGPublicKey || meteredPeers[0].UUID == "" {
		t.Fatal("metered peer lacks its accounting identity")
	}
	exhaustAuxiliaryTestQuota(t, f, meteredPeers[0].UUID)
	auxiliaryRequest(t, f.app, "GET", profile, "", 404)
	if peers := string(auxiliaryRequest(t, f.app, "GET", "/peers?metering_ready=true", "", 200)); peers != "[]" {
		t.Fatal("WireGuard peer remained eligible after exhausting the traffic allowance")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET traffic_limit = NULL WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET speed_limit = 5 WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	auxiliaryRequest(t, f.app, "GET", profile, "", 404)
	if peers := string(auxiliaryRequest(t, f.app, "GET", "/peers", "", 200)); peers != "[]" {
		t.Fatal("a speed-limited plan was admitted to WireGuard")
	}
	if peers := string(auxiliaryRequest(t, f.app, "GET", "/peers?metering_ready=true&shaping_ready=false", "", 200)); peers != "[]" {
		t.Fatal("an unshaped agent received a speed-limited WireGuard peer")
	}
	markAuxiliaryTestShaped(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 200)
	var speedPeers []wireGuardPeerEntry
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/peers?metering_ready=false&shaping_ready=true", "", 200), &speedPeers); err != nil {
		t.Fatal(err)
	}
	if len(speedPeers) != 1 || speedPeers[0].SpeedMbps != 5 || speedPeers[0].Metered {
		t.Fatalf("shaped agent expected one speed-limited WireGuard peer: %+v", speedPeers)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET speed_limit = NULL WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	auxiliaryRequest(t, f.app, "DELETE", "/devices/"+device.ID, "", 204)
	auxiliaryRequest(t, f.app, "GET", profile, "", 404)
	if peers := string(auxiliaryRequest(t, f.app, "GET", "/peers", "", 200)); strings.Contains(peers, device.WGPublicKey) {
		t.Fatal("the removed WireGuard key was still provisioned")
	}
}

func TestHysteria2PortalProfileMatchesReadiness(t *testing.T) {
	f := newSubscriptionHTTPFixture(t, chainTestDB(t))
	seedAuxiliarySubscription(t, f, "hysteria2", json.RawMessage(`{}`), "exit.example.test")
	handler := NewSubscriptionHandler(f.pool, 3600)
	nodeHandler := NewNodeAgentHandler(f.pool, nil, services.ManagedEntryDNSIntentConfig{})
	userID := auxiliaryTestUser(t, f)
	f.app.Get("/options", func(c *fiber.Ctx) error {
		c.Locals("user_id", userID)
		return handler.ConnectionOptions(c)
	})
	f.app.Get("/hysteria2/users", func(c *fiber.Ctx) error {
		c.Locals("node_id", f.exitID)
		return nodeHandler.GetHysteria2Users(c)
	})
	profile := "/sub/" + strings.Split(f.path, "/")[2] + "/sing-box?protocol=hysteria2"
	if body := string(auxiliaryRequest(t, f.app, "GET", "/options", "", 200)); !strings.Contains(body, `"hysteria2":true`) {
		t.Fatalf("applied Hysteria2 route is unavailable: %s", body)
	}
	config := string(auxiliaryRequest(t, f.app, "GET", profile, "", 200))
	if !strings.Contains(config, `"type": "hysteria2"`) || !strings.Contains(config, `"server_name": "exit.example.test"`) ||
		!strings.Contains(config, `"server": "`+f.entryHost+`"`) || !strings.Contains(config, `"type": "tun"`) || strings.Contains(config, `"type": "vless"`) {
		t.Fatal("the profile must use Hysteria2 on the relay and verify the exit certificate")
	}
	setAuxiliaryTestQuota(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 503)
	var legacyUsers []string
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users", "", 200), &legacyUsers); err != nil || len(legacyUsers) != 1 {
		t.Fatalf("legacy Hysteria2 credential format changed: %v", err)
	}
	if users := string(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users?metering_ready=false", "", 200)); users != "[]" {
		t.Fatal("new agent without metering admitted a capped Hysteria2 device")
	}
	markAuxiliaryTestMetered(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 200)
	var meteredUsers []hysteria2UserEntry
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users?metering_ready=true", "", 200), &meteredUsers); err != nil {
		t.Fatal(err)
	}
	if len(meteredUsers) != 1 || !meteredUsers[0].Metered || meteredUsers[0].UUID != legacyUsers[0] {
		t.Fatal("metered Hysteria2 device lacks its accounting identity")
	}
	exhaustAuxiliaryTestQuota(t, f, meteredUsers[0].UUID)
	auxiliaryRequest(t, f.app, "GET", profile, "", 403)
	if users := string(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users?metering_ready=true", "", 200)); users != "[]" {
		t.Fatal("Hysteria2 device remained eligible after exhausting the traffic allowance")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET traffic_limit = 0 WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE users SET traffic_used = 0 WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	auxiliaryRequest(t, f.app, "GET", profile, "", 403)
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET traffic_limit = NULL WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET speed_limit = 5 WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
	auxiliaryRequest(t, f.app, "GET", profile, "", 503)
	if users := string(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users?metering_ready=true&shaping_ready=false", "", 200)); users != "[]" {
		t.Fatal("an unshaped agent admitted a speed-limited Hysteria2 device")
	}
	markAuxiliaryTestShaped(t, f)
	auxiliaryRequest(t, f.app, "GET", profile, "", 200)
	var speedUsers []hysteria2UserEntry
	if err := json.Unmarshal(auxiliaryRequest(t, f.app, "GET", "/hysteria2/users?metering_ready=false&shaping_ready=true", "", 200), &speedUsers); err != nil {
		t.Fatal(err)
	}
	if len(speedUsers) != 1 || speedUsers[0].SpeedMbps != 5 || speedUsers[0].Metered {
		t.Fatal("shaped agent expected one speed-limited Hysteria2 device")
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE nodes SET tls_domain = 'new.example.test' WHERE id = $1`, f.exitID); err != nil {
		t.Fatal(err)
	}
	if body := string(auxiliaryRequest(t, f.app, "GET", "/options", "", 200)); !strings.Contains(body, `"hysteria2":false`) {
		t.Fatalf("Hysteria2 profile was advertised before its certificate applied: %s", body)
	}
	auxiliaryRequest(t, f.app, "GET", profile, "", 503)
}

func setAuxiliaryTestQuota(t *testing.T, f subscriptionHTTPFixture) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `UPDATE plans SET traffic_limit = 100 WHERE id = $1`, f.planID); err != nil {
		t.Fatal(err)
	}
}

func markAuxiliaryTestMetered(t *testing.T, f subscriptionHTTPFixture) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `UPDATE nodes SET metered_inbounds = applied_inbounds WHERE id = $1`, f.exitID); err != nil {
		t.Fatal(err)
	}
}

func markAuxiliaryTestShaped(t *testing.T, f subscriptionHTTPFixture) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), `UPDATE nodes SET shaped_inbounds = applied_inbounds WHERE id = $1`, f.exitID); err != nil {
		t.Fatal(err)
	}
}

func exhaustAuxiliaryTestQuota(t *testing.T, f subscriptionHTTPFixture, id string) {
	t.Helper()
	if _, err := accountStats(t.Context(), f.pool, f.exitID, crypto.NewUUID(), []statEntry{{XrayUUID: id, UpBytes: 60, DnBytes: 40}}); err != nil {
		t.Fatal(err)
	}
}

func seedAuxiliarySubscription(t *testing.T, f subscriptionHTTPFixture, protocol string, settings json.RawMessage, domain string) {
	t.Helper()
	ctx := t.Context()
	var inboundID string
	if err := f.pool.QueryRow(ctx, `UPDATE inbounds SET protocol = $1, settings = $2 WHERE node_id = $3 RETURNING id`, protocol, settings, f.exitID).Scan(&inboundID); err != nil {
		t.Fatal(err)
	}
	hash, err := nodeprov.AuxiliaryInboundHash(protocol, 443, settings, domain)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE nodes SET applied_inbounds = $2, tls_domain = $3,
		tls_cert_file = 'fixture.crt', tls_key_file = 'fixture.key' WHERE id = $1`, f.exitID, map[string]string{inboundID: hash}, domain); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE node_chains SET transport = 'udp' WHERE id = $1`, f.chainID); err != nil {
		t.Fatal(err)
	}
}

func auxiliaryTestUser(t *testing.T, f subscriptionHTTPFixture) string {
	t.Helper()
	var userID string
	if err := f.pool.QueryRow(t.Context(), `SELECT id FROM users WHERE plan_id = $1`, f.planID).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	return userID
}

func auxiliaryRequest(t *testing.T, app *fiber.App, method, path, body string, status int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != status {
		t.Fatalf("%s returned %d, want %d", method, resp.StatusCode, status)
	}
	if strings.HasPrefix(path, "/wireguard/") && status == 200 && resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("WireGuard response with private material was cacheable")
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
