package powerkey

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	keypadName   = "gpio-keys"
	wakeLockName = "zte-u30air-key-"

	evSyn         = 0
	evKey         = 1
	synDropped    = 3
	keyVolumeDown = 114
	keyVolumeUp   = 115
	keyPower      = 116
	keyHelp       = 138
	busVirtual    = 6

	evIOCGrab     = 0x40044590
	evIOCGKey     = 0x80124518 // Current key state through key code 143.
	evIOCSClockID = 0x400445a0
	uiDevCreate   = 0x5501
	uiDevSetup    = 0x405c5503
	uiSetEvBit    = 0x40045564
	uiSetKeyBit   = 0x40045565
)

// input_event uses two 64-bit timeval fields on the arm64 Android ABI.
const eventSize = 24

type uinputSetup struct {
	Bus, Vendor, Product, Version uint16
	Name                          [80]byte
	ForceFeedbackEffects          uint32
}

// Run takes over the U30 Air keypad while the service is running. Closing the
// physical fd releases the grab, so Android regains the original keypad on exit.
func (c *Control) Run(ctx context.Context) error {
	path, err := findKeypad()
	if err != nil {
		return err
	}
	virtual, err := openVirtualKeypad()
	if err != nil {
		return err
	}
	defer unix.Close(virtual)
	keypad, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(keypad)
	if err := unix.IoctlSetPointerInt(keypad, evIOCSClockID, unix.CLOCK_MONOTONIC); err != nil {
		return fmt.Errorf("set keypad clock: %w", err)
	}
	cancelFD, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return err
	}
	defer unix.Close(cancelFD)
	var cancelled sync.WaitGroup
	cancelled.Add(1)
	stop := context.AfterFunc(ctx, func() {
		defer cancelled.Done()
		_, _ = unix.Write(cancelFD, binary.LittleEndian.AppendUint64(nil, 1))
	})
	defer func() {
		if !stop() {
			cancelled.Wait()
		}
	}()

	if err := unix.IoctlSetInt(keypad, evIOCGrab, 1); err != nil {
		return fmt.Errorf("grab %s: %w", path, err)
	}
	c.setActive(true)
	defer c.setActive(false)
	log.Printf("机身按键已启用：%s，电源键持续按住 %s 重启", path, restartHold)
	poll := []unix.PollFd{{Fd: int32(keypad), Events: unix.POLLIN}, {Fd: int32(cancelFD), Events: unix.POLLIN}}
	var power, secondary keyPress
	var taps powerTaps
	defer func() {
		power.release(keyPower)
		secondary.release(keyHelp)
	}()

	for ctx.Err() == nil {
		timeout := -1
		for _, press := range []keyPress{power, secondary} {
			if press.deadline == 0 {
				continue
			}
			remaining, err := untilRestart(press.deadline)
			if err != nil {
				return err
			}
			millis := int(max(0, (remaining+time.Millisecond-1)/time.Millisecond))
			if timeout == -1 || millis < timeout {
				timeout = millis
			}
		}
		if _, err := unix.Poll(poll, timeout); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if poll[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return errors.New("device keypad disconnected")
		}
		if poll[0].Revents&unix.POLLIN != 0 {
			var raw [eventSize]byte
			for {
				n, err := unix.Read(keypad, raw[:])
				if errors.Is(err, unix.EAGAIN) {
					break
				}
				if errors.Is(err, unix.EINTR) {
					continue
				}
				if err != nil {
					return err
				}
				if n != eventSize {
					return errors.New("incomplete device keypad event")
				}
				kind := binary.LittleEndian.Uint16(raw[16:])
				code := binary.LittleEndian.Uint16(raw[18:])
				value := binary.LittleEndian.Uint32(raw[20:])
				if kind == evSyn && code == synDropped {
					return errors.New("U30 Air keypad event queue overflow")
				}
				if kind != evKey {
					continue
				}
				switch code {
				case keyPower:
					at := eventTime(raw[:])
					passTap := true
					if value == 0 && power.mode == reboot && !power.fired && releasedAfter(at-power.at) == tap {
						passTap = taps.forward(at, c.Status().BlockSIMSwitch)
					}
					err = handleKey(ctx, virtual, code, value, at, &power, reboot, passTap)
				case keyHelp:
					err = handleKey(ctx, virtual, code, value, eventTime(raw[:]), &secondary, c.Status().Secondary, true)
				case keyVolumeDown, keyVolumeUp:
					err = sendKeys(virtual, code, value)
				}
				if err != nil {
					return err
				}
			}
		}

		for _, key := range []struct {
			code  uint16
			press *keyPress
		}{{keyPower, &power}, {keyHelp, &secondary}} {
			if key.press.deadline == 0 {
				continue
			}
			remaining, err := untilRestart(key.press.deadline)
			if err != nil {
				return err
			}
			if remaining > 0 {
				continue
			}
			key.press.deadline = 0
			held, err := keyHeld(keypad, key.code)
			if err != nil {
				return err
			}
			if held {
				key.press.fired = true
				requestPower(ctx, restart)
				key.press.releaseWake(key.code)
			}
		}
	}
	return nil
}

type keyPress struct {
	mode       keyMode
	at         time.Duration
	deadline   time.Duration
	fired      bool
	wakeLocked bool
}

