package subscription

import (
	"reflect"
	"strings"
	"testing"
)

// Every format that offers VMess or Trojan must ask the client to verify the
// certificate domain, not the address it dials.
func TestTLSProfilesPublishTheCertificateDomain(t *testing.T) {
	for _, tc := range []struct{ serverName, want string }{
		{"edge.example.test", "edge.example.test"},
		{"", "203.0.113.10"}, // profiles built without one keep the address
	} {
		vmess := NodeInfo{Name: "VMess", IP: "203.0.113.10", Port: 8443, Protocol: "vmess_ws", WSPath: "/custom-ws", TLSEnabled: true, ServerName: tc.serverName}
		trojan := NodeInfo{Name: "Trojan", IP: "203.0.113.10", Port: 2083, Protocol: "trojan_tls", TLSEnabled: true, ServerName: tc.serverName}

		clashVMess := clashProxy(vmess, "uuid").(map[string]any)
		wantOpts := map[string]any{"path": "/custom-ws", "headers": map[string]any{"Host": tc.want}}
		if clashVMess["servername"] != tc.want || !reflect.DeepEqual(clashVMess["ws-opts"], wantOpts) {
			t.Errorf("clash vmess servername=%v ws-opts=%v, want %s", clashVMess["servername"], clashVMess["ws-opts"], tc.want)
		}
		if got := clashProxy(trojan, "uuid").(map[string]any)["sni"]; got != tc.want {
			t.Errorf("clash trojan sni = %v, want %s", got, tc.want)
		}

		for _, node := range []NodeInfo{vmess, trojan} {
			tls := singboxOutbound(node, "uuid")["tls"].(map[string]any)
			if tls["enabled"] != true || tls["server_name"] != tc.want {
				t.Errorf("sing-box %s tls = %v, want server_name %s", node.Protocol, tls, tc.want)
			}
		}
		if path := singboxOutbound(vmess, "uuid")["transport"].(map[string]any)["path"]; path != "/custom-ws" {
			t.Errorf("sing-box vmess path = %v", path)
		}

		// Surfboard VMess has always omitted sni without a server name; the
		// API now sets one for every VMess entry.
		if line := buildSurfboardProxyLine(vmess, "uuid"); tc.serverName != "" && !strings.Contains(line, "sni="+tc.want) {
			t.Errorf("surfboard vmess line %q lacks sni=%s", line, tc.want)
		}
		if line := buildSurfboardProxyLine(trojan, "uuid"); !strings.Contains(line, "sni="+tc.want) {
			t.Errorf("surfboard trojan line %q lacks sni=%s", line, tc.want)
		}
		if line := buildQuantumultLine(vmess, "uuid"); !strings.Contains(line, "obfs=wss,") || !strings.Contains(line, "obfs-host="+tc.want) || !strings.Contains(line, "obfs-uri=/custom-ws") {
			t.Errorf("quantumult vmess line %q, want obfs-host=%s", line, tc.want)
		}
		if line := buildQuantumultLine(trojan, "uuid"); !strings.Contains(line, "tls-host="+tc.want) {
			t.Errorf("quantumult trojan line %q, want tls-host=%s", line, tc.want)
		}
	}
}

func TestShadowsocksProfilesPublishTheConfiguredMethod(t *testing.T) {
	node := NodeInfo{Name: "SS", IP: "203.0.113.10", Port: 8388, Protocol: "shadowsocks", SSMethod: "2022-blake3-aes-256-gcm", SSPassword: "psk"}
	if got := clashProxy(node, "uuid").(map[string]any)["cipher"]; got != node.SSMethod {
		t.Errorf("clash cipher = %v", got)
	}
	if got := singboxOutbound(node, "uuid")["method"]; got != node.SSMethod {
		t.Errorf("sing-box method = %v", got)
	}
	if line := buildSurfboardProxyLine(node, "uuid"); !strings.Contains(line, "encrypt-method="+node.SSMethod) {
		t.Errorf("surfboard line %q", line)
	}
	if line := buildQuantumultLine(node, "uuid"); !strings.Contains(line, "method="+node.SSMethod) {
		t.Errorf("quantumult line %q", line)
	}
}
