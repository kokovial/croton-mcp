//go:build linux || darwin

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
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
	watchRetry        = 10 * time.Millisecond
	watchRetryParts   = 5
)

var errWatchBackground = errors.New("watch-inbox runs only in the terminal's foreground; run it there to count from then on")

// runWatchInbox counts new Inbox entries on the owner's terminal until it is
// stopped or loses the foreground, over its own adapter and Bridge connection.
// With --hook it also sends each count to the owner's loopback receiver.
// Nothing runs the credential helper, dials Bridge or sends an event before the
// owner types yes.
func runWatchInbox(ctx context.Context, arguments []string, tty io.ReadWriter, foreground func() bool, stderr io.Writer, after func(time.Duration) <-chan time.Time) error {
	if !foreground() {
		return errWatchBackground
	}
	flags := flag.NewFlagSet("watch-inbox", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "absolute path to the Croton configuration file")
	// An empty path is refused like any other bad one, not taken as no hook.
	var hookPath *string
	flags.Func("hook", "absolute path to the webhook file", func(path string) error {
		hookPath = &path
		return nil
	})
	if err := flags.Parse(arguments); err != nil || flags.NArg() != 0 {
		return errors.New("invalid arguments")
	}
	if *path == "" {
		return errors.New("usage: croton-mcp watch-inbox --config <absolute path> [--hook <absolute path>]")
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Ctrl-Z ends the watch, so the shell never holds it suspended. After a
	// stop that cannot be caught, resuming in the background cancels any check
	// still running, though one whose reply came in meanwhile may send more
	// reads first. With a hook, resuming in the foreground ends the watch too:
	// the shell held the terminal meanwhile, and a retry may be overdue.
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
				// Asked first, as in the background it also ignores SIGTTOU.
				held := foreground()
				if received == syscall.SIGTSTP || hookPath != nil || !held {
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
	var hook *config.Hook
	if hookPath != nil {
		loaded, err := config.LoadHook(*hookPath)
		if err != nil {
			return err
		}
		hook = &loaded
	}
	if err := confirmWatch(ctx, tty, foreground, hook); err != nil {
		return err
	}

	auditor := mcpserver.NewAuditor(loaded.Audit, stderr)
	adapter.AuditGate(auditor.Gate)
	// Logout keeps its command timeout; then queued audit lines get one second.
	defer func() {
		_ = adapter.Close()
		waitForCleanup(auditor.Flush)
	}()

	err = watchInbox(ctx, adapter, hook, tty, foreground, after)
	if context.Cause(ctx) == errWatchBackground {
		return errWatchBackground
	}
	return err
}

func confirmWatch(ctx context.Context, tty io.ReadWriter, foreground func() bool, hook *config.Hook) error {
	cancelled := errors.New("watch-inbox cancelled; nothing was checked")
	delivery := ""
	if hook != nil {
		delivery = fmt.Sprintf("It also sends each count, signed, to\n%s\n"+
			"The app there learns how many entries arrive and when. Any program holding that port would receive the same.\n\n", hookDestination(*hook))
	}
	err := writeTerminal(ctx, tty, foreground, fmt.Sprintf("watch-inbox checks the Inbox through Bridge every %d seconds and shows only counts of new entries on this\n"+
		"terminal, until you stop it with Ctrl-C.\n\n%sType yes to start: ", watchInterval/time.Second, delivery))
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

// pauseRetry pauses before another attempt, so that a signal that resumed the
// watch ends it first. A wait can run out while the watch is stopped, and so can
// part of this pause: only parts that end on time count, so one always follows.
func pauseRetry(ctx context.Context, after func(time.Duration) <-chan time.Time) {
	for parts := 0; parts < watchRetryParts; {
		start := time.Now()
		select {
		case <-ctx.Done():
			return
		case <-after(watchRetry):
		}
		if time.Since(start) < 2*watchRetry {
			parts++
		}
	}
}

// deliverCount sends one page's count to hook until the receiver accepts it. No
// valid reply, 429 and 5xx are tried again with the same signed event.
func deliverCount(ctx context.Context, hook config.Hook, count int, foreground func() bool, after func(time.Duration) <-chan time.Time) error {
	event := newHookEvent(hook, "inbox_entries", count)
	for _, wait := range []time.Duration{time.Second, 4 * time.Second, 0} {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !foreground() {
			return errWatchBackground
		}
		status := event.post(ctx)
		if status >= 200 && status <= 299 {
			return nil
		}
		if status != 0 && status != http.StatusTooManyRequests && (status < 500 || status > 599) {
			return errors.New("watch-inbox stopped: the receiver refused an event, which is not sent again; run it again to count from then on")
		}
		if wait == 0 {
			break
		}
		select {
		case <-ctx.Done():
		case <-after(wait):
			pauseRetry(ctx, after)
		}
	}
	return errors.New("watch-inbox stopped: three attempts to deliver an event failed, and it is not sent again; run it again to count from then on")
}

// watchInbox records where the Inbox ends, then prints the count of each page
// of entries added since and delivers it to any hook before the next check.
// Only a first check has no cursor, so a failed one ends the watch rather than
// skipping mail behind a new baseline. Outside the foreground it neither
// checks, prints nor delivers. It returns nil once ctx is canceled.
func watchInbox(ctx context.Context, adapter *bridge.Adapter, hook *config.Hook, tty io.Writer, foreground func() bool, after func(time.Duration) <-chan time.Time) error {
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
			if err == nil && hook != nil {
				err = deliverCount(ctx, *hook, count, foreground, after)
			}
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
