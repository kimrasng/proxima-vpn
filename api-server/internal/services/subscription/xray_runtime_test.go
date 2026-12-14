package subscription_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/proximavpn/proxima-vpn/pkg/crypto"
)

// This opt-in Linux proof covers the Xray protocols an Exit advertises besides
// VLESS Reality. Each protocol gets its own Exit, provisioned through the admin
// and user APIs and run by the production agent. A real Xray client uses the
// share link from the user's subscription and must move TCP and UDP payloads
// both ways to a target behind the Exit.
//
// Topology per protocol (all addresses belong to namespaces the test owns):
//
//	host (API, Redis, Xray client) 169.254.22x.1 <-> 169.254.22x.2 agent namespace (Exit)
//	agent namespace                11.0.0.1      <-> 11.0.0.2      target namespace (echo)
//
// TLS protocols use a certificate for the admin-requested domain, issued by a
// test CA. It is placed where the agent's ACME manager looks, so the agent's
// own TLS poll reports it exactly as it would after a successful ACME order.
// The client trusts only that CA and verifies the server name it was given.
func TestXrayRealAgentProtocols(t *testing.T) {
	binaries := os.Getenv("HISTORY_LIVE_BINARIES")
	if binaries == "" {
		t.Skip("HISTORY_LIVE_BINARIES enables real Linux Xray protocol tests")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Fatal("live proof requires owned Linux root namespace privileges")
	}
	for _, tool := range []string{"ip", "unshare", "mount", "python3", "redis-server"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("live Xray proof requires %s: %v", tool, err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	dir, err := os.MkdirTemp("/tmp", "pxr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { t.Logf("LIVE_EVIDENCE=%s", dir) })
	pool, databaseURL := historyLiveDatabase(t, ctx, "xray_live_")

	const adminEmail, adminPassword = "xray-admin@example.test", "xray-live-admin-password"
	adminHash, err := crypto.HashPassword(adminPassword)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO admins(email,password_hash,role) VALUES($1,$2,'owner')`, adminEmail, adminHash); err != nil {
		t.Fatal(err)
	}

	redisPort, apiPort := historyLivePort(t), historyLivePort(t)
	redis := historyLiveStart(t, dir, "redis", nil, "redis-server", "--bind", "127.0.0.1", "--port", fmt.Sprint(redisPort), "--save", "", "--appendonly", "no", "--dir", dir)
	redis.wait(t, ctx, 0, "Ready to accept connections")
	apiConfig := filepath.Join(dir, "api.json")
	historyLiveWrite(t, apiConfig, map[string]any{"server": map[string]any{"host": "0.0.0.0", "port": apiPort}, "storage": map[string]any{"local_path": dir + "/uploads"}})
	api := historyLiveStart(t, dir, "api", []string{"CONFIG_PATH=" + apiConfig, "DATABASE_URL=" + databaseURL, "REDIS_URL=" + fmt.Sprintf("redis://127.0.0.1:%d/0", redisPort), "JWT_SECRET=xray-live-local-proof-secret", "SWAGGER_ENABLED=false"}, filepath.Join(binaries, "api-server"))
	api.wait(t, ctx, 0, "http://")

	env := xrayLiveEnv{binaries: binaries, base: fmt.Sprintf("http://127.0.0.1:%d", apiPort), apiPort: apiPort, api: api, pool: pool}
	var login struct {
		Token string `json:"token"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/auth/login", "", "", map[string]string{"email": adminEmail, "password": adminPassword}, 200, &login)
	if login.Token == "" {
		t.Fatal("admin login returned no token")
	}
	env.adminToken = login.Token

	scenarios := []xrayLiveScenario{
		// Settings NodeInbounds.tsx can submit. VMess and Shadowsocks use
		// non-default values the profiles must publish; the defaults that
		// apply to earlier rows are covered by unit tests.
		{protocol: "vmess_ws", scheme: "vmess", port: 24451, tls: true, wsPath: "/proxima-live-ws", settings: map[string]any{"ws_path": "/proxima-live-ws"}},
		{protocol: "trojan_tls", scheme: "trojan", port: 24452, tls: true, settings: map[string]any{}},
		{protocol: "shadowsocks", scheme: "ss", port: 24453, method: "2022-blake3-aes-256-gcm", settings: map[string]any{"method": "2022-blake3-aes-256-gcm", "password": xrayLiveKey(t, 32)}},
	}
	for i, scenario := range scenarios {
		t.Run(scenario.protocol, func(t *testing.T) {
			testXrayRealAgentProtocol(t, ctx, env, i, scenario)
		})
	}
}

type xrayLiveEnv struct {
	binaries   string
	base       string
	apiPort    int
	api        *historyLiveProcess
	pool       *pgxpool.Pool
	adminToken string
}

type xrayLiveScenario struct {
	protocol string
	scheme   string
	port     int
	tls      bool
	wsPath   string // published VMess path
	method   string // published Shadowsocks cipher
	settings map[string]any
}

// xrayLiveLink holds the client parameters read from a share link.
type xrayLiveLink struct {
	scheme     string
	address    string
	port       int
	credential string
	method     string
	network    string
	security   string
	path       string
	host       string
	sni        string // explicit SNI field of the link
	serverName string // SNI a share-link client uses
}

const (
	// Xray filters IANA special-use ranges on the direct outbound. Both ends
	// of this link are owned test namespaces with no default route.
	xrayLiveExitWAN   = "11.0.0.1"
	xrayLiveTargetIP  = "11.0.0.2"
	xrayLiveTarget    = xrayLiveTargetIP + ":8080"
	xrayLiveCertDir   = "/etc/node-agent/certs"
	xrayLivePayloadSz = 256 << 10
)

// xrayLiveEcho answers a hello line with the address it saw, then returns
// every byte XOR 0x5A, so a reply cannot be a local reflection. UDP datagrams
// get the same address line followed by the transformed payload.
const xrayLiveEcho = `
import socket, sys, threading
host, port = sys.argv[1], int(sys.argv[2])
def flip(data):
    return bytes(b ^ 0x5A for b in data)
def serve_tcp(conn, peer):
    with conn:
        print("tcp peer=%s" % peer[0], flush=True)
        hello = b""
        while not hello.endswith(b"\n"):
            chunk = conn.recv(1)
            if not chunk:
                return
            hello += chunk
        conn.sendall(b"peer=" + peer[0].encode() + b"\n")
        while True:
            chunk = conn.recv(65536)
            if not chunk:
                return
            conn.sendall(flip(chunk))
def serve_udp(sock):
    while True:
        data, peer = sock.recvfrom(65535)
        print("udp peer=%s bytes=%d" % (peer[0], len(data)), flush=True)
        sock.sendto(b"peer=" + peer[0].encode() + b"\n" + flip(data), peer)
tcp = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
tcp.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
tcp.bind((host, port))
tcp.listen(16)
udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
udp.bind((host, port))
threading.Thread(target=serve_udp, args=(udp,), daemon=True).start()
print("echo ready", flush=True)
while True:
    conn, peer = tcp.accept()
    threading.Thread(target=serve_tcp, args=(conn, peer), daemon=True).start()
`

func testXrayRealAgentProtocol(t *testing.T, parent context.Context, env xrayLiveEnv, index int, sc xrayLiveScenario) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Minute)
	defer cancel()
	started := time.Now()
	milestone := func(name string) {
		t.Logf("MILESTONE %s %s elapsed=%s", sc.protocol, name, time.Since(started).Round(time.Millisecond))
	}
	dir, err := os.MkdirTemp("/tmp", "pxr-"+sc.scheme+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { t.Logf("LIVE_EVIDENCE=%s", dir) })
	for _, path := range []string{"bin", "etc/node-agent/certs"} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	xray, err := os.ReadFile(filepath.Join(env.binaries, "xray"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin/xray"), xray, 0o755); err != nil {
		t.Fatal(err)
	}

	suffix := strings.ReplaceAll(crypto.NewUUID(), "-", "")[:8]
	agentNS, targetNS, hostLink := "pxa"+suffix, "pxt"+suffix, "pxh"+suffix
	for _, ns := range []string{agentNS, targetNS} {
		historyLiveCommand(t, "ip", "netns", "add", ns)
		t.Cleanup(func() { historyLiveCommand(t, "ip", "netns", "delete", ns); t.Logf("CLEANUP namespace=%s deleted", ns) })
		historyLiveCommand(t, "ip", "-n", ns, "link", "set", "lo", "up")
	}
	subnet := fmt.Sprintf("169.254.%d", 223+index)
	hostIP, nodeIP := subnet+".1", subnet+".2"
	historyLiveCommand(t, "ip", "link", "add", hostLink, "type", "veth", "peer", "name", "api0", "netns", agentNS)
	t.Cleanup(func() { historyLiveCommand(t, "ip", "link", "delete", hostLink) })
	historyLiveCommand(t, "ip", "addr", "add", hostIP+"/30", "dev", hostLink)
	historyLiveCommand(t, "ip", "link", "set", hostLink, "up")
	historyLiveCommand(t, "ip", "-n", agentNS, "addr", "add", nodeIP+"/30", "dev", "api0")
	historyLiveCommand(t, "ip", "-n", agentNS, "link", "set", "api0", "up")
	historyLiveCommand(t, "ip", "link", "add", "wan0", "netns", agentNS, "type", "veth", "peer", "name", "uplink0", "netns", targetNS)
	for _, end := range [][3]string{{agentNS, "wan0", xrayLiveExitWAN + "/30"}, {targetNS, "uplink0", xrayLiveTargetIP + "/30"}} {
		historyLiveCommand(t, "ip", "-n", end[0], "addr", "add", end[2], "dev", end[1])
		historyLiveCommand(t, "ip", "-n", end[0], "link", "set", end[1], "up")
	}

	// The Exit is provisioned the way an operator does it in the panel.
	var provision struct {
		Token  string `json:"token"`
		NodeID string `json:"node_id"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/nodes/token", env.adminToken, "", map[string]any{"name": "Xray live " + sc.protocol, "role": "exit", "port": sc.port}, 200, &provision)
	var registered struct {
		NodeID string `json:"node_id"`
		APIKey string `json:"api_key"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/nodes/register", "", "", map[string]any{
		"reg_token": provision.Token, "ip": nodeIP, "port": sc.port, "xray_version": "live", "name": "Xray live " + sc.protocol, "country": "US", "region": "live",
	}, 200, &registered)
	if registered.NodeID == "" || registered.NodeID != provision.NodeID || registered.APIKey == "" {
		t.Fatalf("registration returned node %q key=%t, want provisioned node %q", registered.NodeID, registered.APIKey != "", provision.NodeID)
	}
	node, nodeKey := registered.NodeID, registered.APIKey
	nodePath := "/api/v1/nodes/" + node
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/nodes/"+node+"/inbounds", env.adminToken, "", map[string]any{
		"protocol": sc.protocol, "port": sc.port, "tag": sc.protocol, "settings": sc.settings,
	}, 201, nil)

	var caPath, domain, certFile string
	var leaf *x509.Certificate
	if sc.tls {
		domain = strings.ReplaceAll(sc.protocol, "_", "-") + "-" + suffix + ".proxima.test"
		caPath, leaf = xrayLiveCertificate(t, dir, domain)
		certFile = xrayLiveCertDir + "/" + domain + ".crt"
		historyLiveJSON(t, env.base, "POST", "/api/v1/admin/nodes/"+node+"/tls/issue", env.adminToken, "", map[string]string{"domain": domain, "email": "ops@example.test"}, 202, nil)
	}

	var group, plan, user struct {
		ID string `json:"id"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/node-groups/", env.adminToken, "", map[string]string{"name": "Xray live " + sc.protocol + " " + suffix}, 201, &group)
	historyLiveJSON(t, env.base, "PUT", "/api/v1/admin/node-groups/"+group.ID+"/nodes", env.adminToken, "", map[string]any{"node_ids": []string{node}}, 200, nil)
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/plans/", env.adminToken, "", map[string]any{
		"name": "Xray live " + sc.protocol + " " + suffix, "node_group_id": group.ID, "duration_days": 30, "max_devices": 2, "is_active": true,
	}, 201, &plan)
	userEmail, userPassword := "xray-"+suffix+"@example.test", "xray-live-user-"+suffix
	historyLiveJSON(t, env.base, "POST", "/api/v1/admin/users/", env.adminToken, "", map[string]any{
		"email": userEmail, "password": userPassword, "name": "Xray live " + sc.protocol, "plan_id": plan.ID, "is_active": true,
	}, 201, &user)
	var userLogin struct {
		Token string `json:"token"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/auth/login", "", "", map[string]string{"email": userEmail, "password": userPassword}, 200, &userLogin)
	var device struct {
		ID       string `json:"id"`
		XrayUUID string `json:"xray_uuid"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/user/devices", userLogin.Token, "", map[string]string{"name": "Xray live"}, 201, &device)
	if device.ID == "" || device.XrayUUID == "" {
		t.Fatalf("device creation returned no credential: %+v", device)
	}
	var sub struct {
		SubToken string `json:"sub_token"`
	}
	historyLiveJSON(t, env.base, "POST", "/api/v1/user/sub-token/regenerate", userLogin.Token, "", nil, 200, &sub)
	milestone("provisioned")

	echo := historyLiveStart(t, dir, "target", nil, "ip", "netns", "exec", targetNS, "python3", "-u", "-c", xrayLiveEcho, xrayLiveTargetIP, "8080")
	echoStartup, stopEcho := context.WithTimeout(ctx, 20*time.Second)
	echo.wait(t, echoStartup, 0, "echo ready")
	stopEcho()

	historyLiveWrite(t, dir+"/etc/node-agent/config.json", map[string]any{"server_url": fmt.Sprintf("http://%s:%d", hostIP, env.apiPort), "node_id": node, "api_key": nodeKey})
	mark := env.api.mark()
	agent := historyLiveStart(t, dir, "agent", nil, "ip", "netns", "exec", agentNS, "unshare", "--mount", "--propagation", "private", "sh", "-c",
		`mount --bind "$1/bin" /usr/local/bin && mount --bind "$1/etc" /etc && exec "$2" run --config /etc/node-agent/config.json`, "xray-agent", dir, filepath.Join(env.binaries, "node-agent"))

	// The agent's TLS poll runs at startup: it must reuse the preloaded
	// certificate and report it, never attempt an ACME order.
	if sc.tls {
		err := xrayLiveRetry(ctx, 30*time.Second, func() error {
			if line := xrayLiveLine(agent, "tls domain poll:", "tls cert obtain/renew", "tls cert report:"); line != "" {
				return xrayLiveStop{fmt.Errorf("agent log: %s", line)}
			}
			var reported string
			if err := env.pool.QueryRow(ctx, `SELECT COALESCE(tls_cert_file,'') FROM nodes WHERE id=$1`, node).Scan(&reported); err != nil || reported == "" {
				return fmt.Errorf("no certificate reported yet (%v)", err)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("agent did not report the preloaded certificate: %v", err)
		}
		var status struct {
			HasCert  bool   `json:"has_cert"`
			CertFile string `json:"cert_file"`
			Domain   string `json:"domain"`
		}
		historyLiveJSON(t, env.base, "GET", "/api/v1/admin/nodes/"+node+"/tls", env.adminToken, "", nil, 200, &status)
		if !status.HasCert || status.CertFile != certFile || status.Domain != domain {
			t.Fatalf("admin TLS status cert=%t file=%q domain=%q, want %q for %q", status.HasCert, status.CertFile, status.Domain, certFile, domain)
		}
		milestone("certificate_reported")
	}

	// Ready means the API generated the inbound for this device and a fresh
	// heartbeat reports that exact config running.
	ready := func() (bool, string) {
		t.Helper()
		var cfg struct {
			Inbounds []struct {
				Protocol string `json:"protocol"`
				Port     int    `json:"port"`
				Settings struct {
					Clients []struct {
						ID       string `json:"id"`
						Password string `json:"password"`
					} `json:"clients"`
				} `json:"settings"`
			} `json:"inbounds"`
		}
		historyLiveJSON(t, env.base, "GET", nodePath+"/config", "", nodeKey, nil, 200, &cfg)
		generated := false
		for _, ib := range cfg.Inbounds {
			if ib.Port != sc.port || ib.Protocol != map[string]string{"vmess_ws": "vmess", "trojan_tls": "trojan", "shadowsocks": "shadowsocks"}[sc.protocol] {
				continue
			}
			if sc.protocol == "shadowsocks" {
				generated = true
			}
			for _, c := range ib.Settings.Clients {
				if c.ID == device.XrayUUID || c.Password == device.XrayUUID {
					generated = true
				}
			}
		}
		if !generated {
			return false, "generated config lacks the inbound or the device"
		}
		var digest struct {
			Hash string `json:"hash"`
		}
		historyLiveJSON(t, env.base, "GET", nodePath+"/config/digest", "", nodeKey, nil, 200, &digest)
		var reported, status string
		var running bool
		if err := env.pool.QueryRow(ctx, `SELECT COALESCE(config_hash,''), COALESCE(xray_running,false), status FROM nodes WHERE id=$1`, node).Scan(&reported, &running, &status); err != nil {
			t.Fatal(err)
		}
		if digest.Hash == "" || reported != digest.Hash || !running || status != "online" {
			return false, fmt.Sprintf("heartbeat hash_match=%t running=%t status=%s", digest.Hash != "" && reported == digest.Hash, running, status)
		}
		return true, "applied hash=" + digest.Hash
	}
	readyCtx, stopReady := context.WithTimeout(ctx, 2*time.Minute)
	for after, detail := mark, "no heartbeat"; ; {
		if after, err = xrayLiveAwait(readyCtx, env.api, after, "POST | "+nodePath+"/heartbeat"); err != nil {
			t.Fatalf("Exit not ready within 2m: %s", detail)
		}
		var ok bool
		ok, detail = ready()
		t.Logf("READINESS %s ready=%t %s", sc.protocol, ok, detail)
		if ok {
			break
		}
	}
	stopReady()
	milestone("agent_applied")

	// The client uses only what the user's subscription advertises.
	links := xrayLiveSubscription(t, env.base+"/sub/"+sub.SubToken+"/v2ray")
	if len(links) != 1 || !strings.HasPrefix(links[0], sc.scheme+"://") {
		t.Fatalf("subscription advertised %d links (%v), want exactly one %s:// link", len(links), xrayLiveSchemes(links), sc.scheme)
	}
	link, err := xrayLiveParseLink(links[0])
	if err != nil {
		t.Fatalf("parse advertised %s link: %v", sc.scheme, err)
	}
	wantCredential := device.XrayUUID
	if sc.protocol == "shadowsocks" {
		wantCredential = sc.settings["password"].(string)
	}
	if link.address != nodeIP || link.port != sc.port || link.credential != wantCredential {
		t.Fatalf("advertised endpoint %s:%d credential_match=%t, want %s:%d", link.address, link.port, link.credential == wantCredential, nodeIP, sc.port)
	}
	// Exact published fields: what the client verifies and requests must be
	// what the Exit's certificate and inbound serve.
	want := xrayLiveLink{scheme: sc.scheme, address: nodeIP, port: sc.port, credential: wantCredential, method: sc.method}
	switch sc.protocol {
	case "vmess_ws":
		want.network, want.security, want.path, want.host, want.sni, want.serverName = "ws", "tls", sc.wsPath, domain, domain, domain
	case "trojan_tls":
		want.network, want.security, want.sni, want.serverName = "tcp", "tls", domain, domain
	}
	if link != want {
		t.Fatalf("advertised %s link fields\n got %+v\nwant %+v", sc.scheme, xrayLiveRedacted(link), xrayLiveRedacted(want))
	}
	if sc.tls {
		if err := leaf.VerifyHostname(link.serverName); err != nil {
			t.Fatalf("advertised server name does not match the Exit certificate: %v", err)
		}
	}
	xrayLiveSingbox(t, env.base+"/sub/"+sub.SubToken+"/sing-box", sc, nodeIP, domain)
	t.Logf("ADVERTISED_PROFILE scheme=%s address=%s port=%d server_name=%q path=%q method=%q", link.scheme, link.address, link.port, link.serverName, link.path, link.method)

	// The caller's t owns the process, so a subtest can start its own client.
	startClient := func(t *testing.T, name string, l xrayLiveLink) string {
		t.Helper()
		port := historyLivePort(t)
		path := filepath.Join(dir, name+".json")
		historyLiveWrite(t, path, xrayLiveClientConfig(port, l, caPath))
		client := historyLiveStart(t, dir, name, nil, filepath.Join(env.binaries, "xray"), "run", "-c", path)
		// wait does not notice an exit, so a rejected config fails here.
		startup, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		client.wait(t, startup, 0, "started")
		return fmt.Sprintf("127.0.0.1:%d", port)
	}
	socks := startClient(t, "client", link)

	payload := make([]byte, xrayLivePayloadSz)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	tcpOK := t.Run("tcp", func(t *testing.T) {
		var peer string
		err := xrayLiveRetry(ctx, 45*time.Second, func() error {
			var err error
			peer, err = xrayLiveExchangeTCP(socks, xrayLiveTarget, payload, 20*time.Second)
			return err
		})
		if err != nil {
			t.Fatalf("%s TCP payload through the advertised profile: %v", sc.protocol, err)
		}
		if peer != xrayLiveExitWAN {
			t.Fatalf("target saw the tunnel from %q, want the Exit %s", peer, xrayLiveExitWAN)
		}
		t.Logf("LIVE_XRAY_TCP_PASS protocol=%s bytes_each_way=%d exit=%s", sc.protocol, len(payload), peer)
	})
	milestone("tcp")
	if !tcpOK {
		t.Fatalf("%s TCP failed; UDP and credential rejection were not attempted", sc.protocol)
	}
	t.Run("udp", func(t *testing.T) {
		datagram := payload[:1200]
		var peer string
		err := xrayLiveRetry(ctx, 30*time.Second, func() error {
			var err error
			peer, err = xrayLiveExchangeUDP(socks, xrayLiveTarget, datagram)
			return err
		})
		if err != nil {
			t.Fatalf("%s UDP datagram through the advertised profile: %v", sc.protocol, err)
		}
		if peer != xrayLiveExitWAN {
			t.Fatalf("target saw the UDP tunnel from %q, want the Exit %s", peer, xrayLiveExitWAN)
		}
		t.Logf("LIVE_XRAY_UDP_PASS protocol=%s bytes_each_way=%d exit=%s", sc.protocol, len(datagram), peer)
	})
	milestone("udp")
	t.Run("rejects_unknown_credential", func(t *testing.T) {
		wrong := link
		wrong.credential = crypto.NewUUID()
		if sc.protocol == "shadowsocks" {
			wrong.credential = xrayLiveKey(t, 32)
		}
		bogus := startClient(t, "client-wrong-credential", wrong)
		if peer, err := xrayLiveExchangeTCP(bogus, xrayLiveTarget, payload[:4096], 10*time.Second); err == nil {
			t.Fatalf("%s Exit relayed traffic for an unknown credential (target saw %s)", sc.protocol, peer)
		}
		t.Logf("LIVE_XRAY_REJECT_PASS protocol=%s", sc.protocol)
	})
	t.Logf("LIVE_XRAY_PROTOCOL_DONE protocol=%s elapsed=%s", sc.protocol, time.Since(started).Round(time.Millisecond))
}

// xrayLiveKey returns a Shadowsocks 2022 pre-shared key of size bytes.
func xrayLiveKey(t *testing.T, size int) string {
	t.Helper()
	key := make([]byte, size)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(key)
}

// xrayLiveCertificate stands in for an ACME order: a CA-signed certificate for
// domain only, stored under the names the agent's ACME manager reuses while
// more than 30 days remain. It returns the CA file the client trusts.
func xrayLiveCertificate(t *testing.T, dir, domain string) (string, *x509.Certificate) {
	t.Helper()
	now := time.Now()
	issue := func(template, parent *x509.Certificate, key, signer *ecdsa.PrivateKey) *x509.Certificate {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	newKey := func() *ecdsa.PrivateKey {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	writePEM := func(path, kind string, der []byte, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), mode); err != nil {
			t.Fatal(err)
		}
	}
	caKey, leafKey := newKey(), newKey()
	caTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Proxima live test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(90 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	ca := issue(caTemplate, caTemplate, caKey, caKey)
	leaf := issue(&x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: domain}, DNSNames: []string{domain},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(90 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, leafKey, caKey)
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	certDir := filepath.Join(dir, "etc/node-agent/certs")
	writePEM(filepath.Join(certDir, domain+".crt"), "CERTIFICATE", leaf.Raw, 0o644)
	writePEM(filepath.Join(certDir, domain+".key"), "PRIVATE KEY", keyDER, 0o600)
	caPath := filepath.Join(dir, "ca.pem")
	writePEM(caPath, "CERTIFICATE", ca.Raw, 0o644)
	return caPath, leaf
}

// xrayLiveGet fetches a public subscription body, which must be served.
func xrayLiveGet(t *testing.T, target string) []byte {
	t.Helper()
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP GET subscription status=%d bytes=%d", resp.StatusCode, len(body))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("subscription status=%d body=%s", resp.StatusCode, body)
	}
	return body
}

// xrayLiveSubscription fetches a v2ray-format subscription and returns its
// share links.
func xrayLiveSubscription(t *testing.T, target string) []string {
	t.Helper()
	body := xrayLiveGet(t, target)
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(body)))
	if err != nil {
		t.Fatalf("subscription is not base64: %v", err)
	}
	var links []string
	for _, line := range strings.Split(string(decoded), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			links = append(links, line)
		}
	}
	return links
}

// xrayLiveSchemes describes links without exposing their credentials.
func xrayLiveSchemes(links []string) []string {
	schemes := make([]string, 0, len(links))
	for _, link := range links {
		scheme, _, _ := strings.Cut(link, "://")
		schemes = append(schemes, scheme)
	}
	return schemes
}

func xrayLiveParseLink(raw string) (xrayLiveLink, error) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return xrayLiveLink{}, errors.New("missing scheme")
	}
	link := xrayLiveLink{scheme: scheme}
	firstOf := func(values ...string) string {
		for _, v := range values {
			if v != "" {
				return v
			}
		}
		return ""
	}
	decode := func(s string) ([]byte, error) {
		var err error
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			var out []byte
			if out, err = enc.DecodeString(s); err == nil {
				return out, nil
			}
		}
		return nil, err
	}
	switch scheme {
	case "vmess":
		data, err := decode(rest)
		if err != nil {
			return link, fmt.Errorf("vmess payload: %w", err)
		}
		var v struct {
			Add  string          `json:"add"`
			Port json.RawMessage `json:"port"`
			ID   string          `json:"id"`
			Net  string          `json:"net"`
			Host string          `json:"host"`
			Path string          `json:"path"`
			TLS  string          `json:"tls"`
			SNI  string          `json:"sni"`
		}
		if err := json.Unmarshal(data, &v); err != nil {
			return link, fmt.Errorf("vmess payload: %w", err)
		}
		if link.port, err = strconv.Atoi(strings.Trim(string(v.Port), `"`)); err != nil {
			return link, fmt.Errorf("vmess port: %w", err)
		}
		link.address, link.credential, link.network, link.path, link.host, link.security, link.sni = v.Add, v.ID, v.Net, v.Path, v.Host, v.TLS, v.SNI
		// Share-link clients take SNI from sni, then host, then the address.
		link.serverName = firstOf(v.SNI, v.Host, v.Add)
	case "trojan", "ss":
		u, err := url.Parse(raw)
		if err != nil {
			return link, err
		}
		if link.port, err = strconv.Atoi(u.Port()); err != nil {
			return link, fmt.Errorf("port: %w", err)
		}
		link.address = u.Hostname()
		if u.User == nil {
			return link, errors.New("missing credential")
		}
		if scheme == "trojan" {
			q := u.Query()
			link.credential, link.security, link.network, link.sni = u.User.Username(), q.Get("security"), firstOf(q.Get("type"), "tcp"), q.Get("sni")
			link.serverName = firstOf(q.Get("sni"), q.Get("peer"), link.address)
			break
		}
		// SIP002 allows plain method:password or base64 userinfo.
		if password, ok := u.User.Password(); ok {
			link.method, link.credential = u.User.Username(), password
			break
		}
		data, err := decode(u.User.Username())
		if err != nil {
			return link, fmt.Errorf("ss userinfo: %w", err)
		}
		method, password, ok := strings.Cut(string(data), ":")
		if !ok {
			return link, errors.New("ss userinfo lacks method:password")
		}
		link.method, link.credential = method, password
	default:
		return link, fmt.Errorf("unsupported scheme %q", scheme)
	}
	return link, nil
}

