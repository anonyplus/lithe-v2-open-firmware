package airplay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
)

var (
	ErrServiceClosed = errors.New("airplay service is closed")
	ErrInvalidConfig = errors.New("invalid airplay service configuration")
)

// ServiceConfig defines parameters for the native Shairport Sync IPC listener
// and DNS-SD AirPlay 2 advertisement.
type ServiceConfig struct {
	DeviceName     string
	DeviceMAC      string
	AirPlayPort    uint16
	Format         pcm.Format
	Process        receiver.Token
	NonceHex       string
	Scheduled      bool
	StartupSilence bool
}

// AirPlayAdvertisement encapsulates the DNS-SD records required for Apple
// devices (iPhone, iPad, Mac) to discover this speaker on the local network.
type AirPlayAdvertisement struct {
	ServiceName string            `json:"service_name"`
	RAOPName    string            `json:"raop_name"`
	Port        uint16            `json:"port"`
	AirPlayTXT  map[string]string `json:"airplay_txt"`
	RAOPTXT     map[string]string `json:"raop_txt"`
}

// Service manages the live Shairport Sync IPC connection, binds incoming
// AirPlay 2 media sessions, and attaches them to the playback controller.
type Service struct {
	mu          sync.Mutex
	listener    net.Listener
	controller  *playback.Controller
	cfg         ServiceConfig
	activePeer  *Peer
	authEnabled bool
	authSnippet string
	closed      atomic.Bool
	stopCh      chan struct{}
}

// NewService instantiates an AirPlayService with the provided network listener.
// The playback controller may be passed directly or attached later via Attach().
func NewService(listener net.Listener, cfg ServiceConfig, ctrl *playback.Controller) (*Service, error) {
	if listener == nil {
		return nil, ErrInvalidConfig
	}
	if len(cfg.DeviceName) == 0 {
		cfg.DeviceName = "Lithe Speaker"
	}
	if cfg.AirPlayPort == 0 {
		cfg.AirPlayPort = 7000
	}
	if cfg.Format.Rate == 0 {
		cfg.Format = pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	}
	if cfg.NonceHex == "" {
		var raw [16]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return nil, err
		}
		cfg.NonceHex = hex.EncodeToString(raw[:])
	}
	if cfg.Process.ID == "" {
		cfg.Process = receiver.Token{
			ID:         "shairport",
			Instance:   cfg.NonceHex,
			Generation: 1,
		}
	}

	return &Service{
		listener:   listener,
		controller: ctrl,
		cfg:        cfg,
		stopCh:     make(chan struct{}),
	}, nil
}

// Addr returns the network address the service is listening on.
func (s *Service) Addr() net.Addr {
	return s.listener.Addr()
}

// NonceHex returns the 32-character hex authentication nonce expected from Shairport Sync.
func (s *Service) NonceHex() string {
	return s.cfg.NonceHex
}

// ApplyAuthPolicy updates the supervised AirPlay 2 authentication state and
// rendered Shairport Sync general.password configuration snippet.
func (s *Service) ApplyAuthPolicy(enabled bool, configSnippet string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.authEnabled = enabled && configSnippet != ""
	if s.authEnabled {
		s.authSnippet = configSnippet
	} else {
		s.authSnippet = ""
	}
}

// AuthPolicy returns whether AirPlay 2 authentication is active and the rendered
// general.password snippet.
func (s *Service) AuthPolicy() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authEnabled, s.authSnippet
}

// RenderConfig generates the supervised Shairport Sync configuration block
// reflecting current device name, port, and password policy.
func (s *Service) RenderConfig() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "general = {\n  name = %q;\n  port = %d;\n", s.cfg.DeviceName, s.cfg.AirPlayPort)
	if s.authEnabled && s.authSnippet != "" {
		fmt.Fprintf(&b, "  %s\n", s.authSnippet)
	}
	b.WriteString("};\n")
	return b.String()
}

