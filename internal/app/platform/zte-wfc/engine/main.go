// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/ims/registration"
	"github.com/damonto/ims-go/ims/sip"
	"github.com/damonto/ims-go/swu/tunnel"
)

var international = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
var helperPath = regexp.MustCompile(`^/data/system/zte-wfc-sms-[a-z0-9]+/tunnel\.jar$`)
var requestID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type sendRequest struct {
	ID, Number, Text string
}

type event struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	State   string `json:"state"`
	Code    int    `json:"code,omitempty"`
	Retry   int    `json:"retry,omitempty"`
	Attempt uint64 `json:"attempt,omitempty"`
	Tunnel  bool   `json:"tunnel,omitempty"`
}

func main() {
	enc := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	emit := func(item event) {
		mu.Lock()
		defer mu.Unlock()
		_ = enc.Encode(item)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, stop, emit); err != nil {
		emit(event{Kind: "state", State: "unavailable"})
		os.Exit(1)
	}
}

func run(ctx context.Context, stop context.CancelFunc, emit func(event)) error {
	if len(os.Args) != 5 || !helperPath.MatchString(os.Args[1]) || filepath.Clean(os.Args[4]) != os.Args[4] ||
		!filepath.IsAbs(os.Args[4]) || filepath.Base(filepath.Dir(os.Args[4])) != "wfc-sms" ||
		!requestID.MatchString(filepath.Base(os.Args[4])) {
		return errors.New("invalid engine arguments")
	}
	jar := os.Args[1]
	slot, slotErr := strconv.Atoi(os.Args[2])
	sub, subErr := strconv.Atoi(os.Args[3])
	if slotErr != nil || slot < 0 || slot > 1 || subErr != nil || sub < 0 {
		return errors.New("invalid subscription")
	}
	if err := os.MkdirAll(os.Args[4], 0700); err != nil {
		return err
	}
	procCtx, cancelProc := context.WithCancel(context.Background())
	defer cancelProc()
	proc := exec.CommandContext(procCtx, "su", "1000", "-c", "CLASSPATH="+jar+
		" exec /system/bin/app_process64 /system/bin dev.zte.u30air.WfcSim "+strconv.Itoa(slot)+" "+strconv.Itoa(sub))
	in, err := proc.StdinPipe()
	if err != nil {
		return err
	}
	out, err := proc.StdoutPipe()
	if err != nil || proc.Start() != nil {
		_ = in.Close()
		return errors.New("SIM reader unavailable")
	}
	defer func() { cancelProc(); _ = in.Close(); _ = proc.Wait() }()
	card := &platformSIM{in: in, out: bufio.NewScanner(out)}
	card.ident, err = card.read("sim")
	if err != nil || len(card.ident) != 9 || len(card.ident[1]) < 5 {
		return errors.New("SIM not available")
	}
	store := smsStore{subscription: sub, jar: jar, directory: os.Args[4],
		runID: time.Now().UnixNano(), wake: make(chan struct{}, 1), emit: emit}
	var storage sync.WaitGroup
	storage.Go(func() {
		timer := time.NewTicker(20 * time.Second)
		defer timer.Stop()
		for {
			store.flush(ctx)
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			case <-store.wake:
			}
		}
	})
	defer func() { stop(); storage.Wait() }()
	client, err := ims.NewAndroidReference(card, &ims.Config{
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		ReconnectDelay:    15 * time.Second,
		ReconnectMaxDelay: 5 * time.Minute,
		Terminal:          ims.TerminalInfo{ID: card.ident[2], Vendor: "ZTE", Model: "U30 Air"},
		Access: ims.VoWiFi(ims.VoWiFiConfig{
			EPDG:     card.ident[7],
			Underlay: wifiUnderlay{card},
			Tunnel: tunnel.Config{
				PDNType: tunnel.PDNTypeIPv4v6, IKEIntegrity: []uint16{12, 5, 2, 13, 14},
				ChildIntegrity: []uint16{12, 5, 2, 13, 14}, IKEPRF: []uint16{5, 2, 4, 6, 7},
			},
		}),
		IMS: ims.ServiceConfig{
			PrivateIdentity: card.ident[3], PublicIdentity: card.ident[4], HomeDomain: card.ident[5],
			Transport: "tcp", RegisterExpires: time.Hour,
			IPSecIntegrityAlgorithms: []string{"hmac-sha-1-96"}, IPSecEncryptionAlgorithms: []string{"aes-cbc", "null"},
			IPSecModes: []string{"trans"},
		},
		AcceptSMS: store.receive,
		SMSOnly:   true,
	})
	if err != nil {
		return err
	}
	store.attempt = func() uint64 { return client.ConnectionProgress().Attempt }
	defer client.Close()
	commands := make(chan sendRequest)
	go func() {
		defer stop()
		reader := bufio.NewScanner(os.Stdin)
		reader.Buffer(make([]byte, 16384), 65536)
		for reader.Scan() {
			var request sendRequest
			if json.Unmarshal(reader.Bytes(), &request) != nil || !requestID.MatchString(request.ID) {
				continue
			}
			select {
			case commands <- request:
			case <-ctx.Done():
				return
			}
		}
	}()
	events := client.Events()
	defer events.Close()
	statusCtx, stopStatus := context.WithCancel(ctx)
	var statusWorker sync.WaitGroup
	statusWorker.Go(func() { publishSession(statusCtx, client, events, emit) })
	defer func() { stopStatus(); statusWorker.Wait() }()
	smsEvents := client.SMS().Events()
	defer smsEvents.Close()
	connect, done := context.WithTimeout(ctx, 75*time.Second)
	err = client.Connect(connect)
	done()
	if err != nil {
		reportRetry(err, emit)
		return err
	}
	var send sync.WaitGroup
	defer send.Wait()
	transmitting := make(chan struct{}, 1)
	for {
		select {
		case <-ctx.Done():
			shutdown, finish := context.WithTimeout(context.Background(), 6*time.Second)
			reportRetry(client.DeregisterAndroidReference(shutdown), emit)
			finish()
			return nil
		case report := <-smsEvents.Reports:
			store.report(report)
		case request := <-commands:
			select {
			case transmitting <- struct{}{}:
				attempt := client.ConnectionProgress().Attempt
				send.Go(func() {
					defer func() { <-transmitting }()
					result := sendSMS(ctx, client, &store, request, attempt)
					result.Attempt = attempt
					emit(result)
				})
			default:
				emit(event{Kind: "result", ID: request.ID, State: "busy"})
			}
		}
	}
}