// xrayLiveClientConfig renders a device-side Xray config for one share link.
func xrayLiveClientConfig(socksPort int, l xrayLiveLink, caPath string) map[string]any {
	tls := map[string]any{
		"serverName":        l.serverName,
		"disableSystemRoot": true,
		"certificates":      []map[string]string{{"certificateFile": caPath, "usage": "verify"}},
	}
	var outbound map[string]any
	switch l.scheme {
	case "vmess":
		outbound = map[string]any{
			"protocol": "vmess",
			"settings": map[string]any{"vnext": []any{map[string]any{"address": l.address, "port": l.port, "users": []any{map[string]any{"id": l.credential, "security": "auto"}}}}},
			"streamSettings": map[string]any{
				"network": l.network, "security": l.security,
				"wsSettings":  map[string]any{"path": l.path, "host": l.host},
				"tlsSettings": tls,
			},
		}
	case "trojan":
		outbound = map[string]any{
			"protocol":       "trojan",
			"settings":       map[string]any{"servers": []any{map[string]any{"address": l.address, "port": l.port, "password": l.credential}}},
			"streamSettings": map[string]any{"network": l.network, "security": l.security, "tlsSettings": tls},
		}
	case "ss":
		outbound = map[string]any{
			"protocol": "shadowsocks",
			"settings": map[string]any{"servers": []any{map[string]any{"address": l.address, "port": l.port, "method": l.method, "password": l.credential}}},
		}
	}
	outbound["tag"] = "proxy"
	return map[string]any{
		"log":       map[string]any{"loglevel": "info"},
		"inbounds":  []any{map[string]any{"listen": "127.0.0.1", "port": socksPort, "protocol": "socks", "settings": map[string]any{"auth": "noauth", "udp": true, "ip": "127.0.0.1"}}},
		"outbounds": []any{outbound},
	}
}

