package subscription_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/proximavpn/proxima-vpn/api-server/internal/handlers"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

// This opt-in Linux proof sends a real payload through a WireGuard tunnel
// provisioned by the production API and agent. It checks that the agent
// charges the account for the tunnel bytes and removes the kernel peer once the
// plan allowance is exhausted. Every namespace, database and process is
// disposable and owned by the test.
//
// Topology (all addresses are private to the owned namespaces):
//
//	host (API, Redis) 169.254.220.1 <-> 169.254.220.2 agent namespace (wg0)
//	client namespace  198.18.0.2    <-> 198.18.0.1    agent namespace
//	target namespace  192.0.2.2     <-> 192.0.2.1     agent namespace
func TestWireGuardRealAgentTrafficQuota(t *testing.T) {
	testWireGuardRealAgent(t, false)
}

func TestWireGuardRealAgentSpeedLimit(t *testing.T) {
	testWireGuardRealAgent(t, true)
}

func testWireGuardRealAgent(t *testing.T, speed bool) {
	t.Helper()
	binaries := os.Getenv("HISTORY_LIVE_BINARIES")
	if binaries == "" {
		t.Skip("HISTORY_LIVE_BINARIES enables real Linux WireGuard tests")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Fatal("live proof requires owned Linux root namespace privileges")
	}
	tools := []string{"ip", "wg", "wg-quick", "nft", "sysctl", "unshare", "curl", "python3", "redis-server"}
	if speed {
		tools = append(tools, "iperf3", "ss")
	}
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("live WireGuard proof requires %s: %v", tool, err)
		}
	}
	const (
		wgPort      = 51820
		endpoint    = "198.18.0.1:51820"
		targetURL   = "http://192.0.2.2:8080/payload.bin"
		quota       = 4096
		payloadSize = 16 << 10
	)
	payload := bytes.Repeat([]byte("proxima-wg-quota"), payloadSize/len("proxima-wg-quota"))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	started := time.Now()
	milestone := func(name string) {
		t.Logf("MILESTONE %s elapsed=%s", name, time.Since(started).Round(time.Millisecond))
	}

	dir, err := os.MkdirTemp("/tmp", "pwq-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { t.Logf("LIVE_EVIDENCE=%s", dir) })
	for _, path := range []string{"bin", "etc/node-agent/certs", "www"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	xray, err := os.ReadFile(filepath.Join(binaries, "xray"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin/xray"), xray, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "www/payload.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	pool, databaseURL := historyLiveDatabase(t, ctx, "wireguard_live_")

	suffix := strings.ReplaceAll(crypto.NewUUID(), "-", "")[:8]
	agentNS, clientNS, targetNS, hostLink := "pwa"+suffix, "pwc"+suffix, "pwt"+suffix, "pwh"+suffix
	for _, ns := range []string{agentNS, clientNS, targetNS} {
		historyLiveCommand(t, "ip", "netns", "add", ns)
		t.Cleanup(func() { historyLiveCommand(t, "ip", "netns", "delete", ns); t.Logf("CLEANUP namespace=%s deleted", ns) })
		historyLiveCommand(t, "ip", "-n", ns, "link", "set", "lo", "up")
	}
	historyLiveCommand(t, "ip", "link", "add", hostLink, "type", "veth", "peer", "name", "api0", "netns", agentNS)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "link", "delete", hostLink) })
	historyLiveCommand(t, "ip", "addr", "add", "169.254.220.1/30", "dev", hostLink)
	historyLiveCommand(t, "ip", "link", "set", hostLink, "up")
	historyLiveCommand(t, "ip", "-n", agentNS, "addr", "add", "169.254.220.2/30", "dev", "api0")
	historyLiveCommand(t, "ip", "-n", agentNS, "link", "set", "api0", "up")
	wireGuardLiveLink(t, agentNS, "client0", "198.18.0.1/30", clientNS, "198.18.0.2/30")
	wireGuardLiveLink(t, agentNS, "target0", "192.0.2.1/30", targetNS, "192.0.2.2/30")
	// Creating the client interface first fails fast without kernel WireGuard.
	historyLiveCommand(t, "ip", "-n", clientNS, "link", "add", "wg0", "type", "wireguard")

	serverKey, serverPublic, err := crypto.GenerateWireGuardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]string{"private_key": serverKey})
	if err != nil {
		t.Fatal(err)
	}
	node, group, plan, chain, user, admin := crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID()
	nodeKey, subToken := crypto.NewUUID(), crypto.NewUUID()
	execSQL := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO nodes(id,name,api_key,ip,role,status,publish_direct) VALUES($1,'WireGuard live',$2,'198.18.0.1','exit','online',true)`, node, nodeKey)
	execSQL(`INSERT INTO inbounds(node_id,protocol,port,tag,settings) VALUES($1,'wireguard',$2,'wireguard',$3)`, node, wgPort, string(settings))
	execSQL(`INSERT INTO node_groups(id,name) VALUES($1,'WireGuard live')`, group)
	execSQL(`INSERT INTO node_group_nodes VALUES($1,$2)`, group, node)
	var trafficLimit any
	if !speed {
		trafficLimit = quota
	}
	execSQL(`INSERT INTO plans(id,name,duration_days,node_group_id,traffic_limit,max_devices) VALUES($1,'WireGuard live',30,$2,$3,1)`, plan, group, trafficLimit)
	execSQL(`INSERT INTO admins(id,email,password_hash) VALUES($1,'wireguard-admin@example.test','unused')`, admin)
	execSQL(`INSERT INTO users(id,email,password_hash,sub_token,plan_id,is_active,status,traffic_used) VALUES($1,'wireguard-live@example.test','unused',$2,$3,true,'active',0)`, user, subToken, plan)
	execSQL(`INSERT INTO node_chains(id,name,exit_node_id,exit_port,transport,health) VALUES($1,'WireGuard live',$2,$3,'udp','healthy')`, chain, node, wgPort)
	execSQL(`INSERT INTO node_group_chains(node_group_id,chain_id) VALUES($1,$2)`, group, chain)

	redisPort, apiPort := historyLivePort(t), historyLivePort(t)
	redis := historyLiveStart(t, dir, "redis", nil, "redis-server", "--bind", "127.0.0.1", "--port", fmt.Sprint(redisPort), "--save", "", "--appendonly", "no", "--dir", dir)
	redis.wait(t, ctx, 0, "Ready to accept connections")
	const secret = "wireguard-live-local-proof-secret"
	apiConfig := filepath.Join(dir, "api.json")
	historyLiveWrite(t, apiConfig, map[string]any{"server": map[string]any{"host": "0.0.0.0", "port": apiPort}, "storage": map[string]any{"local_path": dir + "/uploads"}})
	api := historyLiveStart(t, dir, "api", []string{"CONFIG_PATH=" + apiConfig, "DATABASE_URL=" + databaseURL, "REDIS_URL=" + fmt.Sprintf("redis://127.0.0.1:%d/0", redisPort), "JWT_SECRET=" + secret, "SWAGGER_ENABLED=false"}, filepath.Join(binaries, "api-server"))
	api.wait(t, ctx, 0, "http://")
	base := fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	now := time.Now()
	claims := handlers.UserClaims{UserID: user, Email: "wireguard-live@example.test", Status: "active", RegisteredClaims: jwt.RegisteredClaims{IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))}}
	userToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	adminClaims := handlers.AdminClaims{AdminID: admin, Email: "wireguard-admin@example.test", RegisteredClaims: claims.RegisteredClaims}
	adminToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, adminClaims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	updatePlan := func(field string, value int) {
		t.Helper()
		historyLiveJSON(t, base, "PUT", "/api/v1/admin/plans/"+plan, adminToken, "", map[string]int{field: value}, 200, nil)
	}
	milestone("api_ready")

	// The device is provisioned through the user API, as the portal does.
	var device struct {
		ID            string `json:"id"`
		WGPublicKey   string `json:"wg_public_key"`
		WGAddress     string `json:"wg_address"`
		WireGuardOnly bool   `json:"wireguard_only"`
	}
	historyLiveJSON(t, base, "POST", "/api/v1/user/devices", userToken, "", map[string]any{"name": "WireGuard live", "wireguard_only": true}, 201, &device)
	if !device.WireGuardOnly || device.WGPublicKey == "" || device.WGAddress == "" {
		t.Fatalf("expected a dedicated WireGuard credential: %+v", device)
	}

	nodePath := "/api/v1/nodes/" + node
	historyLiveWrite(t, dir+"/etc/node-agent/config.json", map[string]any{"server_url": fmt.Sprintf("http://169.254.220.1:%d", apiPort), "node_id": node, "api_key": nodeKey})
	mark := api.mark()
	agent := historyLiveStart(t, dir, "agent", nil, "ip", "netns", "exec", agentNS, "unshare", "--mount", "--propagation", "private", "sh", "-c",
		`mount --bind "$1/bin" /usr/local/bin && mount --bind "$1/etc" /etc && exec "$2" run --config /etc/node-agent/config.json`, "wireguard-agent", dir, filepath.Join(binaries, "node-agent"))
	for heartbeat := mark; ; {
		heartbeat = api.wait(t, ctx, heartbeat, "POST | "+nodePath+"/heartbeat")
		var metered bool
		if err := pool.QueryRow(ctx, `SELECT metered_inbounds <> '{}'::jsonb FROM nodes WHERE id=$1`, node).Scan(&metered); err != nil {
			t.Fatal(err)
		}
		if metered {
			break
		}
	}
	milestone("agent_metered")

	var options struct {
		WireGuard []struct {
			ID string `json:"id"`
		} `json:"wireguard"`
	}
	historyLiveJSON(t, base, "GET", "/api/v1/user/connection-options", userToken, "", nil, 200, &options)
	if len(options.WireGuard) != 1 || options.WireGuard[0].ID != chain {
		t.Fatalf("expected the metered WireGuard route: %+v", options)
	}
	profilePath := "/api/v1/user/devices/" + device.ID + "/wireguard?route_id=" + chain
	profile := wireGuardLiveProfile(wireGuardLiveText(t, base+profilePath, userToken, 200))
	if profile["PublicKey"] != serverPublic || profile["Endpoint"] != endpoint || profile["Address"] != device.WGAddress ||
		profile["PrivateKey"] == "" || profile["PrivateKey"] == serverKey {
		t.Fatalf("profile does not match the provisioned device and node: endpoint=%q address=%q", profile["Endpoint"], profile["Address"])
	}

	// kernelPeer returns the allowed IPs the agent applied for the device.
	kernelPeer := func() (string, bool) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "ip", "netns", "exec", agentNS, "wg", "show", "wg0", "allowed-ips").CombinedOutput()
		if err != nil {
			t.Fatalf("read agent WireGuard peers: %v: %s", err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if fields := strings.Fields(line); len(fields) > 0 && fields[0] == device.WGPublicKey {
				return strings.Join(fields[1:], " "), true
			}
		}
		return "", false
	}
	wireGuardLiveEventually(t, ctx, "kernel peer applied", func() bool {
		allowed, ok := kernelPeer()
		return ok && allowed == device.WGAddress
	})
	milestone("kernel_peer_applied")

	keyFile := filepath.Join(dir, "client.key")
	if err := os.WriteFile(keyFile, []byte(profile["PrivateKey"]+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	historyLiveCommand(t, "ip", "netns", "exec", clientNS, "wg", "set", "wg0", "private-key", keyFile,
		"peer", profile["PublicKey"], "endpoint", profile["Endpoint"], "allowed-ips", strings.ReplaceAll(profile["AllowedIPs"], " ", ""),
		"persistent-keepalive", profile["PersistentKeepalive"])
	historyLiveCommand(t, "ip", "-n", clientNS, "addr", "add", profile["Address"], "dev", "wg0")
	historyLiveCommand(t, "ip", "-n", clientNS, "link", "set", "wg0", "up")
	historyLiveCommand(t, "ip", "-n", clientNS, "route", "add", "192.0.2.2/32", "dev", "wg0")
	historyLiveStart(t, dir, "target", nil, "ip", "netns", "exec", targetNS, "python3", "-m", "http.server", "8080", "--bind", "192.0.2.2", "--directory", filepath.Join(dir, "www"))

	fetch := func() ([]byte, error) {
		return exec.CommandContext(ctx, "ip", "netns", "exec", clientNS, "curl", "--noproxy", "*", "-fsS", "--max-time", "3", targetURL).Output()
	}
	statsMark := api.mark()
	fetchCtx, stopFetch := context.WithTimeout(ctx, 20*time.Second)
	wireGuardLiveEventually(t, fetchCtx, "payload through WireGuard", func() bool {
		body, err := fetch()
		return err == nil && bytes.Equal(body, payload)
	})
	stopFetch()
	milestone("payload_delivered")

	if speed {
		verifyWireGuardLivePlanSpeeds(t, ctx, agentNS, clientNS, targetNS, device.WGAddress, func(mbps int) {
			updatePlan("speed_limit", mbps)
		})
		return
	}

	// One statement keeps the account total and its traffic log consistent.
	accounted := func() (used, up, down int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT u.traffic_used, COALESCE(SUM(l.up_bytes),0)::bigint, COALESCE(SUM(l.dn_bytes),0)::bigint
			FROM users u LEFT JOIN traffic_logs l ON l.device_id=$2 AND l.node_id=$3
			WHERE u.id=$1 GROUP BY u.traffic_used`, user, device.ID, node).Scan(&used, &up, &down); err != nil {
			t.Fatal(err)
		}
		return used, up, down
	}
	var used, up, down int64
	for used < payloadSize {
		statsMark = api.wait(t, ctx, statsMark, "POST | "+nodePath+"/stats")
		used, up, down = accounted()
		t.Logf("STATS used=%d upload=%d download=%d", used, up, down)
	}
	if used != up+down || down < payloadSize || up == 0 {
		t.Fatalf("tunnel bytes were not persisted to the account: used=%d upload=%d download=%d", used, up, down)
	}
	// Tunnel overhead is well under the payload, so this also detects double charging.
	if used >= 2*payloadSize {
		t.Fatalf("tunnel bytes were overcharged: used=%d payload=%d", used, payloadSize)
	}
	chargedAt := time.Now()
	milestone(fmt.Sprintf("account_charged used=%d upload=%d download=%d", used, up, down))

	wireGuardLiveEventually(t, ctx, "kernel peer removed at exhausted quota", func() bool {
		_, ok := kernelPeer()
		return !ok
	})
	milestone(fmt.Sprintf("kernel_peer_removed after_charge=%s", time.Since(chargedAt).Round(time.Millisecond)))
	if body, err := fetch(); err == nil {
		t.Fatalf("the revoked WireGuard peer still reached the target (%d bytes)", len(body))
	}
	var peers []json.RawMessage
	historyLiveJSON(t, base, "GET", nodePath+"/wireguard/peers?metering_ready=true", "", nodeKey, nil, 200, &peers)
	if len(peers) != 0 {
		t.Fatalf("the exhausted device is still provisioned: %d peers", len(peers))
	}
	wireGuardLiveText(t, base+profilePath, userToken, 404)
	finalUsed, finalUp, finalDown := accounted()
	if finalUsed < used || finalUsed != finalUp+finalDown {
		t.Fatalf("persisted account usage changed inconsistently: before=%d after=%d upload=%d download=%d", used, finalUsed, finalUp, finalDown)
	}
	updatePlan("traffic_limit", 0)
	wireGuardLiveText(t, base+profilePath, userToken, 404)
	for _, stats := range []struct{ path, token string }{
		{"/api/v1/user/traffic", userToken},
		{"/api/v1/admin/users/" + user + "/traffic", adminToken},
	} {
		var traffic struct {
			Limit      *int64  `json:"traffic_limit"`
			Percentage float64 `json:"percentage"`
			Unlimited  bool    `json:"unlimited"`
		}
		historyLiveJSON(t, base, "GET", stats.path, stats.token, "", nil, 200, &traffic)
		if traffic.Limit == nil || *traffic.Limit != 0 || traffic.Unlimited || traffic.Percentage != 100 {
			t.Fatalf("%s did not report a zero-byte quota as exhausted: %+v", stats.path, traffic)
		}
	}
	updatePlan("traffic_limit", 1<<20)
	wireGuardLiveEventually(t, ctx, "peer restored after increasing the plan allowance", func() bool {
		allowed, ok := kernelPeer()
		return ok && allowed == device.WGAddress
	})
	if restored := wireGuardLiveProfile(wireGuardLiveText(t, base+profilePath, userToken, 200)); restored["PrivateKey"] != profile["PrivateKey"] {
		t.Fatal("raising the allowance changed the device credential")
	}
	restoreCtx, stopRestore := context.WithTimeout(ctx, 20*time.Second)
	defer stopRestore()
	wireGuardLiveEventually(t, restoreCtx, "tunnel traffic after increasing the plan allowance", func() bool {
		body, err := fetch()
		return err == nil && bytes.Equal(body, payload)
	})
	t.Logf("LIVE_WIREGUARD_QUOTA_PASS agent_pid=%d usage=%d limit=%d restored=true elapsed=%s",
		agent.cmd.Process.Pid, finalUsed, quota, time.Since(started).Round(time.Millisecond))
}

