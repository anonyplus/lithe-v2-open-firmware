// benchlaunch runs a verified simulated speakerd for a bounded Linux trial.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

const maxBinaryBytes = 32 << 20

func launch(ctx context.Context, path, expected string, simulateSources bool) error {
	if os.Geteuid() == 0 {
		return errors.New("bench launcher requires an unprivileged account")
	}
	if !filepath.IsAbs(path) || len(expected) != sha256.Size*2 {
		return errors.New("supply an absolute executable path and its SHA-256")
	}
	if len(os.Getenv("SPEAKER_DEV_TOKEN")) < 32 {
		return errors.New("SPEAKER_DEV_TOKEN must have at least 32 characters")
	}
	staged, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !staged.Mode().IsRegular() {
		return errors.New("expected a regular staged executable path")
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 ||
		info.Size() <= 0 || info.Size() > maxBinaryBytes {
		return errors.New("expected a bounded, regular executable without set-ID bits")
	}
	// Linux can clear the parent-death signal when exec grants capabilities.
	fdPath := fmt.Sprintf("/proc/self/fd/%d", file.Fd())
	if _, err := syscall.Getxattr(fdPath, "security.capability", nil); !errors.Is(err, syscall.ENODATA) && !errors.Is(err, syscall.EOPNOTSUPP) {
		return errors.New("cannot establish that the executable has no file capabilities")
	}
	digest := sha256.New()
	n, err := io.Copy(digest, io.LimitReader(file, maxBinaryBytes+1))
	if err != nil {
		return err
	}
	if n != info.Size() || hex.EncodeToString(digest.Sum(nil)) != expected {
		return errors.New("executable SHA-256 mismatch")
	}

	// Exec the verified inode from immutable staging, even if its path was
	// replaced. Keep the creating OS thread alive until the child exits.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	args := []string{"-listen", "127.0.0.1:0", "-bridge-mode", "stock-mcu"}
	if simulateSources {
		args = append(args, "-simulate-sources")
	}
	child := exec.CommandContext(ctx, "/proc/self/fd/3", args...)
	child.ExtraFiles = []*os.File{file}
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
	child.WaitDelay = 3 * time.Second
	if err := child.Start(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bench child_pid=%d\n", child.Process.Pid)
	err = child.Wait()
	if ctx.Err() != nil && child.ProcessState.Success() {
		return nil
	}
	return err
}

func main() {
	path := flag.String("speakerd", "", "absolute path to the trusted simulated speakerd")
	digest := flag.String("sha256", "", "expected SHA-256 from the trusted build")
	lifetime := flag.Duration("lifetime", 45*time.Second, "maximum trial duration before stopping the child")
	simulateSources := flag.Bool("simulate-sources", false, "enable simulated source arbitration in speakerd")
	flag.Parse()
	if *lifetime < time.Second || *lifetime > 5*time.Minute {
		fmt.Fprintln(os.Stderr, "lifetime must be between one second and five minutes")
		os.Exit(2)
	}
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(interrupted, *lifetime)
	defer cancel()
	if err := launch(ctx, *path, *digest, *simulateSources); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
