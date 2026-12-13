package sshserver

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

const maxSSHSessions = 4

func (s *Server) handleSSH(raw net.Conn) {
	_ = raw.SetDeadline(time.Now().Add(12 * time.Second))
	conn, channels, requests, err := ssh.NewServerConn(raw, s.connectionConfig())
	if err != nil {
		return
	}
	defer conn.Close()
	_ = raw.SetDeadline(time.Time{})
	go ssh.DiscardRequests(requests)
	allowPTY := conn.Permissions == nil
	if !allowPTY {
		_, allowPTY = conn.Permissions.Extensions["permit-pty"]
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slots := make(chan struct{}, maxSSHSessions)
	for incoming := range channels {
		if incoming.ChannelType() != "session" {
			_ = incoming.Reject(ssh.UnknownChannelType, "only session channels are available")
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = incoming.Reject(ssh.ResourceShortage, "too many active sessions")
			continue
		}
		channel, sessionRequests, err := incoming.Accept()
		if err != nil {
			<-slots
			continue
		}
		go func() {
			defer func() { <-slots }()
			s.serveSSHSession(ctx, channel, sessionRequests, allowPTY)
		}()
	}
}

type sshDimensions struct {
	Columns, Rows, PixelWidth, PixelHeight uint32
}

func (size sshDimensions) resize(tty *os.File) error {
	window := unix.Winsize{
		Col: uint16(min(size.Columns, 65535)), Row: uint16(min(size.Rows, 65535)),
		Xpixel: uint16(min(size.PixelWidth, 65535)), Ypixel: uint16(min(size.PixelHeight, 65535)),
	}
	return unix.IoctlSetWinsize(int(tty.Fd()), unix.TIOCSWINSZ, &window)
}

func startTerminal(cmd *exec.Cmd, size sshDimensions) (*os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var started bool
	defer func() {
		if !started {
			master.Close()
		}
	}()
	slaveName, err := terminalSlave(master)
	if err != nil {
		return nil, err
	}
	slave, err := os.OpenFile(slaveName, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	defer slave.Close()
	if err := size.resize(master); err != nil {
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	started = true
	return master, nil
}

func (s *Server) serveSSHSession(parent context.Context, channel ssh.Channel, requests <-chan *ssh.Request, allowPTY bool) {
	ctx, cancel := context.WithCancel(parent)
	defer channel.Close()
	defer cancel()
	terminal := ""
	size := sshDimensions{}
	var process *exec.Cmd
	var tty *os.File
	var result <-chan uint32
	for {
		select {
		case <-ctx.Done():
			return
		case code := <-result:
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
			return
		case req, ok := <-requests:
			if !ok {
				return
			}
			accepted := false
			switch req.Type {
			case "pty-req":
				var args struct {
					Term                                   string
					Columns, Rows, PixelWidth, PixelHeight uint32
					Modes                                  string
				}
				if allowPTY && result == nil && terminal == "" && ssh.Unmarshal(req.Payload, &args) == nil &&
					len(args.Term) <= 64 && args.Term != "" && !strings.ContainsRune(args.Term, 0) {
					terminal = args.Term
					size = sshDimensions{args.Columns, args.Rows, args.PixelWidth, args.PixelHeight}
					accepted = true
				}
			case "window-change":
				var next sshDimensions
				if terminal != "" && ssh.Unmarshal(req.Payload, &next) == nil {
					size = next
					accepted = tty == nil || size.resize(tty) == nil
				}
			case "shell", "exec":
				var arguments struct{ Command string }
				valid := req.Type == "shell" && len(req.Payload) == 0 ||
					req.Type == "exec" && ssh.Unmarshal(req.Payload, &arguments) == nil
				if result == nil && valid {
					var err error
					process, tty, result, err = s.startSSHCommand(ctx, channel, terminal, size, req.Type, arguments.Command)
					accepted = err == nil
				}
			case "subsystem":
				var args struct{ Name string }
				if result == nil && terminal == "" && ssh.Unmarshal(req.Payload, &args) == nil && args.Name == "sftp" {
					server, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory("/"))
					if err == nil {
						done := make(chan uint32, 1)
						result = done
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
						go func() {
							if err := server.Serve(); err != nil && err != io.EOF {
								done <- 1
								return
							}
							done <- 0
						}()
						continue
					}
				}
			case "signal":
				var args struct{ Name string }
				if process != nil && ssh.Unmarshal(req.Payload, &args) == nil {
					signals := map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT,
						"QUIT": syscall.SIGQUIT, "TERM": syscall.SIGTERM}
					if signal := signals[args.Name]; signal != 0 {
						accepted = syscall.Kill(-process.Process.Pid, signal) == nil
					}
				}
			}
			if req.WantReply {
				_ = req.Reply(accepted, nil)
			}
		}
	}
}

func (s *Server) startSSHCommand(ctx context.Context, channel ssh.Channel, terminal string, size sshDimensions,
	requestType, command string) (*exec.Cmd, *os.File, <-chan uint32, error) {
	args := []string{"-i"}
	if requestType == "exec" {
		args = []string{"-c", command}
	}
	cmd := exec.CommandContext(ctx, s.shell, args...)
	cmd.Env = append(os.Environ(), "HOME="+s.dir, "USER="+sshUser, "LOGNAME="+sshUser, "SHELL="+s.shell)
	cmd.Dir = s.dir
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err == syscall.ESRCH {
			return os.ErrProcessDone
		} else {
			return err
		}
	}
	var tty *os.File
	var outputDone <-chan struct{}
	if terminal != "" {
		cmd.Env = append(cmd.Env, "TERM="+terminal)
		var err error
		tty, err = startTerminal(cmd, size)
		if err != nil {
			return nil, nil, nil, err
		}
		drained := make(chan struct{})
		outputDone = drained
		go func() {
			defer close(drained)
			_, _ = io.Copy(channel, tty)
		}()
		go func() {
			_, _ = io.Copy(tty, channel)
		}()
	} else {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdout, cmd.Stderr = channel, channel.Stderr()
		input, err := cmd.StdinPipe()
		if err != nil {
			return nil, nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			_ = input.Close()
			return nil, nil, nil, err
		}
		go func() {
			defer input.Close()
			_, _ = io.Copy(input, channel)
		}()
	}
	done := make(chan uint32, 1)
	go func() {
		err := cmd.Wait()
		if tty != nil {
			select {
			case <-outputDone:
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			_ = tty.Close()
		}
		code := cmd.ProcessState.ExitCode()
		if code < 0 || err != nil && code == 0 {
			code = 1
		}
		done <- uint32(code)
	}()
	return cmd, tty, done, nil
}