func publishSession(ctx context.Context, client *ims.Client, events *ims.Events, emit func(event)) {
	heartbeat := time.NewTicker(4 * time.Second)
	defer heartbeat.Stop()
	var last event
	var published time.Time
	for {
		progress := client.ConnectionProgress()
		state := client.State()
		snapshot := event{Kind: "state", State: "connecting", Attempt: progress.Attempt}
		if state.Active && client.Registration().Registered {
			snapshot.State, snapshot.Tunnel = "ready", true
		} else if progress.Status == ims.ProgressRunning {
			switch string(progress.Stage) {
			case "ims_transport", "ims_registration_slot", "ims_register_challenge", "ims_aka",
				"ims_ipsec", "ims_register_final", "ims_starting":
				snapshot.Tunnel = true
			}
		}
		if snapshot != last || time.Since(published) >= 3*time.Second {
			emit(snapshot)
			last, published = snapshot, time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-events.State:
		case <-events.RegistrationChanged:
		case <-events.ConnectionProgressChanged:
		case <-heartbeat.C:
		}
	}
}

func reportRetry(err error, emit func(event)) {
	if delay, ok := registration.RetryAfterDelay(err); ok {
		emit(event{Kind: "state", State: "connecting", Retry: int(delay.Round(time.Second) / time.Second)})
	}
}

func sendSMS(parent context.Context, client *ims.Client, store *smsStore, request sendRequest, attempt uint64) event {
	result := event{Kind: "result", ID: request.ID, State: "failed"}
	number := request.Number
	if !international.MatchString(number) || strings.TrimSpace(request.Text) == "" || len(request.Text) > 4096 ||
		strings.ContainsRune(request.Text, 0) {
		return result
	}
	if !client.Registration().Registered {
		result.State = "unavailable"
		return result
	}
	ctx, done := context.WithTimeout(parent, 50*time.Second)
	defer done()
	submission, err := client.SMS().Send(ctx, number, request.Text)
	if err != nil {
		var response *sip.ResponseError
		if errors.As(err, &response) {
			result.Code = response.StatusCode
		} else {
			result.State = "uncertain"
		}
		return result
	}
	defer submission.Close()
	store.track(request.ID, number, submission, attempt)
	accepted := make(map[int]bool)
	for {
		select {
		case update, open := <-submission.Updates:
			if !open {
				result.State = "uncertain"
				return result
			}
			switch update.State {
			case ims.SMSRejectedBySMSC:
				result.Code = int(update.RPCause)
				return result
			case ims.SMSAcceptedBySMSC, ims.SMSDelivered:
				accepted[update.SegmentIndex] = true
				if len(accepted) == submission.SegmentCount {
					result.State = "sent"
					if err := store.queue(storedSMS{ID: request.ID, Address: number, Body: request.Text, Sent: true}); err != nil {
						result.State = "sent-unfiled"
					}
					return result
				}
			}
		case <-ctx.Done():
			result.State = "uncertain"
			return result
		}
	}
}
