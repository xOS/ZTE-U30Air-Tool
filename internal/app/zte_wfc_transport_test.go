package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

func TestWFCIKEValidatesTheTransportResponse(t *testing.T) {
	if host := carrierEPDG("46003"); host != "epdg.epc.mnc003.mcc460.pub.3gppnetwork.org" {
		t.Fatalf("incorrect home operator gateway: %s", host)
	}
	target := netip.MustParseAddrPort("192.0.2.1:4500")
	packet, spi, err := wfcIKERequest(netip.MustParseAddrPort("192.0.2.2:4500"), target)
	received, _ := wfcIKEResponse(packet, spi, 4500)
	if err != nil || received {
		t.Fatalf("initiator packet was accepted as a gateway response: %v", err)
	}
	packet[4+19] = 0x20
	valid, notify := wfcIKEResponse(packet, spi, 4500)
	wrongSPI, _ := wfcIKEResponse(packet, make([]byte, 8), 4500)
	truncated, _ := wfcIKEResponse(packet[:len(packet)-1], spi, 4500)
	if !valid || notify != 0 || wrongSPI || truncated {
		t.Fatal("response verification did not check the initiator SPI and packet length")
	}
	reply := append(bytes.Clone(packet[:32]), 0, 0, 0, 8, 0, 0, 0, 14)
	reply[4+16] = 41
	binary.BigEndian.PutUint32(reply[4+24:], 36)
	if valid, notify := wfcIKEResponse(reply, spi, 4500); !valid || notify != 14 {
		t.Fatalf("lost NO_PROPOSAL_CHOSEN response: valid=%v notify=%d", valid, notify)
	}
}

func TestWFCVerificationIsPersistedForTheActiveProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sim-data.json")
	u := webUI{simDataPath: path}
	const profile, other = "active-profile-hash", "another-profile-hash"
	if err := u.recordWFCVerification(0, profile, true, object{
		"state": "tunnel", "ikeAuthenticated": true, "tunnelEstablished": true,
		"imsRegister": 200, "imsBinding": true, "imsDeregister": 200,
	}); err != nil {
		t.Fatal(err)
	}
	if err := u.recordWFCVerification(0, profile, false, object{"state": "wifi"}); err != nil {
		t.Fatal(err)
	}
	reopened := webUI{simDataPath: path}
	history := reopened.wfcVerification(0, profile)
	registration, ok := history["registration"].(*wfcProbeReport)
	if !ok || registration == nil || !registration.IMSBinding || registration.IMSStatus != 200 ||
		registration.IMSDeregister != 200 || !registration.TunnelEstablished {
		t.Fatalf("independent registration history lost after reopen: %v", history)
	}
	tunnel, ok := history["tunnel"].(*wfcProbeReport)
	if !ok || tunnel == nil || tunnel.WiFiReached || tunnel.TunnelEstablished {
		t.Fatalf("failed latest tunnel check was not recorded: %v", history)
	}
	if reopened.wfcVerification(0, other) != nil || reopened.wfcVerification(1, profile) != nil {
		t.Fatal("verification report was exposed under a different profile or slot")
	}
}

func TestWFCIKEProposalTransformLengths(t *testing.T) {
	proposal := wfcIKEProposal()
	if n := binary.BigEndian.Uint16(proposal[2:4]); int(n) != len(proposal) || proposal[7] != 14 {
		t.Fatalf("unexpected proposal length or transform count: %d, %d", n, proposal[7])
	}
	transforms := proposal[8:]
	for i := 0; i < 14; i++ {
		if len(transforms) < 8 {
			t.Fatalf("truncated transform %d", i)
		}
		n := int(binary.BigEndian.Uint16(transforms[2:4]))
		if n < 8 || n > len(transforms) || (i == 13 && transforms[0] != 0) || (i < 13 && transforms[0] != 3) {
			t.Fatalf("malformed transform %d", i)
		}
		if i < 3 && (n != 12 || transforms[4] != 1 || binary.BigEndian.Uint16(transforms[10:12]) != uint16(128+64*i)) {
			t.Fatalf("incorrect AES transform %d", i)
		}
		transforms = transforms[n:]
	}
	if len(transforms) != 0 {
		t.Fatal("unexpected trailing transform data")
	}
}

