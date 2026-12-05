//go:build !linux

package bluetooth

import "context"

// A2DPSinkServer is a stub on non-Linux hosts.
type A2DPSinkServer struct{}

// NewA2DPSinkServer creates a non-Linux no-op A2DPSinkServer.
func NewA2DPSinkServer(_ A2DPCodecRegistry, _ func([]byte, int), _ func(bool, CodecType)) *A2DPSinkServer {
	return &A2DPSinkServer{}
}

// Serve blocks until ctx is cancelled on non-Linux hosts.
func (s *A2DPSinkServer) Serve(ctx context.Context, ready func()) error {
	<-ctx.Done()
	return ctx.Err()
}
