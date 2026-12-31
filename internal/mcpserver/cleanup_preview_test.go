package mcpserver

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

func previewArgs(uids []uint32, action string) map[string]any {
	args := triageArgs(uids, "")
	args["action"] = action
	return args
}

func TestCleanupPreviewBounds(t *testing.T) {
	seeds := starSeeds()
	// 103 is read and unstarred, so a summary counts the pairs apart.
	seeds.Mailboxes[0].Messages[2].Flags = []string{`\Seen`}
	server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: seeds})
	session := connectTestClient(t, Options{Mail: adapter})

	// Each refusal comes before any IMAP command.
	fiftyOne := make([]uint32, bridge.MaxTriageUIDs+1)
	for index := range fiftyOne {
		fiftyOne[index] = uint32(101 + index)
	}
	extra := previewArgs([]uint32{101}, markReadTool)
	extra["planHandle"] = "h"
	stale := previewArgs([]uint32{101}, markReadTool)
	stale["uidvalidity"] = 0
	missing := previewArgs([]uint32{101}, markReadTool)
	delete(missing, "action")
	folded := previewArgs([]uint32{101}, markReadTool)
	folded["Action"] = folded["action"]
	delete(folded, "action")
	for name, args := range map[string]map[string]any{
		"empty":           previewArgs([]uint32{}, markReadTool),
		"duplicate":       previewArgs([]uint32{101, 101}, markReadTool),
		"zero":            previewArgs([]uint32{0}, markReadTool),
		"fifty-one":       previewArgs(fiftyOne, markReadTool),
		"extra field":     extra,
		"move action":     previewArgs([]uint32{101}, moveMailTool),
		"preview action":  previewArgs([]uint32{101}, previewCleanupTool),
		"folded action":   previewArgs([]uint32{101}, "Mark_Read"),
		"folded summary":  previewArgs([]uint32{101}, "Summary"),
		"zero generation": stale,
		"no action":       missing,
		"folded property": folded,
	} {
		requireToolError(t, callTool(t, session, previewCleanupTool, args), errInvalidArgument)
		if commands := server.Commands(); len(commands) != 0 {
			t.Fatalf("%s reached Bridge: %v", name, commands)
		}
	}

	// Fifty distinct UIDs are accepted: the ten present ones are observed and
	// the rest are not found.
	fifty := fiftyOne[:bridge.MaxTriageUIDs]
	var want []string
	for _, uid := range fifty {
		switch {
		case uid > 110:
			want = append(want, previewNotFound)
		case uid%2 == 0:
			want = append(want, previewWouldApply)
		default:
			want = append(want, previewNoOp)
		}
	}
	requireOutcomes(t, callTool(t, session, previewCleanupTool, previewArgs(fifty, unstarMailTool)), fifty, want...)

	// A summary sends one EXAMINE and one flags-only FETCH, and nothing that
	// reads a body or writes.
	sent := len(server.Commands())
	requireSummary(t, callTool(t, session, previewCleanupTool, previewArgs([]uint32{102, 101, 999}, previewSummary)), 1, 1, 1, 1, 1)
	requireOneFlagRead(t, server.Commands()[sent:])

	requireSummary(t, callTool(t, session, previewCleanupTool, previewArgs([]uint32{102, 103, 104}, previewSummary)), 3, 0, 2, 1, 0)
	requireSummary(t, callTool(t, session, previewCleanupTool, previewArgs([]uint32{998, 999}, previewSummary)), 0, 0, 0, 0, 2)

	// An inspection lists each UID's own flags in input order, explicit false
	// included, from the same single read.
	t.Run("Inspect", func(t *testing.T) {
		seeds := starSeeds()
		seeds.Mailboxes[0].Messages[2].Flags = []string{`\Seen`}
		seeds.Mailboxes[0].Messages[3].Flags = []string{`\Flagged`}
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: seeds})
		before := server.Snapshot()
		session := connectTestClient(t, Options{Mail: adapter})

		sent := len(server.Commands())
		requireInspect(t, callTool(t, session, previewCleanupTool, previewArgs([]uint32{104, 101, 999, 103, 102}, previewInspect)),
			`{"uid":104,"readState":"unread","starred":true}`,
			`{"uid":101,"readState":"unread","starred":false}`,
			`{"uid":999,"outcome":"not_found"}`,
			`{"uid":103,"readState":"read","starred":false}`,
			`{"uid":102,"readState":"read","starred":true}`)
		requireOneFlagRead(t, server.Commands()[sent:])
		requireState(t, server, before)
	})
}

