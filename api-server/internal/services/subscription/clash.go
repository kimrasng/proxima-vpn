package subscription

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Proxy group names (Korean, shown in the client UI). DIRECT is offered as a
// selectable policy in the manual/fallback groups so users can route traffic
// without a proxy, mirroring the reference verge.yaml layout.
const (
	groupSelect   = "🚀 노드 선택"
	groupAuto     = "♻️ 자동 선택"
	groupFallback = "🐟 미지정 트래픽"
	groupInfo     = "📊 구독 정보"
)

type clashConfig struct {
	MixedPort               int          `yaml:"mixed-port"`
	AllowLAN                bool         `yaml:"allow-lan"`
	BindAddress             string       `yaml:"bind-address"`
	Mode                    string       `yaml:"mode"`
	LogLevel                string       `yaml:"log-level"`
	IPv6                    bool         `yaml:"ipv6"`
	UnifiedDelay            bool         `yaml:"unified-delay"`
	TCPConcurrent           bool         `yaml:"tcp-concurrent"`
	GlobalClientFingerprint string       `yaml:"global-client-fingerprint"`
	ExternalController      string       `yaml:"external-controller"`
	Profile                 clashProfile `yaml:"profile"`
	Sniffer                 clashSniffer `yaml:"sniffer"`
	DNS                     clashDNS     `yaml:"dns"`
	Proxies                 []any        `yaml:"proxies"`
	ProxyGroups             []proxyGroup `yaml:"proxy-groups"`
	Rules                   []string     `yaml:"rules"`
}

type clashProfile struct {
	StoreSelected bool `yaml:"store-selected"`
	StoreFakeIP   bool `yaml:"store-fake-ip"`
}

type clashSniffer struct {
	Enabled         bool                          `yaml:"enable"`
	OverrideDest    bool                          `yaml:"override-destination"`
	Sniff           map[string]clashSniffPortSpec `yaml:"sniff"`
	SkipDomain      []string                      `yaml:"skip-domain,omitempty"`
	ForceDNSMapping bool                          `yaml:"force-dns-mapping"`
	ParsePureIP     bool                          `yaml:"parse-pure-ip"`
}

type clashSniffPortSpec struct {
	Ports []string `yaml:"ports"`
}

type clashDNS struct {
	Enable        bool     `yaml:"enable"`
	Listen        string   `yaml:"listen"`
	IPv6          bool     `yaml:"ipv6"`
	EnhancedMode  string   `yaml:"enhanced-mode"`
	FakeIPRange   string   `yaml:"fake-ip-range,omitempty"`
	FakeIPFilter  []string `yaml:"fake-ip-filter,omitempty"`
	DefaultServer []string `yaml:"default-nameserver"`
	Nameserver    []string `yaml:"nameserver"`
	Fallback      []string `yaml:"fallback,omitempty"`
}

type proxyGroup struct {
	Name      string   `yaml:"name"`
	Type      string   `yaml:"type"`
	Proxies   []string `yaml:"proxies"`
	URL       string   `yaml:"url,omitempty"`
	Interval  int      `yaml:"interval,omitempty"`
	Tolerance int      `yaml:"tolerance,omitempty"`
	Lazy      bool     `yaml:"lazy,omitempty"`
	Hidden    bool     `yaml:"hidden,omitempty"`
}

// GenerateClash builds a full-featured Clash/verge config for the user's
// allowed nodes. infoLabels are shown as selectable informational pseudo-nodes
// (e.g. remaining traffic, days until expiry).
func GenerateClash(nodes []NodeInfo, userUUID string, infoLabels []string) ([]byte, error) {
	proxies, proxyNames, _, infoNames, err := clashProxies(nodes, userUUID, infoLabels)
	if err != nil {
		return nil, err
	}
	return generateLegacyLayout(proxies, proxyNames, infoNames)
}

