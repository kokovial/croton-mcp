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
	watchRetry        = 50 * time.Millisecond
)

var errWatchBackground = errors.New("watch-inbox runs only in the terminal's foreground; run it there to count from then on")

// runWatchInbox counts new Inbox entries on the owner's terminal until it is
// stopped or loses the foreground, over its own adapter and Bridge connection.
// Nothing runs the credential helper or dials Bridge before the owner types yes.
func runWatchInbox(ctx context.Context, arguments []string, tty io.ReadWriter, foreground func() bool, stderr io.Writer, after func(time.Duration) <-chan time.Time) error {
	if !foreground() {
		return errWatchBackground
	}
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

	// Ctrl-Z ends the watch, so the shell never holds it suspended. After a
	// stop that cannot be caught, resuming in the background cancels any check
	// still running, though one whose reply came in meanwhile may send more
	// reads first.
	ctx, leave := context.WithCancelCause(ctx)
	defer leave(nil)
	suspensions := make(chan os.Signal, 1)
	signal.Notify(suspensions, syscall.SIGTSTP, syscall.SIGCONT)
	defer signal.Stop(suspensions)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case received := <-suspensions:
				if received == syscall.SIGTSTP || !foreground() {
					leave(errWatchBackground)
				}
			}
		}
	}()

	loaded, err := config.Load(*path)
	if err != nil {
		return err
	}
	adapter, err := bridge.NewAdapter(loaded)
	if err != nil {
		return err
	}
	if err := confirmWatch(ctx, tty, foreground); err != nil {
		return err
	}

	auditor := mcpserver.NewAuditor(loaded.Audit, stderr)
	adapter.AuditGate(auditor.Gate)
	// Logout keeps its command timeout; then queued audit lines get one second.
	defer func() {
		_ = adapter.Close()
		waitForCleanup(auditor.Flush)
	}()

	err = watchInbox(ctx, adapter, tty, foreground, after)
	if context.Cause(ctx) == errWatchBackground {
		return errWatchBackground
	}
	return err
}

func confirmWatch(ctx context.Context, tty io.ReadWriter, foreground func() bool) error {
	cancelled := errors.New("watch-inbox cancelled; nothing was checked")
	err := writeTerminal(ctx, tty, foreground, fmt.Sprintf("watch-inbox checks the Inbox through Bridge every %d seconds and shows only counts of new entries on this\n"+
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

// writeTerminal writes text while the watch holds the foreground. Output paused
// with Ctrl-S takes nothing until the owner resumes it, so each retry checks
// again that the terminal is still the watch's to write to.
func writeTerminal(ctx context.Context, tty io.Writer, foreground func() bool, text string) error {
	for text != "" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !foreground() {
			return errWatchBackground
		}
		n, err := tty.Write([]byte(text))
		text = text[n:]
		if errors.Is(err, syscall.EAGAIN) {
			select {
			case <-ctx.Done():
			case <-time.After(watchRetry):
			}
		} else if err != nil {
			return errNoOwnerTerminal
		}
	}
	return nil
}

// watchTerminal is the owner's terminal, with its descriptor taken once
// because File.Fd undoes nonblocking mode.
type watchTerminal struct {
	*os.File
	fd int
}

// Write takes what fits now, possibly less than p, and fails with EAGAIN
// rather than wait on paused output. Reads still block.
func (tty watchTerminal) Write(p []byte) (int, error) {
	if err := unix.SetNonblock(tty.fd, true); err != nil {
		return 0, err
	}
	defer func() { _ = unix.SetNonblock(tty.fd, false) }()
	n, err := unix.Write(tty.fd, p)
	return max(n, 0), err
}

// foreground reports whether this process's group holds the terminal, which
// the shell keeps from a background command and takes back from a stopped one.
// Losing it ends the watch, so from then on the process ignores SIGTTOU: with
// stty tostop, its last lines on standard error would stop it before it exits.
// Ignoring it any sooner would pass that on to the credential command.
func (tty watchTerminal) foreground() bool {
	group, err := unix.IoctlGetInt(tty.fd, unix.TIOCGPGRP)
	held := err == nil && group == unix.Getpgrp()
	if !held {
		signal.Ignore(syscall.SIGTTOU)
	}
	return held
}

// watchInbox records where the Inbox ends, then prints the count of each page
// of entries added since. Only a first check has no cursor, so a failed one
// ends the watch rather than skipping mail behind a new baseline. Outside the
// foreground it neither checks nor prints. It returns nil once ctx is canceled.
func watchInbox(ctx context.Context, adapter *bridge.Adapter, tty io.Writer, foreground func() bool, after func(time.Duration) <-chan time.Time) error {
	cursor := ""
	for {
		if !foreground() {
			return errWatchBackground
		}
		page, err := adapter.InboxArrivals(ctx, cursor, watchPageLimit)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// Bridge errors are fixed codes without mail or account details.
			return fmt.Errorf("watch-inbox stopped: an Inbox check failed (%s); run it again to count from then on", bridge.CodeOf(err))
		}
		cursor = page.NextCursor

		// Truncated only means UIDs are left to check, so a page can be empty
		// with more remaining.
		wait, more := watchInterval, ""
		if page.Truncated {
			wait, more = watchContinuation, ", more remaining to check"
		}
		if count := len(page.Messages); count > 0 {
			err := writeTerminal(ctx, tty, foreground, fmt.Sprintf("New Inbox entries: %d%s\n", count, more))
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
