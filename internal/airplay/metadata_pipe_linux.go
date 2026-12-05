//go:build linux

package airplay

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// RunMetadataPipeReader ensures pipePath exists as a FIFO and continuously reads
// shairport-sync metadata updates until ctx is cancelled.
func RunMetadataPipeReader(ctx context.Context, pipePath string, onChange func(Metadata)) {
	if pipePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(pipePath), 0755)
	if info, err := os.Stat(pipePath); err == nil {
		if info.Mode()&os.ModeNamedPipe == 0 {
			_ = os.Remove(pipePath)
			_ = syscall.Mkfifo(pipePath, 0600)
		}
	} else {
		_ = syscall.Mkfifo(pipePath, 0600)
	}

	tracker := &MetadataTracker{}
	for ctx.Err() == nil {
		f, err := openFIFOContext(ctx, pipePath)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				_ = f.Close()
			case <-done:
			}
		}()
		_ = tracker.FeedStream(f, onChange)
		close(done)
		_ = f.Close()
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func openFIFOContext(ctx context.Context, path string) (*os.File, error) {
	type res struct {
		f   *os.File
		err error
	}
	ch := make(chan res, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_RDONLY, 0)
		ch <- res{f: f, err: err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-ch:
		return r.f, r.err
	}
}
