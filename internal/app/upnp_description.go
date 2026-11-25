package app

import (
	"fmt"
	"slices"
	"strings"
)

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
