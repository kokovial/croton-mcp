package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// recheckMailboxes is threadExtraMailboxes with every message recent enough
// for a digest, beside one empty mailbox.
func recheckMailboxes() []testkit.MailboxSeed {
	mailboxes := append(threadExtraMailboxes(), testkit.MailboxSeed{Name: "Empty"})
	for _, mailbox := range mailboxes {
		for index := range mailbox.Messages {
			mailbox.Messages[index].InternalDate = time.Now().UTC()
		}
	}
	return mailboxes
}

type recheckCall struct {
	name      string
	tool      string
	run       func(context.Context, Options, json.RawMessage) (any, string)
	arguments map[string]any
}

// recheckCalls is each form of both tools, with the threads built from anchor.
func recheckCalls(anchor string) []recheckCall {
	return []recheckCall{
		{"Thread", "get_thread", runGetThread, map[string]any{"messageId": anchor}},
		{"Sent", "get_thread", runGetThread, map[string]any{"messageId": anchor, "includeSent": true}},
		{"Extra", "get_thread", runGetThread, map[string]any{"messageId": anchor, "extraFolders": []string{"Archive", "Folders/Tax"}}},
		{"Counts", "get_thread", runGetThread, map[string]any{"messageId": anchor, "includeSent": true, "countsOnly": true}},
		{"IDs", "get_thread", runGetThread, map[string]any{"messageId": anchor, "includeSent": true, "idsOnly": true}},
		{"Digest", "select_digest_candidates", runSelectDigestCandidates, map[string]any{"mailbox": "INBOX"}},
		{"Senders", "select_digest_candidates", runSelectDigestCandidates, map[string]any{"mailbox": "INBOX", "senderSummaryOnly": true}},
	}
}

func recheckAnchor(t *testing.T, session *mcp.ClientSession) string {
	t.Helper()
	return threadSentIDs(t, func(name string, arguments map[string]any, target any) {
		callJSON(t, session, name, arguments, target)
	}, "INBOX")["INBOX"][7]
}

// requireRecheck makes call once as it is and once with fetches set to reach
// zero at its last UID FETCH, which the fixture's BeforeUIDFetch counts down.
// The second call must fail with code after the same reads.
func requireRecheck(t *testing.T, server *testkit.Server, session *mcp.ClientSession, call recheckCall, fetches *atomic.Int32, code string) {
	t.Helper()
	before := len(server.Commands())
	fetches.Store(0)
	if result := callTool(t, session, call.tool, call.arguments); result.IsError {
		t.Fatalf("%s = %s", call.name, resultText(t, result))
	}
	want := examined(server, before)

	before = len(server.Commands())
	fetches.Store(-fetches.Load())
	requireToolError(t, callTool(t, session, call.tool, call.arguments), code)
	if got := examined(server, before); fetches.Load() != 0 || !slices.Equal(got, want) {
		t.Fatalf("%s examined %v with %d fetches left, want %v and none", call.name, got, fetches.Load(), want)
	}
}

// afterStatusMail runs after once each STATUS has returned its counters.
type afterStatusMail struct {
	Mail
	after func() error
}

func (mail afterStatusMail) Status(ctx context.Context, mailbox string) (bridge.MailboxStatus, error) {
	status, err := mail.Mail.Status(ctx, mailbox)
	if err != nil {
		return status, err
	}
	return status, mail.after()
}

