package app

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"local/zte-u30air-tool/internal/statefile"
)

const zteStandbyField = "sleep_sysIdleTimeToSleep"
const ztePowerWakeLock = "ZTEU30AirTool:ExternalPower"

type zteHotspotTimeout struct {
	Enabled bool  `json:"enabled"`
	Millis  int64 `json:"millis"`
}

func (t zteHotspotTimeout) minutes() string {
	if !t.Enabled {
		return "0"
	}
	if t.Millis <= 0 {
		return ""
	}
	return strconv.FormatInt(t.Millis/60000, 10)
}

// Access is serialized by zteAPI.mu, including the user-facing save operation.
type zteStandbyControl struct {
	path    string
	run     commandFunc
	resume  *zteHotspotTimeout
	applied bool
}

func (s *zteStandbyControl) remember(next *zteHotspotTimeout) error {
	if err := statefile.SaveJSON(s.path, next); err != nil {
		return fmt.Errorf("无法保存电池供电时的热点休眠策略: %w", err)
	}
	s.resume = next
	return nil
}

func (s *zteStandbyControl) apply(ctx context.Context, powered bool, requested *zteHotspotTimeout) error {
	words, offset, current, err := s.readTimeout(ctx)
	if err != nil {
		return err
	}
	target := current
	if requested != nil && !requested.Enabled {
		requested.Millis = current.Millis
	}
	if powered {
		baseline := s.resume
		if requested != nil {
			baseline = requested
		} else if baseline == nil || current.Enabled {
			baseline = &current
		}
		if (s.resume == nil || *baseline != *s.resume) && (current.Enabled || requested != nil || s.resume != nil) {
			if err := s.remember(baseline); err != nil {
				return err
			}
		}
		target.Enabled = false
	} else if requested != nil {
		target = *requested
	} else if s.resume != nil && !current.Enabled {
		target = *s.resume
	}
	if target != current {
		words[offset] = 0
		if target.Enabled {
			words[offset] = 1
		}
		words[offset+1], words[offset+2] = uint32(target.Millis), uint32(uint64(target.Millis)>>32)
		// Pass Android its own typed configuration, with only the timeout fields changed.
		args := []string{"call", "wifi", "78"}
		for _, word := range words[1:] {
			args = append(args, "i32", strconv.FormatInt(int64(int32(word)), 10))
		}
		args = append(args, "s16", "com.android.shell")
		reply, err := s.run(ctx, "/system/bin/service", args...)
		if err != nil || !slices.Equal(softAPParcelWords(string(reply)), []uint32{0, 1}) {
			return fmt.Errorf("系统未应用热点休眠策略")
		}
		if _, _, actual, err := s.readTimeout(ctx); err != nil || actual != target {
			return fmt.Errorf("无法确认热点休眠策略已生效")
		}
	}
	s.applied = powered
	if !powered && s.resume != nil {
		return s.remember(nil)
	}
	return nil
}

func (s *zteStandbyControl) readTimeout(ctx context.Context) ([]uint32, int, zteHotspotTimeout, error) {
	reply, err := s.run(ctx, "/system/bin/service", "call", "wifi", "76")
	words := softAPParcelWords(string(reply))
	offset, value, ok := zteB14Timeout(words)
	if err != nil || !ok {
		return nil, 0, value, fmt.Errorf("无法读取系统热点休眠参数")
	}
	return words, offset, value, nil
}

func softAPParcelWords(reply string) []uint32 {
	_, reply, ok := strings.Cut(reply, "Result: Parcel(")
	if !ok {
		return nil
	}
	var words []uint32
	for line := range strings.SplitSeq(reply, "\n") {
		line, _, _ = strings.Cut(line, "'")
		if before, data, found := strings.Cut(line, ":"); found && strings.HasPrefix(strings.TrimSpace(before), "0x") {
			line = data
		}
		for _, word := range zteParcelWord.FindAllString(line, -1) {
			value, _ := strconv.ParseUint(word, 16, 32)
			words = append(words, uint32(value))
		}
	}
	return words
}

