package webcontrol

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync/atomic"
	"syscall"
	"time"
)

// allowLoopbackAudioFetch is enabled only in local unit tests that serve audio
// from httptest.NewServer on 127.0.0.1 / [::1]. Production gateways reject all
// loopback, link-local, unspecified, and cloud-metadata addresses at dial time.
var allowLoopbackAudioFetch atomic.Bool

// isRestrictedAudioIP blocks SSRF targets at socket connection time so DNS
// rebinding or redirects cannot reach loopback, link-local (169.254.169.254),
// unspecified, or multicast addresses.
func isRestrictedAudioIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	if addr.IsLoopback() && !allowLoopbackAudioFetch.Load() {
		return true
	}
	return false
}

// fetchAudio retrieves a remote announcement asset on behalf of the speaker.
//
// The gateway performs the fetch and the speaker never does: a pushable
// audio_url must not turn into a server-side request from the device. Only
// http/https is accepted, redirects are bounded, loopback/link-local/metadata
// IPs are blocked at dial time, and the body is capped at the same size limit
// as an upload.
func fetchAudio(ctx context.Context, raw string) ([]byte, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("malformed audio_url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("audio_url must use http or https")
	}
	if parsed.Host == "" {
		return nil, errors.New("audio_url has no host")
	}
	dialer := &net.Dialer{
		Timeout: 3 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("invalid dial address %q: %w", address, err)
			}
			ip, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("invalid dial IP %q: %w", host, err)
			}
			if isRestrictedAudioIP(ip) {
				return fmt.Errorf("audio_url target IP %s is restricted (loopback or link-local/metadata blocked)", ip)
			}
			return nil
		},
	}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          2,
		IdleConnTimeout:       5 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("audio_url exceeded the redirect limit")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("audio_url redirect left http/https")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("audio_url returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSoundFileSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSoundFileSize {
		return nil, fmt.Errorf("audio_url payload exceeds %d bytes", maxSoundFileSize)
	}
	if len(data) == 0 {
		return nil, errors.New("audio_url returned no data")
	}
	return data, nil
}
