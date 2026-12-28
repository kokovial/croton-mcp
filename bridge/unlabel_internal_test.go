package bridge

import (
	"bufio"
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// expiresOnFlag reports its deadline as passed once expired is set, without
// closing Done, so the connection stays open and only the wrapper's mapping
// sees the expiry.
type expiresOnFlag struct {
	context.Context
	expired *atomic.Bool
}

func (ctx expiresOnFlag) Err() error {
	if ctx.expired.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

// The deadline expires after go-imap has read the EXPUNGE's whole tagged NO
// but before the bounded wrapper returns. The refusal keeps its meaning, so
// RemoveLabel reports partial rather than unknown.
func TestExpungeUIDKeepsWholeRefusalPastDeadline(t *testing.T) {
	client, server := net.Pipe()
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
		<-done
	})

	var expired atomic.Bool
	go func() {
		defer close(done)
		if _, err := server.Write([]byte("* OK [CAPABILITY IMAP4rev1 UIDPLUS] synthetic\r\n")); err != nil {
			return
		}
		reader := bufio.NewReader(server)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSuffix(line, "\r\n"), " ")
			reply := tag + " OK done\r\n"
			if command == "UID EXPUNGE 7" {
				expired.Store(true)
				reply = tag + " NO refused\r\n"
			}
			if _, err := server.Write([]byte(reply)); err != nil {
				return
			}
		}
	}()

	setup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	session, err := newIMAPSessionOver(setup, client, false)
	if err != nil {
		t.Fatalf("newIMAPSessionOver: %v", err)
	}

	err = session.ExpungeUID(expiresOnFlag{Context: setup, expired: &expired}, 7)
	if !expired.Load() {
		t.Fatal("the EXPUNGE was not sent")
	}
	if errors.Is(err, errNotSent) || CodeOf(err) != CodeIMAPCommand {
		t.Fatalf("ExpungeUID = %v, want the whole refusal", err)
	}
}

// The server acknowledges the STORE and the NOOP confirming it, then closes.
// Once the client itself has seen the connection end, the EXPUNGE cannot
// reach Bridge, so the result is partial, not unknown.
func TestExpungeAfterConnectionEnded(t *testing.T) {
	client, server := net.Pipe()
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
		<-done
	})

	var received []string
	go func() {
		defer close(done)
		defer server.Close()
		if _, err := server.Write([]byte("* OK [CAPABILITY IMAP4rev1 UIDPLUS] synthetic\r\n")); err != nil {
			return
		}
		reader := bufio.NewReader(server)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSuffix(line, "\r\n"), " ")
			received = append(received, command)
			if _, err := server.Write([]byte(tag + " OK done\r\n")); err != nil || command == "NOOP" {
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	session, err := newIMAPSessionOver(ctx, client, false)
	if err != nil {
		t.Fatalf("newIMAPSessionOver: %v", err)
	}
	if err := session.StoreDeleted(ctx, 7); err != nil {
		t.Fatalf("StoreDeleted: %v", err)
	}
	select {
	case <-session.client.Closed():
	case <-ctx.Done():
		t.Fatal("the client did not see the connection end")
	}

	if err := session.ExpungeUID(ctx, 7); !errors.Is(err, errNotSent) {
		t.Fatalf("ExpungeUID = %v, want errNotSent", err)
	}
	// The code is left out: a closed net.Pipe fails unlike a closed socket.
	adapter := &Adapter{config: ValidatedConfig{IMAP: IMAPConfig{CommandTimeoutMs: 3000}}}
	if result := adapter.expungeLabel(ctx, session, messageIDPayload{UID: 7}); result.UID != 7 || result.Outcome != OutcomePartial {
		t.Fatalf("expungeLabel = %+v, want UID 7 partial", result)
	}
	<-done
	if want := []string{`UID STORE 7 +FLAGS.SILENT (\Deleted)`, "NOOP"}; !slices.Equal(received, want) {
		t.Fatalf("server received %q, want %q", received, want)
	}
}
