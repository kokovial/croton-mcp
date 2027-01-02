//go:build linux || darwin

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/internal/config"
)

var (
	hookTestKey = bytes.Repeat([]byte{0xfb}, 32)
	hookBody    = regexp.MustCompile(`^\{"type":"([a-z_]+)","eventId":"([0-9a-f]{32})","issuedAt":([0-9]+),"count":([0-9]+)\}$`)
)

type hookRequest struct {
	*http.Request
	body []byte
}

// hookReceiver is a loopback HTTP server that counts connections and keeps
// each request.
type hookReceiver struct {
	*httptest.Server
	port        int
	connections atomic.Int32
	settled     int32
	requests    chan hookRequest
}

func newHookReceiver(t *testing.T, reply http.HandlerFunc) *hookReceiver {
	t.Helper()
	r := &hookReceiver{requests: make(chan hookRequest, 8)}
	r.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/settle" {
			return
		}
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Error(err)
		}
		r.requests <- hookRequest{request, body}
		reply(w, request)
	}))
	r.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			r.connections.Add(1)
		}
	}
	r.Start()
	t.Cleanup(r.Close)
	r.port = r.Listener.Addr().(*net.TCPAddr).Port
	return r
}

// requireConnections requires how many connections the command made. They are
// accepted in order, so a reply to one more means all before it were counted.
func (r *hookReceiver) requireConnections(t *testing.T, want int32) {
	t.Helper()
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	response, err := client.Get(r.URL + "/settle")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	r.settled++
	if got := r.connections.Load() - r.settled; got != want || len(r.requests) != int(want) {
		t.Fatalf("receiver had %d connections and %d requests, want %d of each", got, len(r.requests), want)
	}
}

// requireEvent requires one signed event of this type and count, issued from
// before until now, and returns its eventId.
func (got hookRequest) requireEvent(t *testing.T, kind string, count int, before int64) string {
	t.Helper()
	after := time.Now().Unix()
	mac := hmac.New(sha256.New, hookTestKey)
	mac.Write(got.body)
	if signature := got.Header.Values("X-Croton-Signature"); len(signature) != 1 || signature[0] != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature = %q, which does not match the body", signature)
	}
	if contentType := got.Header.Get("Content-Type"); got.Method != http.MethodPost || got.URL.Path != "/croton/events" || contentType != "application/json" {
		t.Fatalf("request = %s %s as %q", got.Method, got.URL.Path, contentType)
	}
	fields := hookBody.FindSubmatch(got.body)
	if fields == nil || string(fields[1]) != kind || string(fields[4]) != strconv.Itoa(count) {
		t.Fatalf("body = %q, want %s with count %d", got.body, kind, count)
	}
	if issued, err := strconv.ParseInt(string(fields[3]), 10, 64); err != nil || issued < before || issued > after {
		t.Fatalf("issuedAt = %s, want from %d to %d", fields[3], before, after)
	}
	return string(fields[2])
}

// countedConn counts the bytes read from it and reports its first close.
type countedConn struct {
	net.Conn
	read   atomic.Int64
	once   sync.Once
	closed chan struct{}
}

func (c *countedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

func (c *countedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}

const hookReply = "synthetic-reply-text"

// notHTTP replies with text that is no HTTP response.
func notHTTP(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, hookReply+"\r\n\r\n")
		_ = conn.Close()
	}
}

