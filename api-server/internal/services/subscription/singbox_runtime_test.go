package subscription_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/proximavpn/proxima-vpn/api-server/internal/handlers"
	"github.com/proximavpn/proxima-vpn/api-server/internal/services"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
	"github.com/proximavpn/proxima-vpn/pkg/nodeprov"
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

const hysteriaLiveTarget = "192.0.2.5"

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
	if shaped {
		// Three applied rates, each waiting up to one 30 s agent poll.
		timeout = 8 * time.Minute
	} else if metered {
		timeout = 6 * time.Minute
	}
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
	pool, databaseURL := historyLiveDatabase(t, ctx, "history_i_live_")
	suffix := strings.ReplaceAll(crypto.NewUUID(), "-", "")[:8]
	ns, host, peer := "phi"+suffix, "phh"+suffix, "php"+suffix
	historyLiveCommand(t, "ip", "netns", "add", ns)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "netns", "delete", ns); t.Logf("CLEANUP namespace=%s deleted", ns) })
	historyLiveCommand(t, "ip", "link", "add", host, "type", "veth", "peer", "name", peer)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "link", "delete", host) })
	historyLiveCommand(t, "ip", "link", "set", peer, "netns", ns)
	historyLiveCommand(t, "ip", "addr", "add", "169.254.219.1/30", "dev", host)
	historyLiveCommand(t, "ip", "addr", "add", hysteriaLiveTarget+"/30", "dev", host)
	historyLiveCommand(t, "ip", "link", "set", host, "up")
	historyLiveCommand(t, "ip", "-n", ns, "addr", "add", "169.254.219.2/30", "dev", peer)
	historyLiveCommand(t, "ip", "-n", ns, "addr", "add", "192.0.2.6/30", "dev", peer)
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
	const tlsDomain = "history.test"
	certFile, keyFile := tlsDomain+".crt", tlsDomain+".key"
	historyLiveCommand(t, "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", filepath.Join(certDir, keyFile), "-out", filepath.Join(certDir, certFile), "-subj", "/CN="+tlsDomain, "-addext", "subjectAltName=DNS:"+tlsDomain, "-days", "90")
	node, user, device, group, plan, chain, adminID := crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID()
	credential, subToken, nodeKey := crypto.NewUUID(), crypto.NewUUID(), crypto.NewUUID()
	execSQL := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL(`INSERT INTO admins(id,email,password_hash) VALUES($1,'live@example.test','unused')`, adminID)
	execSQL(`INSERT INTO nodes(id,name,api_key,ip,role,status,publish_direct,tls_cert_file,tls_key_file,tls_domain) VALUES($1,'History live',$2,'169.254.219.2','exit','online',true,$3,$4,$5)`, node, nodeKey, "/etc/node-agent/certs/"+certFile, "/etc/node-agent/certs/"+keyFile, tlsDomain)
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
	api := historyLiveStart(t, dir, "api", []string{"CONFIG_PATH=" + apiConfig, "DATABASE_URL=" + databaseURL, "REDIS_URL=" + fmt.Sprintf("redis://127.0.0.1:%d/0", redisPort), "JWT_SECRET=" + secret, "SWAGGER_ENABLED=false"}, filepath.Join(binaries, "api-server"))
	api.wait(t, ctx, 0, "http://")
	base := fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	claims := handlers.AdminClaims{AdminID: adminID, Email: "live@example.test", RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	nodePath := "/api/v1/nodes/" + node
	controlPath := "/api/v1/admin/nodes/" + node + "/connection-logging"
	// Plan limits change only through the production admin endpoint.
	updatePlan := func(field string, value int64) {
		t.Helper()
		var updated map[string]any
		historyLiveJSON(t, base, "PUT", "/api/v1/admin/plans/"+plan, token, "", map[string]any{field: value}, 200, &updated)
		if got, ok := updated[field].(float64); !ok || int64(got) != value {
			t.Fatalf("admin plan update returned %s=%v, want %d", field, updated[field], value)
		}
		t.Logf("ADMIN_PLAN_UPDATE %s=%d", field, value)
	}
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
		updatePlan("speed_limit", 1)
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
	var inboundID string
	var inboundSettings []byte
	if err := pool.QueryRow(ctx, `SELECT id::text, settings FROM inbounds WHERE node_id=$1 AND protocol='hysteria2'`, node).Scan(&inboundID, &inboundSettings); err != nil {
		t.Fatal(err)
	}
	expectedHash, err := nodeprov.AuxiliaryInboundHash("hysteria2", 24443, inboundSettings, tlsDomain)
	if err != nil {
		t.Fatal(err)
	}
	// Mirrors the subscription gate: a fresh heartbeat must report the current
	// canonical inbound applied, and limited plans need the limit applied too.
	waitAuxiliaryReady := func(after int, column string) {
		t.Helper()
		for {
			after = api.wait(t, ctx, after, "POST | "+nodePath+"/heartbeat")
			var applied, limited string
			var fresh bool
			if err := pool.QueryRow(ctx, `SELECT COALESCE(applied_inbounds->>$2::text,''), COALESCE(`+column+`->>$2::text,''),
				COALESCE(last_seen >= NOW() - INTERVAL '40 seconds', false) FROM nodes WHERE id=$1`, node, inboundID).Scan(&applied, &limited, &fresh); err != nil {
				t.Fatal(err)
			}
			if applied == expectedHash && limited == applied && fresh {
				t.Logf("AUXILIARY_READY inbound=%s hash=%s %s", inboundID, applied, column)
				return
			}
		}
	}
	if metered {
		waitAuxiliaryReady(mark, "metered_inbounds")
	} else if shaped {
		waitAuxiliaryReady(mark, "shaped_inbounds")
	} else {
		waitAuxiliaryReady(mark, "applied_inbounds")
	}
	if shaped {
		// The agent reconciles bindings on its next poll. A second request
		// to the config endpoint can race that update and receive a 409.
		history := services.NewConnectionHistoryService(pool)
		for after := api.mark(); ; {
			after = api.wait(t, ctx, after, "GET | "+nodePath+"/connection-history/config")
			cfg, err := history.Config(ctx, node)
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Bindings) == 1 && cfg.Bindings[0].Label == credential {
				break
			}
			t.Logf("waiting for the shaped Hysteria2 binding at revision %v (%d bindings)", cfg.Revision, len(cfg.Bindings))
		}
	}
	var initialDigest, finalDigest services.ConfigDigest
	historyLiveJSON(t, base, "GET", nodePath+"/config/digest", "", nodeKey, nil, 200, &initialDigest)
	auth := credential + ":" + credential
	profilePath := "/sub/" + subToken + "/" + device + "?format=singbox&protocol=hysteria2"
	startClient := func(t *testing.T, name string, port int) string {
		t.Helper()
		var profile struct {
			Outbounds []struct {
				Type       string `json:"type"`
				Server     string `json:"server"`
				ServerPort int    `json:"server_port"`
				Password   string `json:"password"`
				TLS        struct {
					Enabled    bool   `json:"enabled"`
					ServerName string `json:"server_name"`
					Insecure   bool   `json:"insecure"`
				} `json:"tls"`
			} `json:"outbounds"`
		}
		historyLiveJSON(t, base, "GET", profilePath, "", "", nil, 200, &profile)
		for _, out := range profile.Outbounds {
			if out.Type != "hysteria2" {
				continue
			}
			if out.Server != "169.254.219.2" || out.ServerPort != 24443 || out.Password != auth ||
				!out.TLS.Enabled || out.TLS.Insecure || out.TLS.ServerName != tlsDomain {
				t.Fatal("dedicated Hysteria2 profile has unexpected connection settings")
			}
			path := filepath.Join(dir, name+".json")
			historyLiveWrite(t, path, map[string]any{
				"server": net.JoinHostPort(out.Server, fmt.Sprint(out.ServerPort)),
				"auth":   out.Password,
				"tls":    map[string]any{"sni": out.TLS.ServerName, "ca": filepath.Join(certDir, certFile)},
				"socks5": map[string]any{"listen": fmt.Sprintf("0.0.0.0:%d", port)},
			})
			hyClient := historyLiveStart(t, dir, name, nil, "ip", "netns", "exec", ns, filepath.Join(binaries, "hysteria"), "client", "--config", path)
			hyClient.wait(t, ctx, 0, "SOCKS5 server listening")
			return fmt.Sprintf("169.254.219.2:%d", port)
		}
		t.Fatal("dedicated profile omitted the Hysteria2 outbound")
		return ""
	}
	// The agent writes the runtime config under the bind-mounted /etc.
	hysteriaConfig := func(admitted bool, rates map[string]int) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "etc/node-agent/hysteria2-config.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Auth struct {
				Type     string            `json:"type"`
				UserPass map[string]string `json:"userpass"`
			} `json:"auth"`
			Rates map[string]int `json:"proximaDeviceRates"`
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Auth.Type != "userpass" || (cfg.Auth.UserPass[credential] == credential) != admitted || !maps.Equal(cfg.Rates, rates) {
			t.Fatalf("applied Hysteria2 config admitted=%t rates=%v, want admitted=%t rates=%v", cfg.Auth.UserPass[credential] == credential, cfg.Rates, admitted, rates)
		}
		t.Logf("HYSTERIA_CONFIG admitted=%t rates=%v", admitted, rates)
	}
	waitHysteriaRestart := func(after int) {
		t.Helper()
		after = agent.wait(t, ctx, after, "[hysteria2] process exited")
		agent.wait(t, ctx, after, "server up and running")
	}
	socks := startClient(t, "client", 20801)
	if shaped {
		hysteriaConfig(true, map[string]int{credential: 1})
		// Limited devices remain VLESS-only in the generic profile.
		historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 503, nil)
		verifyHysteriaLiveSpeed(t, socks, 1)
		verifyHysteriaLiveUDP(t, socks, startClient, 1)
		for i, mbps := range []int{2, 0} {
			agentMark := agent.mark()
			updatePlan("speed_limit", int64(mbps))
			waitHysteriaRestart(agentMark)
			rates, column, name := map[string]int{}, "applied_inbounds", "client-unlimited"
			if mbps > 0 {
				rates[credential], column, name = mbps, "shaped_inbounds", fmt.Sprintf("client-%dmbps", mbps)
			}
			hysteriaConfig(true, rates)
			waitAuxiliaryReady(api.mark(), column)
			// A restarted server leaves the old QUIC session silent until its
			// idle timeout, so each applied rate uses a fresh client tunnel.
			socks = startClient(t, name, 20802+i)
			if mbps > 0 {
				historyLiveJSON(t, base, "GET", "/sub/"+subToken+"/"+device+"?format=singbox", "", "", nil, 503, nil)
				verifyHysteriaLiveSpeed(t, socks, mbps)
				verifyHysteriaLiveUDP(t, socks, startClient, mbps)
				continue
			}
			verifyHysteriaLiveUnbounded(t, socks)
		}
		return
	}
	echo, err := net.Listen("tcp", hysteriaLiveTarget+":0")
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
	conn := historyLiveSOCKS(t, socks, echo.Addr().String())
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
		historyLiveJSON(t, base, "GET", profilePath, "", "", nil, 403, nil)
		agent.wait(t, ctx, agentMark, "[hysteria2] process exited")
		hysteriaConfig(false, nil)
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

		// Raising the limit must readmit the same credential on the live node.
		const recoveryPayload = "hysteria-quota-recovery-proof"
		recoveredLimit, recoveredUsage := int64(quota+4096), quota+2*len(recoveryPayload)
		agentMark = agent.mark()
		updatePlan("traffic_limit", recoveredLimit)
		waitHysteriaRestart(agentMark)
		hysteriaConfig(true, nil)
		waitAuxiliaryReady(api.mark(), "metered_inbounds")
		recovered := startClient(t, "client-recovered", 20802)
		statsMark = api.mark()
		hysteriaLiveEcho(t, recovered, recoveryPayload)
		for {
			statsMark = api.wait(t, ctx, statsMark, "POST | "+nodePath+"/stats")
			var used int
			if err := pool.QueryRow(ctx, `SELECT traffic_used FROM users WHERE id=$1`, user).Scan(&used); err != nil {
				t.Fatal(err)
			}
			if used != quota {
				if used != recoveredUsage {
					t.Fatalf("the recovered payload was not charged to the account once in each direction: got %d want %d", used, recoveredUsage)
				}
				break
			}
		}
		t.Logf("LIVE_HYSTERIA_QUOTA_RECOVERY_PASS limit=%d usage=%d", recoveredLimit, recoveredUsage)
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

