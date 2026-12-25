package debuglog

import (
	"bufio"
	"context"
	"io"
	"os"
	"time"
)

// TailOptions controls tail behavior
type TailOptions struct {
	Follow bool // Keep watching for new entries
}

// Tail outputs entries from a session file, optionally following for new entries
func Tail(ctx context.Context, filePath string, w io.Writer, opts TailOptions) error {
	file, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer file.Close()

	reader := bufio.NewReader(file)

	// First, read all existing content
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		FormatTailEntry(w, line)
	}

	// If not following, we're done
	if !opts.Follow {
		return nil
	}

	// Follow mode: poll for new content
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// Try to read more lines
			for {
				line, err := reader.ReadBytes('\n')
				if err == io.EOF {
					break
				}
				if err != nil {
					return err
				}
				FormatTailEntry(w, line)
			}
		}
	}
}