func (p *keyPress) releaseWake(code uint16) {
	if p.wakeLocked {
		_ = writeWakeLock("/sys/power/wake_unlock", fmt.Sprintf("%s%d", wakeLockName, code))
		p.wakeLocked = false
	}
}

func (p *keyPress) release(code uint16) {
	p.releaseWake(code)
	*p = keyPress{}
}

func handleKey(ctx context.Context, virtual int, code uint16, value uint32, at time.Duration, press *keyPress, mode keyMode, passTap bool) error {
	if value == 1 && press.mode == "" {
		press.mode, press.at = mode, at
		if mode == reboot {
			press.deadline = at + restartHold
			// Keep the screen-off device awake through the long-press deadline.
			press.wakeLocked = writeWakeLock("/sys/power/wake_lock", fmt.Sprintf("%s%d 7000000000", wakeLockName, code)) == nil
		}
	}
	if press.mode == "" {
		return nil
	}

	if value != 0 {
		return nil
	}
	defer press.release(code)
	if press.mode != reboot || press.fired {
		return nil
	}
	if code == keyPower {
		action := releasedAfter(at - press.at)
		if action == tap {
			if passTap {
				return sendKeys(virtual, code, 1, 0)
			}
			return nil
		}
		requestPower(ctx, action)
	} else if at-press.at >= restartHold {
		requestPower(ctx, restart)
	}
	return nil
}

func eventTime(raw []byte) time.Duration {
	seconds := binary.LittleEndian.Uint64(raw)
	micros := binary.LittleEndian.Uint64(raw[8:])
	return time.Duration(seconds)*time.Second + time.Duration(micros)*time.Microsecond
}

func untilRestart(restartAt time.Duration) (time.Duration, error) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &now); err != nil {
		return 0, err
	}
	return restartAt - time.Duration(now.Nano()), nil
}

func requestPower(ctx context.Context, action powerAction) {
	var name string
	var command *exec.Cmd
	switch action {
	case shutdown:
		name = "关机"
		command = exec.CommandContext(ctx, "/system/bin/svc", "power", "shutdown")
	case restart:
		name = "重启"
		command = exec.CommandContext(ctx, "/system/bin/reboot")
	default:
		return
	}
	log.Printf("电源键触发%s", name)
	if output, err := command.CombinedOutput(); err != nil {
		log.Printf("电源键%s失败：%v %s", name, err, strings.TrimSpace(string(output)))
	}
}

func findKeypad() (string, error) {
	const inputClass = "/sys/class/input"
	entries, err := os.ReadDir(inputClass)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "event") {
			continue
		}
		name, err := os.ReadFile(filepath.Join(inputClass, entry.Name(), "device", "name"))
		if err == nil && strings.TrimSpace(string(name)) == keypadName {
			device, err := filepath.EvalSymlinks(filepath.Join(inputClass, entry.Name(), "device"))
			if err == nil && strings.HasPrefix(device, "/sys/devices/platform/gpio-keys/") {
				const keys = "/sys/firmware/devicetree/base/gpio-keys/"
				power, _ := os.ReadFile(keys + "key-power/linux,code")
				secondary, _ := os.ReadFile(keys + "key-wifiswitch/linux,code")
				if len(power) == 4 && len(secondary) == 4 &&
					binary.BigEndian.Uint32(power) == keyPower && binary.BigEndian.Uint32(secondary) == keyHelp {
					return filepath.Join("/dev/input", entry.Name()), nil
				}
			}
		}
	}
	return "", errors.New("U30 Air physical keypad not found")
}

func openVirtualKeypad() (int, error) {
	fd, err := unix.Open("/dev/uinput", unix.O_WRONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if err := setupVirtualKeypad(fd); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("create virtual keypad: %w", err)
	}
	return fd, nil
}

func setupVirtualKeypad(fd int) error {
	if err := unix.IoctlSetInt(fd, uiSetEvBit, evKey); err != nil {
		return err
	}
	for _, key := range []int{keyPower, keyVolumeDown, keyVolumeUp, keyHelp} {
		if err := unix.IoctlSetInt(fd, uiSetKeyBit, key); err != nil {
			return err
		}
	}
	setup := uinputSetup{Bus: busVirtual, Version: 1}
	// Reuse the stock key layout so Android preserves the WAKE flags.
	copy(setup.Name[:], keypadName)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uiDevSetup, uintptr(unsafe.Pointer(&setup))); errno != 0 {
		return errno
	}
	return unix.IoctlSetInt(fd, uiDevCreate, 0)
}

func keyHeld(fd int, code uint16) (bool, error) {
	var keys [18]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), evIOCGKey, uintptr(unsafe.Pointer(&keys))); errno != 0 {
		return false, errno
	}
	return keys[code/8]&(1<<(code%8)) != 0, nil
}

func sendKeys(fd int, code uint16, values ...uint32) error {
	var events [4 * eventSize]byte
	for i, value := range values {
		offset := i * 2 * eventSize
		binary.LittleEndian.PutUint16(events[offset+16:], evKey)
		binary.LittleEndian.PutUint16(events[offset+18:], code)
		binary.LittleEndian.PutUint32(events[offset+20:], value)
		// A zero-filled EV_SYN / SYN_REPORT follows each key event.
	}
	size := len(values) * 2 * eventSize
	n, err := unix.Write(fd, events[:size])
	if err == nil && n != size {
		return errors.New("incomplete virtual keypad write")
	}
	return err
}

func writeWakeLock(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = file.WriteString(value)
	return err
}
