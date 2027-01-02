//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/internal/testkit"
)

const watchPrompt = "watch-inbox checks the Inbox through Bridge every 60 seconds and shows only counts of new entries on this\n" +
	"terminal, until you stop it with Ctrl-C.\n\nType yes to start: "

const watchBackground = "watch-inbox stopped: it is no longer in the terminal's foreground; run it again to count from then on"

const watchBody = "From: sender@example.test\r\nSubject: Arrival\r\n\r\nSynthetic arrival\r\n"

// watchFixture is a stateful synthetic Bridge whose login is read from
// credentials, and the configuration that reaches it.
type watchFixture struct {
	server              *testkit.Server
	config, credentials string
}

func newWatchFixture(t *testing.T) watchFixture {
	t.Helper()
	server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
		{Name: "INBOX", UIDValidity: 7301, Messages: []testkit.MessageSeed{{Body: watchBody}, {Body: watchBody}}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	f := watchFixture{server: server, config: writeServerConfig(t, server), credentials: filepath.Join(t.TempDir(), "credentials.json")}
	f.login(t, "owner@example.test")
	editConfig(t, f.config, func(cfg map[string]any) {
		cfg["imap"].(map[string]any)["credentialCommand"] = []string{cat, f.credentials}
	})
	return f
}

func (f watchFixture) login(t *testing.T, username string) {
	t.Helper()
	if err := os.WriteFile(f.credentials, []byte(`{"username":"`+username+`","password":"synthetic-password"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f watchFixture) deliver(t *testing.T, seed testkit.MessageSeed) {
	t.Helper()
	seed.Body = watchBody
	if _, err := f.server.InsertMessage("INBOX", seed); err != nil {
		t.Fatal(err)
	}
}

func (f watchFixture) dropExamine(t *testing.T) {
	t.Helper()
	if _, err := f.server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
		t.Fatal(err)
	}
}

func (f watchFixture) count(verb string) int {
	count := 0
	for _, command := range f.server.Commands() {
		if testkit.ParseTranscriptCommand(command).Verb == verb {
			count++
		}
	}
	return count
}

// inboxWatch is a confirmed watch-inbox whose waits the test ends.
type inboxWatch struct {
	terminal, stderr syncBuffer
	// background takes the terminal's foreground away. paused stalls the next
	// terminal write for good, once stalled has reported it.
	background, paused atomic.Bool
	stalled            chan struct{}
	cancel             context.CancelFunc
	waits              chan time.Duration
	ticks              chan time.Time
	done               chan error
}

func (w *inboxWatch) Write(p []byte) (int, error) {
	if w.paused.Load() {
		w.stalled <- struct{}{}
		select {}
	}
	return w.terminal.Write(p)
}

func (w *inboxWatch) foreground() bool { return !w.background.Load() }

// start runs the command and returns once it waits after the baseline.
func (f watchFixture) start(t *testing.T) *inboxWatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	w := &inboxWatch{stalled: make(chan struct{}), cancel: cancel, waits: make(chan time.Duration, 1), ticks: make(chan time.Time), done: make(chan error, 1)}
	go func() {
		w.done <- runWatchInbox(ctx, []string{"--config", f.config}, terminalIO{strings.NewReader("yes\n"), w}, w.foreground, &w.stderr, func(wait time.Duration) <-chan time.Time {
			w.waits <- wait
			return w.ticks
		})
	}()
	w.requireWait(t, 60*time.Second, "")
	return w
}

// requireWait waits for the running check to complete, then requires the wait
// it started and every count shown so far.
func (w *inboxWatch) requireWait(t *testing.T, want time.Duration, counts string) {
	t.Helper()
	select {
	case wait := <-w.waits:
		if terminal := w.terminal.String(); wait != want || terminal != watchPrompt+counts {
			t.Fatalf("wait %v, terminal %q; want %v after %q", wait, terminal, want, counts)
		}
	case err := <-w.done:
		t.Fatalf("watch ended early: %v", err)
	}
}

func (w *inboxWatch) tick(t *testing.T) {
	t.Helper()
	select {
	case w.ticks <- time.Time{}:
	case err := <-w.done:
		t.Fatalf("watch ended early: %v", err)
	}
}

// requireEnd requires the exact result, no further count and a stderr of only
// content-free gate lines.
func (w *inboxWatch) requireEnd(t *testing.T, want, counts string) {
	t.Helper()
	got := ""
	if err := <-w.done; err != nil {
		got = err.Error()
	}
	if terminal := w.terminal.String(); got != want || terminal != watchPrompt+counts || len(w.waits) != 0 {
		t.Fatalf("watch ended with %q, terminal %q, %d waits; want %q after %q", got, terminal, len(w.waits), want, counts)
	}
	gate := regexp.MustCompile(`^(\{"event":"bridge_gate","operation":"(inbox_arrivals|close)","outcome":"acquired","wait_us":\d+,"hold_us":\d+(,"worker":1)?\}\n)+$`)
	if stderr := w.stderr.String(); !gate.MatchString(stderr) {
		t.Fatalf("stderr = %q", stderr)
	}
}

// heldWatch is the installed command on a terminal, confirmed, with its
// baseline check held by Bridge until release.
type heldWatch struct {
	cmd      *exec.Cmd
	terminal *bytes.Buffer // complete once exited has reported
	exited   chan error
	release  func()
}

// startHeldWatch runs the command under shell, if any.
func startHeldWatch(t *testing.T, shell ...string) heldWatch {
	t.Helper()
	examined, released := make(chan struct{}), make(chan struct{})
	server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{
		Mailboxes:     []testkit.MailboxSeed{{Name: "INBOX"}},
		BeforeExamine: func() { close(examined); <-released },
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	h := heldWatch{terminal: new(bytes.Buffer), exited: make(chan error, 1), release: sync.OnceFunc(func() { close(released) })}
	t.Cleanup(h.release)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	command := append(shell, executable, "watch-inbox", "--config", writeServerConfig(t, server))
	h.cmd = setupTerminal(ctx, command[0], "yes\n", command[1:]...)
	h.cmd.Env = append(os.Environ(), runMainEnv+"=1")
	h.cmd.Stdout, h.cmd.Stderr = h.terminal, h.terminal
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { h.exited <- h.cmd.Wait() }()
	select {
	case <-examined:
	case err := <-h.exited:
		t.Fatalf("watch-inbox ended before its baseline: %v, %q", err, h.terminal.String())
	}
	return h
}

func TestInboxWatch(t *testing.T) {
	t.Run("Pages", func(t *testing.T) {
		f := newWatchFixture(t)
		// Full send settings name a listener that no one may dial.
		smtp, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer smtp.Close()
		var dialed atomic.Bool
		go func() {
			if conn, err := smtp.Accept(); err == nil {
				dialed.Store(true)
				_ = conn.Close()
			}
		}()
		editConfig(t, f.config, func(cfg map[string]any) {
			cfg["forward"] = map[string]any{"enabled": true, "smtpPort": smtp.Addr().(*net.TCPAddr).Port, "stateDir": filepath.Join(filepath.Dir(f.config), "forward")}
		})

		// Nothing may reach the process's own output either.
		output, err := os.Create(filepath.Join(t.TempDir(), "output"))
		if err != nil {
			t.Fatal(err)
		}
		defer output.Close()
		stdout, stderr := os.Stdout, os.Stderr
		os.Stdout, os.Stderr = output, output
		defer func() { os.Stdout, os.Stderr = stdout, stderr }()

		w := f.start(t)
		for range 21 {
			f.deliver(t, testkit.MessageSeed{})
		}
		w.tick(t)
		counts := "New Inbox entries: 20, more remaining to check\n"
		w.requireWait(t, time.Second, counts)
		w.tick(t)
		counts += "New Inbox entries: 1\n"
		w.requireWait(t, 60*time.Second, counts)
		w.tick(t)
		w.requireWait(t, 60*time.Second, counts)

		// A page that ends inside a long run of unused UIDs finds nothing but
		// is continued all the same.
		f.deliver(t, testkit.MessageSeed{UID: 50_000})
		w.tick(t)
		w.requireWait(t, time.Second, counts)
		for wait := time.Second; wait == time.Second; {
			w.tick(t)
			select {
			case wait = <-w.waits:
			case err := <-w.done:
				t.Fatalf("watch ended early: %v", err)
			}
		}
		counts += "New Inbox entries: 1\n"

		w.cancel()
		w.requireEnd(t, "", counts)
		if written, err := os.ReadFile(output.Name()); err != nil || len(written) != 0 {
			t.Fatalf("watch wrote %q to stdout or stderr: %v", written, err)
		}
		if err := f.server.AssertReadOnlyCommands(); err != nil {
			t.Fatal(err)
		}
		if f.count("UID FETCH") == 0 {
			t.Fatal("no metadata was fetched")
		}
		for _, command := range f.server.Commands() {
			if testkit.ParseTranscriptCommand(command).Verb == "UID FETCH" && (!strings.Contains(command.Raw, "BODY.PEEK[HEADER") || strings.Count(command.Raw, "BODY") != 1) {
				t.Fatalf("watch fetched more than headers: %s", command.Raw)
			}
		}
		if dialed.Load() {
			t.Fatal("watch connected to SMTP")
		}
	})

	t.Run("Stop", func(t *testing.T) {
		for _, test := range []struct {
			name, code string
			change     func(*testing.T, watchFixture)
			// examines is what the failing check sends: a dropped one is
			// replayed once, and another login is refused before any.
			examines int
		}{
			{"UIDVALIDITY", "stale_message_id", func(t *testing.T, f watchFixture) {
				if err := f.server.ReplaceUIDValidity("INBOX", 7302); err != nil {
					t.Fatal(err)
				}
			}, 1},
			{"Login", "stale_message_id", func(t *testing.T, f watchFixture) {
				f.login(t, "other@example.test")
				f.dropExamine(t)
			}, 1},
			{"Read", "bridge_unreachable", func(t *testing.T, f watchFixture) {
				f.dropExamine(t)
				f.dropExamine(t)
			}, 2},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newWatchFixture(t)
				w := f.start(t)
				f.deliver(t, testkit.MessageSeed{})
				test.change(t, f)
				before := f.count("EXAMINE")
				w.tick(t)
				w.requireEnd(t, fmt.Sprintf("watch-inbox stopped: an Inbox check failed (%s); run it again to count from then on", test.code), "")
				if got := f.count("EXAMINE") - before; got != test.examines {
					t.Fatalf("failing check sent %d EXAMINEs, want %d", got, test.examines)
				}
			})
		}

		// The command holds SIGINT, which Ctrl-C sends, and SIGTERM while it runs.
		signal := func(t *testing.T, signal syscall.Signal) {
			t.Helper()
			if err := syscall.Kill(os.Getpid(), signal); err != nil {
				t.Fatal(err)
			}
		}
		for _, test := range []struct {
			name, want string
			// stop ends a waiting watch that has one entry left to count.
			stop func(*testing.T, *inboxWatch)
			// examines is how many checks run before the watch ends.
			examines int
		}{
			{"Cancel", "", func(t *testing.T, w *inboxWatch) { signal(t, syscall.SIGINT) }, 0},
			{"Background", watchBackground, func(t *testing.T, w *inboxWatch) {
				w.background.Store(true)
				w.tick(t)
			}, 0},
			{"Stalled", "", func(t *testing.T, w *inboxWatch) {
				w.paused.Store(true)
				w.tick(t)
				select {
				case <-w.stalled:
				case err := <-w.done:
					t.Fatalf("watch ended early: %v", err)
				}
				signal(t, syscall.SIGTERM)
			}, 1},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newWatchFixture(t)
				w := f.start(t)
				f.deliver(t, testkit.MessageSeed{})
				before, examines := len(f.server.Commands()), f.count("EXAMINE")
				test.stop(t, w)
				w.requireEnd(t, test.want, "")
				after := f.server.Commands()[before:]
				if got := f.count("EXAMINE") - examines; got != test.examines {
					t.Fatalf("%d checks before the end, want %d", got, test.examines)
				}
				if test.examines == 0 && len(after) != 1 || len(after) == 0 || testkit.ParseTranscriptCommand(after[len(after)-1]).Verb != "LOGOUT" {
					t.Fatalf("commands before the end = %+v, want a final LOGOUT", after)
				}
			})
		}
	})

	t.Run("Consent", func(t *testing.T) {
		f := newWatchFixture(t)
		sentinel := filepath.Join(t.TempDir(), "helper-ran")
		touch, err := exec.LookPath("touch")
		if err != nil {
			t.Fatal(err)
		}
		editConfig(t, f.config, func(cfg map[string]any) {
			cfg["imap"].(map[string]any)["credentialCommand"] = []string{touch, sentinel}
		})
		requireRefused := func(err error, stderr, want string) {
			t.Helper()
			if !isExitCode(err, 1, new(*exec.ExitError)) || stderr != "croton-mcp: "+want+"\n" {
				t.Fatalf("watch-inbox = %v, stderr %q; want %q", err, stderr, want)
			}
			if _, err := os.Lstat(sentinel); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal("a refused watch-inbox ran the credential helper")
			}
			if sent := f.server.Commands(); len(sent) != 0 {
				t.Fatalf("a refused watch-inbox sent %+v", sent)
			}
		}

		var stderr bytes.Buffer
		cmd := serverCommand(t, f.config, &stderr)
		cmd.Args = []string{cmd.Path, "watch-inbox", "--config", f.config}
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		requireRefused(cmd.Run(), stderr.String(), "owner terminal unavailable")

		transcript, _, diagnostics, err := ownerTerminal(t, os.Environ(), "yes\n", "", "watch-inbox", "--config", f.config, "extra")
		requireRefused(err, diagnostics, "invalid arguments")
		if strings.Contains(transcript, "Type yes") {
			t.Fatalf("an extra argument reached the prompt: %q", transcript)
		}

		for _, input := range []string{"\x04", "\n", "no\n", "y\n", "YES\n", "yes\x04\x04"} {
			transcript, _, diagnostics, err := ownerTerminal(t, os.Environ(), input, "", "watch-inbox", "--config", f.config)
			requireRefused(err, diagnostics, "watch-inbox cancelled; nothing was checked")
			if !strings.Contains(transcript, strings.ReplaceAll(watchPrompt, "\n", "\r\n")) {
				t.Fatalf("answer %q: terminal %q", input, transcript)
			}
		}

		// Canceling leaves an unanswered prompt, and one stalled on its way out.
		silent, typist := io.Pipe()
		defer typist.Close()
		for _, paused := range []bool{false, true} {
			w := &inboxWatch{stalled: make(chan struct{})}
			w.paused.Store(paused)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- runWatchInbox(ctx, []string{"--config", f.config}, terminalIO{silent, w}, w.foreground, io.Discard, time.After)
			}()
			if paused {
				<-w.stalled
			}
			cancel()
			if err := <-done; err == nil || err.Error() != "watch-inbox cancelled; nothing was checked" || len(f.server.Commands()) != 0 {
				t.Fatalf("canceled prompt = %v", err)
			}
		}
	})

	// The installed command starts a baseline on a yes, and SIGTERM cancels
	// that check while Bridge holds its reply.
	t.Run("Consent/Yes", func(t *testing.T) {
		held := startHeldWatch(t)
		if err := held.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := <-held.exited; err != nil {
			t.Fatalf("SIGTERM = %v, %q", err, held.terminal.String())
		}
	})

	// A shell that suspends the installed command and resumes it in the
	// background, as Ctrl-Z and bg do, gets an error rather than a count.
	t.Run("Stop/Shell", func(t *testing.T) {
		const shell = `
import os, signal, sys
def background(*_):
    os.kill(job, signal.SIGSTOP)
    os.waitpid(job, os.WUNTRACED)
    os.tcsetpgrp(0, os.getpgrp())
    os.kill(job, signal.SIGCONT)
    open(sys.argv[1], "x").close()
signal.signal(signal.SIGTERM, background)
signal.signal(signal.SIGTTOU, signal.SIG_IGN)
job = os.fork()
if job == 0:
    os.setpgid(0, 0)
    os.tcsetpgrp(0, os.getpgrp())
    signal.signal(signal.SIGTTOU, signal.SIG_DFL)
    os.execv(sys.argv[2], sys.argv[2:])
_, status = os.waitpid(job, 0)
sys.exit(os.waitstatus_to_exitcode(status))
`
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "backgrounded")
		held := startHeldWatch(t, python, "-I", "-c", shell, marker)
		if err := held.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitForMarker(t, marker)
		held.release()
		err = <-held.exited
		if terminal := held.terminal.String(); !isExitCode(err, 1, new(*exec.ExitError)) || !strings.Contains(terminal, "croton-mcp: "+watchBackground) {
			t.Fatalf("background watch = %v, %q", err, terminal)
		}
	})
}