func verifyWireGuardLivePlanSpeeds(t *testing.T, ctx context.Context, agentNS, clientNS, targetNS, address string, update func(int)) {
	t.Helper()
	prefix := "peer_" + strings.ReplaceAll(strings.TrimSuffix(address, "/32"), ".", "_") + "_"
	// Watch the rules the agent installed before collecting the next sample.
	for _, mbps := range []int{1, 2, 0} {
		update(mbps)
		wireGuardLiveEventually(t, ctx, fmt.Sprintf("agent applied %d Mbps", mbps), func() bool {
			output, err := exec.CommandContext(ctx, "ip", "netns", "exec", agentNS, "nft", "list", "chain", "ip", "proxima_wireguard", "speed_limit").CombinedOutput()
			if err != nil {
				t.Fatalf("read WireGuard speed rules: %v: %s", err, output)
			}
			rules := string(output)
			if mbps == 0 {
				return !strings.Contains(rules, prefix)
			}
			policy := fmt.Sprintf("%s%d_", prefix, mbps)
			return strings.Contains(rules, policy+"upload") && strings.Contains(rules, policy+"download")
		})
		for _, direction := range []string{"upload", "download"} {
			bps := wireGuardLiveRate(t, ctx, clientNS, targetNS, direction)
			if mbps == 0 {
				if bps < 4_000_000 {
					t.Fatalf("clearing the plan limit left WireGuard %s at %.0f bps", direction, bps)
				}
			} else if limit := float64(mbps) * 1_000_000; bps < 0.65*limit || bps > 1.10*limit {
				t.Fatalf("%d Mbps plan: WireGuard %s at %.0f bps", mbps, direction, bps)
			}
			t.Logf("WireGuard speed limit=%d Mbps direction=%s received=%.0f bps", mbps, direction, bps)
		}
	}
}

