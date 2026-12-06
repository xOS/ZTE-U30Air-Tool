package app

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

const upnpHTTPPort = 49154
const igdDevice = "urn:schemas-upnp-org:device:InternetGatewayDevice:1"
const wanDeviceType = "urn:schemas-upnp-org:device:WANDevice:1"
const wanConnectionDevice = "urn:schemas-upnp-org:device:WANConnectionDevice:1"
const wanIPService = "urn:schemas-upnp-org:service:WANIPConnection:1"
const wanCommonService = "urn:schemas-upnp-org:service:WANCommonInterfaceConfig:1"
const soapNamespace = "http://schemas.xmlsoap.org/soap/envelope/"

type upnpLease struct {
	firewallPort
	Description string    `json:"description"`
	Expires     time.Time `json:"expires"`
}

func (c firewallConfig) validUPnPLeases(leases []upnpLease, n firewallNetwork, now time.Time) []upnpLease {
	if !c.Enabled || !c.UPnP {
		return nil
	}
	var active []upnpLease
	for _, lease := range leases {
		ip, _ := netip.ParseAddr(lease.IP)
		if (!lease.Expires.IsZero() && !lease.Expires.After(now)) || !n.lanHost(ip) ||
			slices.ContainsFunc(c.Ports, func(rule firewallPort) bool { return sameUPnPPort(rule, lease.firewallPort) }) {
			continue
		}
		active = append(active, lease)
	}
	return active
}

func (c firewallConfig) withUPnPLeases(leases []upnpLease) firewallConfig {
	if len(leases) != 0 {
		c.Ports = slices.Clone(c.Ports)
		for _, lease := range leases {
			c.Ports = append(c.Ports, lease.firewallPort)
		}
	}
	return c
}

func sameUPnPPort(a, b firewallPort) bool {
	return a.Protocol == b.Protocol && a.External == b.External
}

func (f *firewallSettings) replaceUPnPLeases(ctx context.Context, run commandFunc, c firewallConfig, n firewallNetwork, leases []upnpLease) error {
	step, cancel := context.WithTimeout(context.WithoutCancel(ctx), 9*time.Second)
	defer cancel()
	if err := f.apply(step, run, c.withUPnPLeases(leases), n); err != nil {
		rollback, stop := context.WithTimeout(context.Background(), 9*time.Second)
		defer stop()
		if rollbackErr := f.apply(rollback, run, c.withUPnPLeases(f.leases), n); rollbackErr != nil {
			f.fault = rollbackErr.Error()
		}
		return err
	}
	f.leases, f.key, f.fault = leases, fmt.Sprint(n), ""
	return nil
}

type upnpValue struct{ name, value string }

func upnpPort(args map[string]string) (firewallPort, int) {
	port, err := strconv.Atoi(args["NewExternalPort"])
	protocol := strings.ToLower(args["NewProtocol"])
	if args["NewRemoteHost"] != "" {
		return firewallPort{}, 726
	}
	if err != nil || port < 1 || port > 65535 || (protocol != "tcp" && protocol != "udp") {
		return firewallPort{}, 402
	}
	return firewallPort{Protocol: protocol, External: port}, 0
}

