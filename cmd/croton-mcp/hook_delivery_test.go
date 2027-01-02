//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/internal/config"
	"github.com/kokovial/croton-mcp/internal/testkit"
)

func watchHookPrompt(port int) string {
	return fmt.Sprintf("watch-inbox checks the Inbox through Bridge every 60 seconds and shows only counts of new entries on this\n"+
		"terminal, until you stop it with Ctrl-C.\n\n"+
		"It also sends each count, signed, to\nhttp://127.0.0.1:%d/croton/events\n"+
		"The app there learns how many entries arrive and when. Any program holding that port would receive the same.\n\n"+
		"Type yes to start: ", port)
}

// startHook runs a confirmed watch that delivers to receiver.
func (f watchFixture) startHook(t *testing.T, receiver *hookReceiver) *inboxWatch {
	t.Helper()
	return f.startWith(t, watchHookPrompt(receiver.port), "--hook", writeHook(t, receiver.port, hookTestKey, ""))
}

// TestInboxHook is not parallel: it signals this process, replaces the client's
// transport and redirects standard error.
func TestInboxHook(t *testing.T) {
	logged := log.Writer()
	defer log.SetOutput(logged)
	noContent := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

	t.Run("Delivery", func(t *testing.T) {
		f := newWatchFixture(t)
		receiver := newHookReceiver(t, noContent)
		before := time.Now().Unix()
		w := f.startHook(t, receiver)
		receiver.requireConnections(t, 0)

		for range 21 {
			f.deliver(t, testkit.MessageSeed{})
		}
		w.tick(t)
		counts := "New Inbox entries: 20, more remaining to check\n"
		w.requireWait(t, time.Second, counts)
		receiver.requireConnections(t, 1)
		w.tick(t)
		counts += "New Inbox entries: 1\n"
		w.requireWait(t, 60*time.Second, counts)
		receiver.requireConnections(t, 2)
		w.tick(t)
		w.requireWait(t, 60*time.Second, counts)
		receiver.requireConnections(t, 2)
		w.cancel()
		w.requireEnd(t, "", counts)

		first := (<-receiver.requests).requireEvent(t, "inbox_entries", 20, before)
		if second := (<-receiver.requests).requireEvent(t, "inbox_entries", 1, before); first == second {
			t.Fatal("two events had the same eventId")
		}

		// Without the option, the client that sends events dials nothing.
		original := hookClient.Transport
		defer func() { hookClient.Transport = original }()
		transport := original.(*http.Transport).Clone()
		transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
			t.Error("a watch without --hook sent an event")
			return nil, errors.New("refused")
		}
		hookClient.Transport = transport
		w = f.start(t)
		f.deliver(t, testkit.MessageSeed{})
		w.tick(t)
		w.requireWait(t, 60*time.Second, "New Inbox entries: 1\n")
		w.cancel()
		w.requireEnd(t, "", "New Inbox entries: 1\n")
	})

	t.Run("Retry", func(t *testing.T) {
		f := newWatchFixture(t)
		attempts := 0
		receiver := newHookReceiver(t, func(w http.ResponseWriter, request *http.Request) {
			attempts++
			switch attempts {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				<-request.Context().Done()
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		})
		start := time.Now().Unix()
		w := f.startHook(t, receiver)
		for range 21 {
			f.deliver(t, testkit.MessageSeed{})
		}
		w.tick(t)
		counts := "New Inbox entries: 20, more remaining to check\n"
		w.requireWait(t, time.Second, counts)
		receiver.requireConnections(t, 1)
		checked := len(f.server.Commands())
		w.tick(t)
		w.requireWait(t, 4*time.Second, counts)
		receiver.requireConnections(t, 2)
		w.tick(t)
		// Accepted, so this is the wait before the next page.
		w.requireWait(t, time.Second, counts)
		receiver.requireConnections(t, 3)
		if sent := f.server.Commands()[checked:]; len(sent) != 0 {
			t.Fatalf("the watch sent Bridge %+v between attempts", sent)
		}
		w.tick(t)
		counts += "New Inbox entries: 1\n"
		w.requireWait(t, 60*time.Second, counts)
		receiver.requireConnections(t, 4)
		w.cancel()
		w.requireEnd(t, "", counts)

		first := <-receiver.requests
		id := first.requireEvent(t, "inbox_entries", 20, start)
		for range 2 {
			again := <-receiver.requests
			again.requireEvent(t, "inbox_entries", 20, start)
			if !bytes.Equal(again.body, first.body) || again.Header.Get("X-Croton-Signature") != first.Header.Get("X-Croton-Signature") {
				t.Fatalf("retry sent %q, want the same bytes and signature as %q", again.body, first.body)
			}
		}
		if next := (<-receiver.requests).requireEvent(t, "inbox_entries", 1, start); next == id {
			t.Fatal("the next page had the same eventId")
		}
	})

	t.Run("Stop", func(t *testing.T) {
		const reply = "synthetic-reply-text"
		const refused = "watch-inbox stopped: the receiver refused an event, which is not sent again; run it again to count from then on"
		const failed = "watch-inbox stopped: three attempts to deliver an event failed, and it is not sent again; run it again to count from then on"
		const counts = "New Inbox entries: 1\n"
		redirected := newHookReceiver(t, noContent)
		answer := func(status int) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", redirected.URL+"/"+reply)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, reply)
			}
		}
		notHTTP := func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(conn, reply+"\r\n\r\n")
			_ = conn.Close()
		}

		// Each reply but the last is tried again.
		for _, test := range []struct {
			name, want string
			replies    []http.HandlerFunc
		}{
			{"Redirect", refused, []http.HandlerFunc{answer(http.StatusFound)}},
			{"BadRequest", refused, []http.HandlerFunc{answer(http.StatusBadRequest)}},
			{"RefusedRetry", refused, []http.HandlerFunc{answer(http.StatusInternalServerError), answer(http.StatusUnauthorized)}},
			{"ThirdFailure", failed, []http.HandlerFunc{answer(http.StatusTooManyRequests), notHTTP, answer(599)}},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newWatchFixture(t)
				attempts := 0
				receiver := newHookReceiver(t, func(w http.ResponseWriter, request *http.Request) {
					attempts++
					test.replies[min(attempts, len(test.replies))-1](w, request)
				})
				// Exact output leaves no room for the key, signature or reply.
				log.SetOutput(os.Stderr)
				defer requireNoOutput(t)()
				w := f.startHook(t, receiver)
				f.deliver(t, testkit.MessageSeed{})
				before := f.count("EXAMINE")
				w.tick(t)
				for _, wait := range []time.Duration{time.Second, 4 * time.Second}[:len(test.replies)-1] {
					w.requireWait(t, wait, counts)
					w.tick(t)
				}
				w.requireEnd(t, test.want, counts)
				receiver.requireConnections(t, int32(len(test.replies)))
				if got := f.count("EXAMINE") - before; got != 1 {
					t.Fatalf("watch sent %d EXAMINEs, want only the one for the page", got)
				}
			})
		}
		redirected.requireConnections(t, 0)

		for _, test := range []struct {
			name, want string
			stop       func(*testing.T, *inboxWatch)
		}{
			{"Cancel", "", func(t *testing.T, _ *inboxWatch) { signalWatch(t, syscall.SIGINT) }},
			{"Suspend", watchBackground, func(t *testing.T, _ *inboxWatch) { signalWatch(t, syscall.SIGTSTP) }},
			{"Background", watchBackground, func(t *testing.T, w *inboxWatch) {
				w.background.Store(true)
				w.tick(t)
			}},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newWatchFixture(t)
				receiver := newHookReceiver(t, answer(http.StatusServiceUnavailable))
				w := f.startHook(t, receiver)
				f.deliver(t, testkit.MessageSeed{})
				w.tick(t)
				w.requireWait(t, time.Second, counts)
				before := f.count("EXAMINE")
				test.stop(t, w)
				w.requireEnd(t, test.want, counts)
				receiver.requireConnections(t, 1)
				if got := f.count("EXAMINE") - before; got != 0 {
					t.Fatalf("stopped watch sent %d EXAMINEs", got)
				}
			})
		}

		// The first attempt also needs the foreground.
		t.Run("FirstAttempt", func(t *testing.T) {
			receiver := newHookReceiver(t, noContent)
			err := deliverCount(t.Context(), config.Hook{Port: receiver.port, Key: hookTestKey}, 1, func() bool { return false }, time.After)
			if err != errWatchBackground {
				t.Fatalf("delivery in the background = %v, want %v", err, errWatchBackground)
			}
			receiver.requireConnections(t, 0)
		})
	})

	t.Run("Consent", func(t *testing.T) {
		f := newWatchFixture(t)
		requireRefused := f.requireRefusal(t)
		receiver := newHookReceiver(t, noContent)

		for _, test := range append(refusedHooks(t, receiver), refusedHook{"empty path", "", "configuration file is unreadable"}) {
			t.Run(test.name, func(t *testing.T) {
				transcript, _, stderr, err := ownerTerminal(t, os.Environ(), "yes\n", "", "watch-inbox", "--config", f.config, "--hook", test.path)
				requireRefused(err, stderr, test.want)
				if strings.Contains(transcript, "Type yes") {
					t.Fatalf("a refused hook file reached the prompt: %q", transcript)
				}
			})
		}

		transcript, _, stderr, err := ownerTerminal(t, os.Environ(), "no\n", "yes\n", "watch-inbox", "--config", f.config, "--hook", writeHook(t, receiver.port, hookTestKey, ""))
		requireRefused(err, stderr, "watch-inbox cancelled; nothing was checked")
		// The echo can land anywhere in the prompt.
		shown := strings.Replace(strings.ReplaceAll(transcript, "\r\n", "\n"), "no\n", "", 1)
		if want := watchHookPrompt(receiver.port); shown != want {
			t.Fatalf("terminal = %q, want %q", shown, want)
		}
		receiver.requireConnections(t, 0)
	})
}