func TestWFCIMSProbeUsesSIPOptionsOnly(t *testing.T) {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = socket.SetDeadline(deadline)
	seen := make(chan string, 1)
	go func() {
		buffer := make([]byte, 2048)
		n, peer, err := socket.ReadFromUDP(buffer)
		if err != nil {
			seen <- ""
			return
		}
		seen <- string(buffer[:n])
		_, _ = socket.WriteToUDP([]byte("SIP/2.0 200 OK\r\nContent-Length: 0\r\n\r\n"), peer)
	}()
	addr := socket.LocalAddr().(*net.UDPAddr).AddrPort()
	if code := wfcSIPOptions(ctx, nil, addr.Addr(), addr, "udp"); code != 200 {
		t.Fatalf("SIP response status = %d", code)
	}
	if packet := <-seen; !strings.HasPrefix(packet, "OPTIONS sip:127.0.0.1 SIP/2.0\r\n") || !strings.Contains(packet, "\r\nMax-Forwards: 0\r\n") {
		t.Fatalf("unexpected P-CSCF probe: %q", packet)
	}
}

func TestWFCProxyConfigurationsOnlyReturnPublicFields(t *testing.T) {
	u := webUI{zteB14: true, simDataPath: filepath.Join(t.TempDir(), "sim-data.json")}
	view, err := u.wfcTransport(t.Context(), object{"action": "save", "name": "fixture", "url": "socks5://192.0.2.2:1080",
		"username": "user", "proxyPassword": "test-password"})
	if err != nil || nested(view, "profiles.fixture.passwordSet") != true || nested(view, "profiles.fixture.password") != nil || nested(view, "profiles.fixture.proxyPassword") != nil {
		t.Fatalf("proxy profile was not saved and redacted: %v (%v)", view, err)
	}
	info, err := os.Stat(u.simDataPath + ".wfc-proxies")
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("proxy profile does not have private file permissions: %v (%v)", info, err)
	}
	if _, err := u.wfcTransport(t.Context(), object{"action": "save", "name": "fixture", "url": "socks5://192.0.2.3:1080",
		"username": "user", "keepPassword": true}); err == nil {
		t.Fatal("proxy password was silently reused for a changed address")
	}
}

