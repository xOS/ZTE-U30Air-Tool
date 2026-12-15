// SPDX-License-Identifier: GPL-3.0-only
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ims "github.com/damonto/ims-go"
	"github.com/damonto/ims-go/ims/registration"
	"github.com/damonto/ims-go/ims/sip"
	"github.com/damonto/ims-go/ims/sms"
	"github.com/damonto/ims-go/ims/voice"
	ipsectransport "github.com/damonto/ims-go/ipsec/transport"
	"github.com/damonto/ims-go/swu/tunnel"
)

var international = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
var requestID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type sendRequest struct {
	ID, Number, Text string
}

type imsLineLog struct {
	emit          func(event)
	downlinkFault atomic.Int64
	socket        atomic.Pointer[net.UDPConn]
	outerReads    atomic.Uint64
}

func (l *imsLineLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *imsLineLog) Handle(_ context.Context, row slog.Record) error {
	switch row.Message {
	case "read outer packet":
		l.outerReads.Add(1)
	case "IMS downlink TCP connected", "received inbound IMS SIP MESSAGE", "received inbound IMS SIP INVITE":
		l.downlinkFault.Store(0)
		state := "tcp-connected"
		if row.Message == "received inbound IMS SIP MESSAGE" {
			state = "sip-message"
		} else if row.Message == "received inbound IMS SIP INVITE" {
			state = "sip-invite"
		}
		l.emit(event{Kind: "downlink", State: state})
	case "IMS downlink TCP fault":
		l.downlinkFault.CompareAndSwap(0, time.Now().UnixMilli())
		l.emit(event{Kind: "downlink", State: "tcp-fault"})
	case "IMS RFC6223 keepalive sent":
		l.emit(event{Kind: "downlink", State: "keepalive-ok"})
	case "IMS RFC6223 keepalive failed":
		l.emit(event{Kind: "downlink", State: "keepalive-failed"})
	case "received mobile terminated RP-DATA":
		l.emit(event{Kind: "sms-wire"})
	case "rejecting sms message payload", "rejecting inbound sms deliver", "rejecting inbound sms", "discarding msisdn-less sms without feature-caps", "discarding msisdn-less sms without xml From":
		l.emit(event{Kind: "sms-error", State: "decode"})
	case "sending inbound sms delivery report":
		l.emit(event{Kind: "sms-error", State: "ack"})
	}
	return nil
}
func (l *imsLineLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *imsLineLog) WithGroup(string) slog.Handler      { return l }

type downlinkRecovery struct {
	lastFault int64
	delay     time.Duration
	retryAt   time.Time
}

func (r *downlinkRecovery) due(line *imsLineLog, now time.Time) bool {
	fault := line.downlinkFault.Load()
	// An idle connection does not set fault. Give the peer one brief chance
	// to replace a failed connection before the next registration check.
	if fault == 0 || now.Before(r.retryAt) || now.Sub(time.UnixMilli(fault)) < 5*time.Second {
		return false
	}
	if fault != r.lastFault {
		r.lastFault, r.delay = fault, 2*time.Minute
	} else {
		r.delay = min(2*r.delay, 15*time.Minute)
	}
	return true
}

// REGISTER confirms the registration flow only. Keep the failed incoming
// flow pending until the peer reconnects or delivers a SIP request.
func (r *downlinkRecovery) completed(now time.Time, carrierDelay time.Duration) {
	r.retryAt = now.Add(max(r.delay, carrierDelay))
}

// A quiet IMS session is healthy. Recover only when the same UDP socket has
// an unread datagram across samples and the tunnel has made no read progress.
type receiveProgress struct {
	socket *net.UDPConn
	reads  uint64
	since  time.Time
}