// requireOneFlagRead requires one EXAMINE and one flags-only UID FETCH over
// TLS, and nothing that reads a body or writes.
func requireOneFlagRead(t *testing.T, commands []testkit.Command) {
	t.Helper()
	var examines, fetches int
	for _, recorded := range commands {
		command := testkit.ParseTranscriptCommand(recorded)
		if !command.TLS {
			t.Fatalf("plaintext %s", command.Verb)
		}
		switch command.Verb {
		case "EXAMINE":
			examines++
		case "UID FETCH":
			fetches++
			if !strings.HasSuffix(command.Raw, " (UID FLAGS)") {
				t.Fatalf("preview fetched more than flags: %s", command.Raw)
			}
		case "CAPABILITY", "LOGIN", "NOOP", "UNSELECT":
		default:
			t.Fatalf("unexpected preview command %s", command.Verb)
		}
	}
	if examines != 1 || fetches != 1 {
		t.Fatalf("preview sent %d EXAMINE and %d UID FETCH, want one each", examines, fetches)
	}
}

// requireInspect requires exactly the given rows, so no other field or handle.
func requireInspect(t *testing.T, result *mcp.CallToolResult, rows ...string) {
	t.Helper()
	want := `{"results":[` + strings.Join(rows, ",") + `]}`
	if got := resultText(t, result); result.IsError || got != want {
		t.Fatalf("inspection = %s, want %s", got, want)
	}
}

// requireSummary requires exactly the five counts, so no UID, row or handle.
func requireSummary(t *testing.T, result *mcp.CallToolResult, read, unread, starred, unstarred, notFound int) {
	t.Helper()
	want := fmt.Sprintf(`{"read":%d,"unread":%d,"starred":%d,"unstarred":%d,"notFound":%d}`, read, unread, starred, unstarred, notFound)
	if got := resultText(t, result); result.IsError || got != want {
		t.Fatalf("summary = %s, want %s", got, want)
	}
}

