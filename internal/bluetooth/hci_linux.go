//go:build linux

package bluetooth

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const (
	afBluetooth        = 31
	btProtoHCI         = 1
	btProtoL2CAP       = 0
	solBluetooth       = 274
	btSecurity         = 4
	btSecuritySDP      = 0
	ioctlHCIDevUp      = 0x400448c9
	ioctlHCIGetDevInfo = 0x800448d3
	hciFlagUp          = 1 << 0
)

type rawSockaddrHCI struct {
	Family  uint16
	Dev     uint16
	Channel uint16
}

// hciDevInfo matches Linux <bluetooth/hci.h> struct hci_dev_info (92 bytes on ARMv7/64-bit).
type hciDevInfo struct {
	DevID  uint16
	Name   [8]byte
	BDAddr [6]byte
	Flags  uint32
	_      [72]byte
}

func ensureHCIDevUp(devID uint16) error {
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return fmt.Errorf("open AF_BLUETOOTH HCI socket: %w", err)
	}
	defer syscall.Close(fd)

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(ioctlHCIDevUp), uintptr(devID))
	if errno != 0 && errno != syscall.EALREADY {
		return fmt.Errorf("HCIDEVUP hci%d: %w", devID, errno)
	}
	return nil
}

func hciDevIsUp(devID uint16) bool {
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return false
	}
	defer syscall.Close(fd)

	di := hciDevInfo{DevID: devID}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(ioctlHCIGetDevInfo), uintptr(unsafe.Pointer(&di)))
	return errno == 0 && (di.Flags&hciFlagUp) != 0
}

func openMgmtSocket() (int, error) {
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return -1, fmt.Errorf("open AF_BLUETOOTH HCI socket: %w", err)
	}
	sa := rawSockaddrHCI{
		Family:  afBluetooth,
		Dev:     hciDevNone,
		Channel: hciChannelControl,
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_BIND,
		uintptr(fd),
		uintptr(unsafe.Pointer(&sa)),
		unsafe.Sizeof(sa),
	)
	if errno != 0 {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("bind MGMT control socket: %w", errno)
	}
	timeout := syscall.NsecToTimeval(250_000_000)
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &timeout); err != nil {
		_ = syscall.Close(fd)
		return -1, fmt.Errorf("configure MGMT read timeout: %w", err)
	}
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &timeout)
	return fd, nil
}

func sendMgmtCmd(fd int, pkt []byte) (byte, error) {
	if len(pkt) < mgmtHeaderSize {
		return 0, fmt.Errorf("short MGMT command (%d bytes)", len(pkt))
	}
	wantOpcode := uint16(pkt[0]) | uint16(pkt[1])<<8
	wantIndex := uint16(pkt[2]) | uint16(pkt[3])<<8
	n, err := syscall.Write(fd, pkt)
	if err != nil {
		return 0, fmt.Errorf("write MGMT opcode 0x%04x: %w", wantOpcode, err)
	}
	if n != len(pkt) {
		return 0, fmt.Errorf("short write for MGMT opcode 0x%04x: %d/%d", wantOpcode, n, len(pkt))
	}
	var event [1024]byte
	otherEvents := 0
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		rn, err := syscall.Read(fd, event[:])
		if err == syscall.EAGAIN || err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("read MGMT reply for opcode 0x%04x: %w", wantOpcode, err)
		}
		if st, matched := parseMgmtCmdResult(event[:rn], wantOpcode, wantIndex); matched {
			return st, nil
		}
		otherEvents++
	}
	return 0, fmt.Errorf("timed out waiting for MGMT reply for opcode 0x%04x (saw %d other event(s))", wantOpcode, otherEvents)
}

func requireMgmtOK(fd int, name string, pkt []byte) error {
	st, err := sendMgmtCmd(fd, pkt)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if st != mgmtStatusSuccess {
		return fmt.Errorf("%s rejected with MGMT status 0x%02x", name, st)
	}
	return nil
}

// ConfigureHCIRadio configures Linux Bluetooth adapter hci<devID> via the kernel
// MGMT socket (HCI_CHANNEL_CONTROL) so kernel hdev flags match controller state.
func ConfigureHCIRadio(devID uint16, name string, discoverable bool) error {
	if !discoverable {
		if !hciDevIsUp(devID) {
			return nil
		}
		fd, err := openMgmtSocket()
		if err != nil {
			return err
		}
		defer syscall.Close(fd)
		for _, step := range []struct {
			label string
			pkt   []byte
		}{
			{"set_discoverable(0)", buildMgmtSetDiscoverable(devID, 0, 0)},
			{"set_connectable(0)", buildMgmtSetMode(mgmtOpSetConnectable, devID, false)},
			{"set_pairable(0)", buildMgmtSetMode(mgmtOpSetPairable, devID, false)},
		} {
			st, cmdErr := sendMgmtCmd(fd, step.pkt)
			if cmdErr != nil {
				return fmt.Errorf("hci%d %s: %w", devID, step.label, cmdErr)
			}
			if st == mgmtStatusNotPowered {
				return nil
			}
			// Linux 3.8 MGMT returns Rejected (0x0B) on set_discoverable(0) if already non-connectable.
			if st != mgmtStatusSuccess && st != mgmtStatusRejected {
				return fmt.Errorf("hci%d %s failed with MGMT status 0x%02x", devID, step.label, st)
			}
		}
		return nil
	}

	if err := ensureHCIDevUp(devID); err != nil {
		return err
	}
	fd, err := openMgmtSocket()
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	// Use the legacy PIN flow on the speaker's SD8887 controller, where SSP fails during authentication.
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_ssp(0)", devID), buildMgmtSetMode(mgmtOpSetSSP, devID, false)); err != nil {
		return err
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_local_name", devID), buildMgmtSetLocalName(devID, name)); err != nil {
		return err
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_dev_class", devID), buildMgmtSetDevClass(devID, 0x04, 0x14)); err != nil {
		return err
	}
	if st, err := sendMgmtCmd(fd, buildMgmtAddAudioSinkUUID(devID)); err != nil {
		fmt.Fprintf(os.Stderr, "bt mgmt: hci%d add_uuid(0x110B) err=%v\n", devID, err)
	} else if st != mgmtStatusSuccess && st != mgmtStatusAlreadyPaired && st != 0x03 && st != 0x0A && st != 0x0B {
		fmt.Fprintf(os.Stderr, "bt mgmt: hci%d add_uuid(0x110B) status=0x%02x\n", devID, st)
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_connectable(1)", devID), buildMgmtSetMode(mgmtOpSetConnectable, devID, true)); err != nil {
		return err
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_pairable(1)", devID), buildMgmtSetMode(mgmtOpSetPairable, devID, true)); err != nil {
		return err
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_discoverable(1)", devID), buildMgmtSetDiscoverable(devID, 1, 0)); err != nil {
		return err
	}
	if st, err := sendMgmtCmd(fd, buildMgmtSetMode(mgmtOpSetLinkSecurity, devID, true)); err != nil {
		fmt.Fprintf(os.Stderr, "bt mgmt: hci%d set_link_security(1) err=%v\n", devID, err)
	} else if st != mgmtStatusSuccess && st != mgmtStatusRejected {
		fmt.Fprintf(os.Stderr, "bt mgmt: hci%d set_link_security(1) status=0x%02x\n", devID, st)
	}
	fmt.Fprintf(os.Stderr, "bt mgmt: hci%d powered, legacy PIN pairing enabled, connectable and discoverable name=%q\n", devID, name)
	return nil
}