func (p *receiveProgress) stalled(line *imsLineLog, now time.Time) bool {
	socket, reads := line.socket.Load(), line.outerReads.Load()
	if socket != p.socket || reads != p.reads || !udpDatagramPending(socket) {
		p.socket, p.reads, p.since = socket, reads, time.Time{}
		return false
	}
	if p.since.IsZero() {
		p.since = now
	}
	return now.Sub(p.since) >= 40*time.Second
}

// Capture only function names on the tunnel reader's stack after confirmed
// UDP backlog. No packet contents, addresses or application data are logged.
func stalledReaderStage() string {
	stacks := make([]runtime.StackRecord, runtime.NumGoroutine()+16)
	n, ok := runtime.GoroutineProfile(stacks)
	if !ok {
		return "sample-unavailable"
	}
	for _, record := range stacks[:n] {
		frames := runtime.CallersFrames(record.Stack())
		var path []string
		for {
			frame, more := frames.Next()
			if strings.HasSuffix(frame.Function, "/swu/tunnel.(*Session).readLoop") {
				return strings.Join(path, " > ")
			}
			if !strings.HasPrefix(frame.Function, "runtime.") && len(path) < 12 {
				path = append(path, frame.Function)
			}
			if !more {
				break
			}
		}
	}
	return "no-active-tunnel-reader"
}

func monitorTunnelReader(ctx context.Context, stop context.CancelFunc, line *imsLineLog) {
	ticker := time.NewTicker(8 * time.Second)
	defer ticker.Stop()
	var progress receiveProgress
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if progress.stalled(line, now) {
				line.emit(event{Kind: "downlink", State: "receiver-stalled", Stage: stalledReaderStage()})
				line.emit(event{Kind: "state", State: "unavailable", Failure: "tunnel_receive_stalled", Retry: 30})
				// A stalled reader may also block deregistration. The parent supervises
				// this isolated child and keeps the durable SMS and call queues.
				time.AfterFunc(10*time.Second, func() { os.Exit(1) })
				stop()
				return
			}
		}
	}
}

type event struct {
	Kind    string           `json:"kind"`
	ID      string           `json:"id,omitempty"`
	State   string           `json:"state"`
	Code    int              `json:"code,omitempty"`
	Retry   int              `json:"retry,omitempty"`
	Attempt uint64           `json:"attempt,omitempty"`
	Tunnel  bool             `json:"tunnel,omitempty"`
	Stage   string           `json:"stage,omitempty"`
	Failure string           `json:"failure,omitempty"`
	Call    *json.RawMessage `json:"call,omitempty"`
	Probe   *map[string]any  `json:"probe,omitempty"`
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
	var underlay wifiUnderlay
	if raw := os.Getenv("ZTE_WFC_UNDERLAY"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &underlay.network); err != nil || !underlay.network.valid() {
			return errors.New("invalid network configuration")
		}
	}
	if raw := os.Getenv("ZTE_WFC_RELAY_PEER"); raw != "" {
		peer, err := netip.ParseAddr(raw)
		if err != nil || !peer.IsGlobalUnicast() {
			return errors.New("invalid relay peer")
		}
		const fd = 5
		file := os.NewFile(fd, "wfc-relay")
		conn, err := net.FileConn(file)
		_ = file.Close()
		if err != nil {
			return errors.New("relay channel unavailable")
		}
		defer conn.Close()
		underlay.relay = &relayPacketConn{Conn: conn, peer: peer}
	}
	card, store, cleanup, err := openSIM()
	if err != nil {
		return err
	}
	defer cleanup()
	store.runID, store.wake, store.emit = time.Now().UnixNano(), make(chan struct{}, 1), emit
	return runSession(ctx, stop, emit, store, card, underlay)
}

