package main

import (
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/receiver"
)

type peer struct {
	engine          *pcm.Engine
	supervisor      *receiver.Supervisor
	listener        *net.UnixListener
	directory, path string
	mu              sync.Mutex
	closed          bool
	conn            net.Conn
}

func startPeer(mode string) (p *peer, err error) {
	p = &peer{}
	owned := p
	defer func() {
		if err != nil {
			owned.close()
		}
	}()
	p.directory, err = os.MkdirTemp("/tmp", "pcm-native-")
	if err != nil {
		return nil, err
	}
	p.path = p.directory + "/adapter.sock"
	p.listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: p.path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(p.path, 0600); err != nil {
		return nil, err
	}
	executable, target := "/usr/bin/qemu-arm", "/adapters/pcm-fixture"
	exeHash, err := digest(executable)
	if err != nil {
		return nil, err
	}
	targetHash, err := digest(target)
	if err != nil {
		return nil, err
	}
	accepted := make(chan net.Conn, 1)
	listener := p.listener
	spec := receiver.Spec{ID: "pcm-fixture", Executable: executable, SHA256: exeHash, Args: []string{"-cpu", "cortex-a9", target, p.path, mode}, Assets: []receiver.PinnedFile{{Path: target, SHA256: targetHash}}, StopGrace: time.Second, StartupTimeout: 5 * time.Second, LogBytes: 4096,
		Ready: func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			_ = listener.SetDeadline(deadline)
			stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
			defer stop()
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			if ctx.Err() != nil {
				_ = conn.Close()
				return ctx.Err()
			}
			owned.mu.Lock()
			if owned.closed {
				owned.mu.Unlock()
				_ = conn.Close()
				return errors.New("fixture closed")
			}
			owned.conn = conn
			owned.mu.Unlock()
			accepted <- conn
			return nil
		}}
	p.supervisor, err = receiver.New(spec, nil)
	if err != nil {
		return nil, err
	}
	if _, err = p.supervisor.Start(context.Background()); err != nil {
		return nil, err
	}
	conn := <-accepted
	driver, err := pcm.NewStreamDriver(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	p.engine, err = pcm.New(driver, pcm.Limits{OperationTimeout: 2 * time.Second})
	if err != nil {
		_ = driver.Close()
		return nil, err
	}
	return p, nil
}
func (p *peer) close() {
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p.mu.Lock()
	p.closed = true
	conn := p.conn
	p.mu.Unlock()
	if p.listener != nil {
		_ = p.listener.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if p.engine != nil {
		_ = p.engine.Close(ctx)
	}
	if p.supervisor != nil {
		s := p.supervisor.Snapshot()
		if s.Token.Generation > 0 {
			_, _ = p.supervisor.Stop(ctx, s.Token)
		}
	}
	if p.listener != nil {
		_ = p.listener.Close()
	}
	if p.path != "" {
		_ = os.Remove(p.path)
	}
	if p.directory != "" {
		_ = os.Remove(p.directory)
	}
}
func (p *peer) finish() (int, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := p.engine.Close(ctx); err != nil {
		return 0, "", err
	}
	end := time.Now().Add(2 * time.Second)
	for p.supervisor.Snapshot().ExitedAt == nil {
		if time.Now().After(end) {
			return 0, "", errors.New("C fixture did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	s := p.supervisor.Snapshot()
	if s.ExitCode == nil {
		return 0, "", errors.New("C fixture exit absent")
	}
	return *s.ExitCode, string(p.supervisor.LogTail()), nil
}
