//go:build linux

package bluetooth

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

const (
	solHCI    = 0
	hciFilter = 2
)

type rawHCIFilter struct {
	TypeMask  uint32
	EventMask [2]uint32
	Opcode    uint16
	_         uint16
}

// ServeHCIPairing listens on the Linux kernel Bluetooth MGMT control socket for
// SSP user confirmation, legacy PIN requests, link key notifications, and peer
// connection events on hci<devID>.
func ServeHCIPairing(ctx context.Context, devID uint16, keyStorePath string, ready func()) error {
	if err := ensureHCIDevUp(devID); err != nil {
		return err
	}
	fd, err := openMgmtSocket()
	if err != nil {
		return fmt.Errorf("open MGMT pairing socket: %w", err)
	}
	defer syscall.Close(fd)

	store := NewLinkKeyStore(keyStorePath)
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d set_io_capability", devID), buildMgmtSetIOCapability(devID, mgmtIOCapNoInputNoOutput)); err != nil {
		return err
	}
	if err := requireMgmtOK(fd, fmt.Sprintf("hci%d load_link_keys", devID), buildMgmtLoadLinkKeys(devID, store.Entries())); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bt mgmt: loaded %d link key(s) and set NoInputNoOutput on hci%d\n", len(store.Entries()), devID)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		observeHCIEvents(ctx, devID)
	}()
	defer wg.Wait()

	ready()

	buf := make([]byte, 1024)
	for ctx.Err() == nil {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EAGAIN || err == syscall.EINTR {
			continue
		}
		if err != nil {
			return fmt.Errorf("read MGMT event: %w", err)
		}
		ev, idx, params, ok := parseMgmtEvent(buf[:n])
		if !ok || idx != devID {
			continue
		}
		switch ev {
		case mgmtEvUserConfirmRequest:
			if len(params) < 12 {
				continue
			}
			var addr [6]byte
			copy(addr[:], params[0:6])
			addrType := params[6]
			passkey := binary.LittleEndian.Uint32(params[8:12])
			fmt.Fprintf(os.Stderr, "bt mgmt: UserConfirmRequest from %s (passkey=%06d hint=%d) -> accepting\n", formatBDAddr(addr), passkey, params[7])
			if st, err := sendMgmtCmd(fd, buildMgmtUserConfirmReply(devID, addr, addrType)); err != nil || st != mgmtStatusSuccess {
				fmt.Fprintf(os.Stderr, "bt mgmt: UserConfirmReply failed err=%v status=0x%02x\n", err, st)
			}

		case mgmtEvPinCodeRequest:
			if len(params) < 7 {
				continue
			}
			var addr [6]byte
			copy(addr[:], params[0:6])
			addrType := params[6]
			fmt.Fprintf(os.Stderr, "bt mgmt: PinCodeRequest from %s -> replying 0000\n", formatBDAddr(addr))
			if st, err := sendMgmtCmd(fd, buildMgmtPinCodeReply(devID, addr, addrType, "0000")); err != nil || st != mgmtStatusSuccess {
				fmt.Fprintf(os.Stderr, "bt mgmt: PinCodeReply failed err=%v status=0x%02x\n", err, st)
			}

		case mgmtEvNewLinkKey:
			if len(params) < 26 {
				continue
			}
			var addr [6]byte
			var key [16]byte
			copy(addr[:], params[1:7])
			keyType := params[8]
			copy(key[:], params[9:25])
			pinLen := params[25]
			fmt.Fprintf(os.Stderr, "bt mgmt: saved link key for %s (type=%d)\n", formatBDAddr(addr), keyType)
			if err := store.PutWithMeta(addr, key, keyType, pinLen); err != nil {
				fmt.Fprintf(os.Stderr, "bt mgmt: save link key failed: %v\n", err)
			}

		case mgmtEvDeviceConnected:
			if len(params) < 7 {
				continue
			}
			var addr [6]byte
			copy(addr[:], params[0:6])
			fmt.Fprintf(os.Stderr, "bt mgmt: peer connected %s\n", formatBDAddr(addr))

		case mgmtEvDeviceDisconnected:
			if len(params) < 7 {
				continue
			}
			var addr [6]byte
			copy(addr[:], params[0:6])
			reason := byte(0)
			if len(params) >= 8 {
				reason = params[7]
			}
			fmt.Fprintf(os.Stderr, "bt mgmt: peer disconnected %s reason=0x%02x len=%d data=%v\n", formatBDAddr(addr), reason, len(params), params)

		case mgmtEvNewSettings:
			if len(params) >= 4 {
				fmt.Fprintf(os.Stderr, "bt mgmt: new_settings=0x%08x\n", binary.LittleEndian.Uint32(params[:4]))
			}

		case mgmtEvConnectFailed:
			if len(params) >= 8 {
				var addr [6]byte
				copy(addr[:], params[0:6])
				fmt.Fprintf(os.Stderr, "bt mgmt: connect_failed %s type=%d status=0x%02x\n", formatBDAddr(addr), params[6], params[7])
			}

		case mgmtEvAuthFailed:
			if len(params) >= 8 {
				var addr [6]byte
				copy(addr[:], params[0:6])
				fmt.Fprintf(os.Stderr, "bt mgmt: auth_failed %s type=%d status=0x%02x\n", formatBDAddr(addr), params[6], params[7])
			}

		case mgmtEvUserPasskeyRequest:
			if len(params) >= 7 {
				var addr [6]byte
				copy(addr[:], params[0:6])
				fmt.Fprintf(os.Stderr, "bt mgmt: UserPasskeyRequest from %s type=%d\n", formatBDAddr(addr), params[6])
			}

		case mgmtEvPasskeyNotify:
			if len(params) >= 12 {
				var addr [6]byte
				copy(addr[:], params[0:6])
				passkey := binary.LittleEndian.Uint32(params[7:11])
				fmt.Fprintf(os.Stderr, "bt mgmt: PasskeyNotify %s passkey=%06d entered=%d\n", formatBDAddr(addr), passkey, params[11])
			}

		default:
			fmt.Fprintf(os.Stderr, "bt mgmt: ev=0x%04x len=%d data=%v\n", ev, len(params), params[:min(len(params), 24)])
		}
	}
	return ctx.Err()
}

