package legacyserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/legacy"
)

// Server implements a legacy TCP compatibility proxy (default port 50007).
// It accepts V2 app-style 5-byte getters and 6-byte setters, translates them
// into serialized control.Engine operations, and formats valid readback frames
// back to the client. This allows the official Lithe Audio mobile app to function
// without bypassing the engine's single-flight queue or CRC guards.
type Server struct {
	engine   *control.Engine
	listener net.Listener
	addr     string
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	seq      uint64
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
}

// NewServer binds the unauthenticated legacy Lithe protocol only on loopback.
func NewServer(engine *control.Engine, listenAddr string) (*Server, error) {
	if engine == nil {
		return nil, errors.New("engine required")
	}
	if err := httpapi.ValidateListen(listenAddr); err != nil {
		return nil, fmt.Errorf("legacy listener: %w", err)
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		engine:   engine,
		listener: ln,
		addr:     ln.Addr().String(),
		ctx:      ctx,
		cancel:   cancel,
		conns:    make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// Addr returns the bound TCP address.
func (s *Server) Addr() string {
	return s.addr
}

// Close stops the listener and closes all active client connections.
func (s *Server) Close() error {
	s.cancel()
	err := s.listener.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.conns = make(map[net.Conn]struct{})
	s.mu.Unlock()
	s.wg.Wait()
	return err
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.ctx.Done():
				return
			default:
				time.Sleep(10 * time.Millisecond)
				continue
			}
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go s.handleClient(conn)
	}
}

func (s *Server) handleClient(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	decoder := &legacy.Decoder{}
	readBuf := make([]byte, 1024)

	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}

		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		n, err := conn.Read(readBuf)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return
			}
			return
		}

		frames, err := decoder.Feed(readBuf[:n])
		if err != nil {
			// Malformed frame or buffer overflow: reset and drop connection safely
			return
		}

		for _, frame := range frames {
			resp, err := s.processFrame(frame)
			if err != nil || len(resp) == 0 {
				continue
			}
			_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, writeErr := conn.Write(resp); writeErr != nil {
				return
			}
		}
	}
}

func (s *Server) processFrame(frame []byte) ([]byte, error) {
	// Frame length is in frame[:2] as big-endian.
	// 5-byte getter: [0, 3, checksum, command, getter]
	if len(frame) == 5 && frame[0] == 0 && frame[1] == 3 {
		cmd, getter := frame[3], frame[4]
		fieldName := ""
		for name, f := range legacy.Fields() {
			if f.Command == cmd && f.Getter == getter {
				fieldName = name
				break
			}
		}
		if fieldName == "" {
			return nil, errors.New("unknown legacy getter")
		}

		snap := s.engine.Snapshot()
		setting, ok := snap.Settings[fieldName]
		if !ok || setting.Reported == nil {
			return nil, errors.New("field not available in snapshot")
		}

		valInt := 0
		switch v := setting.Reported.(type) {
		case int:
			valInt = v
		case float64:
			valInt = int(v)
		case bool:
			if v {
				valInt = 1
			}
		default:
			return nil, fmt.Errorf("unsupported reported value type %T", setting.Reported)
		}

		rawByte, err := legacy.Encode(fieldName, valInt)
		if err != nil {
			return nil, err
		}

		// 6-byte readback frame: [0, 4, 0 (checksum), command, getter, rawByte]
		return []byte{0, 4, 0, cmd, getter, rawByte}, nil
	}

	// 6-byte setter: [0, 4, checksum, command, setter, rawValue]
	if len(frame) == 6 && frame[0] == 0 && frame[1] == 4 {
		cmd, setter, rawVal := frame[3], frame[4], frame[5]
		fieldName := ""
		for name, f := range legacy.Fields() {
			if f.Command == cmd && f.Setter == setter {
				fieldName = name
				break
			}
		}
		if fieldName == "" {
			return nil, errors.New("unknown legacy setter")
		}

		val, err := legacy.Decode(fieldName, rawVal)
		if err != nil {
			return nil, err
		}

		seq := atomic.AddUint64(&s.seq, 1)
		randBytes := make([]byte, 4)
		_, _ = rand.Read(randBytes)
		cmdID := fmt.Sprintf("legacy-%d-%s", seq, hex.EncodeToString(randBytes))

		// Submit to engine queue with 1500ms timeout
		_, _, err = s.engine.Submit(cmdID, fieldName, val, 1500*time.Millisecond)
		if err != nil {
			return nil, err
		}

		// Wait for command completion
		deadline := time.Now().Add(1500 * time.Millisecond)
		confirmed := false
		for time.Now().Before(deadline) {
			c, ok := s.engine.Command(cmdID)
			if ok && c.Status != "accepted" && c.Status != "running" {
				if c.Status == "confirmed" {
					confirmed = true
				}
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		if !confirmed {
			return nil, errors.New("command not confirmed")
		}

		f := legacy.Fields()[fieldName]
		rawByte, err := legacy.Encode(fieldName, val)
		if err != nil {
			return nil, err
		}
		// Return 6-byte readback frame on success: [0, 4, 0, command, getter, rawByte]
		return []byte{0, 4, 0, cmd, f.Getter, rawByte}, nil
	}

	return nil, errors.New("unsupported frame size")
}