func TestCleanupPreviewAccess(t *testing.T) {
	// A mail.read grant lists and runs the preview whether or not writes are
	// on; an organize-only grant neither sees it nor reaches Bridge.
	t.Run("Grants", func(t *testing.T) {
		server, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: starSeeds()})
		before := server.Snapshot()
		for _, writes := range []bool{true, false} {
			var audit auditLog
			endpoint := seenEndpoint(t, adapter, writes, audit.Auditor(), authorizeGroupToken)

			reader := seenClient(t, endpoint, "reader.test", "2026-07-28")
			if hints := listedTool(t, reader, previewCleanupTool).Annotations; !hints.ReadOnlyHint {
				t.Fatalf("preview hints = %+v, want read-only", hints)
			}
			uids := []uint32{102, 999, 101}
			requireOutcomes(t, callTool(t, reader, previewCleanupTool, previewArgs(uids, markReadTool)), uids, previewNoOp, previewNotFound, previewWouldApply)
			requireSummary(t, callTool(t, reader, previewCleanupTool, previewArgs(uids, previewSummary)), 1, 1, 1, 1, 1)
			requireInspect(t, callTool(t, reader, previewCleanupTool, previewArgs(uids, previewInspect)),
				`{"uid":102,"readState":"read","starred":true}`,
				`{"uid":999,"outcome":"not_found"}`,
				`{"uid":101,"readState":"unread","starred":false}`)
			for _, action := range []string{previewSummary, previewInspect} {
				stale := previewArgs(uids, action)
				stale["uidvalidity"] = 7002
				requireToolError(t, callTool(t, reader, previewCleanupTool, stale), errStaleID)
			}

			commands := len(server.Commands())
			for _, args := range []map[string]any{previewArgs([]uint32{101, 101}, previewInspect), previewArgs(uids, "Inspect")} {
				requireToolError(t, callTool(t, reader, previewCleanupTool, args), errInvalidArgument)
			}
			if len(server.Commands()) != commands {
				t.Fatal("a refused inspection reached Bridge")
			}
			organizer := seenClient(t, endpoint, "organize.test", "2026-07-28")
			list, err := organizer.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == previewCleanupTool }) {
				t.Fatalf("organize-only grant lists %s with writes %v", previewCleanupTool, writes)
			}
			for _, action := range []string{markReadTool, previewSummary, previewInspect} {
				requireToolError(t, callTool(t, organizer, previewCleanupTool, previewArgs(uids, action)), errAccessDenied)
			}
			if len(server.Commands()) != commands {
				t.Fatal("an organize-only preview reached Bridge")
			}

			// The audit line names the tool and outcome, never the mailbox or UIDs.
			logged := audit.String()
			if !strings.Contains(logged, `{"event":"tool_call","tool":"preview_cleanup","outcome":"ok","client_id":"r","client_name":""}`) || strings.Contains(logged, "INBOX") || strings.Contains(logged, "999") {
				t.Fatalf("audit = %s", logged)
			}
		}
		requireState(t, server, before)
	})

	// A preview queued behind the only session whose bearer is revoked before
	// it gets one is refused without a FETCH, on a public or private listener.
	for name, public := range map[string]bool{"RevokedQueuedPublic": true, "RevokedQueuedPrivate": false} {
		t.Run(name, func(t *testing.T) {
			fetched := make(chan struct{}, 4)
			gate := make(chan struct{})
			server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{
				Mailboxes: starSeeds().Mailboxes[:1],
				BeforeUIDFetch: func() {
					fetched <- struct{}{}
					<-gate
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			var open sync.Once
			release := func() { open.Do(func() { close(gate) }) }
			t.Cleanup(release)

			var mu sync.Mutex
			checks, revoked := map[string]int{}, map[string]bool{}
			access := func(token string) (owneroauth.BearerAccess, bool) {
				mu.Lock()
				defer mu.Unlock()
				checks[token]++
				return owneroauth.BearerAccess{Client: "preview-client.test", Scopes: []string{owneroauth.ScopeRead}}, !revoked[token]
			}
			checked := func(token string) int {
				mu.Lock()
				defer mu.Unlock()
				return checks[token]
			}
			_, endpoint := serveReads(t, server, public, bridge.BoundsPatch{ReadSessions: bridge.Int(1)}, nil, 0, access)
			holder := seenClient(t, endpoint, "holder.test", "2026-07-28")
			waiting := seenClient(t, endpoint, "waiting.test", "2026-07-28")

			uids := []uint32{101}
			call := func(session *mcp.ClientSession) <-chan *mcp.CallToolResult {
				done := make(chan *mcp.CallToolResult, 1)
				go func() {
					result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: previewCleanupTool, Arguments: previewArgs(uids, starMailTool)})
					if err != nil {
						result = nil
					}
					done <- result
				}()
				return done
			}
			held := call(holder)
			receiveWithin(t, fetched, "holder UID FETCH")

			// The waiting call has passed HTTP admission and MCP dispatch once
			// its bearer has been checked twice more.
			base := checked("waiting.test")
			queued := call(waiting)
			for deadline := time.Now().Add(5 * time.Second); checked("waiting.test") < base+2; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("waiting preview was not dispatched")
				}
			}
			mu.Lock()
			revoked["waiting.test"] = true
			mu.Unlock()
			release()

			if result := receiveWithin(t, held, "holder result"); result == nil {
				t.Fatal("holder call failed")
			} else {
				requireOutcomes(t, result, uids, previewWouldApply)
			}
			if result := receiveWithin(t, queued, "waiting result"); result == nil {
				t.Fatal("waiting call failed")
			} else {
				requireToolError(t, result, errAccessDenied)
			}
			select {
			case <-fetched:
				t.Fatal("a revoked queued preview reached UID FETCH")
			default:
			}
		})
	}
}
