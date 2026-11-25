package app

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"local/zte-u30air-tool/internal/jsonvalue"
)

const (
	speedDownloadBytes = 2 << 20
	speedSampleLimit   = 16 << 20
	speedUploadLimit   = 512 << 10
)

func speedDownload(w http.ResponseWriter, input object) {
	size := speedDownloadBytes
	if raw, ok := input["bytes"]; ok {
		var err error
		size, err = strconv.Atoi(jsonvalue.Text(raw))
		if err != nil || size <= 0 || size > speedSampleLimit {
			writeError(w, http.StatusBadRequest, "测速数据大小无效")
			return
		}
	}
	// Reuse a small block to keep random generation and memory off the timed path.
	buf := make([]byte, min(size, 64<<10))
	if _, err := rand.Read(buf); err != nil {
		writeError(w, http.StatusInternalServerError, "无法生成测速样本")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("Content-Length", strconv.Itoa(size))
	for size > 0 {
		n, err := w.Write(buf[:min(size, len(buf))])
		if err != nil || n == 0 {
			return
		}
		size -= n
	}
}

func (u *webUI) speedUploadStream(w http.ResponseWriter, r *http.Request) {
	if _, ok := u.authorize(w, r, sessionMarker); !ok {
		return
	}
	if r.ContentLength > speedSampleLimit || r.ContentLength == 0 {
		writeError(w, http.StatusBadRequest, "测速数据大小无效")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, speedSampleLimit)
	start := time.Now()
	size, err := io.Copy(io.Discard, r.Body)
	elapsed := time.Since(start)
	if err != nil || size == 0 || (r.ContentLength >= 0 && size != r.ContentLength) {
		writeError(w, http.StatusBadRequest, "未收到完整的测速样本")
		return
	}
	writeJSON(w, http.StatusOK, object{"bytes": size, "durationMs": float64(elapsed) / float64(time.Millisecond)})
}

func speedUpload(input object) (object, error) {
	payload := jsonvalue.Text(input["payload"])
	if payload == "" || len(payload) > base64.StdEncoding.EncodedLen(speedUploadLimit) {
		return nil, fmt.Errorf("测速数据大小无效")
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) > speedUploadLimit {
		return nil, fmt.Errorf("测速数据格式无效")
	}
	return object{"bytes": len(data)}, nil
}
