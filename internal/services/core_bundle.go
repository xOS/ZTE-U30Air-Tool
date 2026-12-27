package services

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"local/zte-u30air-tool/internal/httpclient"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const bundledCoreManifest = "core-bundle.json"

// The APK installer records owned processes only for a same-boot replacement.
// Zero explicitly means stopped. With no snapshot, normal boot preferences apply.
func apkServiceState(binDir, name string) (running, known bool) {
	if binDir != filepath.Join(moduleinfo.APKDir, "bin") {
		return false, false
	}
	pid, err := strconv.Atoi(os.Getenv(name))
	return pid > 1, err == nil && (pid == 0 || pid > 1)
}

type coreBundle struct {
	OpenList  bundledCore `json:"openlist"`
	Tailscale bundledCore `json:"tailscale"`
}

type bundledCore struct {
	Version string `json:"version"`
	Archive string `json:"archive"`
	SHA256  string `json:"sha256"`
	Source  string `json:"source"`
}

func readCoreBundle(binDir string) coreBundle {
	var manifest coreBundle
	if statefile.ReadJSON(filepath.Join(binDir, bundledCoreManifest), &manifest) != nil {
		return coreBundle{}
	}
	return manifest
}

// BundleLatestCores writes verified ARM64 cores into the module's build directory.
func BundleLatestCores(ctx context.Context, binDir string) error {
	tailClient := httpclient.New()
	tailClient.Timeout = 2 * time.Minute
	return bundleLatestCores(ctx, binDir, openListReleaseClient(), tailClient)
}

func bundleLatestCores(ctx context.Context, binDir string, openClient, tailClient *http.Client) error {
	open, err := latestOpenList(ctx, openClient)
	if err != nil {
		return fmt.Errorf("OpenList stable release: %w", err)
	}
	tailVersion, tailAsset, err := latestTailscale(ctx, tailClient)
	if err != nil {
		return fmt.Errorf("Tailscale stable release: %w", err)
	}
	log.Printf("Bundling OpenList v%s and Tailscale %s", open.version, tailVersion)
	if err := downloadOpenListCore(ctx, openClient, open, binDir); err != nil {
		return fmt.Errorf("OpenList v%s: %w", open.version, err)
	}
	tailHash, err := downloadTailscaleCore(ctx, tailClient, tailVersion, tailAsset, binDir)
	if err != nil {
		return fmt.Errorf("Tailscale %s: %w", tailVersion, err)
	}
	return statefile.SaveJSON(filepath.Join(binDir, bundledCoreManifest), coreBundle{
		OpenList: bundledCore{
			Version: open.version,
			Archive: open.url,
			SHA256:  open.sha256,
			Source:  openListRepo + "/archive/refs/tags/v" + open.version + ".tar.gz",
		},
		Tailscale: bundledCore{
			Version: tailVersion,
			Archive: officialTailStable + tailAsset,
			SHA256:  tailHash,
			Source:  "https://github.com/tailscale/tailscale/tree/v" + tailVersion,
		},
	})
}