func softAPString(words []uint32, maxWords uint32) (int, string, bool) {
	if len(words) == 0 {
		return 0, "", false
	}
	size := words[0]
	if size == ^uint32(0) {
		return 1, "", true
	}
	payload := (size + 2) / 2
	if size > maxWords || payload >= uint32(len(words)) {
		return 0, "", false
	}
	text := make([]uint16, 0, payload*2)
	for _, word := range words[1 : 1+payload] {
		text = append(text, uint16(word), uint16(word>>16))
	}
	return 1 + int(payload), string(utf16.Decode(text[:size])), text[size] == 0
}

// The B14 Wi-Fi service serializes a typed SoftApConfiguration. Validate its
// variable-length prefix before finding the boolean and long used for shutdown.
func zteB14Timeout(words []uint32) (int, zteHotspotTimeout, bool) {
	var value zteHotspotTimeout
	if len(words) < 20 || len(words) > 4096 || words[0] != 0 || words[1] != 1 {
		return 0, value, false
	}
	step, kind, valid := softAPString(words[2:], 64)
	offset := 2 + step
	if !valid || kind != "android.net.wifi.WifiSsid" || offset >= len(words) || words[offset] > 32 {
		return 0, value, false
	}
	offset += 1 + int((words[offset]+3)/4)
	if offset >= len(words) {
		return 0, value, false
	}
	step, kind, valid = softAPString(words[offset:], 64)
	offset += step
	if kind == "android.net.MacAddress" {
		offset += 2
	} else if kind != "" {
		return 0, value, false
	}
	if !valid || offset >= len(words) {
		return 0, value, false
	}
	step, _, valid = softAPString(words[offset:], 128)
	offset += step
	if !valid || offset+2 >= len(words) || words[offset] > 1 || words[offset+1] < 1 || words[offset+1] > 4 {
		return 0, value, false
	}
	offset += 4 + 2*int(words[offset+1])
	if offset+3 >= len(words) || words[offset] > 1 || words[offset+3] > 1 {
		return 0, value, false
	}
	value = zteHotspotTimeout{Enabled: words[offset] == 1, Millis: int64(uint64(words[offset+1]) | uint64(words[offset+2])<<32)}
	return offset, value, value.Millis >= -1 && value.Millis <= int64(24*time.Hour/time.Millisecond)
}

func externalPowerWakeLock(powered bool) error {
	if powered {
		// The timeout also releases the lock if the process exits unexpectedly.
		return os.WriteFile("/sys/power/wake_lock", []byte(ztePowerWakeLock+" 20000000000\n"), 0200)
	}
	if !slices.Contains(strings.Fields(statefile.ReadText("/sys/power/wake_lock")), ztePowerWakeLock) {
		return nil
	}
	return os.WriteFile("/sys/power/wake_unlock", []byte(ztePowerWakeLock+"\n"), 0200)
}

func (z *zteAPI) keepExternalPowerAwake(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	s := z.standby
	var previous any
	var next time.Time
	var lastWake, lastStandby string
	for ctx.Err() == nil {
		connected := batteryStatus()["powerConnected"]
		// An unreadable sensor cannot restore a timer or extend a wake lock.
		if powered, ok := connected.(bool); ok {
			if err := externalPowerWakeLock(powered); err != nil {
				if lastWake != err.Error() {
					log.Printf("外部供电防休眠: %v", err)
				}
				lastWake = err.Error()
			} else {
				lastWake = ""
			}
			if (previous != connected || time.Now().After(next)) && z.mu.TryLock() {
				probe, cancel := context.WithTimeout(ctx, 3*time.Second)
				err := s.apply(probe, powered, nil)
				cancel()
				z.mu.Unlock()
				if err != nil {
					if lastStandby != err.Error() {
						log.Printf("热点休眠策略: %v", err)
					}
					lastStandby = err.Error()
					next = time.Now().Add(15 * time.Second)
				} else {
					lastStandby = ""
					next = time.Now().Add(time.Minute)
				}
				previous = connected
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	if err := externalPowerWakeLock(false); err != nil {
		log.Printf("释放外部供电唤醒锁: %v", err)
	}
	z.mu.Lock()
	defer z.mu.Unlock()
	if s.resume != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.apply(cleanup, false, nil); err != nil {
			log.Printf("热点休眠将在控制台下次启动时恢复: %v", err)
		}
	}
}