func writeHook(t *testing.T, port int, key []byte, extra string) string {
	t.Helper()
	path := filepath.Join(canonicalTempDir(t), "hook.json")
	contents := fmt.Sprintf(`{"port":%d,"key":%q%s}`, port, base64.StdEncoding.EncodeToString(key), extra)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type refusedHook struct{ name, path, want string }

// refusedHooks returns hook files that break the file policy, each with the
// error it gets.
func refusedHooks(t *testing.T, receiver *hookReceiver) []refusedHook {
	t.Helper()
	link := filepath.Join(canonicalTempDir(t), "link.json")
	if err := os.Symlink(writeHook(t, receiver.port, hookTestKey, ""), link); err != nil {
		t.Fatal(err)
	}
	readable := writeHook(t, receiver.port, hookTestKey, "")
	if err := os.Chmod(readable, 0o644); err != nil {
		t.Fatal(err)
	}
	const unreadable, invalid = "configuration file is unreadable", "configuration file is invalid"
	return []refusedHook{
		{"symlink", link, unreadable},
		{"world-readable", readable, unreadable},
		{"URL field", writeHook(t, receiver.port, hookTestKey, `,"url":"`+receiver.URL+`"`), invalid},
		{"zero port", writeHook(t, 0, hookTestKey, ""), invalid},
		{"short key", writeHook(t, receiver.port, hookTestKey[1:], ""), invalid},
	}
}

func hookPrompt(port int) string {
	return fmt.Sprintf("webhook-test sends one signed test event, which holds no mail, to\nhttp://127.0.0.1:%d/croton/events\n\nType yes to send it: ", port)
}

// runHook runs the installed command on a terminal. It returns what the
// terminal showed, without the echoed input, and standard error.
func runHook(t *testing.T, env []string, input, path string) (terminal, stderr string, err error) {
	t.Helper()
	transcript, stdout, stderr, err := ownerTerminal(t, append(os.Environ(), env...), input, "yes\n", "webhook-test", "--hook", path)
	if stdout != "" {
		t.Fatalf("stdout = %q", stdout)
	}
	// The echo can land anywhere in the prompt.
	terminal = strings.Replace(strings.ReplaceAll(transcript, "\r\n", "\n"), input, "", 1)
	return terminal, stderr, err
}

func TestHookTest(t *testing.T) {
	t.Run("Signed", func(t *testing.T) {
		t.Parallel()
		receiver := newHookReceiver(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		path := writeHook(t, receiver.port, hookTestKey, "")

		// The default mail configuration names a listener that no one may dial.
		bridge := newHookReceiver(t, func(http.ResponseWriter, *http.Request) {})
		home := canonicalTempDir(t)
		if err := os.MkdirAll(filepath.Join(home, ".config", "croton"), 0o700); err != nil {
			t.Fatal(err)
		}
		mail := fmt.Sprintf(`{"imap":{"port":%d,"tlsMode":"implicit","credentialCommand":["/bin/echo","{}"],"tls":{"spkiSha256":"%064d"}},"forward":{"smtpPort":%[1]d,"stateDir":%[3]q}}`,
			bridge.port, 0, filepath.Join(home, "forward"))
		if err := os.WriteFile(filepath.Join(home, ".config", "croton", "mail.json"), []byte(mail), 0o600); err != nil {
			t.Fatal(err)
		}

		ids := map[string]bool{}
		for range 2 {
			before := time.Now().Unix()
			terminal, stderr, err := runHook(t, []string{"HOME=" + home}, "yes\n", path)
			want := hookPrompt(receiver.port) + "\nThe receiver answered HTTP 204. That alone does not prove that it checked the signature.\n"
			if err != nil || stderr != "" || terminal != want {
				t.Fatalf("webhook-test = %v, terminal %q, stderr %q; want %q", err, terminal, stderr, want)
			}

			ids[(<-receiver.requests).requireEvent(t, "webhook_test", 0, before)] = true
		}
		if len(ids) != 2 {
			t.Fatal("two events had the same eventId")
		}
		bridge.requireConnections(t, 0)
	})

	// Not parallel: it replaces the transport's dialer and the log output.
	t.Run("Body", func(t *testing.T) {
		defer log.SetOutput(log.Writer())
		const headers = "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\n"
		client, receiver := net.Pipe()
		defer receiver.Close()
		conn := &countedConn{Conn: client, closed: make(chan struct{})}
		original := hookTransport
		defer func() { hookTransport = original }()
		hookTransport = original.Clone()
		hookTransport.DialContext = func(context.Context, string, string) (net.Conn, error) { return conn, nil }

		go func() {
			request, err := http.ReadRequest(bufio.NewReader(receiver))
			if err == nil {
				_, err = io.Copy(io.Discard, request.Body)
			}
			if err == nil {
				_, err = io.WriteString(receiver, headers)
			}
			if err != nil {
				t.Error(err)
			}
		}()
		if status := newHookEvent(config.Hook{Port: 8788, Key: hookTestKey}, "webhook_test", 0).post(t.Context()); status != http.StatusOK {
			t.Fatalf("post = %d", status)
		}
		// The body comes only now. The write fails once the client has closed.
		_, _ = io.WriteString(receiver, "late")
		<-conn.closed
		if got := conn.read.Load(); got != int64(len(headers)) {
			t.Fatalf("client read %d bytes of the reply, want only its %d header bytes", got, len(headers))
		}
	})

	t.Run("Failure", func(t *testing.T) {
		t.Parallel()
		const noReply = "no valid HTTP reply from the receiver within 5 seconds. It may still have received the event, which is not sent again"
		redirected := newHookReceiver(t, func(http.ResponseWriter, *http.Request) {})
		for _, test := range []struct {
			name, want string
			reply      http.HandlerFunc
		}{
			{"redirect", "the receiver answered HTTP 307, not 2xx. The event is not sent again", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", redirected.URL+"/"+hookReply)
				w.WriteHeader(http.StatusTemporaryRedirect)
				_, _ = io.WriteString(w, hookReply)
			}},
			{"bad request", "the receiver answered HTTP 400, not 2xx. The event is not sent again", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Reply", hookReply)
				http.Error(w, hookReply, http.StatusBadRequest)
			}},
			{"timeout", noReply, func(_ http.ResponseWriter, request *http.Request) {
				start := time.Now()
				<-request.Context().Done()
				if waited := time.Since(start); waited < 4*time.Second || waited > 8*time.Second {
					t.Errorf("webhook-test waited %v for a reply, want about 5s", waited)
				}
			}},
			{"large headers", noReply, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Reply", strings.Repeat(hookReply, 2000))
			}},
			{"not HTTP", noReply, notHTTP(t)},
		} {
			t.Run(test.name, func(t *testing.T) {
				receiver := newHookReceiver(t, test.reply)
				terminal, stderr, err := runHook(t, nil, "yes\n", writeHook(t, receiver.port, hookTestKey, ""))
				// Exact output leaves no room for the key, signature or reply.
				if want := "croton-mcp: webhook-test failed: " + test.want + "\n"; err == nil || stderr != want || terminal != hookPrompt(receiver.port) {
					t.Fatalf("webhook-test = %v, terminal %q, stderr %q; want %q", err, terminal, stderr, want)
				}
				receiver.requireConnections(t, 1)
			})
		}
		redirected.requireConnections(t, 0)
	})

	t.Run("Policy", func(t *testing.T) {
		t.Parallel()
		receiver := newHookReceiver(t, func(http.ResponseWriter, *http.Request) {})
		good := writeHook(t, receiver.port, hookTestKey, "")

		const cancelled = "webhook-test cancelled; nothing was sent"
		type run struct{ name, path, input, terminal, want string }
		tests := []run{
			{"no", good, "no\n", hookPrompt(receiver.port), cancelled},
			{"y", good, "y\n", hookPrompt(receiver.port), cancelled},
		}
		for _, refused := range refusedHooks(t, receiver) {
			tests = append(tests, run{refused.name, refused.path, "yes\n", "", refused.want})
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				terminal, stderr, err := runHook(t, nil, test.input, test.path)
				if want := "croton-mcp: " + test.want + "\n"; err == nil || stderr != want || terminal != test.terminal {
					t.Fatalf("webhook-test = %v, terminal %q, stderr %q; want %q", err, terminal, stderr, want)
				}
			})
		}
		receiver.requireConnections(t, 0)

		// Go itself never proxies loopback, so the run below cannot tell whether
		// the transport would.
		if hookTransport.Proxy != nil {
			t.Fatal("the webhook transport takes a proxy")
		}
		proxy := newHookReceiver(t, func(http.ResponseWriter, *http.Request) {})
		env := []string{"NO_PROXY=", "no_proxy="}
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			env = append(env, name+"="+proxy.URL, strings.ToLower(name)+"="+proxy.URL)
		}
		if _, stderr, err := runHook(t, env, "yes\n", good); err != nil || stderr != "" {
			t.Fatalf("webhook-test with a proxy set = %v, stderr %q", err, stderr)
		}
		receiver.requireConnections(t, 1)
		proxy.requireConnections(t, 0)
	})
}
