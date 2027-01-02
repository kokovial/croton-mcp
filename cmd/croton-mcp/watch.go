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
)

const (
	watchInterval     = 60 * time.Second
	watchContinuation = time.Second
	watchPageLimit    = 20
)

var errWatchNoTerminal = errors.New("owner terminal unavailable")

// runWatchInbox counts new Inbox entries on the owner's terminal until it is
// stopped, over its own adapter and Bridge connection. Nothing runs the
// credential helper or dials Bridge before the owner types yes. after starts
// each wait, as time.After does.
func runWatchInbox(ctx context.Context, arguments []string, tty io.ReadWriter, stderr io.Writer, after func(time.Duration) <-chan time.Time) error {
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
	// As for stdio: logout keeps its command timeout, then queued audit lines
	// get one second to reach stderr.
	defer func() {
		_ = adapter.Close()
		waitForCleanup(auditor.Flush)
	}()

	return watchInbox(ctx, adapter, tty, after)
}

func confirmWatch(ctx context.Context, tty io.ReadWriter) error {
	if _, err := fmt.Fprintf(tty, "watch-inbox checks the Inbox through Bridge every %d seconds and shows only counts of new entries on this\n"+
		"terminal, until you stop it with Ctrl-C.\n\nType yes to start: ", watchInterval/time.Second); err != nil {
		return errWatchNoTerminal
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
	return errors.New("watch-inbox cancelled; nothing was checked")
}

// watchInbox records where the Inbox ends, then prints the count of each page
// of entries added since. Only a first check has no cursor, so a failed one
// ends the watch rather than skipping mail behind a new baseline. It returns
// nil once ctx is canceled.
func watchInbox(ctx context.Context, adapter *bridge.Adapter, tty io.Writer, after func(time.Duration) <-chan time.Time) error {
	cursor := ""
	for {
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
			if _, err := fmt.Fprintf(tty, "New Inbox entries: %d%s\n", count, more); err != nil {
				return errWatchNoTerminal
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-after(wait):
		}
	}
}
