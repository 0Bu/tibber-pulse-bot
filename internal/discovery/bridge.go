package discovery

import (
	"fmt"
	"strings"
)

// BridgePrefix identifies discovery configs produced by releases that exposed
// bridge diagnostics as a separate Home Assistant device. It remains only so
// the consolidated publisher can remove those retained legacy entities.
const BridgePrefix = "tibber-pulse-bridge-"

// LegacyBridgeDevice reconstructs the former HA identifier for migration.
// EUI was preferred from v1.0.5 onward; older installs used the bridge host.
type LegacyBridgeDevice struct {
	Host string
	EUI  string
}

func (b LegacyBridgeDevice) Identifier() string {
	if b.EUI != "" {
		return BridgePrefix + sanitize(b.EUI)
	}
	return BridgePrefix + sanitize(b.Host)
}

func LegacyBridgeConfigTopic(discoveryPrefix, name, component string, b LegacyBridgeDevice) string {
	uniqueID := fmt.Sprintf("%s_%s", b.Identifier(), name)
	return fmt.Sprintf("%s/%s/%s/config",
		strings.TrimRight(discoveryPrefix, "/"), component, uniqueID)
}
