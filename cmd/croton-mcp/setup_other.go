//go:build !linux && !darwin

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

// Setup publishes through descriptor-relative, no-follow opens that only
// Linux and Darwin provide here.
func runSetup([]string, io.ReadWriter) error {
	return errors.New("setup is unavailable on this platform")
}

// The watch needs the terminal's foreground process group.
func runWatchInbox(context.Context, []string, io.ReadWriter, func() bool, io.Writer, func(time.Duration) <-chan time.Time) error {
	return errors.New("watch-inbox is unavailable on this platform")
}

type watchTerminal struct {
	*os.File
	fd int
}

func (watchTerminal) foreground() bool { return false }