func TestWFCUsesAuthenticatedSOCKS5UDP(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	_ = relay.SetDeadline(time.Now().Add(4 * time.Second))
	go func() {
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			request := make([]byte, 3)
			if _, err := io.ReadFull(conn, request); err != nil || !bytes.Equal(request, []byte{5, 1, 2}) {
				conn.Close()
				return
			}
			_, _ = conn.Write([]byte{5, 2})
			auth := make([]byte, 6)
			if _, err := io.ReadFull(conn, auth); err != nil || !bytes.Equal(auth, []byte{1, 1, 'u', 2, 'p', 'w'}) {
				_, _ = conn.Write([]byte{1, 1})
				conn.Close()
				continue
			}
			_, _ = conn.Write([]byte{1, 0})
			association := make([]byte, 10)
			if _, err := io.ReadFull(conn, association); err != nil || association[1] != 3 {
				conn.Close()
				return
			}
			port := uint16(relay.LocalAddr().(*net.UDPAddr).Port)
			_, _ = conn.Write(binary.BigEndian.AppendUint16([]byte{5, 0, 0, 1, 127, 0, 0, 1}, port))
			packet := make([]byte, 256)
			if n, from, err := relay.ReadFrom(packet); err == nil {
				_, _ = relay.WriteTo(packet[:n], from)
			}
			conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	proxy := wfcProxy{Address: listener.Addr().String(), Username: "u", Password: "no"}
	target := netip.MustParseAddrPort("192.0.2.1:4500")
	if conn, err := openWFCSOCKS(ctx, &net.Dialer{}, proxy, target); err == nil {
		conn.Close()
		t.Fatal("SOCKS5 accepted an incorrect password")
	}
	proxy.Password = "pw"
	conn, err := openWFCSOCKS(ctx, &net.Dialer{}, proxy, target)
	checkWFCDatagram(t, ctx, conn, err)
}

func TestWFCUsesAuthenticatedCONNECTUDP(t *testing.T) {
	target, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	go func() {
		packet := make([]byte, 1024)
		if n, from, err := target.ReadFrom(packet); err == nil {
			_, _ = target.WriteTo(packet[:n], from)
		}
	}()
	endpoint, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	identity := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	crt, err := x509.CreateCertificate(rand.Reader, identity, identity, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(crt)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	expectedPath := "/.well-known/masque/udp/127.0.0.1/" + fmt.Sprint(target.LocalAddr().(*net.UDPAddr).Port) + "/"
	srv := http3.Server{TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{crt}, PrivateKey: key}}, NextProtos: []string{http3.NextProtoH3}},
		QUICConfig: &quic.Config{EnableDatagrams: true}, EnableDatagrams: true,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("u:pw")) {
				w.WriteHeader(http.StatusProxyAuthRequired)
				return
			}
			if r.Method != http.MethodConnect || r.Proto != "connect-udp" || r.URL.EscapedPath() != expectedPath ||
				r.Header.Get(http3.CapsuleProtocolHeader) != "?1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			peer, err := net.DialUDP("udp4", nil, target.LocalAddr().(*net.UDPAddr))
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			defer peer.Close()
			_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
			w.Header().Set(http3.CapsuleProtocolHeader, "?1")
			w.WriteHeader(http.StatusOK)
			stream := w.(http3.HTTPStreamer).HTTPStream()
			defer stream.Close()
			datagram, err := stream.ReceiveDatagram(r.Context())
			if err != nil || len(datagram) == 0 || datagram[0] != 0 {
				return
			}
			if _, err := peer.Write(datagram[1:]); err != nil {
				return
			}
			var payload [1024]byte
			if n, err := peer.Read(payload[:]); err == nil {
				// An unregistered context is ignored. Zero can use multiple varint widths.
				_ = stream.SendDatagram([]byte{2, 'x'})
				_ = stream.SendDatagram(append([]byte{0x40, 0}, payload[:n]...))
				_, _ = io.Copy(io.Discard, stream)
			}
		})}
	defer srv.Close()
	go srv.Serve(endpoint)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	proxy := wfcProxy{Address: endpoint.LocalAddr().String(), Username: "u", Password: "no"}
	peer := target.LocalAddr().(*net.UDPAddr).AddrPort()
	peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
	if conn, err := openWFCMASQUE(ctx, &net.Dialer{}, proxy, peer, &tls.Config{RootCAs: roots}); err == nil {
		conn.Close()
		t.Fatal("CONNECT-UDP accepted an incorrect password")
	} else if !strings.Contains(err.Error(), "拒绝凭据") {
		t.Fatalf("CONNECT-UDP fixture failed before authorization: %v", err)
	}
	proxy.Password = "pw"
	conn, err := openWFCMASQUE(ctx, &net.Dialer{}, proxy, peer, &tls.Config{RootCAs: roots})
	checkWFCDatagram(t, ctx, conn, err)
}

func checkWFCDatagram(t *testing.T, ctx context.Context, conn wfcDatagram, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	wire := []byte{0, 0, 0, 0, 'I', 'K', 'E'}
	if _, err := conn.Write(wire); err != nil {
		t.Fatal(err)
	}
	result := make([]byte, 512)
	if n, err := conn.Read(result); err != nil || !bytes.Equal(result[:n], wire) {
		t.Fatalf("UDP payload changed in transit: %v", err)
	}
}
