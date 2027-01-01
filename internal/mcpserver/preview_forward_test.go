//go:build linux || darwin

package mcpserver

import (
	"encoding/json"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// startPreview calls the preview tool in the background.
func startPreview(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) <-chan *mcp.CallToolResult {
	t.Helper()
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _ := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		done <- result
	}()
	return done
}

// previewAfterWait calls the preview tool on a public endpoint while a send
// held at its SMTP greeting keeps every Bridge connection, so the preview waits
// in the read queue while its bearer changes from the scopes in before to those
// in after. A refused preview must send Bridge nothing. It returns the result
// and the number of times the bearer was checked.
func previewAfterWait(t *testing.T, settings owneroauth.Settings, tool, before, after string, args func(*forwardFixture) map[string]any) (*mcp.CallToolResult, int32) {
	t.Helper()
	f := plainForwardFixture(t)
	p := newSMTPPeer(t, "", holdGreeting)
	full := grantAccess(settings)

	var checks atomic.Int32
	var changed atomic.Bool
	access := func(token string) (owneroauth.BearerAccess, bool) {
		if token != "waiting.test" {
			return full(token)
		}
		scopes := before
		if changed.Load() {
			scopes = after
		}
		checks.Add(1)
		return full(scopes)
	}
	endpoint := httptest.NewUnstartedServer(nil)
	handler, err := NewHTTP("http://"+endpoint.Listener.Addr().String(), settings, true, f.store.adapter, func(_, _ string, send func()) bool {
		send()
		return true
	}, &p.config, "", nil, nil, 10*time.Second, publicReads, access, http.NotFoundHandler())
	requireForwardSetup(t, err)
	endpoint.Config.Handler = handler
	endpoint.Start()
	t.Cleanup(endpoint.Close)

	sender, waiting := seenClient(t, endpoint, "mail.send", "2026-07-28"), seenClient(t, endpoint, "waiting.test", "2026-07-28")
	sent := startForward(t, sender, f.arguments(false), func() bool { return p.connections.Load() != 0 },
		"the forward did not reach SMTP", "the held forward", "the held forward has no result")
	f.takeLog()
	connections := bridgeConnections(f)

	checks.Store(0)
	previewed := startPreview(t, waiting, tool, args(f))
	for deadline := time.Now().Add(2 * time.Second); !waitingForLease(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the preview did not wait for a Bridge worker")
		}
	}
	// HTTP admission and the tool gate each check the bearer once.
	if got := checks.Load(); got != 2 {
		t.Fatalf("bearer checks before the wait = %d, want 2", got)
	}
	changed.Store(true)
	requireNoBridgeTraffic(t, f, connections, "a waiting preview")
	close(p.hold)
	requireRemoteOutcome(t, sent(), "accepted")

	result := receiveWithin(t, previewed, "the waiting preview")
	if result == nil {
		t.Fatal("the waiting preview has no result")
	}
	if result.IsError {
		requireNoBridgeTraffic(t, f, connections, "a preview whose bearer changed")
	}
	return result, checks.Load()
}

// stateFiles reads the peer's state directory, which must hold a quota.
func (p *smtpPeer) stateFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(p.config.StateDir)
	requireForwardSetup(t, err)
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(p.config.StateDir, entry.Name()))
		requireForwardSetup(t, err)
		files[entry.Name()] = string(data)
	}
	if files["quota.db"] == "" {
		t.Fatal("the state directory has no quota to compare")
	}
	return files
}

// requireNoBridgeTraffic requires that, since takeLog, Bridge got no command,
// NOOP and CAPABILITY included, and no connection past the given count.
func requireNoBridgeTraffic(t *testing.T, f *forwardFixture, connections int, label string) {
	t.Helper()
	f.locked(func() {
		if len(f.log) != 0 || f.connections != connections {
			t.Fatalf("%s sent Bridge commands %q and opened %d connections", label, commandLines(f.log), f.connections-connections)
		}
	})
}

