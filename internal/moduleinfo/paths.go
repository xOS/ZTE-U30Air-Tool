// Package moduleinfo defines the installed module and state locations.
package moduleinfo

import (
	"path/filepath"
	"strings"
)

const (
	ID              = "ZTE-U30Air-Tool"
	PreviousID      = "KT-U30Air-Tool"
	StateDir        = "/data/adb/" + ID
	RenamedStateDir = "/data/adb/" + PreviousID
	HotspotDir      = "/data/misc/zte-u30air-tool"
	ClientHosts     = HotspotDir + "/dhcp-hosts"
	DNSHosts        = HotspotDir + "/dns-hosts"
)

func BundledCorePath(exe, binDir, core string) bool {
	return exe == filepath.Join(binDir, core) ||
		exe == filepath.Join("/data/adb/modules", ID, "bin", core) ||
		exe == filepath.Join("/data/adb/modules_update", ID, "bin", core)
}

func PathInState(path, state string) bool {
	return path == state || strings.HasPrefix(path, state+"/")
}