func openSIM() (*platformSIM, *smsStore, func(), error) {
	if len(os.Args) != 3 {
		return nil, nil, nil, errors.New("invalid IMS arguments")
	}
	mode, directory := os.Args[1], os.Args[2]
	base := "wfc-sms"
	if mode == "external" {
		base = "external-wfc"
	}
	if mode != "native" && mode != "external" && mode != "tunnel" && mode != "registration" ||
		!filepath.IsAbs(directory) || filepath.Clean(directory) != directory ||
		filepath.Base(filepath.Dir(directory)) != base || !requestID.MatchString(filepath.Base(directory)) {
		return nil, nil, nil, errors.New("invalid SIM storage directory")
	}
	if mode == "native" || mode == "external" {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return nil, nil, nil, err
		}
	}
	in, out := os.NewFile(3, "sim-reply"), os.NewFile(4, "sim-request")
	cleanup := func() { _ = in.Close(); _ = out.Close() }
	card := &platformSIM{in: out, out: bufio.NewScanner(in)}
	var err error
	card.ident, err = card.read("sim")
	if err != nil || len(card.ident) != 9 || len(card.ident[1]) < 5 || len(card.ident[1]) > 6 {
		cleanup()
		return nil, nil, nil, errors.New("SIM not available")
	}
	subscription := 0
	if mode == "native" {
		subscription, err = strconv.Atoi(os.Getenv("ZTE_WFC_SUBSCRIPTION"))
		if err != nil || subscription < 0 {
			cleanup()
			return nil, nil, nil, errors.New("invalid Android subscription")
		}
	}
	store := &smsStore{directory: directory, card: card, subscription: subscription}
	if mode == "native" {
		db, err := openAndroidSMSDatabase(androidSMSDatabase)
		if err != nil {
			cleanup()
			return nil, nil, nil, err
		}
		store.native = db
		return card, store, func() { _ = db.Close(); cleanup() }, nil
	}
	return card, store, cleanup, nil
}

