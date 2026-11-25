package app

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	qrcode "github.com/skip2/go-qrcode"
)

var wifiQREscape = strings.NewReplacer("\\", "\\\\", ";", "\\;", ",", "\\,", "\"", "\\\"", ":", "\\:")

func hotspotQRContent(config string) (string, string, error) {
	fields := map[string]string{}
	for line := range strings.SplitSeq(config, "\n") {
		key, val, ok := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		if ok && !strings.HasPrefix(key, "#") {
			fields[key] = val
		}
	}
	if fields["interface"] != hotspotAP {
		return "", "", fmt.Errorf("未能读取当前热点配置")
	}
	ssid := fields["ssid"]
	if encoded := fields["ssid2"]; encoded != "" {
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return "", "", fmt.Errorf("热点名称格式无法识别")
		}
		ssid = string(decoded)
	}
	if len(ssid) == 0 || len(ssid) > 32 || !utf8.ValidString(ssid) {
		return "", "", fmt.Errorf("热点名称无法生成二维码")
	}

	security, passphrase := "nopass", ""
	modes := strings.Fields(fields["wpa_key_mgmt"])
	switch {
	case slices.Contains(modes, "WPA-PSK"), slices.Contains(modes, "WPA-PSK-SHA256"):
		security, passphrase = "WPA", fields["wpa_passphrase"]
		if passphrase == "" {
			passphrase = fields["wpa_psk"]
		}
	case slices.Contains(modes, "SAE"):
		security, passphrase = "SAE", fields["sae_password"]
		if passphrase == "" {
			passphrase = fields["wpa_passphrase"]
		}
	case len(modes) != 0 || fields["wpa"] != "" && fields["wpa"] != "0" || fields["wep_key0"] != "":
		return "", "", fmt.Errorf("当前热点加密类型无法生成扫码配置")
	}
	content := "WIFI:T:" + security + ";S:" + wifiQREscape.Replace(ssid) + ";"
	if security != "nopass" {
		if passphrase == "" || len(passphrase) > 64 || !utf8.ValidString(passphrase) {
			return "", "", fmt.Errorf("未能读取用于扫码的热点密码")
		}
		content += "P:" + wifiQREscape.Replace(passphrase) + ";"
	}
	if value := fields["ignore_broadcast_ssid"]; value == "1" || value == "2" {
		content += "H:true;"
	}
	return ssid, content + ";", nil
}

func wifiJoinQR(ctx context.Context) (object, error) {
	if hotspotLiveStatus(ctx)["state"] == "DISABLED" {
		return nil, fmt.Errorf("开启设备热点后可生成二维码")
	}
	data, err := os.ReadFile("/data/vendor/wifi/hostapd/hostapd_" + hotspotAP + ".conf")
	if err != nil {
		return nil, fmt.Errorf("未能读取当前热点配置")
	}
	ssid, payload, err := hotspotQRContent(string(data))
	if err != nil {
		return nil, err
	}
	return renderWiFiQR(ssid, payload)
}

func encodeWiFiQR(ssid, security, password string, hidden bool) (object, error) {
	if ssid == "" || len(ssid) > 32 || !utf8.ValidString(ssid) {
		return nil, fmt.Errorf("热点名称无法生成二维码")
	}
	payload := "WIFI:T:" + security + ";S:" + wifiQREscape.Replace(ssid) + ";"
	if security != "nopass" {
		if password == "" || len(password) > 64 || !utf8.ValidString(password) {
			return nil, fmt.Errorf("未能读取用于扫码的热点密码")
		}
		payload += "P:" + wifiQREscape.Replace(password) + ";"
	}
	if hidden {
		payload += "H:true;"
	}
	return renderWiFiQR(ssid, payload+";")
}

func renderWiFiQR(ssid, payload string) (object, error) {
	png, err := qrcode.Encode(payload, qrcode.Medium, -5)
	if err != nil {
		return nil, fmt.Errorf("无法生成热点二维码")
	}
	return object{"ssid": ssid, "image": base64.StdEncoding.EncodeToString(png)}, nil
}
