package subscription

import (
	"encoding/json"
	"fmt"
)

func GenerateSingbox(nodes []NodeInfo, userUUID string) ([]byte, error) {
	var nodeOutbounds []map[string]interface{}
	var nodeTags []string

	for _, node := range nodes {
		if !TCPProtocol(node.Protocol) && node.Protocol != "hysteria2" {
			continue
		}
		ob := singboxOutbound(node, userUUID)
		if ob == nil {
			continue
		}
		ob["network"] = "tcp"
		nodeOutbounds = append(nodeOutbounds, ob)
		nodeTags = append(nodeTags, node.Name)
	}

	selectorOutbounds := append([]string{"auto"}, nodeTags...)
	selectorOutbounds = append(selectorOutbounds, "direct")

	selector := map[string]interface{}{
		"type":      "selector",
		"tag":       "select",
		"outbounds": selectorOutbounds,
	}

	urltest := map[string]interface{}{
		"type":      "urltest",
		"tag":       "auto",
		"outbounds": nodeTags,
		"interval":  "5m",
	}

	direct := map[string]interface{}{
		"type": "direct",
		"tag":  "direct",
	}

	outbounds := []map[string]interface{}{selector, urltest}
	outbounds = append(outbounds, nodeOutbounds...)
	outbounds = append(outbounds, direct)

	config := map[string]interface{}{
		"outbounds": outbounds,
	}

	return json.MarshalIndent(config, "", "  ")
}

// GenerateHysteria2Singbox builds a complete remote profile for sing-box 1.12+.
func GenerateHysteria2Singbox(nodes []NodeInfo, userUUID string) ([]byte, error) {
	outbounds := make([]map[string]interface{}, 0, len(nodes)+2)
	tags := make([]string, 0, len(nodes))
	used := map[string]bool{"select": true, "auto": true}
	for _, node := range nodes {
		base := node.Name
		for suffix := 2; used[node.Name]; suffix++ {
			node.Name = fmt.Sprintf("%s (%d)", base, suffix)
		}
		used[node.Name] = true
		outbounds = append(outbounds, singboxHysteria2(node, userUUID))
		tags = append(tags, node.Name)
	}
	outbounds = append(outbounds,
		map[string]interface{}{"type": "selector", "tag": "select", "outbounds": append([]string{"auto"}, tags...)},
		map[string]interface{}{"type": "urltest", "tag": "auto", "outbounds": tags, "interval": "5m"},
	)
	return json.MarshalIndent(map[string]interface{}{
		"inbounds": []map[string]interface{}{{
			"type": "tun", "tag": "tun-in", "address": []string{"172.19.0.1/30", "fdfe:dcba:9876::1/126"},
			"auto_route": true, "strict_route": true,
		}},
		"outbounds": outbounds,
		"dns": map[string]interface{}{
			"servers": []map[string]interface{}{
				{"type": "local", "tag": "bootstrap"},
				{"type": "tls", "tag": "tunnel-dns", "server": "1.1.1.1", "detour": "select"},
			},
			"final": "tunnel-dns",
		},
		"route": map[string]interface{}{
			"auto_detect_interface": true, "default_domain_resolver": "bootstrap", "final": "select",
			"rules": []map[string]interface{}{{"action": "sniff"}, {"protocol": "dns", "action": "hijack-dns"}},
		},
	}, "", "  ")
}

func singboxOutbound(node NodeInfo, userUUID string) map[string]interface{} {
	switch node.Protocol {
	case "vless_reality":
		return singboxVLESS(node, userUUID)
	case "vmess_ws":
		return singboxVMess(node, userUUID)
	case "trojan_tls":
		return singboxTrojan(node, userUUID)
	case "shadowsocks":
		return singboxShadowsocks(node)
	case "hysteria2":
		return singboxHysteria2(node, userUUID)
	case "wireguard":
		return singboxWireGuard(node)
	default:
		return nil
	}
}

func singboxVLESS(node NodeInfo, userUUID string) map[string]interface{} {
	return map[string]interface{}{
		"type":        "vless",
		"tag":         node.Name,
		"server":      node.IP,
		"server_port": node.Port,
		"uuid":        userUUID,
		"flow":        "xtls-rprx-vision",
		"tls": map[string]interface{}{
			"enabled":     true,
			"server_name": node.ServerName,
			"utls": map[string]interface{}{
				"enabled":     true,
				"fingerprint": "chrome",
			},
			"reality": map[string]interface{}{
				"enabled":    true,
				"public_key": node.RealityPublicKey,
				"short_id":   node.RealityShortID,
			},
		},
	}
}

func singboxVMess(node NodeInfo, userUUID string) map[string]interface{} {
	wsPath := node.WSPath
	if wsPath == "" {
		wsPath = "/vmess"
	}

	return map[string]interface{}{
		"type":        "vmess",
		"tag":         node.Name,
		"server":      node.IP,
		"server_port": node.Port,
		"uuid":        userUUID,
		"security":    "auto",
		"alter_id":    0,
		"transport": map[string]interface{}{
			"type": "ws",
			"path": wsPath,
		},
		"tls": map[string]interface{}{
			"enabled":     true,
			"server_name": node.tlsName(),
		},
	}
}

func singboxTrojan(node NodeInfo, userUUID string) map[string]interface{} {
	return map[string]interface{}{
		"type":        "trojan",
		"tag":         node.Name,
		"server":      node.IP,
		"server_port": node.Port,
		"password":    userUUID,
		"tls": map[string]interface{}{
			"enabled":     true,
			"server_name": node.tlsName(),
		},
	}
}

func singboxShadowsocks(node NodeInfo) map[string]interface{} {
	method := node.SSMethod
	if method == "" {
		method = "2022-blake3-aes-128-gcm"
	}

	return map[string]interface{}{
		"type":        "shadowsocks",
		"tag":         node.Name,
		"server":      node.IP,
		"server_port": node.Port,
		"method":      method,
		"password":    node.SSPassword,
	}
}

func singboxHysteria2(node NodeInfo, userUUID string) map[string]interface{} {
	tls := map[string]interface{}{"enabled": true}
	if node.ServerName != "" {
		tls["server_name"] = node.ServerName
	}
	return map[string]interface{}{
		"type":        "hysteria2",
		"tag":         node.Name,
		"server":      node.IP,
		"server_port": node.Port,
		"password":    userUUID + ":" + userUUID,
		"tls":         tls,
	}
}

func singboxWireGuard(node NodeInfo) map[string]interface{} {
	return map[string]interface{}{
		"type":            "wireguard",
		"tag":             node.Name,
		"server":          node.IP,
		"server_port":     node.Port,
		"private_key":     node.WGPrivateKey,
		"peer_public_key": node.WGPeerPublicKey,
		"local_address":   []string{node.WGAddress},
	}
}
