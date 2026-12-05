package pcm

import (
	"context"
	"io"
)

// ProducerFailed fences incomplete ingress; late failure cannot clear a released
// or replacement session. It never proves output drain.
func (e *Engine) ProducerFailed(token Token) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrClosed
	}
	if token != e.state.Token || (e.state.Phase == "idle" && e.state.OutputReleased) {
		return ErrStale
	}
	if e.current != nil {
		e.current.invalidated = true
	}
	e.unknown("producer_failed")
	return nil
}

// CopyPCM owns and closes one cancellable producer stream. Clean EOF fences
// further writes; Release still requires the adapter drain receipt. Raw PCM has
// no presentation timestamps and is unscheduled. One ingress worker per engine.
func (e *Engine) CopyPCM(ctx context.Context, token Token, reader io.ReadCloser) (frames uint64, err error) {
	if ctx == nil || reader == nil {
		return 0, ErrInput
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return 0, ErrClosed
	}
	if e.ingressActive {
		e.mu.Unlock()
		return 0, ErrBusy
	}
	if token != e.state.Token || e.state.Phase != "streaming" || e.state.ProducerEnded {
		e.mu.Unlock()
		return 0, ErrStale
	}
	width := e.state.Format.FrameBytes()
	ctx, cancel := context.WithCancel(ctx)
	e.ingressCancel = cancel
	e.ingressActive = true
	e.mu.Unlock()
	defer func() { cancel(); e.mu.Lock(); e.ingressActive = false; e.ingressCancel = nil; e.mu.Unlock() }()
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = reader.Close(); close(closed) })
	defer func() {
		if !stop() {
			<-closed
		} else {
			_ = reader.Close()
		}
		if err != nil {
			_ = e.ProducerFailed(token)
		}
	}()
	capacity := e.limits.MaxPacketBytes / width * width
	if capacity/width > 4096 {
		capacity = 4096 * width
	}
	buffer := make([]byte, capacity)
	filled := 0
	empty := 0
	for {
		if ctx.Err() != nil {
			return frames, ctx.Err()
		}
		n, readErr := reader.Read(buffer[filled:])
		if ctx.Err() != nil {
			return frames, ctx.Err()
		}
		if n < 0 || n > len(buffer)-filled {
			return frames, ErrInput
		}
		filled += n
		complete := filled / width * width
		if complete > 0 {
			if _, writeErr := e.Write(ctx, token, buffer[:complete]); writeErr != nil {
				return frames, writeErr
			}
			frames += uint64(complete / width)
			copy(buffer, buffer[complete:filled])
			filled -= complete
		}
		if readErr != nil {
			if readErr == io.EOF {
				if filled != 0 {
					return frames, io.ErrUnexpectedEOF
				}
				_, err = e.EndProducer(ctx, token)
				return frames, err
			}
			return frames, readErr
		}
		if n == 0 {
			empty++
			if empty >= 100 {
				return frames, io.ErrNoProgress
			}
		} else {
			empty = 0
		}
	}
}