// clashProxies serializes the TCP proxies Clash can use and prepends the
// subscription-info pseudo-nodes. kept is aligned with proxyNames so callers
// can read each proxy's node metadata.
func clashProxies(nodes []NodeInfo, userUUID string, infoLabels []string) (proxies []any, proxyNames []string, kept []NodeInfo, infoNames []string, err error) {
	for _, node := range nodes {
		// Every node is served TCP-only: UDP-only protocols are not offered and
		// the remaining proxies set udp: false (nodes also drop UDP egress).
		if !TCPProtocol(node.Protocol) {
			continue
		}
		proxy := clashProxy(node, userUUID)
		if proxy == nil {
			continue
		}
		proxies = append(proxies, proxy)
		proxyNames = append(proxyNames, node.Name)
		kept = append(kept, node)
	}

	if len(proxies) == 0 {
		return nil, nil, nil, nil, fmt.Errorf("no valid proxies generated")
	}

	// Informational pseudo-nodes are real (working) proxies cloned from the
	// first node but renamed, so any Clash client accepts them.
	var infoProxies []any
	if template, ok := proxies[0].(map[string]any); ok {
		for _, label := range infoLabels {
			clone := make(map[string]any, len(template))
			for k, v := range template {
				clone[k] = v
			}
			clone["name"] = label
			infoProxies = append(infoProxies, clone)
			infoNames = append(infoNames, label)
		}
	}
	// Subscription info leads the list so clients show it first.
	proxies = append(infoProxies, proxies...)
	return proxies, proxyNames, kept, infoNames, nil
}

func generateLegacyLayout(proxies []any, proxyNames, infoNames []string) ([]byte, error) {

	// "DIRECT" is a Clash built-in policy. It is offered in the manual node group
	// and the fallback group so users can route a connection without any proxy
	// straight from the client UI.
	selectProxies := make([]string, 0, len(proxyNames)+2)
	selectProxies = append(selectProxies, groupAuto)
	selectProxies = append(selectProxies, proxyNames...)
	selectProxies = append(selectProxies, "DIRECT")

	// The fallback group is the MATCH target; its first entry (the node select
	// group) is the default, but the user can switch it to DIRECT to bypass the
	// proxy entirely.
	fallbackProxies := make([]string, 0, len(proxyNames)+3)
	fallbackProxies = append(fallbackProxies, groupSelect, groupAuto, "DIRECT")
	fallbackProxies = append(fallbackProxies, proxyNames...)

	groups := []proxyGroup{
		{
			Name:    groupSelect,
			Type:    "select",
			Proxies: selectProxies,
		},
		{
			Name:     groupAuto,
			Type:     "url-test",
			Proxies:  proxyNames,
			URL:      "http://www.gstatic.com/generate_204",
			Interval: 300,
		},
		{
			Name:    groupFallback,
			Type:    "select",
			Proxies: fallbackProxies,
		},
	}
	if len(infoNames) > 0 {
		groups = append([]proxyGroup{{
			Name:    groupInfo,
			Type:    "select",
			Proxies: infoNames,
		}}, groups...)
	}

	config := clashConfig{
		MixedPort:               7890,
		AllowLAN:                true,
		BindAddress:             "*",
		Mode:                    "rule",
		LogLevel:                "warning",
		IPv6:                    false,
		UnifiedDelay:            true,
		TCPConcurrent:           true,
		GlobalClientFingerprint: "chrome",
		ExternalController:      "127.0.0.1:9090",
		Profile: clashProfile{
			StoreSelected: true,
			StoreFakeIP:   true,
		},
		Sniffer: clashSniffer{
			Enabled:         true,
			OverrideDest:    false,
			ForceDNSMapping: true,
			ParsePureIP:     true,
			Sniff: map[string]clashSniffPortSpec{
				"HTTP": {Ports: []string{"80", "8080-8880"}},
				"TLS":  {Ports: []string{"443", "8443"}},
				"QUIC": {Ports: []string{"443", "8443"}},
			},
			SkipDomain: []string{"+.push.apple.com", "+.apple.com"},
		},
		// redir-host (not fake-ip): the DNS returns real IPs so DIRECT-routed
		// traffic connects correctly. Proxied traffic keeps its domain via the
		// sniffer, so it still works. fake-ip would hand DIRECT a 198.18.x.x
		// placeholder address it cannot connect to, breaking direct connections.
		DNS: clashDNS{
			Enable:        true,
			Listen:        "0.0.0.0:1053",
			IPv6:          false,
			EnhancedMode:  "redir-host",
			DefaultServer: []string{"1.1.1.1", "8.8.8.8"},
			Nameserver:    []string{"https://cloudflare-dns.com/dns-query", "https://dns.google/dns-query"},
		},
		Proxies:     proxies,
		ProxyGroups: groups,
		Rules: []string{
			"DOMAIN-SUFFIX,local,DIRECT",
			"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
			"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
			"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
			"GEOIP,PRIVATE,DIRECT,no-resolve",
			"MATCH," + groupFallback,
		},
	}

	return yaml.Marshal(config)
}