// DNSAdvertisement constructs the RFC 6763 DNS-SD metadata for AirPlay 2 discovery.
func (s *Service) DNSAdvertisement() AirPlayAdvertisement {
	s.mu.Lock()
	authOn := s.authEnabled
	s.mu.Unlock()

	cleanMAC := strings.ToUpper(strings.ReplaceAll(s.cfg.DeviceMAC, ":", ""))
	if cleanMAC == "" {
		cleanMAC = "001122334455"
	}
	colonMAC := strings.ToLower(s.cfg.DeviceMAC)
	if colonMAC == "" {
		colonMAC = "00:11:22:33:44:55"
	}

	raopName := fmt.Sprintf("%s@%s._raop._tcp.local.", cleanMAC, s.cfg.DeviceName)
	airplayName := fmt.Sprintf("%s._airplay._tcp.local.", s.cfg.DeviceName)
	flags := "0x4"
	pw := "false"
	if authOn {
		flags = "0x84"
		pw = "true"
	}

	return AirPlayAdvertisement{
		ServiceName: airplayName,
		RAOPName:    raopName,
		Port:        s.cfg.AirPlayPort,
		AirPlayTXT: map[string]string{
			"deviceid": colonMAC,
			"features": "0x5A7FFFF7,0x1E",
			"flags":    flags,
			"pw":       pw,
			"model":    "LitheAudioV2",
			"srcvers":  "366.0",
			"pk":       s.cfg.NonceHex,
			"pi":       s.cfg.NonceHex,
			"gid":      s.cfg.NonceHex,
		},
		RAOPTXT: map[string]string{
			"txtvers": "1",
			"ch":      "2",
			"cn":      "0,1,2,3",
			"sr":      "44100,48000",
			"ss":      "16",
			"vn":      "65537",
			"tp":      "UDP",
			"md":      "0,1,2",
			"pw":      pw,
			"ft":      "0x5A7FFFF7,0x1E",
			"pk":      s.cfg.NonceHex,
		},
	}
}

// Attach binds the playback controller to the AirPlay service.
func (s *Service) Attach(ctrl *playback.Controller) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctrl == nil || s.controller != nil || s.closed.Load() {
		return ErrInvalidConfig
	}
	s.controller = ctrl
	return nil
}

// ActivePeer returns the currently active peer session, if any.
func (s *Service) ActivePeer() *Peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activePeer
}

// Format returns the audio format configured for this AirPlay service.
func (s *Service) Format() pcm.Format {
	return s.cfg.Format
}

// Idle returns whether the AirPlay receiver is currently idle.
func (s *Service) Idle(ctx context.Context) (bool, error) {
	s.mu.Lock()
	peer := s.activePeer
	s.mu.Unlock()
	if peer == nil {
		return true, nil
	}
	return peer.Idle(ctx)
}

// Start delegates session starting to the active AirPlay peer.
func (s *Service) Start(ctx context.Context, r playback.StartRequest) (playback.Started, error) {
	s.mu.Lock()
	peer := s.activePeer
	s.mu.Unlock()
	if peer == nil {
		return playback.Started{}, ErrServiceClosed
	}
	return peer.Start(ctx, r)
}

// Stop delegates session stopping to the active AirPlay peer.
func (s *Service) Stop(ctx context.Context, h playback.Handle) (playback.Stopped, error) {
	s.mu.Lock()
	peer := s.activePeer
	s.mu.Unlock()
	if peer == nil {
		return playback.Stopped{Handle: h, Stopped: true}, nil
	}
	return peer.Stop(ctx, h)
}

// Serve accepts incoming connections from the native Shairport Sync backend,
// initializes the peer protocol engine, and routes sessions into the playback controller.
func (s *Service) Serve(ctx context.Context) error {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if s.closed.Load() {
				return nil
			}
			return err
		}

		s.mu.Lock()
		ctrl := s.controller
		s.mu.Unlock()
		if ctrl == nil {
			_ = conn.Close()
			continue
		}

		peerCfg := Config{
			Process:        s.cfg.Process,
			Nonce:          s.cfg.NonceHex,
			Format:         s.cfg.Format,
			LabNullOutput:  true,
			Scheduled:      s.cfg.Scheduled,
			StartupSilence: s.cfg.StartupSilence,
		}

		peer, err := New(conn, peerCfg)
		if err != nil {
			_ = conn.Close()
			continue
		}

		if err := peer.Attach(ctrl); err != nil {
			_ = peer.Close()
			continue
		}

		s.mu.Lock()
		s.activePeer = peer
		s.mu.Unlock()

		// Run peer session (blocks until peer disconnects)
		_ = peer.Serve(ctx)

		s.mu.Lock()
		if s.activePeer == peer {
			s.activePeer = nil
		}
		s.mu.Unlock()

		if s.closed.Load() || ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// Close gracefully closes the listener and terminates any active peer session.
func (s *Service) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	close(s.stopCh)
	err := s.listener.Close()

	s.mu.Lock()
	if s.activePeer != nil {
		_ = s.activePeer.Close()
		s.activePeer = nil
	}
	s.mu.Unlock()

	return err
}