// xrayLiveStop ends xrayLiveRetry early with a definitive failure.
type xrayLiveStop struct{ error }

// xrayLiveRetry repeats attempt until it succeeds, stops, or within elapses,
// and then returns the last error.
func xrayLiveRetry(ctx context.Context, within time.Duration, attempt func() error) error {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for {
		err := attempt()
		var stop xrayLiveStop
		if err == nil || errors.As(err, &stop) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// xrayLiveSOCKS performs a no-auth SOCKS5 request for an IPv4 target and
// returns the bound address from the reply.
func xrayLiveSOCKS(conn net.Conn, command byte, target string) (*net.UDPAddr, error) {
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return nil, fmt.Errorf("SOCKS target %q is not IPv4", target)
	}
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return nil, err
	}
	reply := make([]byte, 2)
	if _, err := io.ReadFull(conn, reply); err != nil || !bytes.Equal(reply, []byte{5, 0}) {
		return nil, fmt.Errorf("SOCKS greeting %v: %v", reply, err)
	}
	request := append([]byte{5, command, 0, 1}, ip...)
	if _, err := conn.Write(append(request, byte(port>>8), byte(port))); err != nil {
		return nil, err
	}
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil || head[1] != 0 {
		return nil, fmt.Errorf("SOCKS command %d reply %v: %v", command, head, err)
	}
	size := map[byte]int{1: 4, 4: 16}[head[3]]
	if size == 0 {
		return nil, fmt.Errorf("SOCKS reply address type %d", head[3])
	}
	bound := make([]byte, size+2)
	if _, err := io.ReadFull(conn, bound); err != nil {
		return nil, err
	}
	return &net.UDPAddr{IP: net.IP(bound[:size]), Port: int(bound[size])<<8 | int(bound[size+1])}, nil
}

