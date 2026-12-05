// Package releaseinfo identifies the audio executables actually installed.
// A matching digest is an interoperability preflight, not a synchronization test.
package releaseinfo

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

var (
	installedCacheMu     sync.Mutex
	installedCacheStamp  string
	installedCacheDigest string
)

func Fingerprint(files map[string]string) (string, error) {
	if len(files) == 0 {
		return "", fmt.Errorf("empty runtime inventory")
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	combined := sha256.New()
	for _, name := range names {
		f, err := os.Open(files[name])
		if err != nil {
			return "", err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			f.Close()
			return "", fmt.Errorf("invalid runtime component %s", name)
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(combined, "%s\x00%x\n", name, h.Sum(nil))
	}
	return hex.EncodeToString(combined.Sum(nil)), nil
}

func InstalledFingerprint() string {
	const root = "/system/chrome/rw/runtime/"
	const selfExe = "/proc/self/exe"
	inv := runtimeInventory(root, selfExe)
	stamp := inventoryStamp(inv)
	if stamp != "" {
		installedCacheMu.Lock()
		if stamp == installedCacheStamp && installedCacheDigest != "" {
			cached := installedCacheDigest
			installedCacheMu.Unlock()
			return cached
		}
		installedCacheMu.Unlock()
	}
	value, err := Fingerprint(inv)
	if err != nil {
		return ""
	}
	if stamp != "" {
		installedCacheMu.Lock()
		installedCacheStamp = stamp
		installedCacheDigest = value
		installedCacheMu.Unlock()
	}
	return value
}

func inventoryStamp(files map[string]string) string {
	if len(files) == 0 {
		return ""
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		path := files[name]
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return ""
		}
		fmt.Fprintf(&b, "%s=%s:%d:%d;", name, path, info.Size(), info.ModTime().UnixNano())
	}
	return b.String()
}

func installedFingerprintFrom(root, selfExe string) string {
	value, err := Fingerprint(runtimeInventory(root, selfExe))
	if err != nil {
		return ""
	}
	return value
}

func isExecutableFile(info os.FileInfo) bool {
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

func runtimeInventory(root, executable string) map[string]string {
	receiver := filepath.Join(root, "receivers", "current", "shairport-sync")
	if info, err := os.Stat(receiver); err != nil || !isExecutableFile(info) {
		receiver = filepath.Join(root, "bin", "shairport-sync")
	}
	files := map[string]string{
		"speakerd":       executable,
		"pcm-alsa-hw":    filepath.Join(root, "bin", "pcm-alsa-hw"),
		"shairport-sync": receiver,
		"nqptp":          filepath.Join(root, "bin", "nqptp"),
	}
	proxy := filepath.Join(root, "bin", "bt-hci-proxy")
	if _, err := os.Stat(proxy); !errors.Is(err, os.ErrNotExist) {
		files["bt-hci-proxy"] = proxy
	}
	return files
}