func (f *firewallSettings) upnpAction(ctx context.Context, run commandFunc, from netip.Addr, action string, args map[string]string) ([]upnpValue, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var config firewallConfig
	network := readFirewallNetwork()
	if statefile.ReadJSON(f.path, &config) != nil || !config.Enabled || !config.UPnP || !network.lanHost(from) {
		return nil, 606
	}
	now := time.Now()
	leases := config.validUPnPLeases(f.leases, network, now)
	wanIP, status := "0.0.0.0", "Disconnected"
	if len(network.wan) != 0 {
		wanIP, status = network.wan[0].ip.String(), "Connected"
	}
	switch action {
	case "GetExternalIPAddress":
		return []upnpValue{{"NewExternalIPAddress", wanIP}}, 0
	case "GetStatusInfo":
		uptime := "0"
		if fields := strings.Fields(statefile.ReadText("/proc/uptime")); len(fields) != 0 && status == "Connected" {
			uptime, _, _ = strings.Cut(fields[0], ".")
		}
		return []upnpValue{{"NewConnectionStatus", status}, {"NewLastConnectionError", "ERROR_NONE"}, {"NewUptime", uptime}}, 0
	case "GetConnectionTypeInfo":
		return []upnpValue{{"NewConnectionType", "IP_Routed"}, {"NewPossibleConnectionTypes", "IP_Routed"}}, 0
	case "GetNATRSIPStatus":
		return []upnpValue{{"NewRSIPAvailable", "0"}, {"NewNATEnabled", "1"}}, 0
	case "GetCommonLinkProperties":
		physical := "Down"
		if status == "Connected" {
			physical = "Up"
		}
		return []upnpValue{{"NewWANAccessType", "Other"}, {"NewLayer1UpstreamMaxBitRate", "0"},
			{"NewLayer1DownstreamMaxBitRate", "0"}, {"NewPhysicalLinkStatus", physical}}, 0
	case "GetTotalBytesSent", "GetTotalBytesReceived", "GetTotalPacketsSent", "GetTotalPacketsReceived":
		fields := map[string]string{"GetTotalBytesSent": "tx_bytes", "GetTotalBytesReceived": "rx_bytes",
			"GetTotalPacketsSent": "tx_packets", "GetTotalPacketsReceived": "rx_packets"}
		var value uint64
		if len(network.wan) != 0 {
			value, _ = strconv.ParseUint(statefile.ReadText("/sys/class/net/"+network.wan[0].name+"/statistics/"+fields[action]), 10, 64)
		}
		return []upnpValue{{"New" + strings.TrimPrefix(action, "Get"), strconv.FormatUint(uint64(uint32(value)), 10)}}, 0
	case "GetGenericPortMappingEntry":
		index, err := strconv.Atoi(args["NewPortMappingIndex"])
		var own []upnpLease
		for _, lease := range leases {
			if lease.IP == from.String() {
				own = append(own, lease)
			}
		}
		if err != nil || index < 0 || index >= len(own) {
			return nil, 713
		}
		lease := own[index]
		return append([]upnpValue{{"NewRemoteHost", ""}, {"NewExternalPort", strconv.Itoa(lease.External)},
			{"NewProtocol", strings.ToUpper(lease.Protocol)}}, lease.details(now)...), 0
	case "GetSpecificPortMappingEntry", "DeletePortMapping", "AddPortMapping":
	default:
		return nil, 401
	}

	port, code := upnpPort(args)
	if code != 0 {
		return nil, code
	}
	index := slices.IndexFunc(leases, func(row upnpLease) bool { return sameUPnPPort(row.firewallPort, port) })
	if action != "AddPortMapping" {
		if index < 0 || leases[index].IP != from.String() {
			return nil, 714
		}
		if action == "GetSpecificPortMappingEntry" {
			return leases[index].details(now), 0
		}
		leases = slices.Delete(leases, index, index+1)
	} else {
		if args["NewInternalClient"] != from.String() {
			return nil, 606
		}
		internal, err := strconv.Atoi(args["NewInternalPort"])
		seconds, durationErr := strconv.ParseUint(args["NewLeaseDuration"], 10, 32)
		if err != nil || internal < 1 || internal > 65535 || durationErr != nil ||
			(args["NewEnabled"] != "1" && !strings.EqualFold(args["NewEnabled"], "true")) {
			return nil, 402
		}
		if slices.Contains(firewallReservedPorts, port.External) ||
			slices.ContainsFunc(config.Ports, func(rule firewallPort) bool { return sameUPnPPort(rule, port) }) ||
			(index >= 0 && (leases[index].IP != from.String() || leases[index].Internal != internal)) {
			return nil, 718
		}
		if index < 0 && len(leases) >= firewallLimit {
			return nil, 728
		}
		port.IP, port.Internal = from.String(), internal
		description := args["NewPortMappingDescription"]
		if len(description) > 128 {
			return nil, 402
		}
		lease := upnpLease{firewallPort: port, Description: description}
		if seconds > 0 {
			lease.Expires = now.Add(time.Duration(seconds) * time.Second)
		}
		if index >= 0 {
			leases[index] = lease
		} else {
			leases = append(leases, lease)
		}
	}
	if err := f.replaceUPnPLeases(ctx, run, config, network, leases); err != nil {
		return nil, 501
	}
	return nil, 0
}

func (lease upnpLease) details(now time.Time) []upnpValue {
	remaining := int64(0)
	if !lease.Expires.IsZero() {
		remaining = max(1, int64(lease.Expires.Sub(now).Seconds()))
	}
	return []upnpValue{{"NewInternalPort", strconv.Itoa(lease.Internal)}, {"NewInternalClient", lease.IP},
		{"NewEnabled", "1"}, {"NewPortMappingDescription", lease.Description}, {"NewLeaseDuration", strconv.FormatInt(remaining, 10)}}
}

type upnpSSDP struct {
	target string
	id     string
}