func xrayLiveFlipped(got, sent []byte) bool {
	if len(got) != len(sent) {
		return false
	}
	for i := range sent {
		if got[i] != sent[i]^0x5A {
			return false
		}
	}
	return true
}

// xrayLiveExchangeTCP opens a tunnelled stream, learns the address the target
// saw, and requires the whole payload back transformed while it is still being
// uploaded.
func xrayLiveExchangeTCP(socks, target string, payload []byte, deadline time.Duration) (string, error) {
	conn, err := net.DialTimeout("tcp", socks, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(deadline)); err != nil {
		return "", err
	}
	if _, err := xrayLiveSOCKS(conn, 1, target); err != nil {
		return "", err
	}
	uploaded := make(chan error, 1)
	go func() {
		_, err := conn.Write(append([]byte("hello\n"), payload...))
		uploaded <- err
	}()
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read target hello: %w", err)
	}
	peer, ok := strings.CutPrefix(strings.TrimSpace(line), "peer=")
	if !ok {
		return "", fmt.Errorf("unexpected target hello %q", line)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(reader, got); err != nil {
		return peer, fmt.Errorf("download: %w", err)
	}
	if err := <-uploaded; err != nil {
		return peer, fmt.Errorf("upload: %w", err)
	}
	if !xrayLiveFlipped(got, payload) {
		return peer, errors.New("payload returned corrupted")
	}
	return peer, nil
}

