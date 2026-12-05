//go:build !linux

package airplay

import "context"

// RunMetadataPipeReader is only implemented on Linux where shairport-sync writes the metadata FIFO.
func RunMetadataPipeReader(ctx context.Context, pipePath string, onChange func(Metadata)) {}
