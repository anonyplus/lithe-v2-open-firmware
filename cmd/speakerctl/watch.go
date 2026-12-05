package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"

	"speakerplatform/internal/pairingclient"
)

// runWatch prints full state/availability replacements as NDJSON. It never
// submits commands; reconnecting cannot repeat an uncertain operation.
func runWatch(ctx context.Context, args []string, stdout, stderr io.Writer, dial pairingclient.DialFunc) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(stderr)
	baseURL := fs.String("url", "", "https://<loopback-ip>:<port> endpoint URL")
	credsPath := fs.String("credentials", "", "absolute path to the credential store")
	deviceID := fs.String("device", "", "device identifier")
	count := fs.Int("count", 0, "stop after this many available snapshots; zero watches until interrupted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *count < 0 || fs.NArg() != 0 {
		return errors.New("watch requires a nonnegative -count and no positional arguments")
	}
	client, _, err := loadAuthenticatedClient(*baseURL, *credsPath, *deviceID, dial)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	updates, failures, err := client.WatchState(ctx, pairingclient.WatchOptions{})
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(stdout)
	seen := 0
	for update := range updates {
		if err := encoder.Encode(update); err != nil {
			return err
		}
		if update.Available {
			seen++
			if *count > 0 && seen >= *count {
				return nil
			}
		}
	}
	for failure := range failures {
		return failure
	}
	return nil
}
