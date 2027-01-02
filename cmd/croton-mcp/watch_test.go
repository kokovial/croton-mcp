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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/internal/testkit"
	"golang.org/x/sys/unix"
)

const watchPrompt = "watch-inbox checks the Inbox through Bridge every 60 seconds and shows only counts of new entries on this\n" +
	"terminal, until you stop it with Ctrl-C.\n\nType yes to start: "

const watchBackground = "watch-inbox runs only in the terminal's foreground; run it there to count from then on"

const watchBody = "From: sender@example.test\r\nSubject: Arrival\r\n\r\nSynthetic arrival\r\n"

// watchGate matches a stderr of only content-free gate lines.
var watchGate = regexp.MustCompile(`^(\{"event":"bridge_gate","operation":"(inbox_arrivals|close)","outcome":"acquired","wait_us":\d+,"hold_us":\d+(,"worker":1)?\}\n)+$`)

// watchFastEnv makes the installed command check again 100 times sooner.
const watchFastEnv = "CROTON_TEST_WATCH_FAST"

// watchStopEnv makes the installed command stop itself during the last part of
// its first pause before a retry.
const watchStopEnv = "CROTON_TEST_WATCH_STOP"

func init() {
	if os.Getenv(watchFastEnv) == "1" {
		parts := 0
		watchAfter = func(wait time.Duration) <-chan time.Time {
			if wait == watchInterval {
				wait /= 100
			}
			over := time.After(wait)
			if wait != watchRetry || os.Getenv(watchStopEnv) != "1" {
				return over
			}
			if parts++; parts == watchRetryParts {
				last := time.Now()
				_ = syscall.Kill(os.Getpid(), syscall.SIGSTOP)
				// Return as soon as the shell resumes it, after 1.5 seconds: a sleep
				// here would let the signal that does so win.
				for now := last; now.Sub(last) < time.Second; now = time.Now() {
					last = now
				}
			}
			return over
		}
	}
}

// watchFixture is a stateful synthetic Bridge whose login is read from
// credentials, and the configuration that reaches it.
type watchFixture struct {
	server              *testkit.Server
	config, credentials string
	// hold makes Bridge keep each later EXAMINE, reported on held, until release.
	hold    *atomic.Bool
	held    chan struct{}
	release func()
}

