package subscription

import (
	"fmt"
	"strings"
)

func GenerateQuantumult(nodes []NodeInfo, userUUID string) ([]byte, error) {
	var lines []string

	for _, node := range nodes {
		if node.Protocol == "vless_reality" {
			continue
		}

		line := buildQuantumultLine(node, userUUID)
		if line == "" {
			continue
		}

		lines = append(lines, line)
	}

	return []byte(strings.Join(lines, "\n")), nil
}

func buildQuantumultLine(node NodeInfo, userUUID string) string {
	switch node.Protocol {
	case "vmess_ws":
		parts := []string{
			fmt.Sprintf("vmess=%s:%d", node.IP, node.Port),
			"method=chacha20-poly1305",
			fmt.Sprintf("password=%s", userUUID),
		}
		if node.WSPath != "" {
			obfs := "obfs=ws"
			if node.TLSEnabled {
				obfs = "obfs=wss"
			}
			parts = append(parts, obfs, fmt.Sprintf("obfs-host=%s", node.tlsName()), fmt.Sprintf("obfs-uri=%s", node.WSPath))
		} else if node.TLSEnabled {
			parts = append(parts, "obfs=over-tls", fmt.Sprintf("obfs-host=%s", node.tlsName()))
		}
		if node.TLSEnabled {
			parts = append(parts, "tls-verification=false")
		}
		parts = append(parts, fmt.Sprintf("tag=%s", node.Name))
		return strings.Join(parts, ", ")

	case "trojan_tls":
		return fmt.Sprintf("trojan=%s:%d, password=%s, over-tls=true, tls-host=%s, tls-verification=false, tag=%s",
			node.IP, node.Port, userUUID, node.tlsName(), node.Name)

	case "shadowsocks":
		return fmt.Sprintf("shadowsocks=%s:%d, method=%s, password=%s, tag=%s",
			node.IP, node.Port, node.SSMethod, node.SSPassword, node.Name)

	// hysteria2/wireguard: intentionally unsupported here, same reasoning as
	// buildSurfboardProxyLine in surfboard.go - not verified against a real
	// QuantumultX client, and getting the syntax subtly wrong would be worse
	// than omitting it. Clash and Sing-box cover both protocols instead.
	default:
		return ""
	}
}
