package hotspotwloc

import (
	"sync"
	"time"
)

type sessionActivity struct {
	mu sync.Mutex

	listenSince       time.Time
	lastHandshake     time.Time
	lastHandshakeHost string
	lastWlocRequest   time.Time
	lastRewrite       time.Time
	lastRewriteHost   string

	handshakeCount   int
	wlocRequestCount int
	rewriteCount     int
	rewriteFailCount int
}

func (a *sessionActivity) markListenStarted() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.listenSince = time.Now()
	a.mu.Unlock()
}

func (a *sessionActivity) markListenStopped() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.listenSince = time.Time{}
	a.mu.Unlock()
}

func (a *sessionActivity) noteHandshake(host string) {
	if a == nil {
		return
	}
	now := time.Now()
	a.mu.Lock()
	a.handshakeCount++
	a.lastHandshake = now
	a.lastHandshakeHost = host
	a.mu.Unlock()
}

func (a *sessionActivity) noteWloc(host string, rewritten, failed bool) {
	if a == nil {
		return
	}
	now := time.Now()
	a.mu.Lock()
	a.wlocRequestCount++
	a.lastWlocRequest = now
	if rewritten {
		a.rewriteCount++
		a.lastRewrite = now
		a.lastRewriteHost = host
	}
	if failed {
		a.rewriteFailCount++
	}
	a.mu.Unlock()
}

func (a *sessionActivity) view() map[string]any {
	if a == nil {
		return map[string]any{
			"listening":      false,
			"rewriteCount":   0,
			"rewriteConfirmed": false,
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	listening := !a.listenSince.IsZero()
	out := map[string]any{
		"listening":        listening,
		"handshakeCount":   a.handshakeCount,
		"wlocRequestCount": a.wlocRequestCount,
		"rewriteCount":     a.rewriteCount,
		"rewriteFailCount": a.rewriteFailCount,
		"rewriteConfirmed": a.rewriteCount > 0,
	}
	if listening {
		out["listenSince"] = a.listenSince.Format(time.RFC3339)
	}
	if !a.lastHandshake.IsZero() {
		out["lastHandshakeAt"] = a.lastHandshake.Format(time.RFC3339)
		out["lastHandshakeHost"] = a.lastHandshakeHost
	}
	if !a.lastWlocRequest.IsZero() {
		out["lastWlocRequestAt"] = a.lastWlocRequest.Format(time.RFC3339)
	}
	if !a.lastRewrite.IsZero() {
		out["lastRewriteAt"] = a.lastRewrite.Format(time.RFC3339)
		out["lastRewriteHost"] = a.lastRewriteHost
	}
	return out
}