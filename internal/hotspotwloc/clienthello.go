package hotspotwloc

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// looksLikeTLSRecord peeks the first TLS record header (type 0x16, version 3.x).
func looksLikeTLSRecord(br *bufio.Reader) bool {
	h, err := br.Peek(5)
	if err != nil || len(h) < 5 {
		return false
	}
	if h[0] != 0x16 {
		return false
	}
	return h[1] == 0x03 && h[2] <= 0x04
}

func looksLikeHTTPWire(br *bufio.Reader) bool {
	h, err := br.Peek(8)
	if err != nil || len(h) < 4 {
		return false
	}
	switch h[0] {
	case 'C', 'G', 'P', 'H', 'O', 'D', 'T':
		return true
	default:
		return false
	}
}

// readClientHello reads the first TLS handshake message (ClientHello) from r
// and returns the exact raw bytes that were consumed plus the SNI hostname.
// The raw bytes can be replayed to a TLS server or forwarded to the origin.
func readClientHello(r io.Reader) (raw []byte, sni string, err error) {
	var hs []byte
	want := -1
	for {
		hdr := make([]byte, 5)
		if _, err := io.ReadFull(r, hdr); err != nil {
			return nil, "", err
		}
		if hdr[0] != 0x16 {
			return nil, "", fmt.Errorf("unexpected TLS record type %d", hdr[0])
		}
		n := int(binary.BigEndian.Uint16(hdr[3:5]))
		if n <= 0 || n > 1<<15 {
			return nil, "", fmt.Errorf("invalid TLS record length %d", n)
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, "", err
		}
		raw = append(raw, hdr...)
		raw = append(raw, payload...)
		hs = append(hs, payload...)
		if want < 0 && len(hs) >= 4 {
			if hs[0] != 0x01 {
				return nil, "", fmt.Errorf("not a ClientHello (handshake type %d)", hs[0])
			}
			want = 4 + (int(hs[1])<<16 | int(hs[2])<<8 | int(hs[3]))
			if want > 1<<16 {
				return nil, "", errors.New("ClientHello too large")
			}
		}
		if want >= 0 && len(hs) >= want {
			return raw, parseSNI(hs[4:want]), nil
		}
		if len(raw) > 1<<16 {
			return nil, "", errors.New("ClientHello too large")
		}
	}
}

// parseSNI extracts the host_name entry (type 0) from the server_name
// extension of a ClientHello body (without the 4-byte handshake header).
func parseSNI(body []byte) string {
	// legacy_version (2) + random (32)
	if len(body) < 2+32+1 {
		return ""
	}
	pos := 2 + 32
	sidLen := int(body[pos])
	pos++
	if sidLen < 0 || pos+sidLen > len(body) {
		return ""
	}
	pos += sidLen
	if pos+2 > len(body) {
		return ""
	}
	csLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2
	if pos+csLen > len(body) {
		return ""
	}
	pos += csLen
	if pos >= len(body) {
		return ""
	}
	compLen := int(body[pos])
	pos++
	if pos+compLen > len(body) {
		return ""
	}
	pos += compLen
	if pos+2 > len(body) {
		return ""
	}
	extLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2
	end := pos + extLen
	if end > len(body) {
		end = len(body)
	}
	for pos+4 <= end {
		extType := binary.BigEndian.Uint16(body[pos : pos+2])
		l := int(binary.BigEndian.Uint16(body[pos+2 : pos+4]))
		pos += 4
		if l < 0 || pos+l > end {
			return ""
		}
		data := body[pos : pos+l]
		pos += l
		if extType != 0 { // server_name
			continue
		}
		if len(data) < 2 {
			return ""
		}
		listLen := int(binary.BigEndian.Uint16(data[0:2]))
		if 2+listLen > len(data) {
			listLen = len(data) - 2
		}
		p := 2
		for p+3 <= 2+listLen {
			nameType := data[p]
			nameLen := int(binary.BigEndian.Uint16(data[p+1 : p+3]))
			p += 3
			if p+nameLen > 2+listLen {
				return ""
			}
			if nameType == 0 {
				return string(data[p : p+nameLen])
			}
			p += nameLen
		}
	}
	return ""
}