func upnpSearch(packet string) string {
	reader := bufio.NewReader(strings.NewReader(packet))
	line, err := reader.ReadString('\n')
	if err != nil || !strings.EqualFold(strings.TrimSpace(line), "M-SEARCH * HTTP/1.1") {
		return ""
	}
	var target, man string
	for {
		line, err := reader.ReadString('\n')
		if err != nil || strings.TrimSpace(line) == "" {
			break
		}
		key, value, _ := strings.Cut(line, ":")
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "man":
			man = strings.Trim(strings.TrimSpace(value), `"`)
		case "st":
			target = strings.TrimSpace(value)
		}
	}
	if !strings.EqualFold(man, "ssdp:discover") {
		return ""
	}
	return target
}

func upnpIDs(serial string) [3]string {
	var ids [3]string
	for i := range ids {
		hash := sha256.Sum256([]byte("zte-u30air-igd-" + strconv.Itoa(i) + ":" + serial))
		hash[6], hash[8] = (hash[6]&0x0f)|0x50, (hash[8]&0x3f)|0x80
		ids[i] = fmt.Sprintf("uuid:%x-%x-%x-%x-%x", hash[:4], hash[4:6], hash[6:8], hash[8:10], hash[10:16])
	}
	return ids
}

func upnpDiscover(socket *net.UDPConn, gateway netip.Prefix, address string, ids [3]string) {
	services := []upnpSSDP{{"upnp:rootdevice", ids[0]}, {ids[0], ids[0]}, {igdDevice, ids[0]},
		{ids[1], ids[1]}, {wanDeviceType, ids[1]}, {wanCommonService, ids[1]},
		{ids[2], ids[2]}, {wanConnectionDevice, ids[2]}, {wanIPService, ids[2]}}
	network := firewallNetwork{gateway: gateway}
	buf := make([]byte, 2048)
	for {
		length, from, err := socket.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		if !network.lanHost(from.Addr().Unmap()) {
			continue
		}
		target := upnpSearch(string(buf[:length]))
		for _, service := range services {
			if !strings.EqualFold(target, "ssdp:all") && !strings.EqualFold(target, service.target) {
				continue
			}
			usn := service.id
			if service.target != service.id {
				usn += "::" + service.target
			}
			reply := fmt.Sprintf("HTTP/1.1 200 OK\r\nCACHE-CONTROL: max-age=120\r\nEXT:\r\nLOCATION: http://%s/root.xml\r\n"+
				"SERVER: Linux/5 UPnP/1.0 ZTE-U30Air-Tool/1.0\r\nST: %s\r\nUSN: %s\r\n\r\n", address, service.target, usn)
			_, _ = socket.WriteToUDPAddrPort([]byte(reply), from)
		}
	}
}

func (f *firewallSettings) serveUPnP(ctx context.Context, run commandFunc, serial string) {
	var current netip.Prefix
	var server *http.Server
	var multicast *net.UDPConn
	closeService := func() {
		if multicast != nil {
			_ = multicast.Close()
			multicast = nil
		}
		if server != nil {
			_ = server.Close()
			server = nil
		}
		current = netip.Prefix{}
	}
	defer closeService()
	ids := upnpIDs(serial)
	timer := time.NewTimer(2 * time.Second)
	timer.Stop()
	defer timer.Stop()
	for {
		var config firewallConfig
		readErr := statefile.ReadJSON(f.path, &config)
		up := readErr == nil && config.Enabled && config.UPnP
		prefix := netip.Prefix{}
		if up {
			prefix = readFirewallNetwork().gateway
		}
		errorText := ""
		if current != prefix {
			closeService()
			if prefix.IsValid() {
				addr := net.JoinHostPort(prefix.Addr().String(), strconv.Itoa(upnpHTTPPort))
				iface, err := net.InterfaceByName(zteLAN)
				var listener net.Listener
				if err == nil {
					listener, err = upnpListen(ctx, addr)
				}
				if err == nil {
					multicast, err = upnpListenSSDP(ctx, iface)
				}
				if err != nil {
					if listener != nil {
						_ = listener.Close()
					}
					errorText = "UPnP 监听失败：" + err.Error()
				} else {
					current = prefix
					server = &http.Server{Handler: f.upnpHandler(run, prefix, addr, ids), ReadHeaderTimeout: 2 * time.Second,
						ReadTimeout: 4 * time.Second, WriteTimeout: 22 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 8192}
					go server.Serve(listener)
					go upnpDiscover(multicast, prefix, addr, ids)
				}
			}
		}
		f.mu.Lock()
		f.upnpReady, f.upnpError = current.IsValid(), errorText
		f.mu.Unlock()
		var tick <-chan time.Time
		if up || readErr != nil {
			timer.Reset(2 * time.Second)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-f.upnpWake:
			timer.Stop()
		case <-tick:
		}
	}
}

