//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/config"
	"github.com/kokovial/croton-mcp/internal/mcpserver"
	"golang.org/x/sys/unix"
)

const (
	watchInterval     = 60 * time.Second
	watchContinuation = time.Second
	watchPageLimit    = 20
)

// runWatchInbox counts new Inbox entries on the owner's terminal until it is
// stopped or loses the foreground, over its own adapter and Bridge connection.
// Nothing runs the credential helper or dials Bridge before the owner types yes.
func runWatchInbox(ctx context.Context, arguments []string, tty io.ReadWriter, foreground func() bool, stderr io.Writer, after func(time.Duration) <-chan time.Time) error {
	flags := flag.NewFlagSet("watch-inbox", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "absolute path to the Croton configuration file")
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments")
	}
	if *path == "" {
		return errors.New("usage: croton-mcp watch-inbox --config <absolute path>")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()

	loaded, err := config.Load(*path)
	if err != nil {
		return err
	}
	adapter, err := bridge.NewAdapter(loaded)
	if err != nil {
		return err
	}
	if err := confirmWatch(ctx, tty); err != nil {
		return err
	}

	auditor := mcpserver.NewAuditor(loaded.Audit, stderr)
	adapter.AuditGate(auditor.Gate)
	// Logout keeps its command timeout; then queued audit lines get one second.
	defer func() {
		_ = adapter.Close()
		waitForCleanup(auditor.Flush)
	}()

	return watchInbox(ctx, adapter, tty, foreground, after)
}

func confirmWatch(ctx context.Context, tty io.ReadWriter) error {
	cancelled := errors.New("watch-inbox cancelled; nothing was checked")
	err := writeTerminal(ctx, tty, fmt.Sprintf("watch-inbox checks the Inbox through Bridge every %d seconds and shows only counts of new entries on this\n"+
		"terminal, until you stop it with Ctrl-C.\n\nType yes to start: ", watchInterval/time.Second))
	if ctx.Err() != nil {
		return cancelled
	}
	if err != nil {
		return err
	}

	// The signal context holds off Ctrl-C, so the prompt watches it instead.
	answer := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(tty).ReadSlice('\n')
		answer <- err == nil && strings.TrimSpace(string(line)) == "yes"
	}()
	select {
	case <-ctx.Done():
	case yes := <-answer:
		if yes {
			return nil
		}
	}
	return cancelled
}

// writeTerminal writes text unless ctx ends first, because output paused with
// Ctrl-S holds a terminal write until the owner resumes it.
func writeTerminal(ctx context.Context, tty io.Writer, text string) error {
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(tty, text)
		written <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-written:
		if err != nil {
			return errNoOwnerTerminal
		}
		return nil
	}
}

// inForeground reports whether this process's group holds tty's foreground,
// which the shell takes back when the owner suspends the command.
func inForeground(tty *os.File) bool {
	group, err := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
	return err == nil && group == unix.Getpgrp()
}

// watchInbox records where the Inbox ends, then prints the count of each page
// of entries added since. Only a first check has no cursor, so a failed one
// ends the watch rather than skipping mail behind a new baseline. Outside the
// foreground it neither checks nor prints. It returns nil once ctx is canceled.
func watchInbox(ctx context.Context, adapter *bridge.Adapter, tty io.Writer, foreground func() bool, after func(time.Duration) <-chan time.Time) error {
	background := errors.New("watch-inbox stopped: it is no longer in the terminal's foreground; run it again to count from then on")
	cursor := ""
	for {
		if !foreground() {
			return background
		}
		page, err := adapter.InboxArrivals(ctx, cursor, watchPageLimit)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// Bridge errors are fixed codes without mail or account details.
			return fmt.Errorf("watch-inbox stopped: an Inbox check failed (%s); run it again to count from then on", bridge.CodeOf(err))
		}
		if !foreground() {
			return background
		}
		cursor = page.NextCursor

		// Truncated only means UIDs are left to check, so a page can be empty
		// with more remaining.
		wait, more := watchInterval, ""
		if page.Truncated {
			wait, more = watchContinuation, ", more remaining to check"
		}
		if count := len(page.Messages); count > 0 {
			err := writeTerminal(ctx, tty, fmt.Sprintf("New Inbox entries: %d%s\n", count, more))
			if ctx.Err() != nil {
				return nil
			}
			if err != nil {
				return err
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-after(wait):
		}
	}
}
