//go:build !linux

package bluetooth

import "context"

// UserChannelConfig configures the HCI_CHANNEL_USER A2DP Sink stub on non-Linux hosts.
type UserChannelConfig struct {
	DevID           uint16
	ProxySocketPath string
	Name            string
	KeyStorePath  string
	Codecs        A2DPCodecRegistry
	OnPCM         func([]byte, int)
	OnState       func(bool, CodecType)
	OnVolume      func(pct int)
	OnPeerChange  func(connected bool, peerName, peerAddr, localAddr string)
	InitialVolume int
	Discoverable  bool
	PinEnabled    bool
	Pin           string
}

// UserChannelSink is a non-Linux no-op stub.
type UserChannelSink struct{}

// NewUserChannelSink creates a non-Linux no-op UserChannelSink.
func NewUserChannelSink(_ UserChannelConfig) *UserChannelSink {
	return &UserChannelSink{}
}

// SetDiscoverable is a no-op on non-Linux hosts.
func (s *UserChannelSink) SetDiscoverable(_ bool) error {
	return nil
}

// SetEnabled is a no-op on non-Linux hosts.
func (s *UserChannelSink) SetEnabled(_ bool) error {
	return nil
}

// SetPinPolicy is a no-op on non-Linux hosts.
func (s *UserChannelSink) SetPinPolicy(_ bool, _ string) error {
	return nil
}

// SetVolume is a no-op on non-Linux hosts.
func (s *UserChannelSink) SetVolume(_ int) error {
	return nil
}

// SetLocalName is a no-op on non-Linux hosts.
func (s *UserChannelSink) SetLocalName(_ string) error {
	return nil
}

// SuspendActiveStream is a no-op on non-Linux hosts.
func (s *UserChannelSink) SuspendActiveStream() {}

// IsStreaming reports whether the Bluetooth A2DP sink is active on non-Linux hosts.
func (s *UserChannelSink) IsStreaming() bool {
	return false
}

// PeerState returns the current Bluetooth peer snapshot on non-Linux hosts.
func (s *UserChannelSink) PeerState() (connected bool, peerName, peerAddr, localAddr string) {
	return false, "", "", ""
}

// Serve blocks until ctx is cancelled on non-Linux hosts.
func (s *UserChannelSink) Serve(ctx context.Context, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}