func upnpXMLEscape(value string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(value))
	return b.String()
}

func upnpReadAction(r *http.Request, service string) (string, map[string]string) {
	scope, action, ok := strings.Cut(strings.Trim(r.Header.Get("SOAPAction"), `"`), "#")
	if !ok || scope != service {
		return "", nil
	}
	var envelope struct {
		XMLName xml.Name
		Body    struct {
			Methods []struct {
				XMLName xml.Name
				Args    []struct {
					XMLName xml.Name
					Value   string `xml:",chardata"`
				} `xml:",any"`
			} `xml:",any"`
		} `xml:"http://schemas.xmlsoap.org/soap/envelope/ Body"`
	}
	if xml.NewDecoder(r.Body).Decode(&envelope) != nil || envelope.XMLName != (xml.Name{Space: soapNamespace, Local: "Envelope"}) ||
		len(envelope.Body.Methods) != 1 || envelope.Body.Methods[0].XMLName != (xml.Name{Space: service, Local: action}) {
		return "", nil
	}
	args := map[string]string{}
	for _, arg := range envelope.Body.Methods[0].Args {
		if _, exists := args[arg.XMLName.Local]; exists {
			return "", nil
		}
		args[arg.XMLName.Local] = strings.TrimSpace(arg.Value)
	}
	return action, args
}

func (f *firewallSettings) upnpHandler(run commandFunc, prefix netip.Prefix, address string, ids [3]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		network := firewallNetwork{gateway: prefix}
		if err != nil || !network.lanHost(peer.Addr().Unmap()) || (r.Host != address && (r.ProtoMajor != 1 || r.ProtoMinor != 0 || r.Host != "")) ||
			r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/root.xml":
			_, _ = fmt.Fprint(w, upnpDeviceXML(ids))
		case r.Method == http.MethodGet && r.URL.Path == "/wan.xml":
			_, _ = fmt.Fprint(w, upnpSCPD(wanIPActions))
		case r.Method == http.MethodGet && r.URL.Path == "/common.xml":
			_, _ = fmt.Fprint(w, upnpSCPD(wanCommonActions))
		case r.Method == http.MethodPost && (r.URL.Path == "/wan" || r.URL.Path == "/common"):
			service, actions := wanIPService, wanIPActions
			if r.URL.Path == "/common" {
				service, actions = wanCommonService, wanCommonActions
			}
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			action, args := upnpReadAction(r, service)
			code := 401
			var result []upnpValue
			if signature, ok := actions[action]; ok {
				code = 0
				for _, arg := range signature.inputs {
					if _, exists := args[strings.Fields(arg)[0]]; !exists {
						code = 402
						break
					}
				}
				if code == 0 {
					result, code = f.upnpAction(r.Context(), run, peer.Addr().Unmap(), action, args)
				}
			}
			writeUPnPReply(w, service, action, result, code)
		default:
			http.NotFound(w, r)
		}
	})
}

func writeUPnPReply(w http.ResponseWriter, service, action string, values []upnpValue, code int) {
	var reply strings.Builder
	fmt.Fprintf(&reply, `<?xml version="1.0"?><s:Envelope xmlns:s="%s" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`, soapNamespace)
	if code != 0 {
		w.WriteHeader(http.StatusInternalServerError)
		description := map[int]string{401: "Invalid Action", 402: "Invalid Args", 501: "Action Failed", 606: "Action not authorized",
			713: "SpecifiedArrayIndexInvalid", 714: "NoSuchEntryInArray", 718: "ConflictInMappingEntry",
			726: "RemoteHostOnlySupportsWildcard", 728: "NoPortMapsAvailable"}[code]
		fmt.Fprintf(&reply, `<s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault>`, code, description)
	} else {
		fmt.Fprintf(&reply, `<u:%sResponse xmlns:u="%s">`, action, service)
		for _, value := range values {
			fmt.Fprintf(&reply, "<%s>%s</%s>", value.name, upnpXMLEscape(value.value), value.name)
		}
		fmt.Fprintf(&reply, "</u:%sResponse>", action)
	}
	reply.WriteString("</s:Body></s:Envelope>")
	_, _ = fmt.Fprint(w, reply.String())
}

type upnpSignature struct{ inputs, outputs []string }

var upnpPortKeys = []string{"NewRemoteHost string", "NewExternalPort ui2", "NewProtocol string"}
var upnpPortValues = []string{"NewInternalPort ui2", "NewInternalClient string", "NewEnabled boolean",
	"NewPortMappingDescription string", "NewLeaseDuration ui4"}

