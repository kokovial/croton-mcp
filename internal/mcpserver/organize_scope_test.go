//go:build linux || darwin

package mcpserver

import (
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

// narrowTools is what each scope narrower than mail.organize grants, written
// out rather than read from owneroauth.NarrowScopes. mail.draft is apart.
var narrowTools = map[string][]string{
	"mail.organize.labels":         {"mark_read", "mark_unread", "star_mail", "unstar_mail", "apply_label", "remove_label", "apply_cleanup"},
	"mail.organize.move":           {"move_mail", "archive_mail", "restore_from_trash", "unmark_spam"},
	"mail.organize.folders":        {"create_mailbox", "rename_mailbox"},
	"mail.organize.attachments":    {"save_attachment"},
	"mail.organize.forward_drafts": {"create_forward_draft", "list_sender_addresses"},
	"mail.organize.trash":          {"trash_mail", "mark_spam"},
	"mail.organize.delete_folders": {"delete_mailbox"},
	"mail.organize.replace_drafts": {"edit_draft", "discard_draft"},
}

// organizeGroup is every tool mail.organize grants, written out rather than
// built from other lists.
var organizeGroup = []string{
	"mark_read", "mark_unread", "star_mail", "unstar_mail", "apply_label", "remove_label", "apply_cleanup",
	"move_mail", "archive_mail", "restore_from_trash", "unmark_spam", "trash_mail", "mark_spam",
	"create_mailbox", "rename_mailbox", "delete_mailbox", "save_attachment",
	"create_draft", "create_forward_draft", "edit_draft", "discard_draft", "list_sender_addresses",
}

// grantAccess admits a bearer whose token is its comma-separated scopes,
// narrowed as the authority narrows a stored grant under settings.
func grantAccess(settings owneroauth.Settings) func(string) (owneroauth.BearerAccess, bool) {
	return func(token string) (owneroauth.BearerAccess, bool) {
		scopes := settings.EffectiveScopes(strings.Split(token, ","), true)
		return owneroauth.BearerAccess{Client: "n", Scopes: scopes}, len(scopes) > 0
	}
}

// scopedWriters is every tool some scope other than mail.read grants.
var scopedWriters = append(slices.Clone(mailWriteTools), listSenderAddressesTool)

// requireWithheld calls writers in turn. Those in granted must reach their
// handler, and every other must be refused and audited before Bridge or SMTP.
func requireWithheld(t *testing.T, f *forwardFixture, p *smtpPeer, audit *auditLog, session *mcp.ClientSession, writers, granted []string) {
	t.Helper()
	connections := bridgeConnections(f)
	for _, name := range writers {
		if slices.Contains(granted, name) {
			// An offered tool's handler refuses this argument.
			requireToolError(t, callTool(t, session, name, map[string]any{"unknown": true}), errInvalidArgument)
			continue
		}
		audit.Reset()
		requireRefused(t, session, name)
		if want := `{"event":"tool_call","tool":"` + name + `","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
			t.Fatalf("audit = %q, want %q", audit.String(), want)
		}
	}
	f.requireNoBridge(t, "a refused writer")
	if bridgeConnections(f) != connections || p.connections.Load() != 0 {
		t.Fatal("a refused writer connected to Bridge or SMTP")
	}
}

// requireNarrowed requires the narrower scopes of group to be exactly want, and
// both they and group to grant exactly tools.
func requireNarrowed(t *testing.T, group string, want map[string][]string, tools []string) {
	t.Helper()
	scopes := 0
	var covered []string
	for _, narrow := range owneroauth.NarrowScopes {
		if narrow.Group != group {
			continue
		}
		scopes++
		if !slices.Equal(slices.Sorted(slices.Values(narrow.Tools)), slices.Sorted(slices.Values(want[narrow.Scope]))) {
			t.Fatalf("%s grants %v, want %v", narrow.Scope, narrow.Tools, want[narrow.Scope])
		}
		covered = append(covered, narrow.Tools...)
	}
	if scopes != len(want) {
		t.Fatalf("%d narrow scopes, want %d", scopes, len(want))
	}
	slices.Sort(covered)
	covered = slices.Compact(covered)

	var granted []string
	for name, scope := range mailGroups {
		if scope == group {
			granted = append(granted, name)
		}
	}
	slices.Sort(granted)
	tools = slices.Sorted(slices.Values(tools))
	if !slices.Equal(granted, tools) || !slices.Equal(covered, tools) {
		t.Fatalf("%s grants %v and its narrow scopes %v, want %v", group, granted, covered, tools)
	}
}

func TestOrganizeScopes(t *testing.T) {
	full := grantAccess(owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true})

	// mail.read with one narrower scope offers the reads and that scope's
	// tools, less those the settings leave out, whichever others are on.
	t.Run("Catalog", func(t *testing.T) {
		f := draftFixture(t)
		smtp, exportDir := newSMTPPeer(t, "", "").config, newExportDir(t)
		type endpoint struct {
			server *httptest.Server
			absent []string
		}
		var endpoints []endpoint
		for _, expose := range []bool{true, false} {
			adapter := listingAdapter(t, f, expose, aliasSender)
			for _, dir := range []string{exportDir, ""} {
				for _, writes := range []bridge.WritesConfig{{Enabled: new(true)}, {}, {Enabled: new(false)}} {
					// No narrower organize scope needs SMTP, so nothing is absent without it.
					for _, forward := range []*bridge.ForwardConfig{&smtp, nil} {
						settings := owneroauth.Settings{RemoteForward: forward != nil}
						settings.SetWrites(writes)
						var absent []string
						if !expose {
							absent = append(absent, "list_sender_addresses")
						}
						if dir == "" {
							absent = append(absent, "save_attachment")
						}
						if !settings.ExplicitWrites {
							absent = append(absent, "archive_mail", "trash_mail")
						}
						if !settings.RemoteWrites {
							absent = scopedWriters
						}
						export := settings.SetExport(bridge.AttachmentsConfig{ExportDir: dir})
						endpoints = append(endpoints, endpoint{httpEndpoint(t, adapter, settings, forward, export, nil, nil, grantAccess(settings), 10*time.Second), absent})
					}
				}
			}
		}

		for scope, tools := range narrowTools {
			t.Run(scope, func(t *testing.T) {
				for _, e := range endpoints {
					want := slices.Concat(readTools, slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return slices.Contains(e.absent, name) }))
					session := seenClient(t, e.server, "mail.read,"+scope, "2026-07-28")
					requireCatalog(t, session, want...)
					for _, name := range slices.Concat(readTools, scopedWriters) {
						// An offered tool's handler refuses this argument.
						code := errAccessDenied
						if slices.Contains(want, name) {
							code = errInvalidArgument
						}
						requireToolError(t, callTool(t, session, name, map[string]any{"unknown": true}), code)
					}
					requireStatus(t, session, false, slices.Contains(want, editDraftTool), false, "")
				}

				// Alone, the scope brings no reads, nor the cleanup that needs them.
				alone := slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return name == applyCleanupTool })
				session := seenClient(t, endpoints[0].server, scope, "2026-07-28")
				requireCatalog(t, session, alone...)
				requireToolError(t, callTool(t, session, "list_folders", map[string]any{}), errAccessDenied)
				requireRefused(t, session, applyCleanupTool)
			})
		}

		// A valid call to each tool passes the write dispatch, which admits only a
		// write scope the bearer holds, with writes explicit or omitted and with
		// SMTP or without. Only Archive and Trash need explicit writes.
		t.Run("Dispatch", func(t *testing.T) {
			dispatch := func(label string, writes bridge.WritesConfig, forward *bridge.ForwardConfig) {
				settings := owneroauth.Settings{RemoteForward: forward != nil}
				settings.SetWrites(writes)
				for scope, tools := range narrowTools {
					for _, name := range tools {
						if !settings.ExplicitWrites && (name == "archive_mail" || name == "trash_mail") {
							continue
						}
						t.Run(label+"/"+scope+"/"+name, func(t *testing.T) {
							t.Parallel()
							writeCalls[name](t, func(t *testing.T, adapter *bridge.Adapter, exportDir string) *mcp.ClientSession {
								t.Helper()
								server := httpEndpoint(t, adapter, settings, forward, exportDir, nil, nil, grantAccess(settings), 10*time.Second)
								return seenClient(t, server, "mail.read,"+scope, "2026-07-28")
							})
						})
					}
				}
			}
			dispatch("Explicit", bridge.WritesConfig{Enabled: new(true)}, nil)
			dispatch("Explicit with SMTP", bridge.WritesConfig{Enabled: new(true)}, &smtp)
			dispatch("Omitted", bridge.WritesConfig{}, nil)
			dispatch("Omitted with SMTP", bridge.WritesConfig{}, &smtp)
		})
	})

	// A reader that can edit drafts but not create them is told so, with no
	// upload route or limit, though the listener has every route.
	t.Run("Staged", func(t *testing.T) {
		server, _ := fullDraftEndpoint(t, draftFixture(t), nil, full)
		session := seenClient(t, server, "mail.read,mail.organize.replace_drafts", "2026-07-28")
		requireStatus(t, session, false, true, false, "")
	})

	t.Run("Limits", func(t *testing.T) {
		// Every other writer is refused and audited before Bridge or SMTP.
		t.Run("Writers", func(t *testing.T) {
			f := draftFixture(t)
			var audit auditLog
			server, p := fullDraftEndpoint(t, f, audit.Auditor(), full)
			for scope, tools := range narrowTools {
				session := seenClient(t, server, "mail.read,"+scope, "2026-07-28")
				withheld := slices.DeleteFunc(slices.Clone(scopedWriters), func(name string) bool { return slices.Contains(tools, name) })
				requireWithheld(t, f, p, &audit, session, withheld, nil)
			}
		})

		// The grant ends once an allowed writer's UID lookup reached Bridge,
		// so only the guard on its STORE or MOVE remains.
		for _, tc := range []struct{ scope, tool, destination, write, sent string }{
			{"mail.organize.labels", markReadTool, "", "UID STORE", `UID STORE 101 +FLAGS.SILENT (\Seen)`},
			{"mail.organize.move", moveMailTool, "Folders/Existing", "UID MOVE", `UID MOVE 101 "Folders/Existing"`},
			{"mail.organize.trash", trashMailTool, "", "UID MOVE", `UID MOVE 101 "Corbeille"`},
		} {
			t.Run("Revoked/"+tc.tool, func(t *testing.T) {
				var armed, looked atomic.Bool
				seeds := triageSeeds()
				seeds.BeforeUIDSearch = func() { looked.Store(armed.Load()) }
				remote, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: seeds})
				var audit auditLog
				server := seenEndpoint(t, adapter, true, audit.Auditor(), func(token string) (owneroauth.BearerAccess, bool) {
					if looked.Load() {
						return owneroauth.BearerAccess{}, false
					}
					return full(token)
				})
				session := seenClient(t, server, "mail.read,"+tc.scope, "2026-07-28")
				requireOutcomes(t, callTool(t, session, tc.tool, triageArgs([]uint32{101}, tc.destination)), []uint32{101}, "applied")
				requireWrites(t, remote, tc.write, tc.sent)

				before := remote.Snapshot()
				audit.Reset()
				armed.Store(true)
				requireToolError(t, callTool(t, session, tc.tool, triageArgs([]uint32{103}, tc.destination)), errAccessDenied)
				if !looked.Load() {
					t.Fatal("the revoked call never reached its UID lookup")
				}
				requireWrites(t, remote, tc.write, tc.sent)
				requireState(t, remote, before)
				if want := `{"event":"tool_call","tool":"` + tc.tool + `","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
					t.Fatalf("audit = %q, want %q", audit.String(), want)
				}
			})
		}
	})

	// Every Organize scope together, with mail.draft, reaches no destructive
	// tool, and move_mail is no way around that.
	t.Run("NotDestructive", func(t *testing.T) {
		organize := []string{"mail.organize.labels", "mail.organize.move", "mail.organize.folders", "mail.organize.attachments", "mail.organize.forward_drafts"}
		token := "mail.read,mail.draft," + strings.Join(organize, ",")
		destructive := []string{"trash_mail", "mark_spam", "delete_mailbox", "edit_draft", "discard_draft"}

		f := draftFixture(t)
		server, _ := fullDraftEndpoint(t, f, nil, full)
		session := seenClient(t, server, token, "2026-07-28")
		requireCatalog(t, session, slices.Concat(readTools, slices.DeleteFunc(slices.Clone(organizeGroup), func(name string) bool {
			return slices.Contains(destructive, name)
		}))...)
		connections := bridgeConnections(f)
		requireRefused(t, session, destructive...)
		f.requireNoBridge(t, "a destructive tool")
		if bridgeConnections(f) != connections {
			t.Fatal("a destructive tool connected to Bridge")
		}

		remote, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: spamSeeds()})
		before := remote.Snapshot()
		session = seenClient(t, seenEndpoint(t, adapter, true, nil, full), token, "2026-07-28")
		for _, destination := range []string{"Corbeille", "Indésirables"} {
			requireOutcomes(t, callTool(t, session, moveMailTool, triageArgs([]uint32{101}, destination)), []uint32{101}, "refused:unsupported")
		}
		requireWrites(t, remote, "UID MOVE")
		requireState(t, remote, before)
	})

	// The table grants exactly these tools, which cover mail.organize.
	t.Run("Complete", func(t *testing.T) {
		want := maps.Clone(narrowTools)
		want[owneroauth.ScopeDraft] = []string{"create_draft", "list_sender_addresses"}
		requireNarrowed(t, owneroauth.ScopeOrganize, want, organizeGroup)
	})
}
