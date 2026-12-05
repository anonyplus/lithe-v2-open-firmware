package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"speakerplatform/internal/legacy"
)

const (
	xmodemSTX byte = 0x02
	xmodemEOT byte = 0x04
	xmodemACK byte = 0x06
	xmodemNAK byte = 0x15
	xmodemCAN byte = 0x18
	xmodemC   byte = 0x43

	xmodem1KSize = 1024
	maxAppSize   = 128 * 1024
)

type otaPort interface {
	Drain()
	WriteAll(data []byte, timeout time.Duration) error
	ReadByteTimeout(timeout time.Duration) (byte, error)
	Close() error
}

type otaOptions struct {
	SkipEnterBootloader bool
	BootloaderWait      time.Duration
	StartTimeout        time.Duration
	BlockTimeout        time.Duration
	MaxRetries          int
	Logf                func(format string, args ...any)
}

func defaultOptions() otaOptions {
	return otaOptions{
		BootloaderWait: 1500 * time.Millisecond,
		StartTimeout:   10 * time.Second,
		BlockTimeout:   3 * time.Second,
		MaxRetries:     5,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(os.Stdout, format+"\n", args...)
		},
	}
}

// validateAppImage ensures the binary looks like a valid N32G455REL7 Cortex-M4
// application linked at 0x08008000 before we ever touch the MCU UART.
func validateAppImage(img []byte) error {
	if len(img) < 512 {
		return fmt.Errorf("image too small (%d bytes)", len(img))
	}
	if len(img) > maxAppSize {
		return fmt.Errorf("image too large (%d bytes, max %d)", len(img), maxAppSize)
	}
	if len(img)%4 != 0 {
		return fmt.Errorf("image length %d is not 4-byte aligned", len(img))
	}
	sp := binary.LittleEndian.Uint32(img[0:4])
	resetVec := binary.LittleEndian.Uint32(img[4:8])
	if sp < 0x20000400 || sp > 0x20024000 || (sp&3) != 0 {
		return fmt.Errorf("invalid Cortex-M initial SP 0x%08x", sp)
	}
	if resetVec < 0x08008001 || resetVec >= 0x08028000 || (resetVec&1) == 0 {
		return fmt.Errorf("invalid Cortex-M Reset_Handler 0x%08x", resetVec)
	}
	return nil
}

func encodeOuterCommand(mailbox uint16, payload []byte) []byte {
	frame := make([]byte, 10+len(payload))
	frame[0] = 0xAA
	frame[1] = 0xAA
	frame[2] = legacy.OuterKindCommand
	binary.BigEndian.PutUint16(frame[3:5], mailbox)
	frame[5] = 0x00
	binary.BigEndian.PutUint16(frame[8:10], uint16(len(payload)))
	copy(frame[10:], payload)

	crcIn := make([]byte, 0, 8+len(payload))
	crcIn = append(crcIn, frame[0:6]...)
	crcIn = append(crcIn, frame[8:10]...)
	crcIn = append(crcIn, payload...)
	binary.BigEndian.PutUint16(frame[6:8], legacy.CRC16XMODEM(crcIn))
	return frame
}

func buildXmodem1KPacket(blockNum byte, data []byte) []byte {
	var block [xmodem1KSize]byte
	for i := range block {
		block[i] = 0xFF
	}
	copy(block[:], data)
	crc := legacy.CRC16XMODEM(block[:])

	pkt := make([]byte, 3+xmodem1KSize+2)
	pkt[0] = xmodemSTX
	pkt[1] = blockNum
	pkt[2] = ^blockNum
	copy(pkt[3:3+xmodem1KSize], block[:])
	binary.BigEndian.PutUint16(pkt[3+xmodem1KSize:], crc)
	return pkt
}

func waitForByte(p otaPort, target byte, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem > 250*time.Millisecond {
			rem = 250 * time.Millisecond
		}
		b, err := p.ReadByteTimeout(rem)
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			return err
		}
		if b == target {
			return nil
		}
	}
	return fmt.Errorf("timeout waiting for 0x%02x", target)
}

func waitAckOrNak(p otaPort, timeout time.Duration) (byte, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem > 250*time.Millisecond {
			rem = 250 * time.Millisecond
		}
		b, err := p.ReadByteTimeout(rem)
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			return 0, err
		}
		switch b {
		case xmodemACK, xmodemNAK, xmodemCAN:
			return b, nil
		}
	}
	return 0, os.ErrDeadlineExceeded
}

