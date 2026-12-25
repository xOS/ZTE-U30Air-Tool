package hotspotwloc

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand"
	"regexp"
	"strings"
)

// target is the location written into Apple /clls/wloc protobuf payloads.
type target struct {
	Latitude     float64
	Longitude    float64
	Accuracy     int
	RandomRadius float64
}

type patchStats struct {
	WiFi      int
	Cell      int
	Locations int
	Skipped   int
}

func (s patchStats) total() int { return s.WiFi + s.Cell + s.Locations }

func (s patchStats) String() string {
	return fmt.Sprintf("locations=%d wifi=%d cell=%d skipped=%d", s.Locations, s.WiFi, s.Cell, s.Skipped)
}

const (
	earthRadiusMeters = 6378137.0
	wlocFieldWiFi  = 2
	wlocFieldCellA = 22
	wlocFieldCellB = 24
)

// jitterTarget applies the same random offset around the target point as
// wloc.js: uniform over the disk of radius RandomRadius.
func jitterTarget(t target) (target, float64) {
	if !(t.RandomRadius > 0) {
		return t, 0
	}
	dist := math.Sqrt(rand.Float64()) * t.RandomRadius
	bearing := 2 * math.Pi * rand.Float64()
	d := dist / earthRadiusMeters
	lat1 := t.Latitude * math.Pi / 180
	lon1 := t.Longitude * math.Pi / 180
	lat2 := math.Asin(math.Sin(lat1)*math.Cos(d) + math.Cos(lat1)*math.Sin(d)*math.Cos(bearing))
	lon2 := lon1 + math.Atan2(math.Sin(bearing)*math.Sin(d)*math.Cos(lat1), math.Cos(d)-math.Sin(lat1)*math.Sin(lat2))
	lon2 = math.Mod(lon2+3*math.Pi, 2*math.Pi) - math.Pi
	t.Latitude = round8(180 * lat2 / math.Pi)
	t.Longitude = round8(180 * lon2 / math.Pi)
	return t, dist
}

func round8(v float64) float64 { return math.Round(v*1e8) / 1e8 }

func isGzip(b []byte) bool { return len(b) >= 2 && b[0] == 0x1f && b[1] == 0x8b }

// patchWlocResponse is the Go port of wloc.js's response rewriter.
//
// It accepts the raw HTTP response body (optionally gzip compressed) and
// returns the patched body. wasGzip reports whether the input was gzip and
// was decompressed; in that case the caller must drop Content-Encoding.
func patchWlocResponse(body []byte, t target) (out []byte, stats patchStats, wasGzip bool, err error) {
	wasGzip = isGzip(body)
	if wasGzip {
		zr, gzErr := gzip.NewReader(bytes.NewReader(body))
		if gzErr != nil {
			return nil, stats, false, fmt.Errorf("gzip: %w", gzErr)
		}
		dec, readErr := io.ReadAll(zr)
		closeErr := zr.Close()
		if readErr != nil {
			return nil, stats, false, fmt.Errorf("gzip: %w", readErr)
		}
		if closeErr != nil {
			return nil, stats, false, fmt.Errorf("gzip: %w", closeErr)
		}
		body = dec
	}
	out, stats, err = patchWlocBody(body, t)
	if err != nil {
		return nil, stats, false, err
	}
	return out, stats, wasGzip, nil
}

func patchWlocBody(body []byte, t target) ([]byte, patchStats, error) {
	var stats patchStats
	if len(body) < 10 {
		return nil, stats, fmt.Errorf("body too short: %d", len(body))
	}

	// Try the frame offsets wloc.js prefers first, then the remaining offsets
	// up to 96.
	offsets := []int{0, 2, 4, 6, 8, 10, 12, 14, 16}
	seen := make(map[int]bool, 104)
	for _, off := range offsets {
		seen[off] = true
	}
	maxOff := len(body) - 10
	if maxOff > 96 {
		maxOff = 96
	}
	for i := 0; i <= maxOff; i++ {
		if !seen[i] {
			seen[i] = true
			offsets = append(offsets, i)
		}
	}

	var attempts []string
	for _, off := range offsets {
		saved := stats
		out, err := patchFrame(body, off, t, &stats)
		if err == nil {
			return out, stats, nil
		}
		stats = saved
		if len(attempts) < 6 {
			attempts = append(attempts, fmt.Sprintf("@%d:%v", off, err))
		}
	}

	// Raw fallback: scan any offset up to 256 for a directly patchable
	// protobuf payload.
	saved := stats
	limit := len(body)
	if limit > 256 {
		limit = 256
	}
	for i := 0; i <= limit; i++ {
		before := stats
		patched, err := patchPayload(body[i:], t, &stats)
		delta := stats.total() - before.total()
		if err == nil && delta > 0 && !bytes.Equal(patched, body[i:]) {
			out := make([]byte, 0, i+len(patched))
			out = append(out, body[:i]...)
			out = append(out, patched...)
			return out, stats, nil
		}
		stats = before
		if err != nil && len(attempts) < 6 {
			attempts = append(attempts, fmt.Sprintf("raw@%d:%v", i, err))
		}
	}
	stats = saved
	return nil, stats, fmt.Errorf("no patchable wloc payload found; %s", strings.Join(attempts, " | "))
}

