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
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/httpclient"
	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/statefile"
)

type tailSettings struct {
	Hostname          string `json:"hostname"`
	LoginServer       string `json:"loginServer"`
	AcceptDNS         bool   `json:"acceptDNS"`
	AcceptRoutes      bool   `json:"acceptRoutes"`
	ExitNode          string `json:"exitNode"`
	ExitNodeAllowLAN  bool   `json:"exitNodeAllowLAN"`
	AdvertiseRoutes   string `json:"advertiseRoutes"`
	AdvertiseExitNode bool   `json:"advertiseExitNode"`
	SOCKSPort         int    `json:"socksPort"`
}

var tailVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var tailHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

const officialTailStable = "https://pkgs.tailscale.com/stable/"

func (cfg tailSettings) routingFlags() []string {
	return []string{fmt.Sprintf("--accept-dns=%t", cfg.AcceptDNS), fmt.Sprintf("--accept-routes=%t", cfg.AcceptRoutes),
		"--exit-node=" + cfg.ExitNode, fmt.Sprintf("--exit-node-allow-lan-access=%t", cfg.ExitNodeAllowLAN),
		"--advertise-routes=" + cfg.AdvertiseRoutes, fmt.Sprintf("--advertise-exit-node=%t", cfg.AdvertiseExitNode)}
}

func (t *Tailscale) settings() tailSettings {
	cfg := tailSettings{SOCKSPort: 1055}
	_ = statefile.ReadJSON(filepath.Join(t.dir, "config.json"), &cfg)
	return cfg
}

func (t *Tailscale) saveSettings(input map[string]any) (map[string]any, error) {
	cfg := tailSettings{Hostname: strings.TrimSpace(jsonvalue.Text(input["hostname"])), LoginServer: strings.TrimSpace(jsonvalue.Text(input["loginServer"])), SOCKSPort: requestInt(input, "socksPort")}
	cfg.AcceptDNS, _ = input["acceptDNS"].(bool)
	cfg.AcceptRoutes, _ = input["acceptRoutes"].(bool)
	cfg.ExitNode = strings.TrimSpace(jsonvalue.Text(input["exitNode"]))
	cfg.ExitNodeAllowLAN, _ = input["exitNodeAllowLAN"].(bool)
	cfg.AdvertiseExitNode, _ = input["advertiseExitNode"].(bool)
	if cfg.ExitNode != "" {
		if _, err := netip.ParseAddr(cfg.ExitNode); err != nil {
			if len(cfg.ExitNode) > 253 {
				return nil, fmt.Errorf("出口节点名称过长")
			}
			for _, part := range strings.Split(strings.TrimSuffix(cfg.ExitNode, "."), ".") {
				if !tailHostname.MatchString(part) {
					return nil, fmt.Errorf("出口节点须为有效的 Tailnet IP 或节点名")
				}
			}
		}
	} else {
		cfg.ExitNodeAllowLAN = false
	}
	if cfg.ExitNode != "" && cfg.AdvertiseExitNode {
		return nil, fmt.Errorf("请选择使用出口节点或将本机作为出口节点")
	}
	routeText := strings.TrimSpace(jsonvalue.Text(input["advertiseRoutes"]))
	if routeText != "" {
		routes := strings.FieldsFunc(routeText, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t' })
		if len(routes) > 32 {
			return nil, fmt.Errorf("最多可公布 32 个子网")
		}
		var parsed []string
		for _, route := range routes {
			prefix, err := netip.ParsePrefix(route)
			if err != nil || prefix.Bits() == 0 {
				return nil, fmt.Errorf("子网必须使用 CIDR 格式；默认路由请使用出口节点设置")
			}
			next := prefix.Masked().String()
			if !slices.Contains(parsed, next) {
				parsed = append(parsed, next)
			}
		}
		cfg.AdvertiseRoutes = strings.Join(parsed, ",")
	}
	if cfg.Hostname != "" && !tailHostname.MatchString(cfg.Hostname) {
		return nil, fmt.Errorf("节点名称须为 1–63 位英文、数字或短横线")
	}
	if cfg.LoginServer != "" {
		u, err := url.Parse(cfg.LoginServer)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, fmt.Errorf("协调服务器须为 HTTPS 地址")
		}
	}
	if cfg.SOCKSPort < 1024 || cfg.SOCKSPort > 65535 || cfg.SOCKSPort == 8899 || cfg.SOCKSPort == 8882 {
		return nil, fmt.Errorf("请填写可用的 SOCKS5 端口（1024–65535）")
	}
	if err := os.MkdirAll(t.dir, 0700); err != nil {
		return nil, err
	}
	if err := statefile.SaveJSON(filepath.Join(t.dir, "config.json"), cfg); err != nil {
		return nil, err
	}
	return map[string]any{"settings": cfg}, nil
}

func (t *Tailscale) updateStatus() map[string]any {
	t.updateMu.Lock()
	defer t.updateMu.Unlock()
	return map[string]any{"running": t.updating, "message": t.updateText}
}

func (t *Tailscale) queueUpdate() {
	t.updateMu.Lock()
	defer t.updateMu.Unlock()
	if t.updating {
		return
	}
	t.updating = true
	t.updateText = "正在检查官方稳定版"
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		message, err := t.updateOfficial(ctx)
		t.updateMu.Lock()
		defer t.updateMu.Unlock()
		if err != nil {
			message = err.Error()
		}
		t.updateText = message
		t.updating = false
	}()
}