var wanIPActions = map[string]upnpSignature{
	"GetExternalIPAddress":        {outputs: []string{"NewExternalIPAddress string"}},
	"GetStatusInfo":               {outputs: []string{"NewConnectionStatus string", "NewLastConnectionError string", "NewUptime ui4"}},
	"GetConnectionTypeInfo":       {outputs: []string{"NewConnectionType string", "NewPossibleConnectionTypes string"}},
	"GetNATRSIPStatus":            {outputs: []string{"NewRSIPAvailable boolean", "NewNATEnabled boolean"}},
	"AddPortMapping":              {inputs: slices.Concat(upnpPortKeys, upnpPortValues)},
	"DeletePortMapping":           {inputs: upnpPortKeys},
	"GetSpecificPortMappingEntry": {inputs: upnpPortKeys, outputs: upnpPortValues},
	"GetGenericPortMappingEntry":  {inputs: []string{"NewPortMappingIndex ui2"}, outputs: slices.Concat(upnpPortKeys, upnpPortValues)},
}

var wanCommonActions = map[string]upnpSignature{
	"GetCommonLinkProperties": {outputs: []string{"NewWANAccessType string", "NewLayer1UpstreamMaxBitRate ui4",
		"NewLayer1DownstreamMaxBitRate ui4", "NewPhysicalLinkStatus string"}},
	"GetTotalBytesSent":       {outputs: []string{"NewTotalBytesSent ui4"}},
	"GetTotalBytesReceived":   {outputs: []string{"NewTotalBytesReceived ui4"}},
	"GetTotalPacketsSent":     {outputs: []string{"NewTotalPacketsSent ui4"}},
	"GetTotalPacketsReceived": {outputs: []string{"NewTotalPacketsReceived ui4"}},
}

func upnpSCPD(actions map[string]upnpSignature) string {
	var xml strings.Builder
	xml.WriteString(`<?xml version="1.0"?><scpd xmlns="urn:schemas-upnp-org:service-1-0"><specVersion><major>1</major><minor>0</minor></specVersion><actionList>`)
	states := map[string]string{}
	names := make([]string, 0, len(actions))
	for name := range actions {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		signature := actions[name]
		fmt.Fprintf(&xml, "<action><name>%s</name><argumentList>", name)
		for _, direction := range []string{"in", "out"} {
			args := signature.inputs
			if direction == "out" {
				args = signature.outputs
			}
			for _, argument := range args {
				name, kind, _ := strings.Cut(argument, " ")
				state := strings.TrimPrefix(name, "New")
				switch state {
				case "Enabled", "LeaseDuration":
					state = "PortMapping" + state
				case "PortMappingIndex":
					state = "PortMappingNumberOfEntries"
				}
				states[state] = kind
				fmt.Fprintf(&xml, "<argument><name>%s</name><direction>%s</direction><relatedStateVariable>%s</relatedStateVariable></argument>", name, direction, state)
			}
		}
		xml.WriteString("</argumentList></action>")
	}
	xml.WriteString("</actionList><serviceStateTable>")
	names = names[:0]
	for name := range states {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(&xml, `<stateVariable sendEvents="no"><name>%s</name><dataType>%s</dataType></stateVariable>`, name, states[name])
	}
	xml.WriteString("</serviceStateTable></scpd>")
	return xml.String()
}

func upnpDeviceXML(ids [3]string) string {
	device := func(kind, id string) string {
		return fmt.Sprintf("<device><deviceType>%s</deviceType><friendlyName>ZTE U30 Air</friendlyName>"+
			"<manufacturer>ZTE</manufacturer><modelName>U30 Air</modelName><UDN>%s</UDN>", kind, id)
	}
	service := func(kind, id, path string) string {
		return fmt.Sprintf("<serviceList><service><serviceType>%s</serviceType><serviceId>urn:upnp-org:serviceId:%s</serviceId>"+
			"<SCPDURL>/%s.xml</SCPDURL><controlURL>/%s</controlURL><eventSubURL>/%s-events</eventSubURL></service></serviceList>", kind, id, path, path, path)
	}
	return `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><specVersion><major>1</major><minor>0</minor></specVersion>` +
		device(igdDevice, ids[0]) + "<deviceList>" + device(wanDeviceType, ids[1]) +
		service(wanCommonService, "WANCommonIFC1", "common") + "<deviceList>" +
		device(wanConnectionDevice, ids[2]) + service(wanIPService, "WANIPConn1", "wan") +
		"</device></deviceList></device></deviceList></device></root>"
}