// waitingForLease reports whether an operation is blocked waiting for a Bridge
// worker. One that already holds its worker has left lease.
func waitingForLease() bool {
	stacks := make([]byte, 4<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	return slices.ContainsFunc(strings.Split(string(stacks), "\n\n"), func(stack string) bool {
		state, _, _ := strings.Cut(stack, "\n")
		return strings.Contains(state, "[select") && strings.Contains(stack, "bridge.(*Adapter).lease(")
	})
}

// requireWholeResult compares a complete MCP result, so mail content, an ID or
// a handle outside the text would show. Only the server's own name and version
// are left out.
func requireWholeResult(t *testing.T, result *mcp.CallToolResult, want string) {
	t.Helper()
	delete(result.Meta, "io.modelcontextprotocol/serverInfo")
	raw, err := json.Marshal(result)
	requireForwardSetup(t, err)
	if string(raw) != want {
		t.Fatalf("preview result = %s, want %s", raw, want)
	}
}

// requirePreviewError requires a refused preview to carry its code and nothing else.
func requirePreviewError(t *testing.T, result *mcp.CallToolResult, code string) {
	t.Helper()
	requireWholeResult(t, result, `{"content":[{"type":"text","text":"{\"error\":{\"code\":\"`+code+`\"}}"}],"isError":true,"resultType":"complete"}`)
}

func TestPreviewForward(t *testing.T) {
	const previewer = "mail.read,mail.send.messages"
	settings := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true}
	full := grantAccess(settings)

	t.Run("MatchesSend", func(t *testing.T) {
		f := newForwardFixture(t, bridge.BoundsPatch{})
		p := newSMTPPeer(t, "", "")
		endpoint := forwardEndpoint(t, f, p.config, nil, full)
		// Each kind of omission has its own count, so none can stand in for another.
		const text = "Synthetic é\r\n.\r\n..last"
		const file = `("application" "pdf" NIL NIL NIL "base64" 7000 NIL ("attachment" ("filename" "file.pdf")) NIL NIL)`
		const nested = `("message" "rfc822" NIL NIL NIL "7bit" 423 (NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL) ("text" "plain" NIL NIL NIL "7bit" 10 1) 5 NIL NIL NIL NIL)`
		const nestedMIME = "Content-Type: message/rfc822\r\n"
		alternative := multiStructure("alternative", plainStructure(text), textStructure("html", "7bit", "NIL", 91))
		f.set(multiStructure("mixed", alternative, file, file, nested, nested, nested), "1.1", text)
		f.setMIME(map[string]string{"HEADER": "Content-Type: multipart/mixed; boundary=mixed\r\n",
			"1.MIME": "Content-Type: multipart/alternative; boundary=alt\r\n", "1.1.MIME": plainMIME, "1.2.MIME": "Content-Type: text/html\r\n",
			"4.MIME": nestedMIME, "5.MIME": nestedMIME, "6.MIME": nestedMIME})
		omissions := bridge.ForwardOmissions{HTMLAlternatives: 1, Files: 2, AttachedMessages: 3}
		args := f.arguments(true)

		for _, token := range []string{"mail.read,mail.send", previewer} {
			t.Run(token, func(t *testing.T) {
				session := seenClient(t, endpoint, token, "2026-07-28")
				var preview forwardPreview
				callJSON(t, session, previewForwardTool, args, &preview)
				if preview.Omissions != omissions || !strings.Contains(preview.Body, "My note") || !strings.Contains(preview.Body, "Synthetic é") {
					t.Fatalf("preview = %+v", preview)
				}

				requireRemoteOutcome(t, callTool(t, session, sendForwardTool, args), "accepted")
				msg, err := mail.ReadMessage(strings.NewReader((<-p.deliveries).message))
				requireForwardSetup(t, err)
				subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
				requireForwardSetup(t, err)
				body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
				requireForwardSetup(t, err)
				if msg.Header.Get("From") != preview.From || msg.Header.Get("To") != preview.To || subject != preview.Subject || string(body) != preview.Body {
					t.Fatal("the message Bridge received differs from its preview")
				}
			})
		}
	})

	t.Run("Access", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		endpoint := forwardEndpoint(t, f, p.config, nil, full)
		withoutSMTP := httpEndpoint(t, f.store.adapter, owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true}, nil, "", nil, nil, full, 10*time.Second)

		hints := listedTool(t, seenClient(t, endpoint, previewer, "2026-07-28"), previewForwardTool).Annotations
		if !hints.ReadOnlyHint || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
			t.Fatalf("preview_forward annotations = %+v, want a closed-world read", hints)
		}

		f.takeLog()
		connections := bridgeConnections(f)
		for _, tc := range []struct {
			name, token string
			server      *httptest.Server
		}{
			{"send alone", "mail.send", endpoint},
			{"send messages alone", "mail.send.messages", endpoint},
			{"read", "mail.read", endpoint},
			{"draft", "mail.read,mail.draft", endpoint},
			{"organize", "mail.read,mail.organize", endpoint},
			{"unsubscribe", "mail.read,mail.send.unsubscribe", endpoint},
			{"without SMTP", "mail.read,mail.send", withoutSMTP},
		} {
			t.Run(tc.name, func(t *testing.T) {
				session := seenClient(t, tc.server, tc.token, "2026-07-28")
				list, err := session.ListTools(t.Context(), nil)
				requireForwardSetup(t, err)
				if slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == previewForwardTool }) {
					t.Fatal("preview_forward is listed")
				}
				requirePreviewError(t, callTool(t, session, previewForwardTool, f.arguments(false)), errAccessDenied)
				requireNoBridgeTraffic(t, f, connections, "a refused preview")
			})
		}
	})

	t.Run("RecheckedAfterWait", func(t *testing.T) {
		for _, tc := range []struct {
			name, scopes string // scopes the bearer has once it waits
			allowed      bool
		}{
			{"Kept", previewer, true},
			{"Revoked", "", false},
			{"SendDropped", "mail.read", false},
			{"ReadDropped", "mail.send.messages", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				result, checks := previewAfterWait(t, settings, previewForwardTool, previewer, tc.scopes, func(f *forwardFixture) map[string]any { return f.arguments(false) })
				if tc.allowed {
					decodeResult(t, result, new(forwardPreview))
					return
				}
				requirePreviewError(t, result, errAccessDenied)
				if checks != 3 {
					t.Fatalf("bearer checks = %d, want the third, on Bridge admission, to refuse", checks)
				}
			})
		}
	})

	t.Run("ChangesNothing", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		session := seenClient(t, forwardEndpoint(t, f, p.config, nil, full), previewer, "2026-07-28")
		before := p.stateFiles(t)
		f.takeLog()

		const want = `{"content":[{"type":"text","text":"{\"from\":\"owner@bridge.test\",\"to\":\"reviewer@recipient.test\",\"subject\":\"Fwd: Original subject\",` +
			`\"body\":\"My note\\r\\n\\r\\n---------- Forwarded message ----------\\r\\nFrom: Sender, Original \\u003csource@sender.test\\u003e\\r\\n` +
			`Date: Thu, 01 Jan 2026 03:04:05 +0530\\r\\nSubject: Original  subject\\r\\n\\r\\nHello\",` +
			`\"omissions\":{\"htmlAlternatives\":0,\"files\":0,\"attachedMessages\":0}}"}],"resultType":"complete"}`
		for range 2 {
			requireWholeResult(t, callTool(t, session, previewForwardTool, f.arguments(false)), want)
		}

		log, appended := f.takeLog()
		read := false
		for _, line := range commandLines(log) {
			read = read || strings.Contains(line, "BODY.PEEK[1]")
			if !strings.HasPrefix(line, "EXAMINE ") && !strings.HasPrefix(line, "UID SEARCH ") && !strings.HasPrefix(line, "UID FETCH ") {
				t.Fatalf("a preview sent %q", line)
			}
		}
		f.locked(func() {
			if !read || len(appended) != 0 || f.seen {
				t.Fatal("expected previews to read the body, append nothing and leave the message unread")
			}
		})
		if p.connections.Load() != 0 {
			t.Fatal("a preview opened SMTP")
		}
		if !maps.Equal(p.stateFiles(t), before) {
			t.Fatal("a preview changed the state directory")
		}
	})

	t.Run("QueuesAsRead", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", holdGreeting)
		// Once armed, the third check of "preview.test" is the one made after
		// its wait. It holds that preview in progress.
		var armed atomic.Bool
		var checks atomic.Int32
		admitting, admit := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(admit) })
		access := func(token string) (owneroauth.BearerAccess, bool) {
			if token != "preview.test" {
				return full(token)
			}
			if armed.Load() && checks.Add(1) == 3 {
				close(admitting)
				<-admit
			}
			return full(previewer)
		}
		endpoint := forwardEndpoint(t, f, p.config, nil, access)
		// Registered after the endpoint's Close, so it runs first.
		t.Cleanup(release)
		writer, reader := seenClient(t, endpoint, "mail.send", "2026-07-28"), seenClient(t, endpoint, "preview.test", "2026-07-28")
		malformed := map[string]any{"unknown": true}

		sent := startForward(t, writer, f.arguments(false), func() bool { return p.connections.Load() != 0 },
			"the forward did not reach SMTP", "the held forward", "the held forward has no result")
		requireToolError(t, callTool(t, writer, sendForwardTool, malformed), errBusy)
		armed.Store(true)
		previewed := startPreview(t, reader, previewForwardTool, f.arguments(false))
		select {
		case <-previewed:
			t.Fatal("a preview did not wait for the write in progress")
		case <-time.After(150 * time.Millisecond):
		}
		close(p.hold)
		requireRemoteOutcome(t, sent(), "accepted")

		// With the preview in progress the write slot is free, so a write
		// reaches its handler.
		receiveWithin(t, admitting, "the preview's admission")
		requireToolError(t, callTool(t, writer, sendForwardTool, malformed), errInvalidArgument)
		release()
		if result := receiveWithin(t, previewed, "the preview"); result == nil || result.IsError {
			t.Fatalf("preview = %+v", result)
		}
	})

	t.Run("Refusals", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		session := seenClient(t, forwardEndpoint(t, f, p.config, nil, full), previewer, "2026-07-28")
		with := func(key string, value any) map[string]any {
			args := f.arguments(false)
			args[key] = value
			return args
		}

		f.takeLog()
		requirePreviewError(t, callTool(t, session, previewForwardTool, with("convertHtml", true)), errInvalidArgument)
		f.requireNoBridgeCommands(t, "a preview converting HTML")

		for _, tc := range []struct {
			name  string
			setup func(t *testing.T)
			args  map[string]any
			want  string
		}{
			{"unknown argument", nil, with("handle", "h"), errInvalidArgument},
			{"bad recipient", nil, with("to", "not a mailbox"), errInvalidArgument},
			{"stale ID", func(t *testing.T) {
				f.locked(func() { f.generation++ })
				t.Cleanup(func() { f.locked(func() { f.generation-- }) })
			}, f.arguments(false), errStaleID},
			{"file without text_only", func(*testing.T) { f.setForward([]byte("file")) }, f.arguments(false), errUnsupported},
			// Quoted-printable triples this text, so only the message is over
			// its limit and the result would fit.
			{"oversize message", func(*testing.T) {
				text := strings.Repeat(strings.Repeat("é", 499)+"\r\n", 90)
				f.set(plainStructure(text), "1", text)
			}, f.arguments(false), errBoundsExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if tc.setup != nil {
					tc.setup(t)
				}
				requireToolError(t, callTool(t, session, sendForwardTool, tc.args), tc.want)
				requirePreviewError(t, callTool(t, session, previewForwardTool, tc.args), tc.want)
			})
		}
		f.setHTMLForward(t, "<p>Receipt</p>", []byte("file"))
		f.takeLog()
		requirePreviewError(t, callTool(t, session, previewForwardTool, f.arguments(true)), errHTMLOnly)
		f.requireNoAppend(t, structureRead)
		if p.connections.Load() != 0 {
			t.Fatal("a refused forward reached SMTP")
		}

		// This text is small enough to send and too large to preview.
		text := strings.Repeat("Synthetic text\r\n", 7000)
		f.set(plainStructure(text), "1", text)
		requirePreviewError(t, callTool(t, session, previewForwardTool, f.arguments(false)), errBoundsExceeded)
		requireRemoteOutcome(t, callTool(t, session, sendForwardTool, f.arguments(false)), "accepted")
	})

	t.Run("Audit", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		var audit auditLog
		endpoint := forwardEndpoint(t, f, p.config, audit.Auditor(), full)
		session := seenClient(t, endpoint, previewer, "2026-07-28")
		callJSON(t, session, previewForwardTool, f.arguments(false), new(forwardPreview))
		f.locked(func() { f.generation++ })
		requireToolError(t, callTool(t, session, previewForwardTool, f.arguments(false)), errStaleID)
		requireToolError(t, callTool(t, seenClient(t, endpoint, "mail.read", "2026-07-28"), previewForwardTool, f.arguments(false)), errAccessDenied)
		const events = `{"event":"tool_call","tool":"preview_forward","outcome":"ok","client_id":"n","client_name":""}
{"event":"tool_call","tool":"preview_forward","outcome":"error","code":"stale_id","client_id":"n","client_name":""}
{"event":"tool_call","tool":"preview_forward","outcome":"error","code":"access_denied","client_id":"n","client_name":""}
`
		if audit.String() != events {
			t.Fatalf("audit = %q, want %q", audit.String(), events)
		}
	})

	t.Run("StdioUnchanged", func(t *testing.T) {
		f := plainForwardFixture(t)
		forward := NewForwardPreviews(f.store.adapter)
		forward.Submission = newSMTPPeer(t, "", "").config
		session := connectTestClient(t, Options{Mail: f.store.adapter, Triage: f.store.adapter, Forward: forward, Writes: true, ExportDir: t.TempDir()})
		requireCatalog(t, session, slices.Concat(stdioReads, mailWriteTools)...)
		requireUnknownWriters(t, session, previewForwardTool, previewReplyAllTool, previewUnsubscribeTool)
	})
}
