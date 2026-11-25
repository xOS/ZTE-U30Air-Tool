package app

import (
	"context"
	"regexp"
	"strings"
	"time"
)

var telecomState = regexp.MustCompile(`\b(NEW|CONNECTING|SELECT_PHONE_ACCOUNT|DIALING|RINGING|SIMULATED_RINGING|ACTIVE|ON_HOLD|HOLDING|PULLING|AUDIO_PROCESSING|DISCONNECTING|DISCONNECTED|ABORTED)\b`)

var telecomStates = map[string]string{
	"NEW": "dialing", "CONNECTING": "dialing", "SELECT_PHONE_ACCOUNT": "dialing", "DIALING": "dialing",
	"PULLING": "dialing", "RINGING": "incoming", "SIMULATED_RINGING": "incoming",
	"ACTIVE": "active", "ON_HOLD": "held", "HOLDING": "held", "AUDIO_PROCESSING": "incoming",
	"DISCONNECTING": "ending", "DISCONNECTED": "idle", "ABORTED": "idle",
}

var phoneStatePriority = map[string]int{
	"idle": 0, "ending": 1, "offhook": 2, "dialing": 3, "alerting": 4, "held": 5, "active": 6, "incoming": 7,
}

func parseTelecomCalls(dump string) (string, bool) {
	manager, found := strings.CutPrefix(strings.TrimSpace(dump), "CallsManager:")
	if !found {
		_, manager, found = strings.Cut(dump, "\nCallsManager:")
	}
	if !found {
		return "", false
	}
	result := "idle"
	indent := -1
	inCalls := true
	recognized, content := false, false
	for line := range strings.SplitSeq(manager, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if indent < 0 {
			value, found := strings.CutPrefix(trimmed, "mCalls:")
			if !found {
				continue
			}
			indent = len(line) - len(strings.TrimLeft(line, " \t"))
			trimmed = strings.TrimSpace(value)
			if trimmed == "" || trimmed == "[]" {
				continue
			}
		} else if len(line)-len(strings.TrimLeft(line, " \t")) <= indent {
			inCalls = false
			if strings.HasPrefix(trimmed, "mCallAudioManager:") || len(line)-len(strings.TrimLeft(line, " \t")) < indent {
				break
			}
			for _, key := range []string{"mPendingCall:", "mPendingRedirectedOutgoingCallInfo:", "mPendingUnredirectedOutgoingCallInfo:"} {
				if value, found := strings.CutPrefix(trimmed, key); found {
					value = strings.TrimSpace(value)
					if value != "" && value != "null" && value != "[]" && phoneStatePriority[result] < phoneStatePriority["dialing"] {
						result = "dialing"
					}
				}
			}
			continue
		}
		if !inCalls {
			continue
		}
		content = true
		if match := telecomState.FindString(trimmed); match != "" {
			recognized = true
			if state := telecomStates[match]; phoneStatePriority[state] > phoneStatePriority[result] {
				result = state
			}
		}
	}
	return result, indent >= 0 && (!content || recognized)
}

func readTelecomState(ctx context.Context, run commandFunc) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	data, err := run(ctx, "/system/bin/dumpsys", "-t", "1", "telecom")
	if err != nil {
		return "", false
	}
	return parseTelecomCalls(string(data))
}