func observeHCIEvents(ctx context.Context, devID uint16) {
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bt hci: observer open failed on hci%d: %v\n", devID, err)
		return
	}
	defer syscall.Close(fd)

	sa := rawSockaddrHCI{
		Family:  afBluetooth,
		Dev:     devID,
		Channel: 0,
	}
	_, _, errno := syscall.Syscall(syscall.SYS_BIND, uintptr(fd), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa))
	if errno != 0 {
		fmt.Fprintf(os.Stderr, "bt hci: observer bind failed on hci%d: %v\n", devID, errno)
		return
	}
	timeout := syscall.NsecToTimeval(250_000_000)
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &timeout); err != nil {
		fmt.Fprintf(os.Stderr, "bt hci: observer timeout setup failed on hci%d: %v\n", devID, err)
		return
	}
	flt := rawHCIFilter{
		TypeMask:  (1 << hciPacketCommand) | (1 << hciPacketEvent) | (1 << hciPacketACL),
		EventMask: [2]uint32{0xFFFFFFFF, 0xFFFFFFFF},
	}
	_, _, errno = syscall.Syscall6(syscall.SYS_SETSOCKOPT, uintptr(fd), solHCI, hciFilter, uintptr(unsafe.Pointer(&flt)), unsafe.Sizeof(flt), 0)
	if errno != 0 {
		fmt.Fprintf(os.Stderr, "bt hci: observer filter failed on hci%d: %v\n", devID, errno)
		return
	}
	fmt.Fprintf(os.Stderr, "bt hci: passive observer active on hci%d\n", devID)

	buf := make([]byte, 1024)
	for ctx.Err() == nil {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EAGAIN || err == syscall.EINTR {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "bt hci: observer read error on hci%d: %v\n", devID, err)
			}
			return
		}
		if n < 1 {
			continue
		}
		switch buf[0] {
		case hciPacketCommand:
			if n < 4 {
				continue
			}
			op := binary.LittleEndian.Uint16(buf[1:3])
			fmt.Fprintf(os.Stderr, "bt hci: cmd=0x%04x data=%v\n", op, buf[4:min(n, 28)])
		case hciPacketEvent:
			if n < 3 {
				continue
			}
			evCode := buf[1]
			switch evCode {
			case 0x05: // Disconnection Complete
				if n >= 7 {
					fmt.Fprintf(os.Stderr, "bt hci: ev=0x05 disconn status=0x%02x reason=0x%02x data=%v\n", buf[3], buf[6], buf[3:min(n, 27)])
				} else {
					fmt.Fprintf(os.Stderr, "bt hci: ev=0x%02x data=%v\n", evCode, buf[3:min(n, 27)])
				}
			default:
				fmt.Fprintf(os.Stderr, "bt hci: ev=0x%02x data=%v\n", evCode, buf[3:min(n, 27)])
			}
		case hciPacketACL:
			if n < 13 || binary.LittleEndian.Uint16(buf[7:9]) != 0x0001 {
				continue
			}
			sigCode, sigID := buf[9], buf[10]
			dataBytes := buf[13:min(n, 37)]
			switch {
			case sigCode == 0x02 && n >= 17:
				psm := binary.LittleEndian.Uint16(buf[13:15])
				scid := binary.LittleEndian.Uint16(buf[15:17])
				fmt.Fprintf(os.Stderr, "bt l2cap sig: CONN_REQ id=%d psm=0x%04x scid=0x%04x data=%v\n", sigID, psm, scid, dataBytes)
			case sigCode == 0x03 && n >= 21:
				dcid := binary.LittleEndian.Uint16(buf[13:15])
				scid := binary.LittleEndian.Uint16(buf[15:17])
				res := binary.LittleEndian.Uint16(buf[17:19])
				st := binary.LittleEndian.Uint16(buf[19:21])
				fmt.Fprintf(os.Stderr, "bt l2cap sig: CONN_RSP id=%d dcid=0x%04x scid=0x%04x res=0x%04x status=0x%04x data=%v\n", sigID, dcid, scid, res, st, dataBytes)
			default:
				fmt.Fprintf(os.Stderr, "bt l2cap sig: code=0x%02x id=%d data=%v\n", sigCode, sigID, dataBytes)
			}
		}
	}
}
