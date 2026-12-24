package services

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/httpclient"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	openListBundled = "4.2.10"
	openListRepo    = "https://github.com/OpenListTeam/OpenList"
	openListLatest  = "https://api.github.com/repos/OpenListTeam/OpenList/releases/latest"
	openListAsset   = "openlist-android-arm64.tar.gz"
)

var openListVersionLine = regexp.MustCompile(`(?m)^Version:\s*v?([0-9]+\.[0-9]+\.[0-9]+)\s*$`)

func (o *OpenList) core() (string, string) {
	bundled := o.bundledVersion
	if bundled == "" {
		bundled = openListBundled
	}
	var version string
	if statefile.ReadJSON(filepath.Join(o.dir, "core-version.json"), &version) == nil &&
		tailVersion.MatchString(version) && newerTail(version, bundled) {
		file := filepath.Join(o.dir, "cores", version, "openlist")
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0100 != 0 {
			return file, version
		}
	}
	return filepath.Join(o.binDir, "openlist"), bundled
}

func openListDownload(ctx context.Context, client *http.Client, target string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ZTE-U30Air-Tool")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接 OpenList 官方软件源")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("OpenList 官方软件源返回 HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func (o *OpenList) queueUpdate() {
	o.updateMu.Lock()
	defer o.updateMu.Unlock()
	if o.updating {
		return
	}
	o.updating, o.updateText = true, "正在检查官方稳定版"
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		text, err := o.updateOfficial(ctx)
		o.updateMu.Lock()
		defer o.updateMu.Unlock()
		if err != nil {
			text = err.Error()
		}
		o.updating, o.updateText = false, text
	}()
}

func (o *OpenList) updateStatus() map[string]any {
	o.updateMu.Lock()
	defer o.updateMu.Unlock()
	return map[string]any{"running": o.updating, "message": o.updateText}
}

func openListReleaseClient() *http.Client {
	client := httpclient.New()
	client.Timeout = 5 * time.Minute
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		host := req.URL.Hostname()
		if len(via) >= 5 || req.URL.Scheme != "https" || (host != "github.com" && host != "api.github.com" &&
			host != "release-assets.githubusercontent.com" && host != "objects.githubusercontent.com") {
			return fmt.Errorf("OpenList 下载地址无效")
		}
		return nil
	}
	return client
}

type openListRelease struct {
	version, url, sha256 string
	size                 int64
}

func latestOpenList(ctx context.Context, client *http.Client) (openListRelease, error) {
	index, err := openListDownload(ctx, client, openListLatest)
	if err != nil {
		return openListRelease{}, err
	}
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	err = json.NewDecoder(io.LimitReader(index, 2<<20)).Decode(&release)
	index.Close()
	version, tag := strings.CutPrefix(release.Tag, "v")
	if err != nil || !tag || release.Draft || release.Prerelease || !tailVersion.MatchString(version) {
		return openListRelease{}, fmt.Errorf("官方软件源未返回 OpenList 稳定版")
	}
	for _, asset := range release.Assets {
		if asset.Name != openListAsset {
			continue
		}
		target := openListRepo + "/releases/download/" + release.Tag + "/" + openListAsset
		sum, prefix := strings.CutPrefix(asset.Digest, "sha256:")
		if asset.URL != target || !prefix || len(sum) != 64 || asset.Size <= 0 || asset.Size > 128<<20 {
			return openListRelease{}, fmt.Errorf("官方安装包缺少有效的 SHA-256 或大小")
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return openListRelease{}, fmt.Errorf("官方 SHA-256 无效")
		}
		return openListRelease{version: version, url: target, sha256: sum, size: asset.Size}, nil
	}
	return openListRelease{}, fmt.Errorf("官方软件源缺少 Android ARM64 安装包")
}

func (o *OpenList) updateOfficial(ctx context.Context) (string, error) {
	client := openListReleaseClient()
	release, err := latestOpenList(ctx, client)
	if err != nil {
		return "", err
	}
	version := release.version
	_, current := o.core()
	if !newerTail(version, current) {
		return "已安装官方稳定版 v" + current, nil
	}
	o.updateMu.Lock()
	o.updateText = "正在下载并校验 v" + version
	o.updateMu.Unlock()
	if err := o.installCore(ctx, client, release); err != nil {
		return "", err
	}
	return "已校验并安装 v" + version + "。已运行的服务可停止后重新启动。", nil
}

func (o *OpenList) installCore(ctx context.Context, client *http.Client, release openListRelease) error {
	cores := filepath.Join(o.dir, "cores")
	if err := os.MkdirAll(cores, 0700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(cores, ".staging-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	binary := filepath.Join(staging, "openlist")
	if err = downloadOpenListCore(ctx, client, release, staging); err != nil {
		return err
	}
	version := release.version
	probe, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, binary, "version")
	cmd.Dir = staging
	info, err := cmd.Output()
	found := openListVersionLine.FindStringSubmatch(string(info))
	if err != nil || len(found) != 2 || found[1] != version {
		return fmt.Errorf("下载的 OpenList 核心无法在 U30 Air 上运行")
	}
	installed := filepath.Join(cores, version)
	if err = os.MkdirAll(installed, 0700); err != nil {
		return err
	}
	if err = os.Rename(binary, filepath.Join(installed, "openlist")); err != nil {
		return err
	}
	return statefile.SaveJSON(filepath.Join(o.dir, "core-version.json"), version)
}

func downloadOpenListCore(ctx context.Context, client *http.Client, release openListRelease, dir string) error {
	archive, err := os.CreateTemp(dir, ".openlist-*.tgz")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	body, err := openListDownload(ctx, client, release.url)
	if err != nil {
		return err
	}
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(body, release.size+1))
	body.Close()
	if err != nil || written != release.size || !strings.EqualFold(release.sha256, hex.EncodeToString(hash.Sum(nil))) {
		return fmt.Errorf("下载失败或 OpenList SHA-256 校验未通过")
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return extractOpenList(archive, filepath.Join(dir, "openlist"))
}

func extractOpenList(src io.Reader, destination string) error {
	zip, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer zip.Close()
	tarball := tar.NewReader(zip)
	for {
		entry, err := tarball.Next()
		if err != nil {
			return fmt.Errorf("官方安装包缺少 OpenList 二进制")
		}
		if path.Base(entry.Name) != "openlist" {
			continue
		}
		if entry.Typeflag != tar.TypeReg || entry.Size <= 0 || entry.Size > 260<<20 {
			return fmt.Errorf("OpenList 二进制格式或大小无效")
		}
		file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, tarball)
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("无法写入 OpenList 二进制")
		}
		binary, err := elf.Open(destination)
		if err != nil {
			return fmt.Errorf("OpenList 二进制格式无效")
		}
		defer binary.Close()
		if binary.Machine != elf.EM_AARCH64 || binary.Class != elf.ELFCLASS64 {
			return fmt.Errorf("OpenList 二进制不适用于 Android ARM64")
		}
		return nil
	}
}
