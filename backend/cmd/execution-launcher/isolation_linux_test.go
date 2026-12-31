package main

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLauncherIsolation(t *testing.T) {
	if os.Getpid() != 1 {
		t.Skip("run the Linux test binary as PID 1 in an isolated container")
	}
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	address := &net.UnixAddr{Name: filepath.Join(t.TempDir(), "control.sock"), Net: "unix"}
	listener, err := net.ListenUnix("unix", address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	connection, err := net.DialUnix("unix", nil, address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	raw, err := connection.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var descriptor string
	var flags int
	var flagErr error
	if err = raw.Control(func(fd uintptr) {
		descriptor = strconv.FormatUint(uint64(fd), 10)
		flags, flagErr = unix.FcntlInt(fd, unix.F_GETFD, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if flagErr != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("expected close-on-exec socket, flags=%d: %v", flags, flagErr)
	}
	child := exec.Command("/bin/sh", "-ec", `
		result=0
		if readlink /proc/1/root >/dev/null 2>&1; then echo 'supervisor root accessible'; result=1; fi
		if readlink "/proc/1/fd/$1" >/dev/null 2>&1; then echo 'supervisor socket descriptor accessible'; result=1; fi
		if ( : < /proc/1/mem ) 2>/dev/null; then echo 'supervisor memory can be opened'; result=1; fi
		for fd in /proc/self/fd/*; do
			case "$(readlink "$fd")" in socket:*) echo 'child inherited socket'; result=1 ;; esac
		done
		exit "$result"
	`, "isolation-check", descriptor)
	if output, childErr := child.CombinedOutput(); childErr != nil {
		t.Fatalf("child isolation check: %v\n%s", childErr, output)
	}
}

func TestLauncherRuntimeGate(t *testing.T) {
	err := isolateLauncher()
	if os.Getpid() != 1 || os.Getenv("COYOTE_TEST_ISOLATION_DENIED") != "" {
		if err == nil {
			t.Fatal("runtime accepted without supervisor isolation")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestLauncherSignalingCapabilities(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		capabilities  unix.CapUserData
		wantRejection bool
	}{
		{name: "no capabilities"},
		{name: "UID change with effective kill", capabilities: unix.CapUserData{Permitted: 1<<unix.CAP_SETUID | 1<<unix.CAP_KILL, Effective: 1<<unix.CAP_SETUID | 1<<unix.CAP_KILL}},
		{name: "UID change without effective kill", capabilities: unix.CapUserData{Permitted: 1<<unix.CAP_SETUID | 1<<unix.CAP_KILL, Effective: 1 << unix.CAP_SETUID}, wantRejection: true},
		{name: "permitted UID change without kill", capabilities: unix.CapUserData{Permitted: 1 << unix.CAP_SETUID}, wantRejection: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if err := checkSignalingCapabilities(scenario.capabilities); (err != nil) != scenario.wantRejection {
				t.Fatalf("unexpected capability check result: %v", err)
			}
		})
	}
}

func TestLauncherCapabilityBoundary(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		capability uintptr
		readErr    error
		wantError  bool
	}{
		{"normal capability", unix.CAP_NET_RAW, nil, false},
		{"ptrace", unix.CAP_SYS_PTRACE, nil, true},
		{"unknown capability", 41, nil, true},
		{"read failure", unix.CAP_CHOWN, unix.EPERM, true},
		{"cannot check ptrace", unix.CAP_SYS_PTRACE, unix.EINVAL, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			err := checkCapabilityBoundary(func(capability uintptr) (int, error) {
				switch {
				case capability == scenario.capability:
					return 1, scenario.readErr
				case capability > 41:
					return 0, unix.EINVAL
				default:
					return 0, nil
				}
			})
			if (err != nil) != scenario.wantError || (scenario.readErr != nil && !errors.Is(err, scenario.readErr)) {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
