package app

import (
	"bufio"
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type callSignal struct {
	ringing  bool
	answered bool
	at       int64
}

// Consume only call lifecycle markers. Caller details never come from logcat.
func parseCallSignal(line string) (callSignal, bool) {
	header, message, found := strings.Cut(line, ":")
	fields := strings.Fields(header)
	if !found || len(fields) != 5 {
		return callSignal{}, false
	}
	message = strings.TrimSpace(message)
	var ringing, answered bool
	switch fields[4] {
	case "Telecom-Common", "Telecom":
		if !strings.HasPrefix(message, "Adding new incoming call with phoneAccountHandle ") {
			return callSignal{}, false
		}
		ringing = true
	case "ImsPhoneCallTracker", "GsmCdmaCallTracker", "MtkGsmCdmaCallTracker":
		if !strings.Contains(message, "updatePhoneState") {
			return callSignal{}, false
		}
		switch {
		case strings.Contains(message, "newState=RINGING"):
			ringing = !strings.Contains(message, "oldState=RINGING")
			if !ringing {
				return callSignal{}, false
			}
		case strings.Contains(message, "oldState=RINGING") &&
			(strings.Contains(message, "newState=IDLE") || strings.Contains(message, "newState=OFFHOOK")):
			answered = strings.Contains(message, "newState=OFFHOOK")
		default:
			return callSignal{}, false
		}
	default:
		return callSignal{}, false
	}
	seconds, fraction, found := strings.Cut(fields[0], ".")
	if !found || len(fraction) < 3 {
		return callSignal{}, false
	}
	sec, errSec := strconv.ParseInt(seconds, 10, 64)
	ms, errMS := strconv.ParseInt(fraction[:3], 10, 64)
	if errSec != nil || errMS != nil {
		return callSignal{}, false
	}
	return callSignal{ringing: ringing, answered: answered, at: sec*1000 + ms}, true
}

func watchCallSignals(ctx context.Context) <-chan callSignal {
	events := make(chan callSignal, 16)
	since := time.Now().UnixMilli()
	go func() {
		defer close(events)
		for ctx.Err() == nil {
			since = readCallSignals(ctx, events, since)
			timer := time.NewTimer(2 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return events
}

func readCallSignals(ctx context.Context, events chan<- callSignal, since int64) int64 {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/system/bin/logcat", "-b", "main", "-b", "radio", "-b", "system", "-v", "epoch",
		"-T", "200", "-s", "Telecom-Common:I", "Telecom:I", "ImsPhoneCallTracker:D", "GsmCdmaCallTracker:D", "MtkGsmCdmaCallTracker:D")
	output, err := cmd.StdoutPipe()
	if err != nil {
		return since
	}
	defer output.Close()
	if err := cmd.Start(); err != nil {
		return since
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	scanner := bufio.NewScanner(output)
	latest := since - 1
	for scanner.Scan() {
		event, ok := parseCallSignal(scanner.Text())
		if !ok || event.at < since {
			continue
		}
		select {
		case events <- event:
			latest = max(latest, event.at)
		case <-ctx.Done():
			return latest + 1
		}
	}
	return latest + 1
}
