package app

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

type updateSettings struct {
	Source    string `json:"source"`
	Automatic bool   `json:"automatic"`
	NextCheck int64  `json:"nextCheck,omitempty"`
}

func validUpdateSource(source string) bool {
	return source == "auto" || source == "domestic" || source == "github"
}

// Settings and job state are protected by moduleUpdater.mu. "auto" selects a
// download mirror and must never opt an existing user into unattended installs.
func (u *moduleUpdater) loadSettings() error {
	if u.settings.Source != "" {
		return nil
	}
	var settings updateSettings
	if err := statefile.ReadJSON(u.state, &settings); err != nil {
		return fmt.Errorf("无法读取更新设置: %w", err)
	}
	if !validUpdateSource(settings.Source) {
		settings.Source = "auto"
	}
	u.settings = settings
	return nil
}

func (u *moduleUpdater) saveSettings(settings updateSettings) error {
	if err := statefile.SaveJSON(u.state, settings); err != nil {
		return err
	}
	u.settings = settings
	return nil
}

func (u *moduleUpdater) busy() bool {
	if u.phase == "restarting" && time.Now().After(u.restartDeadline) {
		u.phase, u.failure = "failed", "新版服务未就绪，请重新打开应用并检查 Root 授权"
	}
	switch u.phase {
	case "checking", "downloading", "staging", "restarting":
		return true
	}
	return false
}

func (u *moduleUpdater) schedule(ctx context.Context, run commandFunc) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			u.automaticUpdate(ctx, now, run, moduleUpdateClient)
		}
	}
}

func (u *moduleUpdater) automaticUpdate(ctx context.Context, now time.Time, run commandFunc, client func(time.Duration) *http.Client) {
	u.mu.Lock()
	if u.loadSettings() != nil || !u.settings.Automatic || now.Unix() < u.settings.NextCheck ||
		u.busy() || u.pending().VersionCode != 0 || u.hotStatus().Phase == "applying" ||
		(u.apk && u.blocker != nil && u.blocker() != "") {
		u.mu.Unlock()
		return
	}
	next := u.settings
	next.NextCheck = now.Add(24 * time.Hour).Unix()
	if err := u.saveSettings(next); err != nil {
		u.phase, u.failure = "failed", "无法保存下次检查时间，已跳过自动更新"
		u.mu.Unlock()
		return
	}
	u.latest, u.failure, u.phase = moduleRelease{}, "", "checking"
	u.mu.Unlock()
	u.work(ctx, "automatic", next.Source, moduleRelease{}, run, client)
}