func patchFrame(body []byte, off int, t target, stats *patchStats) ([]byte, error) {
	if len(body) < off+10 {
		return nil, fmt.Errorf("body too short: %d, base=%d", len(body), off)
	}
	n := int(body[off+8])<<8 | int(body[off+9])
	if n <= 0 {
		return nil, fmt.Errorf("invalid empty frame length at %d", off)
	}
	if off+10+n > len(body) {
		return nil, fmt.Errorf("invalid frame length %d at %d for %d", n, off, len(body))
	}
	prefix := body[:off+8]
	payload := body[off+10 : off+10+n]
	suffix := body[off+10+n:]

	before := *stats
	patched, err := patchPayload(payload, t, stats)
	if err != nil {
		*stats = before
		return nil, err
	}
	if len(patched) > 65535 {
		*stats = before
		return nil, fmt.Errorf("patched payload too large: %d", len(patched))
	}
	if stats.total()-before.total() <= 0 || bytes.Equal(patched, payload) {
		*stats = before
		return nil, fmt.Errorf("frame parsed but no patchable wloc payload at %d", off)
	}
	out := make([]byte, 0, len(prefix)+2+len(patched)+len(suffix))
	out = append(out, prefix...)
	out = append(out, byte(len(patched)>>8), byte(len(patched)))
	out = append(out, patched...)
	out = append(out, suffix...)
	return out, nil
}

// patchPayload corresponds to je() in wloc.js. The top-level payload carries
// Wi-Fi records in field 2 and cell records in fields 22/24.
func patchPayload(payload []byte, t target, stats *patchStats) ([]byte, error) {
	fields, err := parseProtobuf(payload)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(payload))
	for _, f := range fields {
		switch {
		case f.wireType == 2 && f.fieldNo == wlocFieldWiFi:
			sub, err := patchWiFi(f.value, t, stats)
			if err != nil {
				return nil, err
			}
			out = appendBytesField(out, f.fieldNo, f.wireType, sub)
		case f.wireType == 2 && (f.fieldNo == wlocFieldCellA || f.fieldNo == wlocFieldCellB):
			sub, err := patchCell(f.value, t, stats)
			if err != nil {
				return nil, err
			}
			out = appendBytesField(out, f.fieldNo, f.wireType, sub)
		default:
			out = append(out, f.raw...)
		}
	}
	return out, nil
}

var wifiMACPattern = regexp.MustCompile(`^[0-9a-fA-F]{1,2}(:[0-9a-fA-F]{1,2}){5}$`)

// patchWiFi corresponds to Me() in wloc.js: locate the MAC address in field 1
// to recognise a Wi-Fi record, then patch each location in field 2.
func patchWiFi(entry []byte, t target, stats *patchStats) ([]byte, error) {
	fields, err := parseProtobuf(entry)
	if err != nil {
		return nil, err
	}
	isWiFi := false
	for _, f := range fields {
		// wloc.js lets the last field 1 entry decide, so mirror that here.
		if f.fieldNo == 1 && f.wireType == 2 {
			isWiFi = wifiMACPattern.Match(f.value)
		}
	}
	if !isWiFi {
		return entry, nil
	}
	changed := false
	out := make([]byte, 0, len(entry))
	for _, f := range fields {
		if f.fieldNo == 2 && f.wireType == 2 {
			patched, err := patchLocation(f.value, t, stats)
			if err != nil {
				stats.Skipped++
				out = append(out, f.raw...)
				continue
			}
			if !bytes.Equal(patched, f.value) {
				changed = true
			}
			out = appendBytesField(out, f.fieldNo, f.wireType, patched)
			continue
		}
		out = append(out, f.raw...)
	}
	if changed {
		stats.WiFi++
	}
	return out, nil
}