func wireGuardLiveRate(t *testing.T, ctx context.Context, clientNS, targetNS, direction string) float64 {
	t.Helper()
	// Give the buckets time to refill before iperf3's UDP setup datagram.
	time.Sleep(2 * time.Second)
	server := exec.CommandContext(ctx, "ip", "netns", "exec", targetNS, "iperf3", "-s", "-1", "-B", "192.0.2.2")
	server.Stderr = os.Stderr
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Process.Kill(); _ = server.Wait() }()
	ready, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	wireGuardLiveEventually(t, ready, "iperf3 target listener", func() bool {
		out, err := exec.CommandContext(ready, "ip", "netns", "exec", targetNS, "ss", "-ltn").Output()
		return err == nil && strings.Contains(string(out), ":5201")
	})
	args := []string{"netns", "exec", clientNS, "iperf3", "-c", "192.0.2.2", "-u", "-b", "8M", "-l", "1100", "-O", "2", "-t", "4", "-J"}
	if direction == "download" {
		args = append(args, "-R")
	}
	out, err := exec.CommandContext(ctx, "ip", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("iperf3 %s: %v: %s", direction, err, out)
	}
	var result struct {
		Error string `json:"error"`
		End   struct {
			SumReceived struct {
				Rate float64 `json:"bits_per_second"`
			} `json:"sum_received"`
		} `json:"end"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.Error != "" || result.End.SumReceived.Rate <= 0 {
		t.Fatalf("iperf3 %s did not measure a UDP receiver rate: %v: %s", direction, err, out)
	}
	return result.End.SumReceived.Rate
}

// wireGuardLiveLink joins two owned namespaces with an addressed veth pair.
// Deleting either namespace removes the pair.
func wireGuardLiveLink(t *testing.T, ns, name, address, peerNS, peerAddress string) {
	t.Helper()
	historyLiveCommand(t, "ip", "link", "add", name, "netns", ns, "type", "veth", "peer", "name", "uplink0", "netns", peerNS)
	for _, end := range [][3]string{{ns, name, address}, {peerNS, "uplink0", peerAddress}} {
		historyLiveCommand(t, "ip", "-n", end[0], "addr", "add", end[2], "dev", end[1])
		historyLiveCommand(t, "ip", "-n", end[0], "link", "set", end[1], "up")
	}
}

func wireGuardLiveEventually(t *testing.T, ctx context.Context, what string, done func() bool) {
	t.Helper()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for !done() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		}
	}
}

func wireGuardLiveText(t *testing.T, target, token string, want int) string {
	t.Helper()
	req, err := http.NewRequest("GET", target, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP GET %s status=%d bytes=%d", req.URL.Path, resp.StatusCode, len(body))
	if resp.StatusCode != want {
		t.Fatalf("HTTP status=%d, want %d", resp.StatusCode, want)
	}
	return string(body)
}

// wireGuardLiveProfile reads the wg-quick key/value lines. Keys are unique in a
// single-peer profile; base64 values keep their trailing '='.
func wireGuardLiveProfile(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	return fields
}
