package main

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func isolateLauncher() error {
	if os.Getpid() != 1 {
		return errors.New("execution launcher needs a private PID namespace")
	}
	privileges, err := unix.PrctlRetInt(unix.PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0)
	if err != nil {
		return fmt.Errorf("read no-new-privileges: %w", err)
	}
	if privileges != 1 {
		return errors.New("execution launcher requires allowPrivilegeEscalation=false")
	}
	if err = checkCapabilityBoundary(func(capability uintptr) (int, error) {
		return unix.PrctlRetInt(unix.PR_CAPBSET_READ, capability, 0, 0, 0)
	}); err != nil {
		return err
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err = unix.Capget(&header, &capabilities[0]); err != nil {
		return fmt.Errorf("read launcher process capabilities: %w", err)
	}
	if err = checkSignalingCapabilities(capabilities[0]); err != nil {
		return err
	}
	if err = unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return fmt.Errorf("protect launcher process: %w", err)
	}
	return nil
}

func checkSignalingCapabilities(capabilities unix.CapUserData) error {
	if capabilities.Permitted&(1<<unix.CAP_SETUID) != 0 && capabilities.Effective&(1<<unix.CAP_KILL) == 0 {
		return errors.New("execution launcher requires effective CAP_KILL when CAP_SETUID is permitted")
	}
	return nil
}

func checkCapabilityBoundary(read func(uintptr) (int, error)) error {
	for capability := uintptr(0); ; capability++ {
		granted, err := read(capability)
		if errors.Is(err, unix.EINVAL) && capability > unix.CAP_SYS_PTRACE {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Linux capability %d: %w", capability, err)
		}
		if granted == 0 {
			continue
		}
		switch capability {
		case unix.CAP_AUDIT_WRITE, unix.CAP_CHOWN, unix.CAP_DAC_OVERRIDE, unix.CAP_FOWNER, unix.CAP_FSETID,
			unix.CAP_KILL, unix.CAP_MKNOD, unix.CAP_NET_BIND_SERVICE, unix.CAP_NET_RAW, unix.CAP_SETFCAP,
			unix.CAP_SETGID, unix.CAP_SETPCAP, unix.CAP_SETUID, unix.CAP_SYS_CHROOT:
		case unix.CAP_SYS_PTRACE:
			return errors.New("execution launcher cannot run with CAP_SYS_PTRACE")
		default:
			return fmt.Errorf("unsupported Linux capability %d for launcher isolation", capability)
		}
	}
}
