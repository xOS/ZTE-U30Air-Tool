package sshserver

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func testSSHSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestSSHAuthenticationAndStartup(t *testing.T) {
	shellPath := "/bin/sh"
	if runtime.GOOS == "android" {
		shellPath = "/system/bin/sh"
	}
	manager := &Server{dir: t.TempDir(), shell: shellPath}
	manager.Initialize()
	t.Cleanup(manager.Shutdown)
	if _, err := manager.Route(map[string]any{"action": "start"}); err == nil {
		t.Fatal("started SSH without credentials")
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	key, authority := testSSHSigner(t), testSSHSigner(t)
	certificate := func(source string) ssh.Signer {
		t.Helper()
		cert := &ssh.Certificate{
			Key: key.PublicKey(), CertType: ssh.UserCert, ValidPrincipals: []string{"root"},
			ValidAfter: uint64(time.Now().Add(-time.Minute).Unix()), ValidBefore: uint64(time.Now().Add(time.Minute).Unix()),
			Permissions: ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}},
		}
		if source != "" {
			cert.Permissions.CriticalOptions = map[string]string{"source-address": source}
		}
		if err := cert.SignCert(rand.Reader, authority); err != nil {
			t.Fatal(err)
		}
		signer, err := ssh.NewCertSigner(cert, key)
		if err != nil {
			t.Fatal(err)
		}
		return signer
	}
	cfg := map[string]any{"action": "save", "port": port, "autoStart": true, "sshPassword": "temporary-test-password",
		"authorizedKeys": string(ssh.MarshalAuthorizedKey(key.PublicKey())),
		"trustedCA":      string(ssh.MarshalAuthorizedKey(authority.PublicKey()))}
	if _, err := manager.Route(cfg); err != nil {
		t.Fatal(err)
	}
	state, err := manager.Route(map[string]any{"action": "start"})
	if err != nil {
		t.Fatal(err)
	}
	address := fmt.Sprintf("127.0.0.1:%d", port)
	hostKey := manager.host.PublicKey()
	dial := func(user string, method ...ssh.AuthMethod) (*ssh.Client, error) {
		return ssh.Dial("tcp", address, &ssh.ClientConfig{User: user, Auth: method,
			HostKeyCallback: ssh.FixedHostKey(hostKey), Timeout: 3 * time.Second})
	}
	for _, method := range []ssh.AuthMethod{
		ssh.Password("temporary-test-password"),
		ssh.KeyboardInteractive(func(_, _ string, questions []string, echo []bool) ([]string, error) {
			if len(questions) != 1 || len(echo) != 1 || echo[0] {
				return nil, fmt.Errorf("incorrect password challenge")
			}
			return []string{"temporary-test-password"}, nil
		}),
		ssh.PublicKeys(key), ssh.PublicKeys(certificate("127.0.0.1/32")),
	} {
		client, err := dial("root", method)
		if err != nil {
			t.Fatal(err)
		}
		session, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if out, err := session.Output("printf 'zte ssh'"); err != nil || string(out) != "zte ssh" {
			t.Fatalf("SSH output = %q, %v", out, err)
		}
		_ = client.Close()
	}
	client, err := dial("root", ssh.Password("temporary-test-password"))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	terminal, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	if err := terminal.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var terminalOutput bytes.Buffer
	terminal.Stdout = &terminalOutput
	terminalInput, err := terminal.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := terminal.Start("test -t 0 && test -t 1 && read -r line && stty size"); err != nil {
		t.Fatal(err)
	}
	if err := terminal.WindowChange(43, 112); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(terminalInput, "continue"); err != nil {
		t.Fatal(err)
	}
	if err := terminal.Wait(); err != nil || !bytes.Contains(terminalOutput.Bytes(), []byte("43 112")) {
		t.Fatalf("SSH interactive terminal did not apply the new size: %q, %v", terminalOutput.String(), err)
	}
	shell, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer shell.Close()
	input, err := shell.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := shell.Start("read -r line"); err != nil {
		t.Fatal(err)
	}
	files, err := sftp.NewClient(client)
	if err != nil {
		t.Fatalf("SFTP with an active SSH shell on the same connection: %v", err)
	}
	defer files.Close()
	filePath := filepath.Join(manager.dir, "sftp-test")
	file, err := files.Create(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("zte sftp")); err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	reopenedFile, err := files.Open(filePath)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reopenedFile)
	_ = reopenedFile.Close()
	if err != nil || string(data) != "zte sftp" {
		t.Fatalf("SFTP read = %q, %v", data, err)
	}
	for _, test := range []struct {
		user string
		auth []ssh.AuthMethod
	}{
		{"root", nil},
		{"root", []ssh.AuthMethod{ssh.Password("wrong-password")}},
		{"other", []ssh.AuthMethod{ssh.PublicKeys(key)}},
		{"root", []ssh.AuthMethod{ssh.PublicKeys(certificate("192.0.2.0/24"))}},
	} {
		if client, err := dial(test.user, test.auth...); err == nil {
			_ = client.Close()
			t.Fatal("an invalid SSH login was accepted")
		}
	}
	manager.Shutdown()
	reopened := &Server{dir: manager.dir, shell: manager.shell}
	reopened.Initialize()
	t.Cleanup(reopened.Shutdown)
	status, err := reopened.Route(map[string]any{})
	if err != nil || status["running"] != true || status["fingerprint"] != state["fingerprint"] {
		t.Fatalf("startup did not restore SSH and the original host key: %v, %v", status, err)
	}
}