// xrayLiveExchangeUDP relays one datagram through SOCKS5 UDP ASSOCIATE.
func xrayLiveExchangeUDP(socks, target string, payload []byte) (string, error) {
	control, err := net.DialTimeout("tcp", socks, 5*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = control.Close() }()
	if err := control.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return "", err
	}
	relay, err := xrayLiveSOCKS(control, 3, "0.0.0.0:0")
	if err != nil {
		return "", err
	}
	if relay.IP.IsUnspecified() {
		host, _, _ := net.SplitHostPort(socks)
		relay.IP = net.ParseIP(host)
	}
	conn, err := net.DialUDP("udp", nil, relay)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	host, portText, _ := net.SplitHostPort(target)
	port, _ := strconv.Atoi(portText)
	packet := append([]byte{0, 0, 0, 1}, net.ParseIP(host).To4()...)
	packet = append(append(packet, byte(port>>8), byte(port)), payload...)
	if _, err := conn.Write(packet); err != nil {
		return "", err
	}
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return "", err
	}
	buf := make([]byte, 65535)
	n, err := conn.Read(buf)
	if err != nil {
		return "", fmt.Errorf("read UDP reply: %w", err)
	}
	if n < 4 {
		return "", fmt.Errorf("malformed SOCKS UDP reply (%d bytes)", n)
	}
	header := map[byte]int{1: 10, 4: 22}[buf[3]]
	if header == 0 || n < header {
		return "", fmt.Errorf("malformed SOCKS UDP reply (%d bytes)", n)
	}
	line, data, ok := bytes.Cut(buf[header:n], []byte("\n"))
	peer, hasPeer := strings.CutPrefix(string(line), "peer=")
	if !ok || !hasPeer {
		return "", errors.New("UDP reply lacks the target hello")
	}
	if !xrayLiveFlipped(data, payload) {
		return peer, errors.New("UDP payload returned corrupted")
	}
	return peer, nil
}

