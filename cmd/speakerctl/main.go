// speakerctl is the pinned TLS 1.3 management CLI for speakerd -pairing.
// It never disables TLS verification, never logs or prints bearer token values,
// and requires an explicit 64-hex SHA-256 certificate fingerprint or verified
// credential store for every authenticated operation.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/discovery"
	"speakerplatform/internal/legacy"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
	"speakerplatform/internal/source"
	"speakerplatform/internal/webcontrol"
)

const pairingPINEnv = "SPEAKER_PAIRING_PIN"

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(value string) error {
	*s = append(*s, value)
	return nil
}

type pairSummary struct {
	DeviceID        string    `json:"device_id"`
	Fingerprint     string    `json:"fingerprint"`
	TokenID         string    `json:"token_id"`
	Name            string    `json:"name"`
	ExpiresAt       time.Time `json:"expires_at"`
	CredentialsPath string    `json:"credentials_path"`
}

type statusSummary struct {
	DeviceID    string           `json:"device_id"`
	Fingerprint string           `json:"fingerprint"`
	TokenID     string           `json:"token_id"`
	Pairing     pairing.Snapshot `json:"pairing"`
	State       control.Snapshot `json:"state"`
}

type revokeSummary struct {
	DeviceID string `json:"device_id"`
	Revoked  string `json:"revoked"`
}

type webSummary struct {
	URL               string   `json:"url"`
	CSRFToken         string   `json:"csrf_token"`
	Rooms             []string `json:"rooms"`
	Backend           string   `json:"backend"`
	HardwareConnected bool     `json:"hardware_connected"`
}

type discoverSummary struct {
	Instance   string                   `json:"instance"`
	Service    string                   `json:"service"`
	Target     string                   `json:"target"`
	Host       string                   `json:"host"`
	Port       uint16                   `json:"port"`
	URL        string                   `json:"url"`
	Record     discovery.Record         `json:"record"`
	Descriptor pairingclient.Descriptor `json:"descriptor"`
}