// verifyHysteriaLiveSpeed transfers complete payloads over two TCP streams
// that must stay within one device budget together.
func verifyHysteriaLiveSpeed(t *testing.T, socksAddress string, mbps int) {
	t.Helper()
	const connections = 2
	limit := float64(mbps) * 1_000_000
	size := mbps * (512 << 10)
	upload := measureHysteriaLiveTCP(t, socksAddress, true, connections, size, 25*time.Second)
	download := measureHysteriaLiveTCP(t, socksAddress, false, connections, size, 25*time.Second)
	if upload < 0.65*limit || upload > 1.25*limit || download < 0.65*limit || download > 1.25*limit {
		t.Fatalf("%d Mbps across two Hysteria2 connections: upload %.0f bps, download %.0f bps", mbps, upload, download)
	}
	t.Logf("LIVE_HYSTERIA_SPEED_PASS mbps=%d upload=%.0f download=%.0f connections=%d", mbps, upload, download, connections)
}

// verifyHysteriaLiveUnbounded requires TCP and UDP to clearly exceed the
// 2 Mbps budget that the unlimited plan replaced.
func verifyHysteriaLiveUnbounded(t *testing.T, socksAddress string) {
	t.Helper()
	const connections, tcpFloor, udpOffered, udpFloor = 2, 8_000_000, 10_000_000, 4_000_000
	upload := measureHysteriaLiveTCP(t, socksAddress, true, connections, 8<<20, time.Minute)
	download := measureHysteriaLiveTCP(t, socksAddress, false, connections, 8<<20, time.Minute)
	_, udpUpload := measureHysteriaLiveFlows(t, "", socksAddress, true, udpOffered)
	_, udpDownload := measureHysteriaLiveFlows(t, "", socksAddress, false, udpOffered)
	if upload < tcpFloor || download < tcpFloor || udpUpload < udpFloor || udpDownload < udpFloor {
		t.Fatalf("unlimited Hysteria2 plan is still bounded: tcp upload %.0f, download %.0f; udp upload %.0f, download %.0f bps", upload, download, udpUpload, udpDownload)
	}
	t.Logf("LIVE_HYSTERIA_UNBOUNDED_PASS tcp_upload=%.0f tcp_download=%.0f udp_upload=%.0f udp_download=%.0f", upload, download, udpUpload, udpDownload)
}