func fetchTail(ctx context.Context, c *http.Client, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, officialTailStable+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接 Tailscale 官方软件源")
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("官方软件源返回 HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func tailFileVersion(ctx context.Context, path, arg string) string {
	data, err := exec.CommandContext(ctx, path, arg).Output()
	fields := strings.Fields(string(data))
	if err != nil || len(fields) == 0 || !tailVersion.MatchString(fields[0]) {
		return ""
	}
	return fields[0]
}

func newerTail(a, b string) bool {
	if b == "" {
		return true
	}
	ap, bp := strings.Split(a, "."), strings.Split(b, ".")
	for i := range ap {
		x, _ := strconv.Atoi(ap[i])
		y, _ := strconv.Atoi(bp[i])
		if x != y {
			return x > y
		}
	}
	return false
}

func latestTailscale(ctx context.Context, client *http.Client) (version, asset string, err error) {
	index, err := fetchTail(ctx, client, "?mode=json")
	if err != nil {
		return "", "", err
	}
	var listing struct {
		Tarballs        map[string]string
		TarballsVersion string
	}
	err = json.NewDecoder(io.LimitReader(index, 1<<20)).Decode(&listing)
	index.Close()
	version = listing.TarballsVersion
	asset = "tailscale_" + version + "_arm64.tgz"
	if err != nil || !tailVersion.MatchString(version) || listing.Tarballs["arm64"] != asset {
		return "", "", fmt.Errorf("官方软件源未返回 ARM64 稳定版")
	}
	return version, asset, nil
}

func (t *Tailscale) updateOfficial(ctx context.Context) (string, error) {
	client := httpclient.New()
	client.Timeout = 2 * time.Minute
	version, asset, err := latestTailscale(ctx, client)
	if err != nil {
		return "", err
	}
	if !newerTail(version, tailFileVersion(ctx, t.cli(), "version")) {
		return "内置核心已是官方稳定版 " + version, nil
	}
	cores := filepath.Join(t.dir, "cores")
	if err = os.MkdirAll(cores, 0700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(cores, ".staging-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if _, err = downloadTailscaleCore(ctx, client, version, asset, tmp); err != nil {
		return "", err
	}
	if tailFileVersion(ctx, filepath.Join(tmp, "tailscale"), "version") != version || tailFileVersion(ctx, filepath.Join(tmp, "tailscaled"), "--version") != version {
		return "", fmt.Errorf("下载的核心无法在 U30 Air 上运行")
	}
	selected := filepath.Join(cores, version)
	if err = os.Rename(tmp, selected); err != nil {
		if tailFileVersion(ctx, filepath.Join(selected, "tailscale"), "version") != version ||
			tailFileVersion(ctx, filepath.Join(selected, "tailscaled"), "--version") != version {
			return "", err
		}
	}
	if err = statefile.SaveJSON(filepath.Join(t.dir, "core-version.json"), version); err != nil {
		return "", err
	}
	return "已校验并安装 " + version + "，断开后重新连接以启用新核心", nil
}

func downloadTailscaleCore(ctx context.Context, client *http.Client, version, asset, dir string) (string, error) {
	checksum, err := fetchTail(ctx, client, asset+".sha256")
	if err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(checksum, 1024))
	checksum.Close()
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) == 0 || len(fields[0]) != 64 {
		return "", fmt.Errorf("官方软件源未返回有效的 SHA-256")
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", fmt.Errorf("官方 SHA-256 无效")
	}
	bundle, err := os.CreateTemp(dir, ".tailscale-*.tgz")
	if err != nil {
		return "", err
	}
	defer os.Remove(bundle.Name())
	defer bundle.Close()
	body, err := fetchTail(ctx, client, asset)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(bundle, sum), io.LimitReader(body, 100<<20))
	body.Close()
	if err != nil || n == 100<<20 || !strings.EqualFold(hex.EncodeToString(sum.Sum(nil)), fields[0]) {
		return "", fmt.Errorf("下载失败或 SHA-256 校验未通过")
	}
	if _, err := bundle.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if err := unpackTailCore(bundle, dir, version); err != nil {
		return "", err
	}
	return strings.ToLower(fields[0]), nil
}

func unpackTailCore(bundle io.Reader, dir, version string) error {
	gz, err := gzip.NewReader(bundle)
	if err != nil {
		return err
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	remaining := 2
	for remaining > 0 {
		header, err := archive.Next()
		if err != nil {
			return fmt.Errorf("官方安装包缺少核心文件")
		}
		name := strings.TrimPrefix(header.Name, "tailscale_"+version+"_arm64/")
		if header.Name == name || (name != "tailscale" && name != "tailscaled") {
			continue
		}
		if header.Typeflag != tar.TypeReg || header.Size <= 0 || header.Size > 80<<20 {
			return fmt.Errorf("核心文件格式无效")
		}
		path := filepath.Join(dir, name)
		out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, archive)
		closeErr := out.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("无法写入新核心")
		}
		binary, err := elf.Open(path)
		if err != nil {
			return fmt.Errorf("核心 ELF 格式无效")
		}
		valid := binary.Machine == elf.EM_AARCH64 && binary.Class == elf.ELFCLASS64
		binary.Close()
		if !valid {
			return fmt.Errorf("核心架构不适用于 U30 Air")
		}
		remaining--
	}
	return nil
}
