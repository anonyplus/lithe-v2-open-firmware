package cast

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"time"
)

var (
	ErrChrootNotConfigured = errors.New("chroot root path is not configured")
	ErrBinaryNotFound      = errors.New("cast binary executable not found")
	ErrProcessAlreadyRuns  = errors.New("cast container process is already running")
	ErrProcessNotRunning   = errors.New("cast container process is not running")
)

// ChrootConfig defines the isolation boundary for running the stock Google Cast binary.
type ChrootConfig struct {
	RootPath   string   `json:"root_path"`
	BinaryPath string   `json:"binary_path"`
	Args       []string `json:"args"`
	Env        []string `json:"env"`
	Simulated  bool     `json:"simulated"`
}

// ChrootProcess manages execution, isolation, and bounded termination of the containerized Cast process.
type ChrootProcess struct {
	mu     sync.Mutex
	cfg    ChrootConfig
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
	exited bool
}

// NewChrootProcess instantiates a Cast container runner.
func NewChrootProcess(cfg ChrootConfig) (*ChrootProcess, error) {
	if !cfg.Simulated && cfg.RootPath == "" {
		return nil, ErrChrootNotConfigured
	}
	if !cfg.Simulated && cfg.BinaryPath == "" {
		return nil, ErrBinaryNotFound
	}
	return &ChrootProcess{
		cfg: cfg,
	}, nil
}

// Start launches the containerized Cast process in its chroot sandbox.
func (p *ChrootProcess) Start(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.cmd != nil && !p.exited {
		return ErrProcessAlreadyRuns
	}

	p.done = make(chan struct{})
	p.exited = false
	p.err = nil

	if p.cfg.Simulated {
		p.cmd = &exec.Cmd{}
		go func() {
			select {
			case <-ctx.Done():
				p.mu.Lock()
				p.exited = true
				p.err = ctx.Err()
				select {
				case <-p.done:
				default:
					close(p.done)
				}
				p.mu.Unlock()
			case <-p.done:
			}
		}()
		return nil
	}

	// On real Linux hardware: configure chroot sys-proc attributes
	cmd := exec.Command(p.cfg.BinaryPath, p.cfg.Args...)
	cmd.Env = append(os.Environ(), p.cfg.Env...)
	setupChrootSysProcAttr(cmd, p.cfg.RootPath)

	if err := cmd.Start(); err != nil {
		return err
	}
	p.cmd = cmd

	go p.waitProcess()
	return nil
}

func (p *ChrootProcess) waitSimulated(ctx context.Context) {
	select {
	case <-ctx.Done():
		p.mu.Lock()
		p.exited = true
		p.err = ctx.Err()
		if p.cmd != nil && p.cmd.Process != nil && p.cmd.Process.Pid != 99999 {
			_ = p.cmd.Process.Kill()
		}
		close(p.done)
		p.mu.Unlock()
	case <-p.done:
	}
}

func (p *ChrootProcess) waitProcess() {
	err := p.cmd.Wait()
	p.mu.Lock()
	p.exited = true
	p.err = err
	close(p.done)
	p.mu.Unlock()
}

// Running reports whether the Cast container process is currently running.
func (p *ChrootProcess) Running() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cmd != nil && !p.exited
}

// Stop gracefully terminates the containerized Cast process with SIGTERM, falling
// back to kill if the process fails to exit within the deadline.
func (p *ChrootProcess) Stop(ctx context.Context) error {
	p.mu.Lock()
	if p.cmd == nil || p.exited {
		p.mu.Unlock()
		return nil
	}
	if p.cfg.Simulated {
		p.exited = true
		select {
		case <-p.done:
		default:
			close(p.done)
		}
		p.mu.Unlock()
		return nil
	}
	proc := p.cmd.Process
	done := p.done
	p.mu.Unlock()

	if proc == nil {
		p.mu.Lock()
		p.exited = true
		select {
		case <-done:
		default:
			close(done)
		}
		p.mu.Unlock()
		return nil
	}

	// Attempt graceful termination
	_ = terminateProcess(proc)

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		_ = proc.Kill()
		return ctx.Err()
	case <-time.After(2 * time.Second):
		_ = proc.Kill()
		return nil
	}
}