// verifyHysteriaLiveUDP saturates UDP alone, then opens TCP and UDP on separate
// tunnels for the same device. Both tunnels must share the one device rate.
func verifyHysteriaLiveUDP(t *testing.T, tcpSOCKS string, startUDP func(*testing.T, string, int) string, mbps int) {
	t.Helper()
	limit := float64(mbps) * 1_000_000
	for i, upload := range []bool{true, false} {
		direction := "download"
		if upload {
			direction = "upload"
		}
		port := 20810 + 10*mbps + 2*i
		// Closing each client's QUIC connection clears any datagrams queued
		// at the old destination while the sender exceeded the plan rate.
		t.Run(fmt.Sprintf("%dMbps_%s_udp", mbps, direction), func(t *testing.T) {
			udpSOCKS := startUDP(t, fmt.Sprintf("client-%d-udp", port), port)
			_, delivered := measureHysteriaLiveFlows(t, "", udpSOCKS, upload, 3*limit)
			if delivered < 0.6*limit || delivered > 1.3*limit {
				t.Fatalf("%d Mbps Hysteria2 UDP %s delivered %.0f bps from %.0f bps offered", mbps, direction, delivered, 3*limit)
			}
			t.Logf("LIVE_HYSTERIA_UDP_PASS mbps=%d direction=%s udp=%.0f", mbps, direction, delivered)
		})
		t.Run(fmt.Sprintf("%dMbps_%s_tcp_udp", mbps, direction), func(t *testing.T) {
			udpSOCKS := startUDP(t, fmt.Sprintf("client-%d-udp", port+1), port+1)
			tcp, udp := measureHysteriaLiveFlows(t, tcpSOCKS, udpSOCKS, upload, 3*limit)
			if tcp <= 0 || udp <= 0 || tcp+udp < 0.6*limit || tcp+udp > 1.35*limit {
				t.Fatalf("%d Mbps Hysteria2 TCP and UDP %s do not share one budget: tcp %.0f bps, udp %.0f bps", mbps, direction, tcp, udp)
			}
			t.Logf("LIVE_HYSTERIA_MIXED_PASS mbps=%d direction=%s tcp=%.0f udp=%.0f", mbps, direction, tcp, udp)
		})
	}
}

