package services

import (
	"encoding/json"
	"testing"
)

// Subscriptions publish VmessWSPath and ShadowsocksMethod, so the server
// config must be built from the same values, including earlier rows that
// predate these settings.
func TestXrayInboundSettingsMatchPublishedValues(t *testing.T) {
	svc := &XrayConfigService{}
	cert, key := "/etc/node-agent/certs/edge.crt", "/etc/node-agent/certs/edge.key"
	for _, tc := range []struct {
		settings, path, method string
	}{
		{`{"ws_path":"/custom-ws","method":"2022-blake3-aes-256-gcm","password":"psk"}`, "/custom-ws", "2022-blake3-aes-256-gcm"},
		{`{"ws_path":"","method":"","password":"psk"}`, DefaultVmessWSPath, DefaultShadowsocksMethod},
		{`{"password":"psk"}`, DefaultVmessWSPath, DefaultShadowsocksMethod},
	} {
		raw := json.RawMessage(tc.settings)
		if got := VmessWSPath(raw); got != tc.path {
			t.Errorf("VmessWSPath(%s) = %q, want %q", tc.settings, got, tc.path)
		}
		if got := ShadowsocksMethod(raw); got != tc.method {
			t.Errorf("ShadowsocksMethod(%s) = %q, want %q", tc.settings, got, tc.method)
		}
		vmess, err := svc.buildVmessWS(inboundRow{Port: 8443, Tag: "vmess", Settings: raw}, nil, &cert, &key)
		if err != nil {
			t.Fatal(err)
		}
		if vmess.StreamSettings.WSSettings.Path != tc.path {
			t.Errorf("server WebSocket path = %q, want %q", vmess.StreamSettings.WSSettings.Path, tc.path)
		}
		ss, err := svc.buildShadowsocks(inboundRow{Port: 8388, Tag: "ss", Settings: raw})
		if err != nil {
			t.Fatal(err)
		}
		var server xrayShadowsocksSettings
		if err := json.Unmarshal(ss.Settings, &server); err != nil {
			t.Fatal(err)
		}
		if server.Method != tc.method {
			t.Errorf("server Shadowsocks method = %q, want %q", server.Method, tc.method)
		}
	}
	if got := VmessWSPath(json.RawMessage(`{"ws_path":42}`)); got != DefaultVmessWSPath {
		t.Errorf("malformed ws_path published %q, want the server fallback %q", got, DefaultVmessWSPath)
	}
}
