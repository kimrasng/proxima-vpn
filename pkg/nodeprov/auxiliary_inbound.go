package nodeprov

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// AuxiliaryInboundHash identifies the settings applied by a non-Xray runtime.
func AuxiliaryInboundHash(protocol string, port int, settings json.RawMessage, tlsDomain string) (string, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(settings))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	data, err := json.Marshal(struct {
		Protocol  string
		Port      int
		Settings  any
		TLSDomain string
	}{protocol, port, value, tlsDomain})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
