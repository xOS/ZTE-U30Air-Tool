package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const zteMapHTTPUserAgent = "ZTE-U30Air-Tool/2.15.9 (U30 console map; +https://github.com/xOS/ZTE-U30Air-Tool)"

func serveZTEGlobalMapTile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/pkg/zte-map/tiles/global/")
	rest = strings.TrimSuffix(rest, ".png")
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	z, err1 := strconv.Atoi(parts[0])
	x, err2 := strconv.Atoi(parts[1])
	y, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || z < 0 || z > 19 {
		http.NotFound(w, r)
		return
	}
	n := 1 << z
	if x < 0 || y < 0 || x >= n || y >= n {
		http.NotFound(w, r)
		return
	}
	body, contentType, err := fetchGlobalMapTile(z, x, y)
	if err != nil {
		http.Error(w, "tile upstream unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.Header().Set("Content-Type", contentType)
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(body)
}

func fetchGlobalMapTile(z, x, y int) (body []byte, contentType string, err error) {
	hosts := []byte{'a', 'b', 'c', 'd'}
	upstreams := []string{
		fmt.Sprintf("https://%c.basemaps.cartocdn.com/rastertiles/voyager/%d/%d/%d.png", hosts[x%4], z, x, y),
		fmt.Sprintf("https://server.arcgisonline.com/ArcGIS/rest/services/World_Street_Map/MapServer/tile/%d/%d/%d", z, y, x),
		fmt.Sprintf("https://maps.wikimedia.org/osm-intl/%d/%d/%d.png", z, x, y),
	}
	for _, raw := range upstreams {
		b, ct, fetchErr := fetchURLBytes(raw)
		if fetchErr == nil && len(b) > 0 {
			return b, ct, nil
		}
	}
	return nil, "", fmt.Errorf("all tile upstreams failed")
}

func fetchURLBytes(raw string) ([]byte, string, error) {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", zteMapHTTPUserAgent)
	req.Header.Set("Accept", "image/png,image/*,*/*;q=0.8")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 3<<20))
	if err != nil {
		return nil, "", err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/png"
	}
	return body, ct, nil
}

func geocodePlace(query string) ([]map[string]any, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("请输入搜索地点")
	}
	if hit, ok := geocodeCoordsLiteral(query); ok {
		return []map[string]any{hit}, nil
	}
	if list, err := geocodePhoton(query); err == nil && len(list) > 0 {
		return list, nil
	}
	if list, err := geocodeNominatim(query); err == nil && len(list) > 0 {
		return list, nil
	}
	return nil, fmt.Errorf("未找到地点，请检查设备网络、换关键词，或直接输入经纬度")
}

func geocodeCoordsLiteral(query string) (map[string]any, bool) {
	repl := strings.NewReplacer("，", ",", "；", ",", ";", ",", " ", " ", "\t", " ")
	norm := repl.Replace(query)
	norm = strings.Join(strings.Fields(norm), " ")
	var a, b float64
	if n, _ := fmt.Sscanf(norm, "%f,%f", &a, &b); n == 2 {
		if mathIsLatLon(a, b) {
			return map[string]any{
				"lat":          fmt.Sprintf("%f", a),
				"lon":          fmt.Sprintf("%f", b),
				"display_name": fmt.Sprintf("坐标 %.6f, %.6f", a, b),
			}, true
		}
	}
	if n, _ := fmt.Sscanf(norm, "%f %f", &a, &b); n == 2 {
		if mathIsLatLon(a, b) {
			return map[string]any{
				"lat":          fmt.Sprintf("%f", a),
				"lon":          fmt.Sprintf("%f", b),
				"display_name": fmt.Sprintf("坐标 %.6f, %.6f", a, b),
			}, true
		}
	}
	return nil, false
}

func mathIsLatLon(lat, lon float64) bool {
	return lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

func geocodePhoton(query string) ([]map[string]any, error) {
	endpoint := "https://photon.komoot.io/api/?limit=5&q=" + url.QueryEscape(query)
	raw, err := fetchURLBytesWithAccept(endpoint, "application/json")
	if err != nil {
		return nil, err
	}
	var payload struct {
		Features []struct {
			Properties map[string]any `json:"properties"`
			Geometry   struct {
				Coordinates []float64 `json:"coordinates"`
			} `json:"geometry"`
		} `json:"features"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(payload.Features))
	for _, f := range payload.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}
		lon, lat := f.Geometry.Coordinates[0], f.Geometry.Coordinates[1]
		if !mathIsLatLon(lat, lon) {
			continue
		}
		name := geocodePropText(f.Properties, "name")
		parts := []string{name}
		for _, key := range []string{"city", "state", "country"} {
			if t := geocodePropText(f.Properties, key); t != "" && t != name {
				parts = append(parts, t)
			}
		}
		display := strings.Join(parts, ", ")
		if display == "" {
			display = fmt.Sprintf("%.6f, %.6f", lat, lon)
		}
		out = append(out, map[string]any{
			"lat":          fmt.Sprintf("%f", lat),
			"lon":          fmt.Sprintf("%f", lon),
			"display_name": display,
		})
	}
	return out, nil
}

func geocodePropText(props map[string]any, key string) string {
	if props == nil {
		return ""
	}
	v, ok := props[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func geocodeNominatim(query string) ([]map[string]any, error) {
	endpoint := "https://nominatim.openstreetmap.org/search?format=json&limit=5&q=" + url.QueryEscape(query)
	raw, err := fetchURLBytesWithAccept(endpoint, "application/json")
	if err != nil {
		return nil, err
	}
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("无法解析搜索结果")
	}
	return list, nil
}

func fetchURLBytesWithAccept(raw, accept string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", zteMapHTTPUserAgent)
	req.Header.Set("Accept", accept)
	client := &http.Client{Timeout: 20 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}