func runSession(ctx context.Context, stop context.CancelFunc, emit func(event), store *smsStore, card *platformSIM, underlay wifiUnderlay) error {
	mode := os.Args[1]
	probe := mode == "registration" || mode == "tunnel"
	voiceTest := !probe && os.Getenv("ZTE_WFC_VOICE_TEST") == "1"
	transport := "tcp"
	if os.Args[1] == "external" && os.Getenv("ZTE_WFC_SIP_TRANSPORT") == "udp" {
		transport = "udp"
	}

	line := &imsLineLog{emit: emit}
	logger := slog.New(line)
	if underlay.relay == nil {
		underlay.receive = line
	}
	client, err := ims.NewAndroidReference(card, &ims.Config{
		Logger:            logger,
		ReconnectDelay:    15 * time.Second,
		ReconnectMaxDelay: 5 * time.Minute,
		Terminal:          ims.TerminalInfo{ID: card.ident[2], Vendor: "ZTE", Model: "U30 Air"},
		Access: ims.VoWiFi(ims.VoWiFiConfig{
			EPDG:     card.ident[7],
			Underlay: underlay,
			Tunnel: tunnel.Config{
				PDNType: tunnel.PDNTypeIPv4v6, IKEIntegrity: []uint16{12, 5, 2, 13, 14},
				ChildIntegrity: []uint16{12, 5, 2, 13, 14}, IKEPRF: []uint16{5, 2, 4, 6, 7},
			},
		}),
		IMS: ims.ServiceConfig{
			PrivateIdentity: card.ident[3], PublicIdentity: card.ident[4], HomeDomain: card.ident[5],
			Transport: transport, RegisterExpires: time.Hour,
			IPSecIntegrityAlgorithms: []string{"hmac-sha-1-96"}, IPSecEncryptionAlgorithms: []string{"aes-cbc", "null"},
			IPSecModes: []string{"trans"},
		},
		AcceptSMS: func(ctx context.Context, message sms.Incoming) error {
			if probe {
				return &sms.RPError{Cause: sms.RPCauseMemoryCapacityExceeded}
			}
			err := store.receive(ctx, message)
			if err != nil {
				emit(event{Kind: "sms-error", State: "spool"})
			} else {
				emit(event{Kind: "sms-spool"})
			}
			return err
		},
		SMSOnly:          !voiceTest,
		ScopedDeregister: true,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	if probe {
		runWFCProbe(ctx, client, mode, emit)
		return nil
	}
	store.attempt = func() uint64 { return client.ConnectionProgress().Attempt }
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
	statusWorker.Go(func() { publishSession(statusCtx, client, events, emit, true, transport) })
	defer func() { stopStatus(); statusWorker.Wait() }()
	smsEvents := client.SMS().Events()
	defer smsEvents.Close()
	var incoming <-chan ims.IncomingCall
	var callEvents <-chan ims.CallEvent
	if voiceTest {
		calls := client.Voice().Events()
		defer calls.Close()
		incoming, callEvents = calls.Incoming, calls.Events
	}
	connect, done := context.WithTimeout(ctx, 75*time.Second)
	err = client.Connect(connect)
	done()
	if err != nil {
		progress := client.ConnectionProgress()
		reportRetry(err, progress.Attempt, emit)
		if progress.LastFailure != nil {
			emit(event{Kind: "state", State: "unavailable", Attempt: progress.Attempt,
				Stage: string(progress.LastFailure.Stage), Failure: progress.LastFailure.Code})
		}
		return err
	}
	if underlay.receive != nil {
		go monitorTunnelReader(ctx, stop, line)
	}
	var send sync.WaitGroup
	defer send.Wait()
	transmitting := make(chan struct{}, 1)
	check := time.NewTicker(8 * time.Second)
	defer check.Stop()
	var recovery downlinkRecovery
	var recovered <-chan time.Duration
	if voiceTest {
		emit(event{Kind: "voice", State: "waiting"})
	}
	for {
		select {
		case <-ctx.Done():
			shutdown, finish := context.WithTimeout(context.Background(), 6*time.Second)
			reportRetry(client.DeregisterAndroidReference(shutdown), client.ConnectionProgress().Attempt, emit)
			finish()
			return nil
		case report := <-smsEvents.Reports:
			store.report(report)
		case invite := <-incoming:
			if invite.Call == nil {
				continue
			}
			emit(event{Kind: "voice", State: "ringing"})
			persistIMSCall(emit, "ringing", invite.Call.ID(), invite.FromNumber, invite.ReceivedAt)
			if state := invite.Call.State(); state == voice.CallStateEnded || state == voice.CallStateFailed {
				persistIMSCall(emit, "ended", invite.Call.ID(), "", time.Now())
				emit(event{Kind: "voice-ended"})
				continue
			}
			if os.Getenv("ZTE_WFC_VOICE_REJECT") == "1" {
				callCtx, done := context.WithTimeout(ctx, 4*time.Second)
				err := invite.Call.Reject(callCtx, 486, "Busy Here")
				done()
				if err == nil {
					emit(event{Kind: "voice", State: "rejected"})
					persistIMSCall(emit, "rejected", invite.Call.ID(), "", time.Now())
				}
			}
		case call := <-callEvents:
			if call.State == voice.CallStateEnded || call.State == voice.CallStateFailed {
				emit(event{Kind: "voice-ended"})
				persistIMSCall(emit, "ended", call.CallID, "", call.At)
			}
		case <-check.C:
			if underlay.relay != nil && !client.State().Active {
				return errors.New("relay session disconnected")
			}
			if recovered == nil && client.Registration().Registered && recovery.due(line, time.Now()) {
				result := make(chan time.Duration, 1)
				recovered = result
				attempt := client.ConnectionProgress().Attempt
				send.Go(func() {
					refresh, done := context.WithTimeout(ctx, 12*time.Second)
					defer done()
					err := client.RefreshAndroidReference(refresh)
					state := "refresh-succeeded"
					if err != nil {
						state = "refresh-failed"
					}
					pause := reportRetry(err, attempt, emit)
					emit(event{Kind: "downlink", State: state})
					result <- pause
				})
			}
		case pause := <-recovered:
			recovery.completed(time.Now(), pause)
			recovered = nil
		case request := <-commands:
			select {
			case transmitting <- struct{}{}:
				attempt := client.ConnectionProgress().Attempt
				send.Go(func() {
					defer func() { <-transmitting }()
					result := sendSMS(ctx, client, store, request, attempt)
					result.Attempt = attempt
					emit(result)
				})
			default:
				emit(event{Kind: "result", ID: request.ID, State: "busy"})
			}
		}
	}
}

func runWFCProbe(ctx context.Context, client *ims.Client, mode string, emit func(event)) {
	report := map[string]any{"state": "wifi", "simReady": true, "ikeAuthenticated": false, "tunnelEstablished": false, "pcscfCount": 0}
	defer func() { emit(event{Kind: "probe", Probe: &report}) }()
	if mode == "tunnel" {
		probe, done := context.WithTimeout(ctx, 34*time.Second)
		defer done()
		err := client.ProbeAndroidReferenceTunnel(probe, func(info tunnel.Info, stack *ipsectransport.Netstack) {
			peers := info.PCSCFAddresses()
			report["state"], report["ikeAuthenticated"], report["tunnelEstablished"], report["pcscfCount"] = "tunnel", true, true, len(peers)
			if stack == nil {
				return
			}
			for _, peer := range peers[:min(3, len(peers))] {
				if code := wfcProbeSIP(probe, stack, peer); code > 0 {
					report["state"], report["sipStatus"] = "sip", code
					return
				}
			}
		})
		if err != nil {
			progress := client.ConnectionProgress()
			if progress.Stage != "epdg_resolve" && !report["tunnelEstablished"].(bool) {
				report["state"] = "authentication"
			}
			if progress.LastFailure != nil {
				report["failure"] = progress.LastFailure.Code
			}
			if errors.Is(err, context.DeadlineExceeded) {
				report["timeout"] = true
			}
		}
		return
	}

	connect, done := context.WithTimeout(ctx, 60*time.Second)
	err := client.Connect(connect)
	done()
	progress := client.ConnectionProgress()
	if err != nil {
		report["state"], report["imsError"] = "authentication", true
		if strings.HasPrefix(string(progress.Stage), "ims_") {
			report["state"], report["ikeAuthenticated"], report["tunnelEstablished"] = "tunnel", true, true
		}
		if progress.LastFailure != nil {
			report["failure"] = progress.LastFailure.Code
		}
		var response *sip.ResponseError
		if errors.As(err, &response) {
			report["imsRegister"] = response.StatusCode
		}
		return
	}
	if client.Registration().Registered {
		report["state"], report["ikeAuthenticated"], report["tunnelEstablished"] = "registered", true, true
		report["imsAKA"], report["imsProtectedTCP"], report["imsBinding"], report["imsRegister"] = true, true, true, 200
		shutdown, finish := context.WithTimeout(context.WithoutCancel(ctx), 6*time.Second)
		if client.DeregisterAndroidReference(shutdown) == nil {
			report["imsDeregister"] = 200
		}
		finish()
	}
}

type wfcProbeTransport interface {
	LocalAddr() net.Addr
	WritePacket(context.Context, []byte) error
	ReadPacket(context.Context) ([]byte, net.Addr, error)
	Close() error
}

func wfcProbeSIP(ctx context.Context, stack *ipsectransport.Netstack, peer net.IP) int {
	for _, protocol := range []string{"udp", "tcp"} {
		probe, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		var conn wfcProbeTransport
		var err error
		if protocol == "udp" {
			conn, err = stack.DialUDP(probe, ipsectransport.UDPConfig{RemoteIP: peer, RemotePort: 5060})
		} else {
			conn, err = stack.DialTCP(probe, ipsectransport.TCPConfig{RemoteIP: peer, RemotePort: 5060})
		}
		var code int
		if err == nil {
			code = wfcOptions(probe, conn, peer, protocol)
			_ = conn.Close()
		}
		cancel()
		if code > 0 {
			return code
		}
	}
	return 0
}

func wfcOptions(ctx context.Context, conn wfcProbeTransport, peer net.IP, protocol string) int {
	var entropy [12]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return 0
	}
	tag := hex.EncodeToString(entropy[:])
	host := peer.String()
	if peer.To4() == nil {
		host = "[" + host + "]"
	}
	uri := "sip:" + host
	message := fmt.Sprintf("OPTIONS %s SIP/2.0\r\nVia: SIP/2.0/%s %s;branch=z9hG4bK%s;rport\r\nMax-Forwards: 0\r\nFrom: <sip:anonymous@anonymous.invalid>;tag=%s\r\nTo: <%s>\r\nCall-ID: %s@zte-u30air\r\nCSeq: 1 OPTIONS\r\nContent-Length: 0\r\n\r\n",
		uri, strings.ToUpper(protocol), conn.LocalAddr(), tag, tag, uri, tag)
	if err := conn.WritePacket(ctx, []byte(message)); err != nil {
		return 0
	}
	response, _, err := conn.ReadPacket(ctx)
	if err != nil {
		return 0
	}
	firstLine, _, _ := strings.Cut(string(response[:min(len(response), 1024)]), "\n")
	fields := strings.Fields(firstLine)
	if len(fields) >= 2 && fields[0] == "SIP/2.0" {
		if code, err := strconv.Atoi(fields[1]); err == nil && code >= 200 && code < 700 {
			return code
		}
	}
	return 0
}

func persistIMSCall(emit func(event), state, id, number string, at time.Time) {
	if id == "" {
		return
	}
	key := sha256.Sum256([]byte(id))
	if at.IsZero() {
		at = time.Now()
	}
	payload, err := json.Marshal(struct {
		ID, State, Number string
		At                int64
	}{hex.EncodeToString(key[:]), state, number, at.UnixMilli()})
	if err != nil {
		return
	}
	record := json.RawMessage(payload)
	emit(event{Kind: "native-call", Call: &record})
}

func publishSession(ctx context.Context, client *ims.Client, events *ims.Events, emit func(event), external bool, transport string) {
	heartbeat := time.NewTicker(4 * time.Second)
	defer heartbeat.Stop()
	var last event
	var published time.Time
	var lastBinding string
	for {
		progress := client.ConnectionProgress()
		state := client.State()
		snapshot := event{Kind: "state", State: "connecting", Attempt: progress.Attempt, Stage: string(progress.Stage)}
		if progress.LastFailure != nil && progress.LastFailure.Attempt == progress.Attempt {
			snapshot.Failure = progress.LastFailure.Code
		}
		registration := client.Registration()
		if state.Active && registration.Registered {
			snapshot.State, snapshot.Tunnel = "ready", true
			if external {
				binding := "number-not-reported"
				if registration.MSISDNAmbiguous {
					binding = "multiple-numbers"
				} else if registration.MSISDN != "" {
					binding = "number-associated"
				}
				if binding != lastBinding {
					emit(event{Kind: "binding", State: binding, Stage: transport})
					lastBinding = binding
				}
			}
		} else if progress.Status == ims.ProgressRunning {
			switch string(progress.Stage) {
			case "ims_transport", "ims_registration_slot", "ims_register_challenge", "ims_aka",
				"ims_ipsec", "ims_register_final", "ims_starting":
				snapshot.Tunnel = true
			}
		}
		if snapshot.State != "ready" {
			lastBinding = ""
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

func reportRetry(err error, attempt uint64, emit func(event)) time.Duration {
	if delay, ok := registration.RetryAfterDelay(err); ok {
		emit(event{Kind: "state", State: "connecting", Retry: int(delay / time.Second), Attempt: attempt})
		return delay
	}
	return 0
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