func TestThreadDigestRecheck(t *testing.T) {
	t.Parallel()

	// Another Bridge connection that logs in as another login during the last
	// read, with no later session to refuse, fails the call without its rows,
	// counts or IDs.
	t.Run("Login", func(t *testing.T) {
		t.Parallel()

		for index, form := range recheckCalls("") {
			t.Run(form.name, func(t *testing.T) {
				t.Parallel()

				var fetches atomic.Int32
				var f *threadSentFixture
				options := &testkit.StatefulOptions{Mailboxes: recheckMailboxes()}
				options.BeforeUIDFetch = func() {
					if fetches.Add(-1) == 0 {
						if err := f.login("other@croton.test"); err != nil {
							panic(err)
						}
						if _, err := f.adapter.ListFolders(context.Background()); err != nil {
							panic(err)
						}
					}
				}
				f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
				session := connectTestClient(t, Options{Mail: f.adapter})
				requireRecheck(t, f.server, session, recheckCalls(recheckAnchor(t, session))[index], &fetches, errStaleID)
			})
		}
	})

	// A login that changes after the STATUS fails the digest before its search
	// runs under the new one, whether another connection logs in before the
	// search leases a session or the search's own session drops and reopens.
	t.Run("BetweenReads", func(t *testing.T) {
		t.Parallel()

		for _, test := range []struct{ name, commands string }{
			// The second LIST runs on the other connection while the first
			// holds its session, which the search then replaces.
			{"Lease", "[STATUS LIST LOGIN LIST LOGIN]"},
			{"Replay", "[STATUS EXAMINE LOGIN]"},
		} {
			for _, sendersOnly := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/sendersOnly=%t", test.name, sendersOnly), func(t *testing.T) {
					t.Parallel()

					var nested atomic.Bool
					var f *threadSentFixture
					options := &testkit.StatefulOptions{Mailboxes: recheckMailboxes()}
					options.BeforeList = func() {
						if nested.CompareAndSwap(true, false) {
							if _, err := f.adapter.ListFolders(context.Background()); err != nil {
								panic(err)
							}
						}
					}
					f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
					session := connectTestClient(t, Options{Mail: afterStatusMail{f.adapter, func() error {
						if err := f.login("other@croton.test"); err != nil {
							return err
						}
						if test.name == "Replay" {
							_, err := f.server.InjectFault(testkit.MutationFault{Command: "EXAMINE"})
							return err
						}
						nested.Store(true)
						_, err := f.adapter.ListFolders(context.Background())
						return err
					}}})
					// The session logs in before the call.
					recheckAnchor(t, session)

					before := len(f.server.Commands())
					requireToolError(t, callTool(t, session, "select_digest_candidates", map[string]any{"mailbox": "INBOX", "senderSummaryOnly": sendersOnly}), errStaleID)
					var names []string
					for _, command := range f.server.Commands()[before:] {
						// Each new session also sends CAPABILITY and NOOP.
						if command.Name != "CAPABILITY" && command.Name != "NOOP" {
							names = append(names, command.Name)
						}
					}
					if got := fmt.Sprint(names); got != test.commands {
						t.Fatalf("sent %s, want %s and no search under the other login", got, test.commands)
					}
				})
			}
		}
	})

	// Over HTTP, a grant revoked during the last read, with no later lease to
	// recheck it, fails the call without its rows,
	// counts or IDs.
	t.Run("Grant", func(t *testing.T) {
		t.Parallel()

		var revoked atomic.Bool
		var fetches atomic.Int32
		options := &testkit.StatefulOptions{Mailboxes: recheckMailboxes()}
		options.BeforeUIDFetch = func() { revoked.Store(fetches.Add(-1) == 0) }
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, func(token string) (owneroauth.BearerAccess, bool) {
			access, ok := authorizeGroupToken(token)
			return access, ok && !revoked.Load()
		})
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		for _, call := range recheckCalls(recheckAnchor(t, session)) {
			requireRecheck(t, server, session, call, &fetches, errAccessDenied)
			revoked.Store(false)
		}
	})

	// Each read's lease checks the grant, then the call checks it once more. A
	// caller that cancels during that last check gets no data.
	t.Run("Canceled", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: recheckMailboxes()}, bridge.BoundsPatch{}, 0)
		var leases atomic.Int32
		f.adapter.AuditGate(func(bridge.GateTiming) { leases.Add(1) })
		for _, call := range recheckCalls(recheckAnchor(t, connectTestClient(t, Options{Mail: f.adapter}))) {
			arguments, err := json.Marshal(call.arguments)
			if err != nil {
				t.Fatal(err)
			}
			leases.Store(0)
			if result, code := call.run(t.Context(), Options{Mail: f.adapter}, arguments); code != "" || result == nil {
				t.Fatalf("%s returned %v, %q", call.name, result, code)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			last, checks := leases.Load()+1, int32(0)
			ctx = bridge.WithReadAdmission(ctx, func() bool {
				if checks++; checks == last {
					cancel()
				}
				return true
			})
			if result, code := call.run(ctx, Options{Mail: f.adapter}, arguments); code != errCanceled || result != nil || checks != last {
				t.Fatalf("%s canceled in its last grant check returned %v, %q after %d of %d checks", call.name, result, code, checks, last)
			}
		}
	})

	// A missing, refused or empty mailbox keeps its code or result and its
	// commands: no LIST tells a missing one apart, and a thread's target in an
	// emptied one is still searched for.
	t.Run("Unchanged", func(t *testing.T) {
		t.Parallel()

		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: recheckMailboxes()}
		options.BeforeExamine = func() {
			if lastExamined(f.server) == "Stalled" {
				if err := f.server.RemoveMailbox("Stalled"); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		anchor := recheckAnchor(t, session)
		require := func(tool string, arguments map[string]any, want, commands string) {
			t.Helper()
			before := len(f.server.Commands())
			if got := resultText(t, callTool(t, session, tool, arguments)); got != want {
				t.Fatalf("%s %v = %s, want %s", tool, arguments, got, want)
			}
			var verbs []string
			for _, command := range f.server.Commands()[before:] {
				verbs = append(verbs, testkit.ParseTranscriptCommand(command).Verb)
			}
			if got := fmt.Sprint(verbs); got != commands {
				t.Fatalf("%s %v sent %s, want %s", tool, arguments, got, commands)
			}
		}
		unavailable, stale := `{"error":{"code":"unavailable"}}`, `{"error":{"code":"stale_id"}}`

		require("select_digest_candidates", map[string]any{"mailbox": "Absent"}, unavailable, "[STATUS]")
		require("select_digest_candidates", map[string]any{"mailbox": "Folders"}, unavailable, "[STATUS]")
		// Stalled is removed after its STATUS, so its EXAMINE is refused.
		require("select_digest_candidates", map[string]any{"mailbox": "Stalled"}, unavailable, "[STATUS EXAMINE]")
		require("select_digest_candidates", map[string]any{"mailbox": "Empty"}, `{"mailbox":"Empty","candidates":[],"totalMessages":0,"unseenCount":0}`, "[STATUS EXAMINE]")

		for _, uid := range []uint32{7, 8, 9} {
			if err := f.server.RemoveMessage("INBOX", uid); err != nil {
				t.Fatal(err)
			}
		}
		require("get_thread", map[string]any{"messageId": anchor}, stale, "[EXAMINE UID SEARCH]")
		if err := f.server.RemoveMailbox("INBOX"); err != nil {
			t.Fatal(err)
		}
		require("get_thread", map[string]any{"messageId": anchor}, unavailable, "[EXAMINE]")
	})
}
