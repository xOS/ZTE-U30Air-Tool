package hotspotwloc

import (
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// targetState mirrors the persisted wloc_settings object. Nil pointers mean
// "no target saved" (passthrough mode, matching wloc.js).
// utcPlus8 is used for the updatedAt timestamp so it matches the +08:00
// suffix produced by wloc-settings.js regardless of the host timezone.
var utcPlus8 = time.FixedZone("UTC+8", 8*60*60)

type targetState struct {
	Longitude    *float64 `json:"longitude"`
	Latitude     *float64 `json:"latitude"`
	Accuracy     int      `json:"accuracy"`
	RandomRadius float64  `json:"randomRadius"`
	UpdatedAt    string   `json:"updatedAt,omitempty"`
}

type stateStore struct {
	mu    sync.RWMutex
	path  string
	state targetState
	logf  func(format string, args ...any)
}

func newStateStore(path string, logf func(string, ...any)) *stateStore {
	s := &stateStore{path: path, logf: logf}
	if s.logf == nil {
		s.logf = log.Printf
	}
	s.load()
	return s
}

func (s *stateStore) load() {
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.logf("[WLOC] 读取状态文件 %s 失败: %v", s.path, err)
		}
		return
	}
	var st targetState
	if err := json.Unmarshal(data, &st); err != nil {
		s.logf("[WLOC] 解析状态文件 %s 失败: %v", s.path, err)
		return
	}
	if st.Latitude == nil || st.Longitude == nil ||
		math.IsNaN(*st.Latitude) || math.IsNaN(*st.Longitude) ||
		*st.Latitude < -90 || *st.Latitude > 90 || *st.Longitude < -180 || *st.Longitude > 180 {
		return
	}
	if st.Accuracy <= 0 {
		st.Accuracy = 25
	}
	if st.RandomRadius < 0 || math.IsNaN(st.RandomRadius) || math.IsInf(st.RandomRadius, 0) {
		st.RandomRadius = 0
	}
	s.state = st
	s.logf("[WLOC] 已加载坐标: lon=%.6f lat=%.6f acc=%d radius=%.1f", *st.Longitude, *st.Latitude, st.Accuracy, st.RandomRadius)
}

// Target returns the stored target, or ok=false in passthrough mode.
func (s *stateStore) Target() (target, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Latitude == nil || s.state.Longitude == nil {
		return target{}, false
	}
	return target{
		Latitude:     *s.state.Latitude,
		Longitude:    *s.state.Longitude,
		Accuracy:     s.state.Accuracy,
		RandomRadius: s.state.RandomRadius,
	}, true
}

func (s *stateStore) Snapshot() targetState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.state
	if st.Longitude != nil {
		v := *st.Longitude
		st.Longitude = &v
	}
	if st.Latitude != nil {
		v := *st.Latitude
		st.Latitude = &v
	}
	return st
}

func (s *stateStore) Save(lon, lat float64, acc int, radius *float64) error {
	if math.IsNaN(lon) || math.IsNaN(lat) || math.IsInf(lon, 0) || math.IsInf(lat, 0) {
		return errors.New("坐标无效")
	}
	if lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return errors.New("坐标超出范围")
	}
	if acc <= 0 {
		acc = 25
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lonCopy, latCopy := lon, lat
	s.state.Longitude = &lonCopy
	s.state.Latitude = &latCopy
	s.state.Accuracy = acc
	if radius != nil {
		r := *radius
		if math.IsNaN(r) || math.IsInf(r, 0) || r < 0 {
			r = 0
		}
		s.state.RandomRadius = r
	}
	if math.IsNaN(s.state.RandomRadius) || s.state.RandomRadius < 0 {
		s.state.RandomRadius = 0
	}
	// wloc-settings.js writes new Date(Date.now() + 8h).toISOString()
	// with "Z" replaced by "+08:00"; keep the exact same format.
	s.state.UpdatedAt = time.Now().In(utcPlus8).Format("2006-01-02T15:04:05.000-07:00")
	return s.persistLocked()
}

func (s *stateStore) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = targetState{}
	return s.persistLocked()
}

func (s *stateStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".wloc-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}