func clashProxy(node NodeInfo, userUUID string) any {
	switch node.Protocol {
	case "vless_reality":
		return clashVLESSReality(node, userUUID)
	case "vmess_ws":
		return clashVMessWS(node, userUUID)
	case "trojan_tls":
		return clashTrojan(node, userUUID)
	case "shadowsocks":
		return clashShadowsocks(node)
	case "wireguard":
		return clashWireGuard(node)
	case "hysteria2":
		return clashHysteria2(node, userUUID)
	default:
		return nil
	}
}

// clashHysteria2 builds a Clash Meta (mihomo) hysteria2 proxy entry. Vanilla
// Clash does not support this proxy type either, same caveat as
// clashWireGuard above.
func clashHysteria2(node NodeInfo, userUUID string) map[string]any {
	return map[string]any{
		"name":     node.Name,
		"type":     "hysteria2",
		"server":   node.IP,
		"port":     node.Port,
		"password": userUUID,
		"sni":      node.IP,
		"udp":      false,
	}
}

// clashWireGuard builds a Clash Meta (mihomo) wireguard proxy entry. Vanilla
// Clash does not support this proxy type; clients on unpatched Clash will
// simply fail to parse this one proxy (see clashVMessWS/clashTrojan/
// clashShadowsocks above, which all remain vanilla-Clash compatible).
func clashWireGuard(node NodeInfo) map[string]any {
	return map[string]any{
		"name":        node.Name,
		"type":        "wireguard",
		"server":      node.IP,
		"port":        node.Port,
		"ip":          strings.SplitN(node.WGAddress, "/", 2)[0],
		"private-key": node.WGPrivateKey,
		"public-key":  node.WGPeerPublicKey,
		"udp":         false,
	}
}

// quotedYAMLString forces a quoted scalar. A hex REALITY short ID such as
// 85e12345 is otherwise written bare and read back as a float, which Mihomo
// rejects with "invalid REALITY short ID".
func quotedYAMLString(s string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s, Style: yaml.DoubleQuotedStyle}
}

func clashVLESSReality(node NodeInfo, uuid string) map[string]any {
	return map[string]any{
		"name":               node.Name,
		"type":               "vless",
		"server":             node.IP,
		"port":               node.Port,
		"uuid":               uuid,
		"network":            "tcp",
		"tls":                true,
		"udp":                false,
		"flow":               "xtls-rprx-vision",
		"client-fingerprint": "chrome",
		"servername":         node.ServerName,
		"reality-opts": map[string]any{
			"public-key":             node.RealityPublicKey,
			"short-id":               quotedYAMLString(node.RealityShortID),
			"support-x25519mlkem768": true,
		},
	}
}

func clashVMessWS(node NodeInfo, uuid string) map[string]any {
	wsPath := node.WSPath
	if wsPath == "" {
		wsPath = "/vmess"
	}

	return map[string]any{
		"name":       node.Name,
		"type":       "vmess",
		"server":     node.IP,
		"port":       node.Port,
		"uuid":       uuid,
		"alterId":    0,
		"cipher":     "auto",
		"tls":        true,
		"servername": node.tlsName(),
		"udp":        false,
		"network":    "ws",
		"ws-opts": map[string]any{
			"path": wsPath,
			"headers": map[string]any{
				"Host": node.tlsName(),
			},
		},
	}
}

func clashTrojan(node NodeInfo, uuid string) map[string]any {
	return map[string]any{
		"name":     node.Name,
		"type":     "trojan",
		"server":   node.IP,
		"port":     node.Port,
		"password": uuid,
		"udp":      false,
		"sni":      node.tlsName(),
	}
}

func clashShadowsocks(node NodeInfo) map[string]any {
	method := node.SSMethod
	if method == "" {
		method = "2022-blake3-aes-128-gcm"
	}

	return map[string]any{
		"name":     node.Name,
		"type":     "ss",
		"server":   node.IP,
		"port":     node.Port,
		"cipher":   method,
		"password": node.SSPassword,
		"udp":      false,
	}
}

// TCPProtocol reports whether a protocol runs over TCP. Subscriptions only
// offer these: Hysteria2 (QUIC) and WireGuard are UDP-only.
func TCPProtocol(protocol string) bool {
	switch protocol {
	case "vless_reality", "vmess_ws", "trojan_tls", "shadowsocks":
		return true
	default:
		return false
	}
}
