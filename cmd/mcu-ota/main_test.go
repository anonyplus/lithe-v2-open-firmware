package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
	"time"

	"speakerplatform/internal/legacy"
)

type fakeBootloaderPort struct {
	rx          []byte
	txLog       [][]byte
	inXmodem    bool
	expectedBlk byte
	nakOnce     bool
	received    []byte
	completed   bool
}

func (f *fakeBootloaderPort) Drain() {}

func (f *fakeBootloaderPort) WriteAll(data []byte, _ time.Duration) error {
	cp := append([]byte(nil), data...)
	f.txLog = append(f.txLog, cp)

	if !f.inXmodem {
		if len(data) >= 10 && data[0] == 0xAA && data[1] == 0xAA && data[2] == legacy.OuterKindCommand {
			cmd := binary.BigEndian.Uint16(data[3:5])
			payloadLen := int(binary.BigEndian.Uint16(data[8:10]))
			payload := data[10 : 10+payloadLen]
			if cmd == 0x0044 && len(f.txLog) >= 2 {
				f.inXmodem = true
				f.expectedBlk = 1
				f.rx = append(f.rx, xmodemC)
			} else if cmd == 0x0042 && string(payload) == "complete" {
				f.completed = true
			}
		}
		return nil
	}

	if len(data) == 1 && data[0] == xmodemEOT {
		f.inXmodem = false
		f.rx = append(f.rx, xmodemACK)
		return nil
	}
	if len(data) == 3+xmodem1KSize+2 && data[0] == xmodemSTX {
		blk := data[1]
		inv := data[2]
		if blk != ^inv || blk != f.expectedBlk {
			f.rx = append(f.rx, xmodemNAK)
			return nil
		}
		wantCRC := legacy.CRC16XMODEM(data[3 : 3+xmodem1KSize])
		gotCRC := binary.BigEndian.Uint16(data[3+xmodem1KSize:])
		if wantCRC != gotCRC {
			f.rx = append(f.rx, xmodemNAK)
			return nil
		}
		if f.nakOnce && blk == 2 {
			f.nakOnce = false
			f.rx = append(f.rx, xmodemNAK)
			return nil
		}
		f.received = append(f.received, data[3:3+xmodem1KSize]...)
		f.expectedBlk++
		f.rx = append(f.rx, xmodemACK)
	}
	return nil
}

func (f *fakeBootloaderPort) ReadByteTimeout(_ time.Duration) (byte, error) {
	if len(f.rx) == 0 {
		return 0, os.ErrDeadlineExceeded
	}
	b := f.rx[0]
	f.rx = f.rx[1:]
	return b, nil
}

func (f *fakeBootloaderPort) Close() error { return nil }

func makeSyntheticAppImage(size int) []byte {
	img := make([]byte, size)
	binary.LittleEndian.PutUint32(img[0:4], 0x2000A000)
	binary.LittleEndian.PutUint32(img[4:8], 0x08008155)
	for i := 8; i < size; i++ {
		img[i] = byte((i * 31) & 0xFF)
	}
	return img
}

func TestValidateAppImage(t *testing.T) {
	if err := validateAppImage(makeSyntheticAppImage(2048)); err != nil {
		t.Fatalf("valid image rejected: %v", err)
	}
	if err := validateAppImage(make([]byte, 100)); err == nil {
		t.Fatal("expected too-small error")
	}
	bad := makeSyntheticAppImage(2048)
	binary.LittleEndian.PutUint32(bad[0:4], 0xDEADBEEF)
	if err := validateAppImage(bad); err == nil {
		t.Fatal("expected invalid SP error")
	}
}

func TestRunOTASimulatedBootloaderWithRetry(t *testing.T) {
	img := makeSyntheticAppImage(2560) // 3 XMODEM-1K blocks (last padded with 0xFF)
	fake := &fakeBootloaderPort{nakOnce: true}
	opts := otaOptions{
		BootloaderWait: 0,
		StartTimeout:   time.Second,
		BlockTimeout:   time.Second,
		MaxRetries:     3,
	}
	if err := runOTA(fake, img, opts); err != nil {
		t.Fatalf("runOTA failed: %v", err)
	}
	if !fake.completed {
		t.Fatal("expected complete command (0x0042) to be received")
	}
	if len(fake.received) != 3*xmodem1KSize {
		t.Fatalf("received %d bytes, want %d", len(fake.received), 3*xmodem1KSize)
	}
	if !bytes.Equal(fake.received[:len(img)], img) {
		t.Fatal("received image payload mismatch")
	}
	for i := len(img); i < len(fake.received); i++ {
		if fake.received[i] != 0xFF {
			t.Fatalf("padding byte %d = 0x%02x, want 0xFF", i, fake.received[i])
		}
	}
}