func runOTA(p otaPort, img []byte, opts otaOptions) error {
	if err := validateAppImage(img); err != nil {
		return err
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 5
	}
	if opts.BlockTimeout <= 0 {
		opts.BlockTimeout = 3 * time.Second
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = 10 * time.Second
	}

	p.Drain()
	sizePayload := []byte(strconv.Itoa(len(img)))

	if !opts.SkipEnterBootloader {
		opts.Logf("mcu-ota: requesting bootloader entry (0x0044, %d bytes)...", len(img))
		enterFrame := encodeOuterCommand(0x0044, sizePayload)
		if err := p.WriteAll(enterFrame, 500*time.Millisecond); err != nil {
			return fmt.Errorf("send enter-bootloader frame: %w", err)
		}
		if opts.BootloaderWait > 0 {
			time.Sleep(opts.BootloaderWait)
		}
		p.Drain()
	}

	opts.Logf("mcu-ota: requesting XMODEM start in bootloader...")
	startFrame := encodeOuterCommand(0x0044, sizePayload)
	startDeadline := time.Now().Add(opts.StartTimeout)
	gotC := false
	for time.Now().Before(startDeadline) {
		if err := p.WriteAll(startFrame, 500*time.Millisecond); err != nil {
			return fmt.Errorf("send xmodem-start frame: %w", err)
		}
		if err := waitForByte(p, xmodemC, 500*time.Millisecond); err == nil {
			gotC = true
			break
		}
	}
	if !gotC {
		return errors.New("bootloader did not respond with XMODEM 'C' (0x43)")
	}
	opts.Logf("mcu-ota: received 'C' from bootloader, streaming XMODEM-1K blocks...")

	totalBlocks := (len(img) + xmodem1KSize - 1) / xmodem1KSize
	for i := 0; i < totalBlocks; i++ {
		start := i * xmodem1KSize
		end := start + xmodem1KSize
		if end > len(img) {
			end = len(img)
		}
		blkNum := byte((i + 1) & 0xFF)
		pkt := buildXmodem1KPacket(blkNum, img[start:end])

		acked := false
		for attempt := 1; attempt <= opts.MaxRetries; attempt++ {
			if err := p.WriteAll(pkt, 2*time.Second); err != nil {
				return fmt.Errorf("write block %d/%d: %w", i+1, totalBlocks, err)
			}
			resp, err := waitAckOrNak(p, opts.BlockTimeout)
			if err == nil && resp == xmodemACK {
				acked = true
				break
			}
			if err == nil && resp == xmodemCAN {
				return fmt.Errorf("bootloader cancelled transfer at block %d/%d", i+1, totalBlocks)
			}
			opts.Logf("mcu-ota: block %d/%d retry %d/%d (resp=0x%02x err=%v)", i+1, totalBlocks, attempt, opts.MaxRetries, resp, err)
		}
		if !acked {
			return fmt.Errorf("block %d/%d failed after %d attempts", i+1, totalBlocks, opts.MaxRetries)
		}
		if (i+1)%10 == 0 || i+1 == totalBlocks {
			opts.Logf("mcu-ota: programmed %d/%d blocks (%d/%d bytes)", i+1, totalBlocks, end, len(img))
		}
	}

	opts.Logf("mcu-ota: sending EOT...")
	eotAcked := false
	for attempt := 1; attempt <= opts.MaxRetries; attempt++ {
		if err := p.WriteAll([]byte{xmodemEOT}, 500*time.Millisecond); err != nil {
			return fmt.Errorf("write EOT: %w", err)
		}
		resp, err := waitAckOrNak(p, opts.BlockTimeout)
		if err == nil && resp == xmodemACK {
			eotAcked = true
			break
		}
	}
	if !eotAcked {
		return errors.New("bootloader did not ACK EOT")
	}

	time.Sleep(200 * time.Millisecond)
	opts.Logf("mcu-ota: sending complete command (0x0042) to reboot into new app...")
	completeFrame := encodeOuterCommand(0x0042, []byte("complete"))
	if err := p.WriteAll(completeFrame, 500*time.Millisecond); err != nil {
		return fmt.Errorf("send complete frame: %w", err)
	}
	opts.Logf("mcu-ota: XMODEM OTA COMPLETE")
	return nil
}

func main() {
	device := flag.String("device", "/dev/ttyS0", "UART device path")
	imagePath := flag.String("image", "", "Path to 0x08008000 MCU application .bin image")
	skipEnter := flag.Bool("skip-enter-bl", false, "Skip initial 0x0044 enter-bootloader step (MCU already in bootloader)")
	flag.Parse()

	if *imagePath == "" {
		fmt.Fprintln(os.Stderr, "usage: mcu-ota -device /dev/ttyS0 -image <app.bin>")
		os.Exit(2)
	}
	img, err := os.ReadFile(*imagePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read image: %v\n", err)
		os.Exit(1)
	}
	sum := sha256.Sum256(img)
	fmt.Printf("mcu-ota: image=%s bytes=%d sha256=%s\n", *imagePath, len(img), hex.EncodeToString(sum[:]))

	if err := validateAppImage(img); err != nil {
		fmt.Fprintf(os.Stderr, "invalid image: %v\n", err)
		os.Exit(1)
	}

	port, err := openOTAPort(*device)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open UART %s: %v\n", *device, err)
		os.Exit(1)
	}
	defer func() {
		_ = port.Close()
	}()

	opts := defaultOptions()
	opts.SkipEnterBootloader = *skipEnter
	if err := runOTA(port, img, opts); err != nil {
		fmt.Fprintf(os.Stderr, "mcu-ota FAILED: %v\n", err)
		os.Exit(1)
	}
}

var _ = io.EOF
