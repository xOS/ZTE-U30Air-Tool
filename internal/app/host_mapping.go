package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
	"local/zte-u30air-tool/internal/moduleinfo"
	"local/zte-u30air-tool/internal/statefile"
)

const (
	dnsmasqConfigPath = "/system/etc/dnsmasq.conf"
	hostMapFile       = moduleinfo.DNSHosts
	hostMapDirective  = "addn-hosts=" + hostMapFile
	hostMapProbe      = "zte-u30air-tool-hosts.invalid"
	oldHostMapProbe   = legacyConsolePrefix + "-tool-hosts.invalid"
	hostMapProbeLine  = "127.0.0.1 " + hostMapProbe + "\n"
	maxHostMappings   = 96
)

var hostLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

type hostMapping struct {
	Domain string `json:"domain"`
	IP     string `json:"ip"`
}

type hostMappings struct {
	mu   sync.Mutex
	path string
}

func canonicalHostMapping(domain, ip string) (hostMapping, error) {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if len(domain) > 253 || domain == hostMapProbe || domain == oldHostMapProbe || domain == "localhost" {
		return hostMapping{}, fmt.Errorf("域名无效或已保留")
	}
	if _, err := netip.ParseAddr(domain); err == nil {
		return hostMapping{}, fmt.Errorf("请填写域名")
	}
	for label := range strings.SplitSeq(domain, ".") {
		if !hostLabel.MatchString(label) {
			return hostMapping{}, fmt.Errorf("请输入有效域名，国际化域名请使用 Punycode")
		}
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || addr.Zone() != "" || addr.IsMulticast() {
		return hostMapping{}, fmt.Errorf("请输入有效的 IPv4 或 IPv6 地址")
	}
	return hostMapping{Domain: domain, IP: addr.Unmap().String()}, nil
}

func hostMapRecords(raw []any) ([]hostMapping, error) {
	if len(raw) > maxHostMappings {
		return nil, fmt.Errorf("最多保存 %d 条映射", maxHostMappings)
	}
	rules := make([]hostMapping, 0, len(raw))
	seen := make(map[hostMapping]bool)
	for i, row := range raw {
		input := asObject(row)
		record, err := canonicalHostMapping(jsonvalue.Text(input["domain"]), jsonvalue.Text(input["ip"]))
		if err != nil {
			return nil, fmt.Errorf("第 %d 条：%w", i+1, err)
		}
		if seen[record] {
			return nil, fmt.Errorf("第 %d 条映射重复", i+1)
		}
		seen[record] = true
		rules = append(rules, record)
	}
	return rules, nil
}

func (m *hostMappings) read() ([]hostMapping, string, error) {
	records := make([]hostMapping, 0)
	f, err := os.Open(m.path)
	if os.IsNotExist(err) {
		return records, fmt.Sprintf("%x", sha256.Sum256(nil)), nil
	}
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	const maxBytes = 32 << 10
	content, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(content) > maxBytes {
		return nil, "", fmt.Errorf("无法读取域名映射文件")
	}
	for line := range bytes.SplitSeq(content, []byte("\n")) {
		fields := strings.Fields(string(line))
		if len(fields) == 0 || fields[0][0] == '#' || (len(fields) == 2 && (fields[1] == hostMapProbe || fields[1] == oldHostMapProbe)) {
			continue
		}
		if len(fields) != 2 || len(records) >= maxHostMappings {
			return nil, "", fmt.Errorf("域名映射文件格式无效")
		}
		rule, err := canonicalHostMapping(fields[1], fields[0])
		if err != nil {
			return nil, "", err
		}
		records = append(records, rule)
	}
	return records, fmt.Sprintf("%x", sha256.Sum256(content)), nil
}

func (m *hostMappings) mapsTo(domain string, address netip.Addr) bool {
	if m.path == "" || len(domain) > 253 || strings.ContainsAny(domain, "[]:%") {
		return false
	}
	// Saves replace the file atomically, so this can read the current rules without waiting for a DNS probe.
	records, _, err := m.read()
	if err != nil {
		return false
	}
	ip := address.String()
	for _, record := range records {
		if record.Domain == domain && record.IP == ip {
			return true
		}
	}
	return false
}

func (m *hostMappings) write(records []hostMapping) error {
	var content strings.Builder
	content.WriteString(hostMapProbeLine)
	for _, item := range records {
		fmt.Fprintf(&content, "%s %s\n", item.IP, item.Domain)
	}
	return writeDNSHostFile(m.path, content.String())
}

func writeDNSHostFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".dns-hosts-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	if err := f.Chmod(0644); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func hostMappingsActive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	addresses, err := hotspotResolver("127.0.0.1").LookupNetIP(ctx, "ip4", hostMapProbe+".")
	return err == nil && len(addresses) == 1 && addresses[0].IsLoopback()
}

func hotspotResolver(server string) *net.Resolver {
	dialer := net.Dialer{}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, net.JoinHostPort(server, "53"))
	}}
}

func testHostMapping(ctx context.Context, records []hostMapping, domain string) (object, error) {
	rule, err := canonicalHostMapping(domain, "127.0.0.1")
	if err != nil {
		return nil, err
	}
	var expected []string
	for _, record := range records {
		if record.Domain == rule.Domain {
			expected = append(expected, record.IP)
		}
	}
	if len(expected) == 0 {
		return nil, fmt.Errorf("请先保存此域名的映射")
	}
	server := hotspotGateway()
	if server == "" {
		server = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addresses, _ := hotspotResolver(server).LookupNetIP(ctx, "ip", rule.Domain+".")
	actual := make([]string, 0, len(addresses))
	for _, addr := range addresses {
		actual = append(actual, addr.Unmap().String())
	}
	slices.Sort(actual)
	slices.Sort(expected)
	return object{"domain": rule.Domain, "server": server, "addresses": actual, "matched": slices.Equal(expected, actual)}, nil
}

func (m *hostMappings) route(ctx context.Context, input object) (object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	records, revision, err := m.read()
	if err != nil {
		return nil, err
	}
	mounted := strings.Contains(statefile.ReadText(dnsmasqConfigPath), hostMapDirective)
	switch jsonvalue.Text(input["action"]) {
	case "":
	case "test":
		return testHostMapping(ctx, records, jsonvalue.Text(input["domain"]))
	case "save":
		if revision != jsonvalue.Text(input["revision"]) {
			return nil, fmt.Errorf("映射在其他页面已被修改，请重新打开后再保存")
		}
		raw, ok := input["records"].([]any)
		if !ok {
			return nil, fmt.Errorf("无效的映射列表")
		}
		if records, err = hostMapRecords(raw); err != nil {
			return nil, err
		}
		if err := m.write(records); err != nil {
			return nil, fmt.Errorf("无法保存域名映射")
		}
		if mounted {
			reloadClientLeases()
		}
		records, revision, err = m.read()
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("未知的域名映射操作")
	}
	return object{"records": records, "revision": revision, "mounted": mounted,
		"active": mounted && hostMappingsActive(ctx), "gateway": hotspotGateway()}, nil
}