func newWatchFixture(t *testing.T) watchFixture {
	t.Helper()
	hold, held, released := new(atomic.Bool), make(chan struct{}, 1), make(chan struct{})
	server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{
		Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", UIDValidity: 7301, Messages: []testkit.MessageSeed{{Body: watchBody}, {Body: watchBody}}}},
		BeforeExamine: func() {
			if hold.Load() {
				held <- struct{}{}
				<-released
			}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	release := sync.OnceFunc(func() { close(released) })
	t.Cleanup(release)
	cat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	f := watchFixture{server: server, hold: hold, held: held, release: release, config: writeServerConfig(t, server), credentials: filepath.Join(t.TempDir(), "credentials.json")}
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

// requireRefusal replaces the credential helper with one that leaves a trace.
// The returned function requires that watch-inbox ended with want before it ran
// that helper or connected to Bridge.
func (f watchFixture) requireRefusal(t *testing.T) func(err error, stderr, want string) {
	t.Helper()
	sentinel := filepath.Join(t.TempDir(), "helper-ran")
	touch, err := exec.LookPath("touch")
	if err != nil {
		t.Fatal(err)
	}
	editConfig(t, f.config, func(cfg map[string]any) {
		cfg["imap"].(map[string]any)["credentialCommand"] = []string{touch, sentinel}
	})
	return func(err error, stderr, want string) {
		t.Helper()
		if !isExitCode(err, 1, new(*exec.ExitError)) || stderr != "croton-mcp: "+want+"\n" {
			t.Fatalf("watch-inbox = %v, stderr %q; want %q", err, stderr, want)
		}
		if _, err := os.Lstat(sentinel); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("a refused watch-inbox ran the credential helper")
		}
		if got := f.server.PeakConnections(); got != 0 {
			t.Fatalf("a refused watch-inbox had %d Bridge connections open at once", got)
		}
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
	prompt           string
	terminal, stderr syncBuffer
	// background takes the terminal's foreground away. paused refuses terminal
	// writes, as Ctrl-S does, and stalled reports the first refusal.
	background, paused atomic.Bool
	stalled            chan struct{}
	cancel             context.CancelFunc
	waits              chan time.Duration
	ticks              chan time.Time
	done               chan error
}

func (w *inboxWatch) Write(p []byte) (int, error) {
	if w.paused.Load() {
		select {
		case w.stalled <- struct{}{}:
		default:
		}
		return 0, syscall.EAGAIN
	}
	// A terminal may take less than it is given.
	return w.terminal.Write(p[:min(len(p), 64)])
}

func (w *inboxWatch) foreground() bool { return !w.background.Load() }

func (f watchFixture) start(t *testing.T) *inboxWatch {
	t.Helper()
	return f.startWith(t, watchPrompt)
}

// startWith runs the command, which must show prompt, and returns once it waits
// after the baseline.
func (f watchFixture) startWith(t *testing.T, prompt string, arguments ...string) *inboxWatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	w := &inboxWatch{prompt: prompt, stalled: make(chan struct{}, 1), cancel: cancel, waits: make(chan time.Duration, 1), ticks: make(chan time.Time), done: make(chan error, 1)}
	go func() {
		w.done <- runWatchInbox(ctx, append([]string{"--config", f.config}, arguments...), terminalIO{strings.NewReader("yes\n"), w}, w.foreground, &w.stderr, func(wait time.Duration) <-chan time.Time {
			if wait == watchRetry {
				return time.After(wait)
			}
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
		if terminal := w.terminal.String(); wait != want || terminal != w.prompt+counts {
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

// await waits for event, which the running check must reach.
func (w *inboxWatch) await(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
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
	if terminal := w.terminal.String(); got != want || terminal != w.prompt+counts || len(w.waits) != 0 {
		t.Fatalf("watch ended with %q, terminal %q, %d waits; want %q after %q", got, terminal, len(w.waits), want, counts)
	}
	if stderr := w.stderr.String(); !watchGate.MatchString(stderr) {
		t.Fatalf("stderr = %q", stderr)
	}
}

// signalWatch signals this process. A running watch holds these signals;
// Ctrl-C and Ctrl-Z send SIGINT and SIGTSTP.
func signalWatch(t *testing.T, signal syscall.Signal) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), signal); err != nil {
		t.Fatal(err)
	}
}

// watchShell runs its job on a terminal that stops background writers. Once the
// job stops, for which SIGTERM asks, it takes back the terminal and resumes the
// job, as bg does or, after a while, as fg does. A second stop is a failure.
const watchShell = `
import os, signal, sys, termios, time
signal.signal(signal.SIGTERM, lambda *_: os.kill(job, signal.SIGSTOP))
modes = termios.tcgetattr(0)
modes[3] |= termios.TOSTOP
termios.tcsetattr(0, termios.TCSANOW, modes)
signal.signal(signal.SIGTTOU, signal.SIG_IGN)
job = os.fork()
if job == 0:
    os.setpgid(0, 0)
    os.tcsetpgrp(0, os.getpgrp())
    signal.signal(signal.SIGTTOU, signal.SIG_DFL)
    os.execv(sys.argv[2], sys.argv[2:])
_, status = os.waitpid(job, os.WUNTRACED)
if os.WIFSTOPPED(status):
    os.tcsetpgrp(0, os.getpgrp())
    if sys.argv[1] == "fg":
        time.sleep(1.5)
        os.tcsetpgrp(0, job)
    os.kill(job, signal.SIGCONT)
    _, status = os.waitpid(job, os.WUNTRACED)
    if os.WIFSTOPPED(status):
        os.kill(job, signal.SIGKILL)
        sys.exit(f"job stopped again by signal {os.WSTOPSIG(status)}")
sys.exit(os.waitstatus_to_exitcode(status))
`

// endHeldWatch ends the installed command, under shell if any, while Bridge
// holds its baseline check.
func endHeldWatch(t *testing.T, shell ...string) (string, error) {
	t.Helper()
	f := newWatchFixture(t)
	f.hold.Store(true)
	return f.signalInstalled(t, f.held, nil, shell...)
}

// signalInstalled confirms the installed command on a terminal, under shell if
// any, and sends SIGTERM there once ready, or never if that is nil. It returns
// all the terminal showed and how the command ended.
func (f watchFixture) signalInstalled(t *testing.T, ready <-chan struct{}, arguments []string, shell ...string) (string, error) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	command := append(append(shell, executable, "watch-inbox", "--config", f.config), arguments...)
	cmd := setupTerminal(ctx, command[0], "yes\n", command[1:]...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1", watchFastEnv+"=1")
	var terminal bytes.Buffer
	cmd.Stdout, cmd.Stderr = &terminal, &terminal
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case <-ready:
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		err = <-exited
	case err = <-exited:
		if ready != nil {
			t.Fatalf("watch-inbox ended too soon: %v, %q", err, terminal.String())
		}
	}
	return terminal.String(), err
}

// requireNoOutput sends the process's own stdout and stderr to a file until the
// returned function restores them and requires that nothing was written.
func requireNoOutput(t *testing.T) (restore func()) {
	t.Helper()
	output, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	var saved [2]int
	for i, fd := range []int{1, 2} {
		if saved[i], err = unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0); err != nil {
			t.Fatal(err)
		}
	}
	redirect := func(stdout, stderr int) {
		if err := errors.Join(unix.Dup2(stdout, 1), unix.Dup2(stderr, 2)); err != nil {
			t.Error(err)
		}
	}
	redirect(int(output.Fd()), int(output.Fd()))
	return func() {
		redirect(saved[0], saved[1])
		_, _, _ = unix.Close(saved[0]), unix.Close(saved[1]), output.Close()
		if written, err := os.ReadFile(output.Name()); err != nil || len(written) != 0 {
			t.Errorf("stdout and stderr = %q, %v; want nothing", written, err)
		}
	}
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

		defer requireNoOutput(t)()
		w := f.start(t)
		// Resumed in the foreground without a hook, the watch goes on.
		signalWatch(t, syscall.SIGCONT)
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

	// The installed command takes its yes from the terminal, not standard
	// input, and shows the same counts there and nowhere else.
	t.Run("Pages/Installed", func(t *testing.T) {
		f := newWatchFixture(t)
		var bridge sync.WaitGroup
		t.Cleanup(bridge.Wait)
		bridge.Go(func() {
			reach := func(checks int) {
				for f.count("EXAMINE") < checks && t.Context().Err() == nil {
					time.Sleep(time.Millisecond)
				}
			}
			// The baseline is complete once a second check starts.
			reach(2)
			f.hold.Store(true)
			select {
			case <-f.held:
			case <-t.Context().Done():
				return
			}
			for range 21 {
				if _, err := f.server.InsertMessage("INBOX", testkit.MessageSeed{Body: watchBody}); err != nil {
					t.Error(err)
				}
			}
			f.hold.Store(false)
			f.release()
			// Two checks count the 21, then at least one finds nothing before
			// the UIDs change.
			reach(f.count("EXAMINE") + 3)
			if err := f.server.ReplaceUIDValidity("INBOX", 7302); err != nil {
				t.Error(err)
			}
		})
		transcript, stdout, stderr, err := ownerTerminal(t, append(os.Environ(), watchFastEnv+"=1"), "yes\n", "no\n", "watch-inbox", "--config", f.config)
		// The terminal also echoes the answer.
		shown := strings.ReplaceAll(strings.Replace(transcript, "yes\r\n", "", 1), "\r\n", "\n")
		if want := watchPrompt + "New Inbox entries: 20, more remaining to check\nNew Inbox entries: 1\n"; shown != want {
			t.Fatalf("terminal = %q, want %q", shown, want)
		}
		gates, stopped := strings.CutSuffix(stderr, "croton-mcp: watch-inbox stopped: an Inbox check failed (stale_message_id); run it again to count from then on\n")
		if !isExitCode(err, 1, new(*exec.ExitError)) || stdout != "" || !stopped || !watchGate.MatchString(gates) {
			t.Fatalf("watch-inbox = %v, stdout %q, stderr %q", err, stdout, stderr)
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

		for _, test := range []struct {
			name, want string
			// stop ends a waiting watch that has one entry left to count.
			stop func(*testing.T, watchFixture, *inboxWatch)
			// sent is every command from then on.
			sent []string
		}{
			{"Cancel", "", func(t *testing.T, _ watchFixture, w *inboxWatch) { signalWatch(t, syscall.SIGINT) }, []string{"LOGOUT"}},
			{"Suspend", watchBackground, func(t *testing.T, _ watchFixture, w *inboxWatch) { signalWatch(t, syscall.SIGTSTP) }, []string{"LOGOUT"}},
			{"Background", watchBackground, func(t *testing.T, _ watchFixture, w *inboxWatch) {
				w.background.Store(true)
				w.tick(t)
			}, []string{"LOGOUT"}},
			// Resumed in the background, a check reads nothing more.
			{"BackgroundCheck", watchBackground, func(t *testing.T, f watchFixture, w *inboxWatch) {
				f.hold.Store(true)
				w.tick(t)
				w.await(t, f.held)
				w.background.Store(true)
				signalWatch(t, syscall.SIGCONT)
			}, []string{"EXAMINE"}},
			{"Stalled", "", func(t *testing.T, _ watchFixture, w *inboxWatch) {
				w.paused.Store(true)
				w.tick(t)
				w.await(t, w.stalled)
				signalWatch(t, syscall.SIGTERM)
			}, []string{"EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT"}},
			{"StalledBackground", watchBackground, func(t *testing.T, _ watchFixture, w *inboxWatch) {
				w.paused.Store(true)
				w.tick(t)
				w.await(t, w.stalled)
				w.background.Store(true)
			}, []string{"EXAMINE", "UID SEARCH", "UID FETCH", "LOGOUT"}},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newWatchFixture(t)
				w := f.start(t)
				f.deliver(t, testkit.MessageSeed{})
				before := len(f.server.Commands())
				test.stop(t, f, w)
				w.requireEnd(t, test.want, "")
				var sent []string
				for _, command := range f.server.Commands()[before:] {
					sent = append(sent, testkit.ParseTranscriptCommand(command).Verb)
				}
				if !slices.Equal(sent, test.sent) {
					t.Fatalf("commands = %q, want %q", sent, test.sent)
				}
			})
		}

		// The real descriptor must refuse a write it cannot take, as a paused
		// terminal or this full pipe does, for the foreground to be checked again.
		t.Run("Paused", func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			defer time.AfterFunc(10*time.Second, func() { _ = reader.Close() }).Stop()
			checks := 0
			err = writeTerminal(t.Context(), watchTerminal{writer, int(writer.Fd())}, func() bool { checks++; return checks < 4 }, strings.Repeat("x", 1<<20))
			if err != errWatchBackground {
				t.Fatalf("paused write = %v, want %v", err, errWatchBackground)
			}
			_ = reader.Close()
		})
	})

	t.Run("Consent", func(t *testing.T) {
		f := newWatchFixture(t)
		requireRefused := f.requireRefusal(t)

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

		// A yes on standard input is not the owner's.
		for _, input := range []string{"\x04", "\n", "no\n", "y\n", "YES\n", "yes\x04\x04"} {
			transcript, _, diagnostics, err := ownerTerminal(t, os.Environ(), input, "yes\n", "watch-inbox", "--config", f.config)
			requireRefused(err, diagnostics, "watch-inbox cancelled; nothing was checked")
			if !strings.Contains(transcript, strings.ReplaceAll(watchPrompt, "\n", "\r\n")) {
				t.Fatalf("answer %q: terminal %q", input, transcript)
			}
		}

		// Started with & by a job-control shell, it shows no prompt and exits
		// even where the terminal stops background writers. The extra argument
		// shows that this comes before any other error.
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd = setupTerminal(ctx, sh, "yes\n", "-c", `stty tostop; set -m; "$@" & wait $!`, sh, cmd.Path, "watch-inbox", "--config", f.config, "extra")
		cmd.Env = append(os.Environ(), runMainEnv+"=1")
		shown, err := cmd.Output()
		before, after, _ := strings.Cut(string(shown), "croton-mcp: ")
		// The shell may report the finished job after the refusal line.
		refusal := strings.SplitAfter(strings.ReplaceAll(after, "\r\n", "\n"), "\n")[0]
		requireRefused(err, "croton-mcp: "+refusal, watchBackground)
		if strings.Contains(before, "watch-inbox") || strings.Contains(after, "Type yes") {
			t.Fatalf("a background watch-inbox showed %q", shown)
		}

		// Canceling leaves an unanswered prompt, and one stalled on its way out.
		silent, typist := io.Pipe()
		defer typist.Close()
		for _, paused := range []bool{false, true} {
			w := &inboxWatch{stalled: make(chan struct{}, 1)}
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
		if terminal, err := endHeldWatch(t); err != nil {
			t.Fatalf("SIGTERM = %v, %q", err, terminal)
		}
	})

	// A shell that stops the installed command and resumes it in the background
	// ends it while Bridge still holds its check.
	t.Run("Stop/Shell", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil {
			t.Fatal(err)
		}
		terminal, err := endHeldWatch(t, python, "-I", "-c", watchShell, "bg")
		if !isExitCode(err, 1, new(*exec.ExitError)) || !strings.Contains(terminal, "croton-mcp: "+watchBackground) {
			t.Fatalf("background watch = %v, %q", err, terminal)
		}
	})
}