func main() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if len(os.Args) > 1 && (os.Args[1] == "web" || os.Args[1] == "watch") {
		ctx, cancel = signal.NotifyContext(context.Background(), os.Interrupt)
	} else {
		ctx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
	}
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	if len(args) == 0 {
		return errors.New("usage: speakerctl <discover|probe|pair|admin-pair|admin-status|admin-set-password|admin-unlock|admin-lock|admin-ssh|status|network-status|hw-audio|bt-pin|wifi|reset-wifi|software-reset|reboot|watch|set|source|revoke|web> [flags]")
	}
	subcommand := args[0]
	subArgs := args[1:]

	switch subcommand {
	case "discover":
		return runDiscover(ctx, subArgs, stdout, stderr, dialContext)
	case "probe":
		return runProbe(ctx, subArgs, stdout, stderr, dialContext)
	case "pair":
		return runPair(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "admin-pair":
		return runAdminPair(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "admin-status":
		return runAdminStatus(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "admin-set-password":
		return runAdminSetPassword(ctx, subArgs, stdout, stderr, dialContext)
	case "admin-unlock":
		return runAdminUnlock(ctx, subArgs, stdout, stderr, dialContext)
	case "admin-lock":
		return runAdminLock(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "admin-ssh":
		return runAdminSSH(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "status":
		return runStatus(ctx, subArgs, stdout, stderr, dialContext)
	case "network-status":
		return runNetworkStatus(ctx, subArgs, stdout, stderr, dialContext)
	case "hw-audio":
		return runHardwareAudio(ctx, subArgs, stdout, stderr, dialContext)
	case "bt-pin":
		return runBluetoothPIN(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "wifi":
		return runWiFi(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "reset-wifi":
		return runResetWiFi(ctx, subArgs, getenv, stdout, stderr, dialContext)
	case "software-reset":
		return runSystemAction(ctx, "software-reset", subArgs, getenv, stdout, stderr, dialContext)
	case "reboot":
		return runSystemAction(ctx, "reboot", subArgs, getenv, stdout, stderr, dialContext)
	case "watch":
		return runWatch(ctx, subArgs, stdout, stderr, dialContext)
	case "set":
		return runSet(ctx, subArgs, stdout, stderr, dialContext)
	case "source":
		return runSource(ctx, subArgs, stdout, stderr, dialContext)
	case "revoke":
		return runRevoke(ctx, subArgs, stdout, stderr, dialContext)
	case "web":
		return runWeb(ctx, subArgs, stdout, stderr, dialContext)
	default:
		return fmt.Errorf("unknown subcommand %q", subcommand)
	}
}

func runDiscover(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverAddr := fs.String("server", "", "loopback UDP address (e.g. 127.0.0.1:port) of the DNS-SD _lithe-speaker._tcp.local. responder")
	deviceID := fs.String("device", "", "optional expected device identifier")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*serverAddr) == "" {
		return errors.New("-server is required")
	}
	client, adv, desc, err := discovery.DiscoverAndVerifyUDP(ctx, *serverAddr, 0x4201, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	if *deviceID != "" && desc.Device != *deviceID {
		return fmt.Errorf("%w: expected device %q, discovered %q", discovery.ErrMismatch, *deviceID, desc.Device)
	}
	baseURL, err := discovery.ValidateLoopbackEndpoint(adv.Host, adv.Port)
	if err != nil {
		return err
	}
	return writeJSON(stdout, discoverSummary{
		Instance:   adv.Record.DeviceID + "." + discovery.ServiceType,
		Service:    discovery.ServiceType,
		Target:     adv.Record.DeviceID + ".local.",
		Host:       adv.Host,
		Port:       adv.Port,
		URL:        baseURL,
		Record:     adv.Record,
		Descriptor: desc,
	})
}

func runProbe(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	deviceID := fs.String("device", "", "expected device identifier")
	host := fs.String("host", "127.0.0.1", "discovered loopback IPv4/IPv6 host when verifying -txt records")
	port := fs.Uint("port", 0, "discovered TCP port when verifying -txt records")
	var txt stringSliceFlag
	fs.Var(&txt, "txt", "optional DNS-SD TXT entry (repeatable) to cross-verify against the live TLS 1.3 leaf")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if len(txt) > 0 {
		if *port == 0 || *port > 65535 {
			return fmt.Errorf("%w: port must be between 1 and 65535", discovery.ErrEndpoint)
		}
		client, desc, err := discovery.ProbeAndVerify(ctx, *host, uint16(*port), txt, dialContext)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		if *deviceID != "" && desc.Device != *deviceID {
			return fmt.Errorf("%w: expected device %q, TXT has %q", discovery.ErrMismatch, *deviceID, desc.Device)
		}
		return writeJSON(stdout, desc)
	}
	desc, err := pairingclient.ProbeDescriptor(ctx, *baseURL, *deviceID, pairingclient.WithProbeDialer(dialContext))
	if err != nil {
		return err
	}
	return writeJSON(stdout, desc)
}

func runPair(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	deviceID := fs.String("device", "", "device identifier")
	fingerprint := fs.String("fingerprint", "", "64-hex SHA-256 certificate fingerprint to pin")
	clientName := fs.String("name", "speakerctl", "client label recorded on the token grant")
	credsPath := fs.String("credentials", "", "absolute path to write the 0600 credential store")
	pinFlag := fs.String("pin", "", "8-digit pairing PIN (defaults to SPEAKER_PAIRING_PIN environment variable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !filepath.IsAbs(*credsPath) {
		return errors.New("the credentials path must be absolute")
	}
	store, err := pairingclient.NewCredentialStore(*credsPath)
	if err != nil {
		return err
	}
	pin := *pinFlag
	if pin == "" && getenv != nil {
		pin = getenv(pairingPINEnv)
	}
	client, err := pairingclient.New(pairingclient.Config{
		BaseURL:     *baseURL,
		DeviceID:    *deviceID,
		Fingerprint: *fingerprint,
		AllowLAN:    true,
		DialContext: dialContext,
	})
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	cred, err := client.Pair(ctx, pin, *clientName)
	if err != nil {
		return err
	}
	if err := store.Save(cred); err != nil {
		return err
	}
	return writeJSON(stdout, pairSummary{
		DeviceID:        cred.DeviceID,
		Fingerprint:     cred.Fingerprint,
		TokenID:         cred.TokenID,
		Name:            cred.Name,
		ExpiresAt:       cred.ExpiresAt,
		CredentialsPath: store.Path(),
	})
}

func loadAuthenticatedClient(
	baseURL string,
	credsPath string,
	deviceID string,
	dialContext pairingclient.DialFunc,
) (*pairingclient.Client, pairingclient.ClientCredential, error) {
	if !filepath.IsAbs(credsPath) {
		return nil, pairingclient.ClientCredential{}, errors.New("the credentials path must be absolute")
	}
	if strings.TrimSpace(deviceID) == "" {
		return nil, pairingclient.ClientCredential{}, errors.New("-device is required")
	}
	store, err := pairingclient.NewCredentialStore(credsPath)
	if err != nil {
		return nil, pairingclient.ClientCredential{}, err
	}
	cred, err := store.Load(deviceID)
	if err != nil {
		return nil, pairingclient.ClientCredential{}, err
	}
	client, err := pairingclient.New(pairingclient.Config{
		BaseURL:     baseURL,
		DeviceID:    cred.DeviceID,
		Fingerprint: cred.Fingerprint,
		Token:       cred.Token,
		AllowLAN:    true,
		DialContext: dialContext,
	})
	if err != nil {
		return nil, pairingclient.ClientCredential{}, err
	}
	return client, cred, nil
}

func runStatus(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, cred, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	pairingStatus, err := client.PairingStatus(ctx)
	if err != nil {
		return err
	}
	state, err := client.State(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, statusSummary{
		DeviceID:    cred.DeviceID,
		Fingerprint: cred.Fingerprint,
		TokenID:     cred.TokenID,
		Pairing:     pairingStatus,
		State:       state,
	})
}

func runNetworkStatus(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("network-status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	status, err := client.NetworkStatus(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, status)
}

func runHardwareAudio(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("hw-audio", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	vol := fs.Int("volume", -1, "amplifier volume 0-100 (-1 keeps unchanged)")
	leftVol := fs.Int("left", -1, "left speaker channel volume 0-100 (-1 keeps unchanged)")
	rightVol := fs.Int("right", -1, "right speaker channel volume 0-100 (-1 keeps unchanged)")
	linkedFlag := fs.Int("linked", -1, "stereo L/R channel link: 0 unlink, 1 link (-1 keeps unchanged)")
	muteFlag := fs.Int("mute", -1, "mute flag: 0 unmute, 1 mute (-1 keeps unchanged)")
	src := fs.String("source", "", "hardware input source: wifi, bluetooth, aux, optical")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	var req control.HardwareAudioUpdate
	if *vol >= 0 {
		v := *vol
		req.Volume = &v
	}
	if *leftVol >= 0 {
		v := *leftVol
		req.LeftVolume = &v
	}
	if *rightVol >= 0 {
		v := *rightVol
		req.RightVolume = &v
	}
	if *linkedFlag >= 0 {
		l := *linkedFlag != 0
		req.ChannelsLinked = &l
	}
	if *muteFlag >= 0 {
		m := *muteFlag != 0
		req.Muted = &m
	}
	if *src != "" {
		s := *src
		req.Source = &s
	}
	if req.Volume == nil && req.LeftVolume == nil && req.RightVolume == nil && req.ChannelsLinked == nil && req.Muted == nil && req.Source == nil {
		st, err := client.HardwareAudioStatus(ctx)
		if err != nil {
			return err
		}
		return writeJSON(stdout, st)
	}
	st, err := client.UpdateHardwareAudio(ctx, req)
	if err != nil {
		return err
	}
	return writeJSON(stdout, st)
}

func applyAdminToken(client *pairingclient.Client, flagToken string, getenv func(string) string) {
	tok := strings.TrimSpace(flagToken)
	if tok == "" && getenv != nil {
		tok = strings.TrimSpace(getenv("SPEAKER_ADMIN_TOKEN"))
	}
	if tok != "" {
		client.SetAdminToken(tok)
	}
}

func runBluetoothPIN(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("bt-pin", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	pin := fs.String("pin", "", "Bluetooth pairing PIN (4-16 printable ASCII chars)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pin == "" {
		return errors.New("-pin is required")
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	if err := client.SetBluetoothPIN(ctx, *pin); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{"bluetooth_pin_set": true})
}

func runWiFi(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("wifi", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	ssid := fs.String("ssid", "", "Wi-Fi network SSID")
	psk := fs.String("psk", "", "Wi-Fi passphrase (empty for open network)")
	name := fs.String("name", "", "optional speaker display/AirPlay name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	res, err := client.ConfigureWiFi(ctx, *ssid, *psk, *name)
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runResetWiFi(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("reset-wifi", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	res, err := client.ResetWiFi(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runSystemAction(
	ctx context.Context,
	action string,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	var (
		res map[string]string
	)
	if action == "software-reset" {
		res, err = client.SoftwareReset(ctx)
	} else {
		res, err = client.Reboot(ctx)
	}
	if err != nil {
		return err
	}
	return writeJSON(stdout, res)
}

func runAdminStatus(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	st, err := client.AdminStatus(ctx)
	if err != nil {
		return err
	}
	return writeJSON(stdout, st)
}

func runAdminSetPassword(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-set-password", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	currentPW := fs.String("current-password", "", "existing Household Admin Password (when rotating)")
	newPW := fs.String("new-password", "", "new Household Admin Password (6-64 printable ASCII)")
	disableSSH := fs.Bool("disable-ssh", false, "disable on-device SSH when configuring Admin Mode")
	keepSSH := fs.Bool("enable-ssh", false, "explicitly enable on-device SSH")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	var disablePtr *bool
	if *disableSSH {
		v := true
		disablePtr = &v
	} else if *keepSSH {
		v := false
		disablePtr = &v
	}
	sess, err := client.SetAdminPassword(ctx, *currentPW, *newPW, disablePtr)
	if err != nil {
		return err
	}
	return writeJSON(stdout, sess)
}

func runAdminUnlock(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-unlock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	pw := fs.String("password", "", "Household Admin Password")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	sess, err := client.UnlockAdmin(ctx, *pw)
	if err != nil {
		return err
	}
	return writeJSON(stdout, sess)
}

func runAdminLock(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-lock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	if err := client.LockAdmin(ctx); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{"admin_unlocked": false})
}

func runAdminSSH(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-ssh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	adminToken := fs.String("admin-token", "", "optional X-Admin-Token header")
	enabledFlag := fs.Int("enabled", -1, "1 enable SSH, 0 disable SSH")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *enabledFlag != 0 && *enabledFlag != 1 {
		return errors.New("-enabled 0 or 1 is required")
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	applyAdminToken(client, *adminToken, getenv)
	st, err := client.SetSSHEnabled(ctx, *enabledFlag == 1)
	if err != nil {
		return err
	}
	return writeJSON(stdout, st)
}

func runAdminPair(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("admin-pair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<ip>:<port> endpoint URL")
	deviceID := fs.String("device", "", "device identifier")
	fingerprint := fs.String("fingerprint", "", "64-hex SHA-256 certificate fingerprint to pin")
	clientName := fs.String("name", "speakerctl", "client label recorded on the token grant")
	credsPath := fs.String("credentials", "", "absolute path to write the 0600 credential store")
	password := fs.String("password", "", "Household Admin Password (defaults to SPEAKER_ADMIN_PASSWORD env)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !filepath.IsAbs(*credsPath) {
		return errors.New("the credentials path must be absolute")
	}
	store, err := pairingclient.NewCredentialStore(*credsPath)
	if err != nil {
		return err
	}
	pw := *password
	if pw == "" && getenv != nil {
		pw = getenv("SPEAKER_ADMIN_PASSWORD")
	}
	client, err := pairingclient.New(pairingclient.Config{
		BaseURL:     *baseURL,
		DeviceID:    *deviceID,
		Fingerprint: *fingerprint,
		AllowLAN:    true,
		DialContext: dialContext,
	})
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	cred, sess, err := client.AdminPair(ctx, pw, *clientName)
	if err != nil {
		return err
	}
	if err := store.Save(cred); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"device_id":        cred.DeviceID,
		"fingerprint":      cred.Fingerprint,
		"token_id":         cred.TokenID,
		"name":             cred.Name,
		"expires_at":       cred.ExpiresAt,
		"credentials_path": store.Path(),
		"admin_token":      sess.AdminToken,
		"admin_expires_at": sess.ExpiresAt,
	})
}

func runSet(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	cmdID := fs.String("id", "cli-set-1", "unique command request ID")
	field := fs.String("field", "", "setting field name (e.g. bass, mid, treble, loudness, night_mode)")
	value := fs.Int("value", 0, "setting integer value")
	timeoutMS := fs.Int("timeout-ms", 1000, "command timeout in milliseconds (50..5000)")
	wait := fs.Bool("wait", false, "wait until the command reaches a terminal status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	var payloadValue any = *value
	if control.IsSoftwareField(*field) || legacy.Fields()[*field].Kind == "bool" {
		payloadValue = *value != 0
	}
	submitted, err := client.SubmitCommand(ctx, *cmdID, *field, payloadValue, *timeoutMS)
	if err != nil {
		return err
	}
	if *wait {
		finalCmd, err := client.WaitCommand(ctx, submitted.Command.ID, 15*time.Millisecond)
		if err != nil {
			return err
		}
		submitted.Command = finalCmd
	}
	return writeJSON(stdout, submitted)
}

func runSource(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("source", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	cmdID := fs.String("id", "cli-src-1", "unique source command request ID")
	operation := fs.String("operation", "", "source operation (select, release, reconcile)")
	sourceName := fs.String("source", "", "source identifier (airplay, bluetooth, aux, spotify, cast)")
	sessionID := fs.String("session", "", "optional receiver session identifier")
	takeover := fs.Bool("takeover", false, "explicitly authorize handover from an active source lease")
	timeoutMS := fs.Int("timeout-ms", 1000, "command timeout in milliseconds (50..5000)")
	wait := fs.Bool("wait", false, "wait until the source command reaches a terminal status")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	var takeoverPtr *bool
	if *takeover {
		v := true
		takeoverPtr = &v
	}
	var resolvedLease *source.Ticket
	if *operation == "release" {
		before, err := client.State(ctx)
		if err != nil {
			return err
		}
		if before.Source.Policy != nil && before.Source.Policy.Active != nil {
			ticket := before.Source.Policy.Active.Ticket
			resolvedLease = &ticket
		}
	}
	submitted, err := client.SubmitSource(ctx, pairingclient.SourceCommandRequest{
		ID:        *cmdID,
		Operation: control.SourceOperation(*operation),
		Source:    source.Source(*sourceName),
		SessionID: *sessionID,
		Takeover:  takeoverPtr,
		Lease:     resolvedLease,
		TimeoutMS: *timeoutMS,
	})
	if err != nil {
		return err
	}
	if *wait {
		finalCmd, err := client.WaitSourceCommand(ctx, submitted.SourceCommand.ID, 15*time.Millisecond)
		if err != nil {
			return err
		}
		submitted.SourceCommand = finalCmd
	}
	return writeJSON(stdout, submitted)
}

func runRevoke(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	tokenID := fs.String("token-id", "", "token ID to revoke (defaults to the credential store's own token ID)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, cred, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dialContext)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	targetID := *tokenID
	if targetID == "" {
		targetID = cred.TokenID
	}
	if err := client.RevokeToken(ctx, targetID); err != nil {
		return err
	}
	return writeJSON(stdout, revokeSummary{
		DeviceID: cred.DeviceID,
		Revoked:  targetID,
	})
}

func runWeb(
	ctx context.Context,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	dialContext pairingclient.DialFunc,
) error {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:0", "explicit loopback address for the local web control gateway")
	demo := fs.Bool("demo", false, "spin up built-in simulated multi-room demonstration speakers")
	var roomSpecs stringSliceFlag
	fs.Var(&roomSpecs, "room", "room spec: <device>=<https-url>=<credentials-path>[=<display-name>] (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*demo && len(roomSpecs) == 0 {
		return errors.New("at least one -room <device>=<https-url>=<credentials-path>[=<display-name>] flag or -demo is required")
	}
	rooms := make([]webcontrol.RoomConfig, 0, len(roomSpecs))
	roomIDs := make([]string, 0, len(roomSpecs))
	defer func() {
		for _, r := range rooms {
			r.Client.CloseIdleConnections()
		}
	}()
	if *demo {
		demoSpecs := []struct {
			id   string
			name string
		}{
			{"living-room-1", "Living Room (Ceiling Pair)"},
			{"kitchen-2", "Kitchen (Ceiling Pair)"},
			{"patio-3", "Patio"},
		}
		for i, spec := range demoSpecs {
			bridge := &control.SimulatedBridge{Outer: true, Delay: 2 * time.Millisecond}
			engine, err := control.NewWithOptions(bridge, control.Options{QueueDepth: 8, SimulateSources: true})
			if err != nil {
				return err
			}
			defer engine.Close()

			identity, err := pairing.NewIdentity(spec.id, nil)
			if err != nil {
				return err
			}
			manager, err := pairing.New(pairing.Config{DeviceID: spec.id})
			if err != nil {
				return err
			}
			pin, err := manager.RotatePIN()
			if err != nil {
				return err
			}
			apiSrv, err := pairingapi.New(engine, identity, manager)
			if err != nil {
				return err
			}
			l, err := apiSrv.Listen("127.0.0.1:0")
			if err != nil {
				return err
			}
			defer l.Close()
			defer apiSrv.Shutdown(context.Background())
			go func() { _ = apiSrv.Serve(l) }()

			baseURL := "https://" + l.Addr().String()
			pairClient, err := pairingclient.New(pairingclient.Config{
				BaseURL:     baseURL,
				DeviceID:    spec.id,
				Fingerprint: identity.Fingerprint(),
				DialContext: dialContext,
			})
			if err != nil {
				return err
			}
			cred, err := pairClient.Pair(ctx, pin, fmt.Sprintf("Demo Gateway %d", i+1))
			pairClient.CloseIdleConnections()
			if err != nil {
				return err
			}
			authedClient, err := pairingclient.New(pairingclient.Config{
				BaseURL:     baseURL,
				DeviceID:    spec.id,
				Fingerprint: cred.Fingerprint,
				Token:       cred.Token,
				DialContext: dialContext,
			})
			if err != nil {
				return err
			}
			// Reconcile initial source ownership so the demo speaker enters idle/ready state
			recID := fmt.Sprintf("boot-rec-%s", spec.id)
			if _, err := authedClient.SubmitSource(ctx, pairingclient.SourceCommandRequest{
				ID:        recID,
				Operation: control.ReconcileSource,
				TimeoutMS: 2000,
			}); err != nil {
				return fmt.Errorf("initial source reconcile submit for %s: %w", spec.id, err)
			}
			if recCmd, err := authedClient.WaitSourceCommand(ctx, recID, 50*time.Millisecond); err != nil {
				return fmt.Errorf("initial source reconcile wait for %s: %w", spec.id, err)
			} else if recCmd.Status != "confirmed" {
				return fmt.Errorf("initial source reconcile for %s finished with status %q (%s)", spec.id, recCmd.Status, recCmd.Error)
			}

			rooms = append(rooms, webcontrol.RoomConfig{
				DeviceID: spec.id,
				Name:     spec.name,
				Client:   authedClient,
			})
			roomIDs = append(roomIDs, spec.id)
		}
	} else {
		for _, spec := range roomSpecs {
			parts := strings.SplitN(spec, "=", 4)
			if len(parts) < 3 {
				return fmt.Errorf("invalid -room spec %q: expected <device>=<https-url>=<credentials-path>[=<display-name>]", spec)
			}
			devID, baseURL, credsPath := parts[0], parts[1], parts[2]
			displayName := devID
			if len(parts) == 4 && strings.TrimSpace(parts[3]) != "" {
				displayName = parts[3]
			}
			client, _, err := loadAuthenticatedClient(baseURL, credsPath, devID, dialContext)
			if err != nil {
				return fmt.Errorf("room %s: %w", devID, err)
			}
			rooms = append(rooms, webcontrol.RoomConfig{
				DeviceID: devID,
				Name:     displayName,
				Client:   client,
			})
			roomIDs = append(roomIDs, devID)
		}
	}
	srv, err := webcontrol.New(webcontrol.Config{Rooms: rooms})
	if err != nil {
		return err
	}
	listener, err := srv.Listen(*listen)
	if err != nil {
		return err
	}
	defer listener.Close()

	if err := writeJSON(stdout, webSummary{
		URL:               "http://" + listener.Addr().String(),
		CSRFToken:         srv.CSRFToken(),
		Rooms:             roomIDs,
		Backend:           "simulated",
		HardwareConnected: false,
	}); err != nil {
		return err
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
