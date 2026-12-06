package app

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"local/zte-u30air-tool/internal/statefile"
)

type callTask struct {
	Source        string `json:"source,omitempty"`
	Transport     string `json:"transport,omitempty"`
	Device        string `json:"device,omitempty"`
	DeviceName    string `json:"deviceName,omitempty"`
	Number        string `json:"number,omitempty"`
	At            int64  `json:"at"`
	Seen          bool   `json:"seen"`
	State         string `json:"state"`
	IdleSince     int64  `json:"-"`
	LastIdle      int64  `json:"-"`
	IdleConfirmed bool   `json:"-"`
}

func (u *webUI) browserCallLog() deviceCallLog {
	calls := deviceCallLog{path: defaultCallDB, sqlite: u.app.db.Tool, run: u.runner()}
	if u.stock.zte != nil {
		var state callDelivery
		if statefile.ReadJSON(filepath.Join(u.app.dir, "call-alerts.json"), &state) == nil {
			state.recoverAnsweredHistory()
			calls.observedMissed = state.ObservedMissed
			calls.observedIncoming = append(state.ObservedAnswered, state.ObservedRejected...)
		}
	}
	return calls
}

func updateCallTask(task callTask, sample object, now int64) callTask {
	live := stockText(sample, "state")
	if live != "" && live != "idle" {
		if task.At == 0 {
			task.At = now
		}
		if number := callNumber(stockText(sample, "number")); number != "" {
			task.Number = number
		}
		// A temporary disconnecting report during setup should keep the task
		// in its visible dialling state until the sources agree it has ended.
		if live != "ending" || task.State == "" {
			task.State = live
		}
		task.Seen, task.IdleSince, task.LastIdle = true, 0, 0
		return task
	}
	if task.At == 0 {
		return callTask{}
	}
	if sample["idleConfirmed"] != true {
		task.IdleSince, task.LastIdle = 0, 0
		return task
	}
	if task.IdleSince == 0 || now-task.LastIdle > 5_000 || now < task.LastIdle {
		task.IdleSince = now
	}
	task.LastIdle = now
	grace := int64(12_000)
	if task.State == "active" || task.State == "held" {
		grace = 4_000
	}
	if now-task.IdleSince >= grace && (task.Seen || now-task.At >= 40_000) {
		return callTask{}
	}
	return task
}

// The persisted task bridges Android Telecom's setup interval. Only a series
// of fresh idle reports can clear it when the caller did not request hangup.
func (u *webUI) currentCallTask(ctx context.Context) (callTask, error) {
	now := time.Now().UnixMilli()
	if age := now - u.callTaskChecked; age >= 0 && age < 700 {
		return u.callTaskSample, nil
	}
	path := filepath.Join(u.app.dir, "call-task.json")
	if !u.callTaskLoaded {
		if err := statefile.ReadJSON(path, &u.callTaskSample); err != nil {
			return callTask{}, fmt.Errorf("无法读取通话任务")
		}
		u.callTaskLoaded = true
	}
	saved := u.callTaskSample
	status, err := u.ztePhoneStatus(ctx)
	if err != nil && saved.At == 0 {
		return callTask{}, err
	}
	next := updateCallTask(saved, status, time.Now().UnixMilli())
	next.IdleConfirmed = next.At == 0 && err == nil && status["idleConfirmed"] == true
	if next.At != saved.At || next.State != saved.State || next.Number != saved.Number || next.Seen != saved.Seen {
		if err := statefile.SaveJSON(path, next); err != nil {
			return callTask{}, fmt.Errorf("无法保存通话任务")
		}
	}
	u.callTaskSample, u.callTaskChecked = next, time.Now().UnixMilli()
	return next, nil
}

func (u *webUI) phoneTaskStatus(ctx context.Context) (object, error) {
	u.callTaskMu.Lock()
	defer u.callTaskMu.Unlock()
	task, err := u.currentCallTask(ctx)
	if err != nil {
		return nil, err
	}
	if task.At == 0 {
		return object{"state": "idle"}, nil
	}
	return object{"state": task.State, "number": task.Number, "task": task}, nil
}

func (u *webUI) callTasks(ctx context.Context) (object, error) {
	u.callTaskMu.Lock()
	defer u.callTaskMu.Unlock()
	task, err := u.currentCallTask(ctx)
	if err != nil {
		return nil, err
	}
	tasks := []callTask{}
	if task.At != 0 {
		tasks = append(tasks, task)
	}
	revision := ""
	if log := u.browserCallLog(); len(log.observedIncoming) > 0 {
		last := log.observedIncoming[0]
		for _, entry := range log.observedIncoming[1:] {
			if entry.At > last.At {
				last = entry
			}
		}
		revision = fmt.Sprintf("%d:%d:%d", last.At, last.Duration, last.Type)
	}
	return object{"tasks": tasks, "idleConfirmed": task.IdleConfirmed, "historyRevision": revision}, nil
}

func (u *webUI) startCallTask(ctx context.Context, number string) (object, error) {
	u.callTaskMu.Lock()
	defer u.callTaskMu.Unlock()
	active, err := u.currentCallTask(ctx)
	if err != nil {
		return nil, err
	}
	if active.At != 0 {
		return nil, fmt.Errorf("设备已有通话任务，请先处理现有通话")
	}
	path := filepath.Join(u.app.dir, "call-task.json")
	task := callTask{Number: number, At: time.Now().UnixMilli(), State: "dialing"}
	if err := statefile.SaveJSON(path, task); err != nil {
		return nil, fmt.Errorf("无法保存拨号任务")
	}
	u.callTaskSample, u.callTaskChecked = task, 0
	if err := dialPhone(ctx, u.runner(), number); err != nil {
		_ = statefile.SaveJSON(path, callTask{})
		u.callTaskSample = callTask{}
		return nil, err
	}
	return object{"number": number, "task": task}, nil
}

func (u *webUI) finishCallTask(ctx context.Context, force bool) (object, error) {
	u.callTaskMu.Lock()
	defer u.callTaskMu.Unlock()
	var saved callTask
	path := filepath.Join(u.app.dir, "call-task.json")
	if !u.callTaskLoaded {
		_ = statefile.ReadJSON(path, &saved)
		force = force || saved.At != 0
	}
	result, err := u.hangUpZTEPhone(ctx, force || u.callTaskSample.At != 0)
	u.callTaskChecked = 0
	if err == nil && result["state"] == "idle" {
		if err := statefile.SaveJSON(path, callTask{}); err != nil {
			return nil, fmt.Errorf("设备已空闲，通话任务清理失败")
		}
		u.callTaskSample, u.callTaskLoaded = callTask{}, true
	}
	return result, err
}