// patchCell corresponds to Oe() in wloc.js: cell records carry locations in
// field 5.
func patchCell(entry []byte, t target, stats *patchStats) ([]byte, error) {
	fields, err := parseProtobuf(entry)
	if err != nil {
		return nil, err
	}
	changed := false
	out := make([]byte, 0, len(entry))
	for _, f := range fields {
		if f.fieldNo == 5 && f.wireType == 2 {
			patched, err := patchLocation(f.value, t, stats)
			if err != nil {
				stats.Skipped++
				out = append(out, f.raw...)
				continue
			}
			if !bytes.Equal(patched, f.value) {
				changed = true
			}
			out = appendBytesField(out, f.fieldNo, f.wireType, patched)
			continue
		}
		out = append(out, f.raw...)
	}
	if changed {
		stats.Cell++
	}
	return out, nil
}

// patchLocation corresponds to Ne() in wloc.js: field 1 = latitude, field 2 =
// longitude (both fixed-point int64 scaled by 1e8), field 3 = accuracy.
func patchLocation(loc []byte, t target, stats *patchStats) ([]byte, error) {
	fields, err := parseProtobuf(loc)
	if err != nil {
		return nil, err
	}
	hasLat, hasLon := false, false
	for _, f := range fields {
		if f.fieldNo == 1 && f.wireType == 0 {
			hasLat = true
		}
		if f.fieldNo == 2 && f.wireType == 0 {
			hasLon = true
		}
	}
	if !hasLat || !hasLon {
		return loc, nil
	}

	lat := int64(math.Floor(1e8*t.Latitude + 0.5))
	lon := int64(math.Floor(1e8*t.Longitude + 0.5))
	acc := int64(t.Accuracy)
	if acc < 0 {
		acc = 0
	}

	out := make([]byte, 0, len(loc))
	for _, f := range fields {
		switch {
		case f.fieldNo == 1 && f.wireType == 0:
			out = appendVarintField(out, 1, uint64(lat))
		case f.fieldNo == 2 && f.wireType == 0:
			out = appendVarintField(out, 2, uint64(lon))
		case f.fieldNo == 3 && f.wireType == 0:
			out = appendVarintField(out, 3, uint64(acc))
		default:
			out = append(out, f.raw...)
		}
	}
	stats.Locations++
	return out, nil
}

type protoField struct {
	fieldNo  int
	wireType int
	value    []byte // set for length-delimited (wire type 2) fields
	num      uint64 // set for varint (wire type 0) fields
	raw      []byte
}

func parseProtobuf(b []byte) ([]protoField, error) {
	var fields []protoField
	pos := 0
	for pos < len(b) {
		start := pos
		key, n := binary.Uvarint(b[pos:])
		if n <= 0 {
			return nil, fmt.Errorf("invalid protobuf key at %d", pos)
		}
		pos += n
		fieldNo := int(key >> 3)
		wireType := int(key & 7)
		if fieldNo == 0 {
			return nil, fmt.Errorf("invalid protobuf field 0 at %d", start)
		}
		f := protoField{fieldNo: fieldNo, wireType: wireType}
		switch wireType {
		case 0:
			v, n := binary.Uvarint(b[pos:])
			if n <= 0 {
				return nil, fmt.Errorf("truncated varint at %d", pos)
			}
			f.num = v
			pos += n
		case 1:
			if pos+8 > len(b) {
				return nil, fmt.Errorf("truncated fixed64 at %d", pos)
			}
			f.value = b[pos : pos+8]
			pos += 8
		case 2:
			l, n := binary.Uvarint(b[pos:])
			if n <= 0 {
				return nil, fmt.Errorf("invalid length at %d", pos)
			}
			pos += n
			if l > uint64(len(b)-pos) {
				return nil, fmt.Errorf("truncated length-delimited field at %d", pos)
			}
			f.value = b[pos : pos+int(l)]
			pos += int(l)
		case 5:
			if pos+4 > len(b) {
				return nil, fmt.Errorf("truncated fixed32 at %d", pos)
			}
			f.value = b[pos : pos+4]
			pos += 4
		default:
			return nil, fmt.Errorf("unsupported wire type %d", wireType)
		}
		f.raw = b[start:pos]
		fields = append(fields, f)
	}
	return fields, nil
}

func appendVarintField(dst []byte, fieldNo int, v uint64) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNo)<<3)
	return binary.AppendUvarint(dst, v)
}

func appendBytesField(dst []byte, fieldNo, wireType int, value []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(fieldNo)<<3|uint64(wireType))
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}
