package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"speakerplatform/internal/bluetooth"
)

func main() {
	devID := flag.Int("dev", 0, "HCI adapter index (e.g. 0 for hci0)")
	socketPath := flag.String("socket", "/tmp/bt-hci-proxy.sock", "Unix socket path exposed to speakerd")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := bluetooth.RunHCIProxy(ctx, uint16(*devID), *socketPath); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
