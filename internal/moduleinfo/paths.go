// Package moduleinfo defines the installed module and state locations.
package moduleinfo

import (
	"path/filepath"
	"strings"
)

const (
	ID          = "ZTE-U30Air-Tool"
	APKDir      = "/data/adb/zte-u30air-apk/active"
	StateDir    = "/data/adb/" + ID
	HotspotDir  = "/data/misc/zte-u30air-tool"
	ClientHosts = HotspotDir + "/dhcp-hosts"
	DNSHosts    = HotspotDir + "/dns-hosts"
)

// These identifiers are read by migration code for older U30 Air installs.
var (
	PreviousID      = strings.Join([]string{string([]byte{0x4b, 0x54}), "U30Air", "Tool"}, "-")
	RenamedStateDir = "/data/adb/" + PreviousID
)

func BundledCorePath(exe, binDir, core string) bool {
	return exe == filepath.Join(binDir, core) ||
		exe == filepath.Join("/data/adb/modules", ID, "bin", core) ||
		exe == filepath.Join("/data/adb/modules_update", ID, "bin", core)
}

func PathInState(path, state string) bool {
	return path == state || strings.HasPrefix(path, state+"/")
}
