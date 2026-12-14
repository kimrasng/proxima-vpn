package handlers

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/proximavpn/proxima-vpn/api-server/internal/services/subscription"
)

// configuredExit has the settings an operator sets in the panel: a requested
// certificate domain, a custom VMess path and a non-default 2022 cipher.
func configuredExit() subscriptionNode {
	n := exitNode()
	n.TLSDomain = "Edge.Example.Test"
	n.VmessSettings = json.RawMessage(`{"ws_path":"/custom-ws"}`)
	n.SSSettings = json.RawMessage(`{"method":"2022-blake3-aes-256-gcm","password":"sspass"}`)
	return n
}

func infoFor(t *testing.T, infos []subscription.NodeInfo, protocol string) subscription.NodeInfo {
	t.Helper()
	for _, info := range infos {
		if info.Protocol == protocol {
			return info
		}
	}
	t.Fatalf("no %s entry in %+v", protocol, infos)
	return subscription.NodeInfo{}
}

func TestPublishedProfilesMatchConfiguredXrayInbounds(t *testing.T) {
	for _, tc := range []struct {
		name               string
		node               subscriptionNode
		serverName, path   string
		method, dialedHost string
	}{
		{"configured direct", configuredExit(), "edge.example.test", "/custom-ws", "2022-blake3-aes-256-gcm", "203.0.113.10"},
		// Rows saved before these settings existed keep the earlier profile.
		{"earlier direct", exitNode(), "203.0.113.10", "/vmess", "2022-blake3-aes-128-gcm", "203.0.113.10"},
		{"address as domain", func() subscriptionNode { n := exitNode(); n.TLSDomain = "203.0.113.10"; return n }(), "203.0.113.10", "/vmess", "2022-blake3-aes-128-gcm", "203.0.113.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infos := buildNodeInfoList([]subscriptionNode{tc.node}, "uuid-1", 0, nil, nil)
			vmess, trojan, ss := infoFor(t, infos, "vmess_ws"), infoFor(t, infos, "trojan_tls"), infoFor(t, infos, "shadowsocks")
			if vmess.ServerName != tc.serverName || vmess.WSPath != tc.path || trojan.ServerName != tc.serverName || ss.SSMethod != tc.method {
				t.Fatalf("profile vmess=%q%s trojan=%q ss=%q, want %q%s and %q", vmess.ServerName, vmess.WSPath, trojan.ServerName, ss.SSMethod, tc.serverName, tc.path, tc.method)
			}

			vmessJSON, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(buildVMESSLink("uuid-1", tc.node, 8443, "n"), "vmess://"))
			if err != nil {
				t.Fatal(err)
			}
			var link map[string]any
			if err := json.Unmarshal(vmessJSON, &link); err != nil {
				t.Fatal(err)
			}
			if link["add"] != tc.dialedHost || link["sni"] != tc.serverName || link["host"] != tc.serverName || link["path"] != tc.path || link["tls"] != "tls" {
				t.Fatalf("vmess link = %v", link)
			}
			trojanLink, err := url.Parse(buildTrojanLink("uuid-1", tc.node, 2083, "n"))
			if err != nil {
				t.Fatal(err)
			}
			if trojanLink.Hostname() != tc.dialedHost || trojanLink.Query().Get("sni") != tc.serverName || trojanLink.Query().Get("security") != "tls" {
				t.Fatalf("trojan link = %s", trojanLink)
			}
			ssLink, err := url.Parse(buildSSLink("sspass", tc.node, 8388, "n"))
			if err != nil {
				t.Fatal(err)
			}
			userinfo, err := base64.URLEncoding.DecodeString(ssLink.User.Username())
			if err != nil || string(userinfo) != tc.method+":sspass" {
				t.Fatalf("ss userinfo = %q (%v), want %s:sspass", userinfo, err, tc.method)
			}
		})
	}
}

// A relay forwards TLS untouched, so the client still verifies the exit's
// certificate domain while dialling the entry.
func TestRelayedTLSProfilesVerifyTheExitCertificateDomain(t *testing.T) {
	for exitPort, protocol := range map[int]string{8443: "vmess_ws", 2083: "trojan_tls"} {
		node := relayedTo("entry.example.test", 7000, exitPort)
		node.TLSDomain, node.VmessSettings = configuredExit().TLSDomain, configuredExit().VmessSettings
		infos := buildNodeInfoList([]subscriptionNode{node}, "uuid-1", 0, nil, nil)
		if len(infos) != 1 || infos[0].Protocol != protocol || infos[0].IP != "entry.example.test" || infos[0].ServerName != "edge.example.test" {
			t.Fatalf("relayed %s = %+v, want entry address with the exit certificate domain", protocol, infos)
		}
		if protocol == "vmess_ws" && infos[0].WSPath != "/custom-ws" {
			t.Fatalf("relayed vmess path = %q, want /custom-ws", infos[0].WSPath)
		}

		// Without a requested domain the earlier entry-host name is kept.
		infos = buildNodeInfoList([]subscriptionNode{relayedTo("entry.example.test", 7000, exitPort)}, "uuid-1", 0, nil, nil)
		if len(infos) != 1 || infos[0].ServerName != "entry.example.test" {
			t.Fatalf("relayed %s fallback = %+v, want entry.example.test", protocol, infos)
		}
	}
	node := relayedTo("entry.example.test", 7000, 8388)
	node.SSSettings = configuredExit().SSSettings
	if infos := buildNodeInfoList([]subscriptionNode{node}, "uuid-1", 0, nil, nil); len(infos) != 1 || infos[0].SSMethod != "2022-blake3-aes-256-gcm" {
		t.Fatalf("relayed shadowsocks = %+v, want the configured cipher", infos)
	}
}
