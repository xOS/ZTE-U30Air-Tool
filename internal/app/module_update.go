package app

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/httpclient"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	moduleReleaseURL = "https://github.com/xOS/ZTE-U30Air-Tool/releases"
	moduleMirrorURL  = "https://assets.cnic.eu.org/zte-u30air-tool"
	maxModuleZIP     = 256 << 20
	maxModuleFiles   = 512 << 20
)

var stableModuleVersion = regexp.MustCompile(`^(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})$`)

// The installer updates module.prop before reboot, while the running binary is still the old release.
var compiledModuleVersion, compiledModuleVersionCode string

type moduleVersion struct {
	Version     string `json:"version"`
	VersionCode int    `json:"versionCode"`
}

type moduleRelease struct {
	moduleVersion
	URL    string `json:"zipUrl"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Source string `json:"source,omitempty"`
}

type moduleUpdater struct {
	mu        sync.Mutex
	installed moduleVersion
	staged    string
	state     string
	hotModule string
	source    string
	latest    moduleRelease
	phase     string
	failure   string
}

func readModuleVersion(data []byte) (moduleVersion, error) {
	props := map[string]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			if _, exists := props[key]; exists {
				return moduleVersion{}, fmt.Errorf("模块属性重复")
			}
			props[key] = value
		}
	}
	v := moduleVersion{Version: props["version"]}
	v.VersionCode, _ = strconv.Atoi(props["versionCode"])
	if props["id"] != moduleinfo.ID || !stableModuleVersion.MatchString(v.Version) || v.VersionCode <= 0 {
		return moduleVersion{}, fmt.Errorf("安装包的模块 ID 或版本无效")
	}
	return v, nil
}

func moduleFeed(source string) string {
	if source == "domestic" {
		return moduleMirrorURL + "/update.json"
	}
	return moduleReleaseURL + "/latest/download/update.json"
}

func moduleAsset(source, version string) string {
	name := moduleinfo.ID + "-v" + version + ".zip"
	if source == "domestic" {
		return moduleMirrorURL + "/v" + version + "/" + name
	}
	return moduleReleaseURL + "/download/v" + version + "/" + name
}

func moduleUpdateClient(timeout time.Duration) *http.Client {
	client := httpclient.New()
	client.Timeout = timeout
	client.CheckRedirect = func(r *http.Request, previous []*http.Request) error {
		host := r.URL.Hostname()
		if len(previous) >= 5 || r.URL.Scheme != "https" || r.URL.User != nil ||
			r.URL.Port() != "" || (host != "github.com" && host != "release-assets.githubusercontent.com" &&
			host != "objects.githubusercontent.com" && host != "assets.cnic.eu.org") {
			return fmt.Errorf("更新源重定向地址无效")
		}
		return nil
	}
	return client
}

func moduleGet(ctx context.Context, client *http.Client, from string, out io.Writer, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, fmt.Errorf("无法连接更新源")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("更新源返回 HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return 0, fmt.Errorf("下载超过大小限制")
	}
	size, err := io.Copy(out, io.LimitReader(resp.Body, limit+1))
	if err == nil && (size == 0 || size > limit) {
		err = fmt.Errorf("下载文件为空或超出大小限制")
	}
	return size, err
}

func fetchModuleRelease(ctx context.Context, client *http.Client, source string) (moduleRelease, error) {
	var body bytes.Buffer
	if _, err := moduleGet(ctx, client, moduleFeed(source), &body, 32<<10); err != nil {
		return moduleRelease{}, err
	}
	var rel moduleRelease
	err := json.Unmarshal(body.Bytes(), &rel)
	sum, sumErr := hex.DecodeString(rel.SHA256)
	if err != nil || !stableModuleVersion.MatchString(rel.Version) || rel.VersionCode <= 0 ||
		rel.Size <= 0 || rel.Size > maxModuleZIP || sumErr != nil || len(sum) != sha256.Size ||
		rel.URL != moduleAsset(source, rel.Version) {
		return moduleRelease{}, fmt.Errorf("更新发布清单不完整或与所选源不匹配")
	}
	rel.Source = source
	return rel, nil
}

func findModuleRelease(ctx context.Context, client *http.Client, source string, installed int) (moduleRelease, error) {
	if source != "auto" {
		return fetchModuleRelease(ctx, client, source)
	}
	domestic, mirrorErr := fetchModuleRelease(ctx, client, "domestic")
	if mirrorErr == nil && domestic.VersionCode > installed {
		return domestic, nil
	}
	foreign, ghErr := fetchModuleRelease(ctx, client, "github")
	if ghErr == nil && (mirrorErr != nil || foreign.VersionCode > domestic.VersionCode) {
		return foreign, nil
	}
	if mirrorErr == nil {
		return domestic, nil
	}
	return moduleRelease{}, fmt.Errorf("国内镜像：%v；GitHub：%v", mirrorErr, ghErr)
}

func verifyModuleZIP(filename string, release moduleVersion) error {
	archive, err := zip.OpenReader(filename)
	if err != nil {
		return fmt.Errorf("无法读取 Magisk 安装包: %w", err)
	}
	defer archive.Close()
	required := map[string]bool{
		"module.prop": false, "customize.sh": false, "device.sh": false, "service.sh": false,
		"post-fs-data.sh": false, "uninstall.sh": false, "web/index.html": false,
		"web/pkg/zte_ui_bg.wasm": false, "bin/zte-u30air-tool": false, "bin/zte-ims-sms": false,
		"bin/openlist": false, "bin/tailscale": false, "bin/tailscaled": false, "bin/lpac": false,
		"META-INF/com/google/android/update-binary": false, "META-INF/com/google/android/updater-script": false,
	}
	seen := make(map[string]bool, len(archive.File))
	var total uint64
	for _, file := range archive.File {
		name := strings.TrimSuffix(file.Name, "/")
		if !filepath.IsLocal(name) || path.Clean(name) != name || name == "." || seen[name] ||
			strings.ContainsAny(name, "\\\x00\r\n") || (!file.Mode().IsRegular() && !file.Mode().IsDir()) ||
			file.UncompressedSize64 > maxModuleFiles-total {
			return fmt.Errorf("安装包包含无效文件或超出解压大小限制")
		}
		seen[name] = true
		total += file.UncompressedSize64
		if _, ok := required[name]; ok {
			required[name] = file.Mode().IsRegular() && file.UncompressedSize64 != 0
		}
	}
	for name, found := range required {
		if !found {
			return fmt.Errorf("安装包缺少 %s", name)
		}
	}
	props, err := archive.Open("module.prop")
	if err != nil {
		return err
	}
	defer props.Close()
	data, err := io.ReadAll(io.LimitReader(props, 4097))
	got, parseErr := readModuleVersion(data)
	if err != nil || len(data) > 4096 || parseErr != nil || got != release {
		return fmt.Errorf("安装包的模块 ID 或版本与发布清单不符")
	}
	return nil
}

func downloadModule(ctx context.Context, client *http.Client, file *os.File, rel moduleRelease) error {
	digest := sha256.New()
	size, err := moduleGet(ctx, client, rel.URL, io.MultiWriter(file, digest), rel.Size)
	if err != nil {
		return err
	}
	if size != rel.Size || !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), rel.SHA256) {
		return fmt.Errorf("安装包大小或 SHA-256 校验失败")
	}
	return verifyModuleZIP(file.Name(), rel.moduleVersion)
}

func (u *moduleUpdater) pending() moduleVersion {
	data, _ := os.ReadFile(filepath.Join(u.staged, "module.prop"))
	version, _ := readModuleVersion(data)
	if version.VersionCode <= u.installed.VersionCode {
		return moduleVersion{}
	}
	return version
}

func (u *moduleUpdater) install(ctx context.Context, client *http.Client, rel moduleRelease, source string, run commandFunc) error {
	file, err := os.CreateTemp(filepath.Dir(u.state), "module-update-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	err = downloadModule(ctx, client, file, rel)
	if err != nil && source == "auto" && ctx.Err() == nil {
		if resetErr := file.Truncate(0); resetErr != nil {
			return resetErr
		}
		if _, resetErr := file.Seek(0, io.SeekStart); resetErr != nil {
			return resetErr
		}
		alternate := "domestic"
		if rel.Source == "domestic" {
			alternate = "github"
		}
		index, stop := context.WithTimeout(ctx, 9*time.Second)
		fallback, readErr := fetchModuleRelease(index, client, alternate)
		stop()
		if readErr == nil && fallback.moduleVersion == rel.moduleVersion &&
			fallback.Size == rel.Size && strings.EqualFold(fallback.SHA256, rel.SHA256) {
			err = downloadModule(ctx, client, file, fallback)
		}
	}
	if err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if u.pending().VersionCode != 0 {
		return fmt.Errorf("已有模块更新等待重启")
	}
	u.mu.Lock()
	u.phase = "staging"
	u.mu.Unlock()
	stage, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := run(stage, "magisk", "--install-module", file.Name()); err != nil {
		return fmt.Errorf("Magisk 暂存失败: %w", err)
	}
	if u.pending() != rel.moduleVersion {
		return fmt.Errorf("Magisk 未确认目标版本已暂存")
	}
	u.markHotCandidate(rel.moduleVersion)
	return nil
}

func (u *moduleUpdater) route(input object, run commandFunc) (object, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.source == "" {
		var settings struct{ Source string }
		if err := statefile.ReadJSON(u.state, &settings); err != nil {
			return nil, fmt.Errorf("无法读取模块更新源: %w", err)
		}
		switch settings.Source {
		case "domestic", "github":
			u.source = settings.Source
		default:
			u.source = "auto"
		}
	}
	action, source := stockText(input, "action"), stockText(input, "source")
	pending := u.pending()
	hot := u.hotStatus()
	relevant := pending
	if relevant.VersionCode == 0 {
		relevant = u.installed
	}
	if hot.Phase != "applying" && hot.Target != relevant {
		hot = moduleHotStatus{}
	}
	hotReady := hot.Phase == "ready" && hot.From == u.installed && hot.Target == pending && hot.Digest != ""
	busy := u.phase == "checking" || u.phase == "downloading" || u.phase == "staging" || hot.Phase == "applying"
	if action == "check" || action == "install" {
		if busy {
			return nil, fmt.Errorf("已有模块更新任务正在执行")
		}
		if action == "check" {
			switch source {
			case "auto", "domestic", "github":
			default:
				return nil, fmt.Errorf("请选择更新源")
			}
			if source != u.source {
				if err := statefile.SaveJSON(u.state, object{"source": source}); err != nil {
					return nil, err
				}
				u.source = source
			}
			u.latest, u.failure, u.phase = moduleRelease{}, "", "checking"
		} else {
			code, _ := strconv.Atoi(stockText(input, "versionCode"))
			if source != u.source || code != u.latest.VersionCode || code <= u.installed.VersionCode || pending.VersionCode != 0 {
				return nil, fmt.Errorf("请先检查更新，并确认没有待重启版本")
			}
			u.failure, u.phase = "", "downloading"
		}
		go u.work(action, u.source, u.latest, run)
	} else if action == "apply" {
		code, _ := strconv.Atoi(stockText(input, "versionCode"))
		if busy || !hotReady || code != pending.VersionCode || input["confirmed"] != true {
			return nil, fmt.Errorf("暂存版本未通过热更新检查或尚未确认")
		}
		hot.Phase, hot.Boot = "applying", hotBootID()
		hot.Began = time.Now()
		if hot.Boot == "" {
			return nil, fmt.Errorf("无法确认设备启动状态")
		}
		if err := statefile.SaveJSON(u.hotStatusPath(), hot); err != nil {
			return nil, err
		}
		if err := u.launchHotWorker(); err != nil {
			hot.Phase = "ready"
			return nil, errors.Join(err, statefile.SaveJSON(u.hotStatusPath(), hot))
		}
		hotReady = false
	} else if action != "" && action != "status" {
		return nil, fmt.Errorf("未知的模块更新操作")
	}
	return object{
		"current": u.installed, "pending": pending, "source": u.source,
		"latest": u.latest, "phase": u.phase, "error": u.failure,
		"available": pending.VersionCode == 0 && u.latest.VersionCode > u.installed.VersionCode,
		"hotReady":  hotReady, "hotPhase": hot.Phase, "hotNotice": hot.Notice,
	}, nil
}

func (u *moduleUpdater) work(action, source string, rel moduleRelease, run commandFunc) {
	var err error
	if action == "check" {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		rel, err = findModuleRelease(ctx, moduleUpdateClient(8*time.Second), source, u.installed.VersionCode)
		cancel()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		err = u.install(ctx, moduleUpdateClient(4*time.Minute), rel, source, run)
		cancel()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.phase = "done"
	if err == nil {
		u.latest = rel
		return
	}
	u.phase = "failed"
	if errors.Is(err, context.DeadlineExceeded) {
		u.failure = "更新操作超时，请检查设备网络后重试"
	} else {
		u.failure = err.Error()
	}
}