func measureHysteriaLiveTCP(t *testing.T, socksAddress string, upload bool, connections, size int, deadline time.Duration) float64 {
	t.Helper()
	payload := make([]byte, size)
	listener, err := net.Listen("tcp", hysteriaLiveTarget+":0")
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
			if err := target.SetDeadline(time.Now().Add(deadline)); err != nil {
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
		if err := client.SetDeadline(time.Now().Add(deadline)); err != nil {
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

const hysteriaLiveDatagram = 1000

// measureHysteriaLiveFlows saturates one direction with the selected flows and
// returns the rates delivered to their receivers after a warmup. UDP is paced
// at offeredUDP bits per second through the client's SOCKS5 UDP association.
func measureHysteriaLiveFlows(t *testing.T, tcpSOCKS, udpSOCKS string, upload bool, offeredUDP float64) (tcpBps, udpBps float64) {
	t.Helper()
	const warmup, window = 1500 * time.Millisecond, 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	var closers []io.Closer
	defer func() {
		cancel()
		for _, closer := range closers {
			_ = closer.Close()
		}
		wg.Wait()
	}()
	var tcpBytes, udpBytes atomic.Int64
	tcpEnded := make(chan error, 1)
	if tcpSOCKS != "" {
		listener, err := net.Listen("tcp", hysteriaLiveTarget+":0")
		if err != nil {
			t.Fatal(err)
		}
		closers = append(closers, listener)
		accepted := make(chan net.Conn, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if conn, err := listener.Accept(); err == nil {
				accepted <- conn
			}
		}()
		client := historyLiveSOCKS(t, tcpSOCKS, listener.Addr().String())
		closers = append(closers, client)
		var target net.Conn
		select {
		case target = <-accepted:
		case <-time.After(10 * time.Second):
			t.Fatal("TCP target was not reached through Hysteria2")
		}
		closers = append(closers, target)
		sender, receiver := target, client
		if upload {
			sender, receiver = client, target
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			chunk := make([]byte, 32<<10)
			for ctx.Err() == nil {
				if _, err := sender.Write(chunk); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			buf := make([]byte, 64<<10)
			for {
				n, err := receiver.Read(buf)
				tcpBytes.Add(int64(n))
				if err != nil {
					if ctx.Err() == nil {
						tcpEnded <- err
					}
					return
				}
			}
		}()
	}
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(hysteriaLiveTarget)})
	if err != nil {
		t.Fatal(err)
	}
	closers = append(closers, target)
	control, relay := hysteriaLiveSOCKSUDP(t, udpSOCKS)
	closers = append(closers, control, relay)
	targetAddr := target.LocalAddr().(*net.UDPAddr)
	header := append([]byte{0, 0, 0, 1}, targetAddr.IP.To4()...)
	header = binary.BigEndian.AppendUint16(header, uint16(targetAddr.Port))
	datagram := make([]byte, len(header)+hysteriaLiveDatagram)
	copy(datagram, header)
	probe := append(append([]byte{}, header...), "go"...)
	var peer atomic.Pointer[net.UDPAddr]
	stopped := func(err error) bool { return ctx.Err() != nil || errors.Is(err, net.ErrClosed) }
	wg.Add(3)
	go func() {
		defer wg.Done()
		buf := make([]byte, 64<<10)
		for {
			n, from, err := target.ReadFromUDP(buf)
			if err != nil {
				if stopped(err) {
					return
				}
				continue
			}
			peer.Store(from)
			if upload {
				udpBytes.Add(int64(n))
			}
		}
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 64<<10)
		for {
			n, err := relay.Read(buf)
			if err != nil {
				if stopped(err) {
					return
				}
				continue
			}
			if !upload && n > len(header) {
				udpBytes.Add(int64(n - len(header)))
			}
		}
	}()
	go func() {
		defer wg.Done()
		send := func() { _, _ = relay.Write(datagram) }
		if !upload {
			send = func() {
				if to := peer.Load(); to != nil {
					_, _ = target.WriteToUDP(datagram[len(header):], to)
				}
			}
		}
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		// Credit follows elapsed time so coalesced ticks keep the offered rate.
		credit, ceiling, last := 0.0, max(offeredUDP/8*0.05, 2*hysteriaLiveDatagram), time.Now()
		for tick := 0; ; tick++ {
			var now time.Time
			select {
			case <-ctx.Done():
				return
			case now = <-ticker.C:
			}
			if !upload && tick%40 == 0 {
				// Opens the server association and tells the target
				// where the runtime's outbound socket is.
				_, _ = relay.Write(probe)
			}
			credit = min(credit+offeredUDP/8*now.Sub(last).Seconds(), ceiling)
			last = now
			for ; credit >= hysteriaLiveDatagram; credit -= hysteriaLiveDatagram {
				send()
			}
		}
	}()
	time.Sleep(warmup)
	tcpStart, udpStart, started := tcpBytes.Load(), udpBytes.Load(), time.Now()
	time.Sleep(window)
	elapsed := time.Since(started).Seconds()
	tcpBps = float64(tcpBytes.Load()-tcpStart) * 8 / elapsed
	udpBps = float64(udpBytes.Load()-udpStart) * 8 / elapsed
	select {
	case err := <-tcpEnded:
		t.Fatalf("TCP flow ended during measurement: %v", err)
	default:
	}
	return tcpBps, udpBps
}

// hysteriaLiveSOCKSUDP opens a SOCKS5 UDP association, which lasts while the
// returned control connection stays open.
func hysteriaLiveSOCKSUDP(t *testing.T, proxy string) (net.Conn, *net.UDPConn) {
	t.Helper()
	control, err := net.DialTimeout("tcp", proxy, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Close() })
	if err := control.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, 2)
	if _, err := io.ReadFull(control, greeting); err != nil || !bytes.Equal(greeting, []byte{5, 0}) {
		t.Fatalf("SOCKS greeting: %v %v", greeting, err)
	}
	if _, err := control.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(control, reply); err != nil || reply[1] != 0 {
		t.Fatalf("SOCKS UDP associate: %v %v", reply, err)
	}
	var bound net.IP
	switch reply[3] {
	case 1:
		bound = make(net.IP, net.IPv4len)
	case 4:
		bound = make(net.IP, net.IPv6len)
	default:
		t.Fatalf("SOCKS UDP associate address type %d", reply[3])
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(control, bound); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(control, port); err != nil {
		t.Fatal(err)
	}
	if bound.IsUnspecified() {
		host, _, err := net.SplitHostPort(proxy)
		if err != nil {
			t.Fatal(err)
		}
		bound = net.ParseIP(host)
	}
	relay, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: bound, Port: int(binary.BigEndian.Uint16(port))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Close() })
	if err := control.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	return control, relay
}

// hysteriaLiveEcho round-trips one payload through a new tunnel stream and
// closes it so the runtime can report the flow's traffic.
func hysteriaLiveEcho(t *testing.T, socksAddress, label string) {
	t.Helper()
	echo, err := net.Listen("tcp", hysteriaLiveTarget+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = echo.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := echo.Accept()
		if err == nil {
			defer func() { _ = conn.Close() }()
			_, _ = io.Copy(conn, conn)
		}
	}()
	conn := historyLiveSOCKS(t, socksAddress, echo.Addr().String())
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data := []byte(label)
	if _, err := conn.Write(data); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("payload %s: %v", label, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the tunnel did not close the echo target")
	}
}
