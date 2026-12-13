package subscription_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proximavpn/proxima-vpn/api-server/internal/database"
	"github.com/proximavpn/proxima-vpn/api-server/internal/handlers"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

// This opt-in Linux proof uses production API/agent executables, actual patched
// runtimes, a private network/mount namespace, its own database and Redis.
func TestSingboxHysteriaRealAgentLifecycle(t *testing.T) {
	testSingboxHysteriaRealAgent(t, "history")
}

func TestHysteria2RealAgentTrafficQuota(t *testing.T) {
	testSingboxHysteriaRealAgent(t, "quota")
}

func TestHysteria2RealAgentSpeedLimit(t *testing.T) {
	testSingboxHysteriaRealAgent(t, "speed")
}

func testSingboxHysteriaRealAgent(t *testing.T, scenario string) {
	metered, shaped := scenario == "quota", scenario == "speed"
	binaries := os.Getenv("HISTORY_LIVE_BINARIES")
	if binaries == "" {
		t.Skip("HISTORY_LIVE_BINARIES enables real Linux lifecycle proof")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Fatal("live proof requires owned Linux root namespace privileges")
	}
	timeout := 4 * time.Minute
	if os.Getenv("HISTORY_LIVE_UI_HANDOFF") != "" {
		timeout = 30 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	dir, err := os.MkdirTemp("/tmp", "phi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { t.Logf("LIVE_EVIDENCE=%s", dir) })
	admin, err := pgx.Connect(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	dbName := "history_i_live_" + strings.ReplaceAll(crypto.NewUUID(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = dbName
	databaseURL, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	databaseURL.Path = "/" + dbName
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{dbName}.Sanitize()); err != nil {
			t.Error(err)
		}
		_ = admin.Close(context.Background())
		t.Logf("CLEANUP database=%s dropped", dbName)
	})
	if err := database.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	suffix := strings.ReplaceAll(crypto.NewUUID(), "-", "")[:8]
	ns, host, peer := "phi"+suffix, "phh"+suffix, "php"+suffix
	historyLiveCommand(t, "ip", "netns", "add", ns)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "netns", "delete", ns); t.Logf("CLEANUP namespace=%s deleted", ns) })
	historyLiveCommand(t, "ip", "link", "add", host, "type", "veth", "peer", "name", peer)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "link", "delete", host) })
	historyLiveCommand(t, "ip", "link", "set", peer, "netns", ns)
	historyLiveCommand(t, "ip", "addr", "add", "169.254.219.1/30", "dev", host)
	historyLiveCommand(t, "ip", "link", "set", host, "up")
	historyLiveCommand(t, "ip", "-n", ns, "addr", "add", "169.254.219.2/30", "dev", peer)
	historyLiveCommand(t, "ip", "-n", ns, "link", "set", peer, "up")
	historyLiveCommand(t, "ip", "-n", ns, "link", "set", "lo", "up")
	for _, path := range []string{"bin", "etc/node-agent/certs"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"xray", "hysteria"} {
		data, err := os.ReadFile(filepath.Join(binaries, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bin", name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hysteriaBinary, err := os.ReadFile(filepath.Join(binaries, "hysteria"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(hysteriaBinary)
	artifact := map[string]any{"runtime": "hysteria2", "commit": "ca8fbd874fd6ca82413948de6dc5924405e103e1", "version": "v2.13.0", "build": "hysteria2-ca8fbd874fd6-history-v1", "os": "linux", "arch": runtime.GOARCH, "path": filepath.Join(binaries, "hysteria"), "sha256": strings.Repeat("0", 64)}
	manifest := map[string]any{"schema_version": 1, "artifacts": []map[string]any{artifact}}
	manifestPath := filepath.Join(dir, "runtime-manifest.json")
	historyLiveWrite(t, manifestPath, manifest)
	installArgs := []string{"install-runtime", "--runtime", "hysteria2", "--manifest", manifestPath, "--destination", filepath.Join(dir, "bin/hysteria")}
	if err := exec.Command(filepath.Join(binaries, "node-agent"), installArgs...).Run(); err == nil {
		t.Fatal("runtime installer accepted a corrupt checksum")
	}
	artifact["sha256"] = hex.EncodeToString(sum[:])
	historyLiveWrite(t, manifestPath, manifest)
	historyLiveCommand(t, append([]string{filepath.Join(binaries, "node-agent")}, installArgs...)...)
	t.Logf("RUNTIME_STAGE_PASS runtime=hysteria2 sha256=%s", artifact["sha256"])
	certDir := filepath.Join(dir, "etc/node-agent/certs")
	historyLiveCommand(t, "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", certDir+"/key.pem", "-out", certDir+"/cert.pem", "-subj", "/CN=history.test", "-days", "1")
	node, user, device, group, plan, chain, adminID := crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID()
	credential, subToken, nodeKey := crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID()
	execSQL := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO admins(id,email,password_hash) VALUES($1,'live@example.test','unused')`, adminID)
	execSQL(`INSERT INTO nodes(id,name,api_key,ip,role,status,publish_direct,tls_cert_file,tls_key_file) VALUES($1,'History live',$2,'169.254.219.2','exit','online',true,'/etc/node-agent/certs/cert.pem','/etc/node-agent/certs/key.pem')`, node, nodeKey)
	execSQL(`INSERT INTO inbounds(node_id,protocol,port,tag,settings) VALUES($1,'hysteria2',24443,'hysteria2','{}')`, node)
	execSQL(`INSERT INTO node_groups(id,name) VALUES($1,'History live')`, group)
	execSQL(`INSERT INTO node_group_nodes VALUES($1,$2)`, group, node)
	execSQL(`INSERT INTO plans(id,name,duration_days,node_group_id) VALUES($1,'History live',30,$2)`, plan, group)
	execSQL(`INSERT INTO users(id,email,password_hash,sub_token,plan_id,is_active,status,traffic_used) VALUES($1,'live-user@example.test','unused',$2,$3,true,'active',713)`, user, subToken, plan)
	execSQL(`INSERT INTO devices(id,user_id,name,xray_uuid) VALUES($1,$2,'Live client',$3)`, device, user, credential)
	execSQL(`INSERT INTO node_chains(id,name,exit_node_id,exit_port,transport,health) VALUES($1,'History live',$2,24443,'udp','healthy')`, chain, node)
	execSQL(`INSERT INTO node_group_chains(node_group_id,chain_id) VALUES($1,$2)`, group, chain)
	const quotaPayload = "hysteria-quota-proof"
	const quota = 713 + 2*len(quotaPayload)
	if metered {
		execSQL(`UPDATE plans SET traffic_limit=$2 WHERE id=$1`, plan, quota)
	}
	redisPort, apiPort := historyLivePort(t), historyLivePort(t)
	redis := historyLiveStart(t, dir, "redis", nil, "redis-server", "--bind", "127.0.0.1", "--port", fmt.Sprint(redisPort), "--save", "", "--appendonly", "no", "--dir", dir)
	redis.wait(t, ctx, 0, "Ready to accept connections")
	const secret = "history-i-local-proof-secret"
	apiConfig := filepath.Join(dir, "api.json")
	historyLiveWrite(t, apiConfig, map[string]any{"server": map[string]any{"host": "0.0.0.0", "port": apiPort}, "storage": map[string]any{"local_path": dir + "/uploads"}})
	api := historyLiveStart(t, dir, "api", []string{"CONFIG_PATH=" + apiConfig, "DATABASE_URL=" + databaseURL.String(), "REDIS_URL=" + fmt.Sprintf("redis://127.0.0.1:%d/0", redisPort), "JWT_SECRET=" + secret, "SWAGGER_ENABLED=false"}, filepath.Join(binaries, "api-server"))
	api.wait(t, ctx, 0, "http://")
	base := fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	claims := handlers.AdminClaims{AdminID: adminID, Email: "live@example.test", RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	nodePath := "/api/v1/nodes/" + node
	controlPath := "/api/v1/admin/nodes/" + node + "/connection-logging"
	var historyConfig services.ConnectionHistoryConfig
	historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", "wrong", nil, 401, nil)
	historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
	if len(historyConfig.Bindings) != 1 || historyConfig.Bindings[0].Label != credential {
		t.Fatal("actual Hysteria authenticated label not bound")
	}
	oldRef := historyConfig.Bindings[0].CredentialRef
	// New nodes permit one inbound each. Exercise actual generated labels on
	// separate nodes rather than bypass that production schema constraint.
	for _, protocol := range []string{"vmess_ws", "trojan_tls", "shadowsocks"} {
		bindingNode := crypto.NewUUID()
		execSQL(`INSERT INTO nodes(id,name,api_key,ip,role,status,tls_cert_file,tls_key_file) VALUES($1,'History binding',$2,'169.254.219.2','exit','online','/etc/node-agent/certs/cert.pem','/etc/node-agent/certs/key.pem')`, bindingNode, nodeKey)
		execSQL(`INSERT INTO node_group_nodes VALUES($1,$2)`, group, bindingNode)
		execSQL(`INSERT INTO inbounds(node_id,protocol,port,tag,settings) VALUES($1,$2,24444,$2,'{"path":"/live","method":"aes-256-gcm","password":"local-fixture-shared"}')`, bindingNode, protocol)
		bindingPath := "/api/v1/nodes/" + bindingNode
		var generatedConfig struct {
			Inbounds []struct {
				Tag      string `json:"tag"`
				Settings struct {
					Clients []struct {
						Email string `json:"email"`
					} `json:"clients"`
				} `json:"settings"`
			} `json:"inbounds"`
		}
		var generatedHistory services.ConnectionHistoryConfig
		historyLiveJSON(t, base, "GET", bindingPath+"/config", "", nodeKey, nil, 200, &generatedConfig)
		historyLiveJSON(t, base, "GET", bindingPath+"/connection-history/config", "", nodeKey, nil, 200, &generatedHistory)
		if len(generatedHistory.Bindings) != 1 {
			t.Fatalf("%s generated bindings=%d, want one", protocol, len(generatedHistory.Bindings))
		}
		binding := generatedHistory.Bindings[0]
		if protocol == "shadowsocks" {
			if binding.Kind != "shared" || binding.Label != protocol {
				t.Fatalf("shared credential gained a device owner: %+v", binding)
			}
		} else {
			found := false
			for _, inbound := range generatedConfig.Inbounds {
				for _, configured := range inbound.Settings.Clients {
					if binding.InboundTag != inbound.Tag || binding.Label != configured.Email || binding.Kind != "device" {
						t.Fatal("binding did not use the complete actual authenticated email")
					}
					found = true
				}
			}
			if !found {
				t.Fatal("generated config omitted eligible device")
			}
		}
		execSQL(`DELETE FROM nodes WHERE id=$1`, bindingNode)
	}
	historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
	if len(historyConfig.Bindings) != 1 || historyConfig.Bindings[0].CredentialRef != oldRef {
		t.Fatal("unrelated runtime removal rotated retained Hysteria credential")
	}
	if shaped {
		execSQL(`UPDATE plans SET speed_limit=1 WHERE id=$1`, plan)
	}
	historyLiveWrite(t, dir+"/etc/node-agent/config.json", map[string]any{"server_url": fmt.Sprintf("http://169.254.219.1:%d", apiPort), "node_id": node, "api_key": nodeKey})
	mark := api.mark()
	agent := historyLiveStart(t, dir, "agent", nil, "ip", "netns", "exec", ns, "unshare", "--mount", "--propagation", "private", "sh", "-c",
		`mount --bind "$1/bin" /usr/local/bin && mount --bind "$1/etc" /etc && exec "$2" run --config /etc/node-agent/config.json`, "history-agent", dir, filepath.Join(binaries, "node-agent"))
	if shaped {
		startup, stop := context.WithTimeout(ctx, 45*time.Second)
		defer stop()
		agent.wait(t, startup, 0, "server up and running")
	}
	readControl := func() map[string]any {
		t.Helper()
		var out map[string]any
		historyLiveJSON(t, base, "GET", controlPath, token, "", nil, 200, &out)
		return out
	}
	waitState := func(after int, state string) map[string]any {
		t.Helper()
		for {
			after = api.wait(t, ctx, after, "POST | "+nodePath+"/heartbeat")
			out := readControl()
			t.Logf("STATUS observed=%v wanted=%s desired=%v applied=%v error=%v queue=%v",
				out["state"], state, out["desired_revision"], out["applied_revision"], out["error_code"], out["queue_bytes"])
			if out["state"] == state {
				t.Logf("STATUS %s revision=%v epoch=%v producers=%v", state, out["applied_revision"], out["applied_collection_epoch"], out["producers"])
				return out
			}
		}
	}
	initial := waitState(mark, "off")
	if metered || shaped {
		for heartbeat := mark; ; {
			heartbeat = api.wait(t, ctx, heartbeat, "POST | "+nodePath+"/heartbeat")
			var ready bool
			if err := pool.QueryRow(ctx, `SELECT CASE WHEN $2 THEN shaped_inbounds ELSE metered_inbounds END <> '{}'::jsonb FROM nodes WHERE id=$1`, node, shaped).Scan(&ready); err != nil {
				t.Fatal(err)
			}
			if ready {
				break
			}
		}
	}
	if shaped {
		historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
		if len(historyConfig.Bindings) != 1 || historyConfig.Bindings[0].Label != credential {
			t.Fatal("the shaped Hysteria2 device is missing its history binding")
		}
	}
	var initialDigest, finalDigest services.ConfigDigest
	historyLiveJSON(t, base, "GET", nodePath+"/config/digest", "", nodeKey, nil, 200, &initialDigest)
	auth := credential + ":" + credential
	if !shaped {
		var profile struct {
			Outbounds []struct {
				Type     string `json:"type"`
				Password string `json:"password"`
			} `json:"outbounds"`
		}
		historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 200, &profile)
		found := false
		for _, out := range profile.Outbounds {
			if out.Type == "hysteria2" && out.Password == auth {
				found = true
			}
		}
		if !found {
			t.Fatal("public profile omitted or mismatched userpass")
		}
	}
	historyLiveWrite(t, dir+"/client.json", map[string]any{"server": "127.0.0.1:24443", "auth": auth, "tls": map[string]any{"insecure": true}, "socks5": map[string]any{"listen": "0.0.0.0:20801"}})
	hyClient := historyLiveStart(t, dir, "client", nil, "ip", "netns", "exec", ns, filepath.Join(binaries, "hysteria"), "client", "--config", dir+"/client.json")
	hyClient.wait(t, ctx, 0, "SOCKS5 server listening")
	if shaped {
		verifyHysteriaLiveSpeed(t, "169.254.219.2:20801")
		return
	}
	echo, err := net.Listen("tcp", "169.254.219.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	echoDone := make(chan struct{})
	go func() {
		defer close(echoDone)
		conn, err := echo.Accept()
		if err == nil {
			defer func() { _ = conn.Close() }()
			_, _ = io.Copy(conn, conn)
		}
	}()
	conn := historyLiveSOCKS(t, "169.254.219.2:20801", echo.Addr().String())
	defer func() { _ = conn.Close() }()
	payload := func(label string) {
		t.Helper()
		data := []byte(label)
		if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write(data); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(data))
		if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("payload %s: %v", label, err)
		}
		if err := conn.SetDeadline(time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if metered {
		statsMark, agentMark := api.mark(), agent.mark()
		payload(quotaPayload)
		for {
			statsMark = api.wait(t, ctx, statsMark, "POST | "+nodePath+"/stats")
			var used int
			if err := pool.QueryRow(ctx, `SELECT traffic_used FROM users WHERE id=$1`, user).Scan(&used); err != nil {
				t.Fatal(err)
			}
			if used != 713 {
				if used != quota {
					t.Fatalf("the metered payload was not charged once in each direction: got %d want %d", used, quota)
				}
				break
			}
		}
		historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 403, nil)
		agent.wait(t, ctx, agentMark, "[hysteria2] process exited")
		if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte(quotaPayload)); err == nil {
			got := make([]byte, len(quotaPayload))
			if _, err := io.ReadFull(conn, got); err == nil {
				t.Fatal("the open Hysteria2 connection can still forward traffic after quota revocation")
			}
		}
		t.Logf("LIVE_HYSTERIA_QUOTA_PASS usage=%d", quota)
		return
	}
	payload("before-enable")
	toggle := func(enabled bool, state string) map[string]any {
		t.Helper()
		current := readControl()
		before := api.mark()
		historyLiveJSON(t, base, "POST", "/api/v1/admin/nodes/connection-logging", token, "", map[string]any{"nodes": []map[string]any{{"id": node, "expected_revision": current["desired_revision"]}}, "enabled": enabled}, 200, nil)
		return waitState(before, state)
	}
	on := toggle(true, "collecting")
	payload("first-epoch")
	toggle(false, "off")
	payload("while-disabled")
	second := toggle(true, "collecting")
	if on["collection_epoch"] == second["collection_epoch"] {
		t.Fatal("reenable reused epoch")
	}
	producerBoot := func(status map[string]any) any {
		t.Helper()
		producers, ok := status["producers"].([]any)
		if !ok || len(producers) != 1 {
			t.Fatal("expected the actual Hysteria supplier")
		}
		producer, ok := producers[0].(map[string]any)
		if !ok {
			t.Fatal("invalid producer status")
		}
		return producer["observer_boot_id"]
	}
	if producerBoot(initial) == nil || producerBoot(initial) != producerBoot(second) {
		t.Fatal("toggle restarted runtime observer")
	}
	historyLiveJSON(t, base, "GET", nodePath+"/config/digest", "", nodeKey, nil, 200, &finalDigest)
	if initialDigest.Hash != finalDigest.Hash {
		t.Fatal("logging toggle changed VPN config digest")
	}
	payload("second-epoch")
	beforeEnd := api.mark()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	<-echoDone
	for {
		beforeEnd = api.wait(t, ctx, beforeEnd, "POST | "+nodePath+"/connection-history")
		var page services.ConnectionHistoryPage
		historyLiveJSON(t, base, "GET", "/api/v1/admin/connection-history/flows?node_id="+node, token, "", nil, 200, &page)
		final := false
		for _, row := range page.Items {
			if row.Event.Kind == "flow_end" && row.Event.Bytes.Final {
				final = true
				if row.Event.Auth.Kind != "device" || row.Event.Auth.CredentialRef == nil || *row.Event.Auth.CredentialRef != oldRef ||
					row.Event.Bytes.Upload == nil || row.Event.Bytes.Download == nil ||
					uint64(*row.Event.Bytes.Upload) != uint64(len("second-epoch")) ||
					uint64(*row.Event.Bytes.Download) != uint64(len("second-epoch")) ||
					!row.Event.Lifecycle.PartialStart || string(row.Event.CollectionEpoch) != second["collection_epoch"] {
					t.Fatalf("held flow attribution/epoch/counters mismatch: %+v", row.Event)
				}
				t.Logf("FLOW_FINAL event=%s auth=%s upload=%s download=%s partial_start=%t", row.Event.EventID, row.Event.Auth.Kind, row.Event.Bytes.Upload.String(), row.Event.Bytes.Download.String(), row.Event.Lifecycle.PartialStart)
			}
		}
		if final {
			break
		}
	}
	execSQL(`UPDATE inbounds SET enabled=false WHERE node_id=$1`, node)
	historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 503, nil)
	execSQL(`UPDATE inbounds SET enabled=true WHERE node_id=$1`, node)
	execSQL(`UPDATE users SET is_active=false WHERE id=$1`, user)
	historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 403, nil)
	execSQL(`UPDATE users SET is_active=true WHERE id=$1`, user)
	// Rotate and revoke through the production private config path.
	execSQL(`UPDATE devices SET xray_uuid=$2 WHERE id=$1`, device, crypto.NewUUID())
	historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
	if len(historyConfig.Bindings) != 1 || historyConfig.Bindings[0].CredentialRef == oldRef {
		t.Fatal("rotation reused immutable binding")
	}
	execSQL(`DELETE FROM devices WHERE id=$1`, device)
	historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
	if len(historyConfig.Bindings) != 0 {
		t.Fatal("deleted device retained active binding")
	}
	var used int64
	if err := pool.QueryRow(ctx, `SELECT traffic_used FROM users WHERE id=$1`, user).Scan(&used); err != nil || used != 713 {
		t.Fatalf("billing changed: %d %v", used, err)
	}
	t.Logf("LIVE_CONNECTED_PASS agent_pid=%d final_binding_revision=%s quota=%d", agent.cmd.Process.Pid, historyConfig.Revision.String(), used)
	if handoff := os.Getenv("HISTORY_LIVE_UI_HANDOFF"); handoff != "" {
		execSQL(`INSERT INTO devices(id,user_id,name,xray_uuid) VALUES($1,$2,'Live client',$3)`, device, user, credential)
		historyLiveJSON(t, base, "GET", nodePath+"/connection-history/config", "", nodeKey, nil, 200, &historyConfig)
		toggle(false, "off")
		historyLiveBrowserHandoff(t, ctx, pool, api, binaries, dir, base, node, group, user, device, token, handoff)
	}
}

func verifyHysteriaLiveSpeed(t *testing.T, socksAddress string) {
	t.Helper()
	const connections = 2
	payload := make([]byte, 512<<10)
	measure := func(upload bool) float64 {
		t.Helper()
		listener, err := net.Listen("tcp", "169.254.219.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = listener.Close() }()
		serverDone := make(chan error, connections)
		for range connections {
			go func() {
				target, err := listener.Accept()
				if err != nil {
					serverDone <- err
					return
				}
				defer func() { _ = target.Close() }()
				if err := target.SetDeadline(time.Now().Add(25 * time.Second)); err != nil {
					serverDone <- err
					return
				}
				if upload {
					if _, err := io.CopyN(io.Discard, target, int64(len(payload))); err != nil {
						serverDone <- err
						return
					}
					_, err = target.Write([]byte{1})
				} else {
					if _, err := io.ReadFull(target, make([]byte, 1)); err != nil {
						serverDone <- err
						return
					}
					_, err = io.Copy(target, bytes.NewReader(payload))
				}
				serverDone <- err
			}()
		}
		clients := make([]net.Conn, connections)
		for i := range clients {
			client := historyLiveSOCKS(t, socksAddress, listener.Addr().String())
			defer func() { _ = client.Close() }()
			if err := client.SetDeadline(time.Now().Add(25 * time.Second)); err != nil {
				t.Fatal(err)
			}
			clients[i] = client
		}
		clientDone := make(chan error, connections)
		started := time.Now()
		for _, client := range clients {
			go func() {
				if upload {
					if _, err := io.Copy(client, bytes.NewReader(payload)); err != nil {
						clientDone <- err
						return
					}
					_, err := io.ReadFull(client, make([]byte, 1))
					clientDone <- err
					return
				}
				if _, err := client.Write([]byte{1}); err != nil {
					clientDone <- err
					return
				}
				_, err := io.CopyN(io.Discard, client, int64(len(payload)))
				clientDone <- err
			}()
		}
		for range connections {
			if err := <-clientDone; err != nil {
				t.Fatal(err)
			}
		}
		bitsPerSecond := float64(len(payload)*connections*8) / time.Since(started).Seconds()
		for range connections {
			if err := <-serverDone; err != nil {
				t.Fatal(err)
			}
		}
		return bitsPerSecond
	}
	upload, download := measure(true), measure(false)
	if upload < 650_000 || upload > 1_250_000 || download < 650_000 || download > 1_250_000 {
		t.Fatalf("1 Mbps across two Hysteria2 connections: upload %.0f bps, download %.0f bps", upload, download)
	}
	t.Logf("LIVE_HYSTERIA_SPEED_PASS upload=%.0f download=%.0f connections=%d", upload, download, connections)
}