// xrayLiveSingbox checks the sing-box profile publishes the same endpoint,
// TLS server name, WebSocket path and cipher as the share link.
func xrayLiveSingbox(t *testing.T, target string, sc xrayLiveScenario, nodeIP, domain string) {
	t.Helper()
	var profile struct {
		Outbounds []struct {
			Type       string `json:"type"`
			Server     string `json:"server"`
			ServerPort int    `json:"server_port"`
			Method     string `json:"method"`
			TLS        struct {
				Enabled    bool   `json:"enabled"`
				ServerName string `json:"server_name"`
			} `json:"tls"`
			Transport struct {
				Type string `json:"type"`
				Path string `json:"path"`
			} `json:"transport"`
		} `json:"outbounds"`
	}
	if err := json.Unmarshal(xrayLiveGet(t, target), &profile); err != nil {
		t.Fatal(err)
	}
	kind := map[string]string{"vmess_ws": "vmess", "trojan_tls": "trojan", "shadowsocks": "shadowsocks"}[sc.protocol]
	for _, out := range profile.Outbounds {
		if out.Type != kind {
			continue
		}
		got := fmt.Sprintf("%s:%d tls=%t sni=%q transport=%q path=%q method=%q", out.Server, out.ServerPort, out.TLS.Enabled, out.TLS.ServerName, out.Transport.Type, out.Transport.Path, out.Method)
		want := fmt.Sprintf("%s:%d tls=%t sni=%q transport=%q path=%q method=%q", nodeIP, sc.port, sc.tls, domain, map[bool]string{true: "ws"}[sc.wsPath != ""], sc.wsPath, sc.method)
		if got != want {
			t.Fatalf("sing-box %s outbound\n got %s\nwant %s", kind, got, want)
		}
		return
	}
	t.Fatalf("sing-box profile has no %s outbound", kind)
}

// xrayLiveRedacted hides a link's credential in failure output.
func xrayLiveRedacted(l xrayLiveLink) xrayLiveLink {
	l.credential = fmt.Sprintf("<%d chars>", len(l.credential))
	return l
}

// xrayLiveLine returns the first line of a process's output that contains
// any of substrings.
func xrayLiveLine(p *historyLiveProcess, substrings ...string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, line := range p.lines {
		for _, s := range substrings {
			if strings.Contains(line, s) {
				return line
			}
		}
	}
	return ""
}

// xrayLiveAwait is historyLiveProcess.wait returning the deadline instead of
// failing, so the caller can report why it was waiting.
func xrayLiveAwait(ctx context.Context, p *historyLiveProcess, after int, contains string) (int, error) {
	for {
		p.mu.Lock()
		for i := after; i < len(p.lines); i++ {
			if strings.Contains(p.lines[i], contains) {
				p.mu.Unlock()
				return i + 1, nil
			}
		}
		after = len(p.lines)
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return after, ctx.Err()
		}
	}
}
