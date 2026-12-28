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

// organizeGroup is every tool mail.organize grants.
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

func TestOrganizeScopes(t *testing.T) {
	full := grantAccess(owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true})
	writers := append(slices.Clone(mailWriteTools), listSenderAddressesTool)

	// mail.read with one narrower scope offers the reads and that scope's
	// tools, less those the settings leave out.
	t.Run("Catalog", func(t *testing.T) {
		f := draftFixture(t)
		everything, _ := fullDraftEndpoint(t, f, nil, full)
		var omitted, off owneroauth.Settings
		omitted.SetWrites(bridge.WritesConfig{})
		off.SetWrites(bridge.WritesConfig{Enabled: new(false)})
		unset := httpEndpoint(t, f.store.adapter, omitted, nil, "", nil, nil, grantAccess(omitted), 10*time.Second)
		disabled := httpEndpoint(t, f.store.adapter, off, nil, "", nil, nil, grantAccess(off), 10*time.Second)
		optional := []string{"archive_mail", "trash_mail", "save_attachment", "list_sender_addresses"}

		for scope, tools := range narrowTools {
			t.Run(scope, func(t *testing.T) {
				required := slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return slices.Contains(optional, name) })
				for _, tc := range []struct {
					server *httptest.Server
					want   []string
				}{{everything, tools}, {unset, required}, {disabled, nil}} {
					session := seenClient(t, tc.server, "mail.read,"+scope, "2026-07-28")
					requireCatalog(t, session, slices.Concat(readTools, tc.want)...)
					for _, name := range slices.Concat(readTools, writers) {
						// An offered tool's handler refuses this argument.
						code := errAccessDenied
						if slices.Contains(readTools, name) || slices.Contains(tc.want, name) {
							code = errInvalidArgument
						}
						requireToolError(t, callTool(t, session, name, map[string]any{"unknown": true}), code)
					}
					requireStatus(t, session, false, false, "")
				}

				// Alone, the scope brings no reads, nor the cleanup that needs them.
				alone := slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return name == applyCleanupTool })
				session := seenClient(t, everything, scope, "2026-07-28")
				requireCatalog(t, session, alone...)
				requireToolError(t, callTool(t, session, "list_folders", map[string]any{}), errAccessDenied)
				requireRefused(t, session, applyCleanupTool)
			})
		}
	})

	// The labels scope, with mail.read, gets a plan and applies it.
	t.Run("Cleanup", func(t *testing.T) {
		remote, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: starSeeds()})
		session := seenClient(t, seenEndpoint(t, adapter, true, nil, full), "mail.read,mail.organize.labels", "2026-07-28")
		uids := []uint32{101}
		plan := previewPlan(t, session, uids, starMailTool)
		requireOutcomes(t, callTool(t, session, applyCleanupTool, applyArgs(plan, uids, starMailTool)), uids, "applied")
		requireStores(t, remote, `UID STORE 101 +FLAGS.SILENT (\Flagged)`)
	})

	t.Run("Limits", func(t *testing.T) {
		// Every other writer is refused and audited before Bridge or SMTP.
		t.Run("Writers", func(t *testing.T) {
			f := draftFixture(t)
			var audit auditLog
			server, p := fullDraftEndpoint(t, f, audit.Auditor(), full)
			for scope, tools := range narrowTools {
				session := seenClient(t, server, "mail.read,"+scope, "2026-07-28")
				connections := bridgeConnections(f)
				for _, name := range writers {
					if slices.Contains(tools, name) {
						continue
					}
					audit.Reset()
					requireRefused(t, session, name)
					if want := `{"event":"tool_call","tool":"` + name + `","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
						t.Fatalf("%s: audit = %q, want %q", scope, audit.String(), want)
					}
				}
				f.requireNoBridge(t, "a refused writer")
				if bridgeConnections(f) != connections || p.connections.Load() != 0 {
					t.Fatal("a refused writer connected to Bridge or SMTP")
				}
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
		if len(owneroauth.NarrowScopes) != len(want) {
			t.Fatalf("%d narrow scopes, want %d", len(owneroauth.NarrowScopes), len(want))
		}
		scopes := make(map[string]int)
		for _, narrow := range owneroauth.NarrowScopes {
			if !slices.Equal(slices.Sorted(slices.Values(narrow.Tools)), slices.Sorted(slices.Values(want[narrow.Scope]))) {
				t.Fatalf("%s grants %v, want %v", narrow.Scope, narrow.Tools, want[narrow.Scope])
			}
			for _, name := range narrow.Tools {
				scopes[name]++
			}
		}

		var group []string
		for name, granted := range mailGroups {
			if granted == bridge.WriteGroupOrganize {
				group = append(group, name)
			}
		}
		slices.Sort(group)
		if len(organizeGroup) != 22 || !slices.Equal(group, slices.Sorted(slices.Values(organizeGroup))) || !slices.Equal(group, slices.Sorted(maps.Keys(scopes))) {
			t.Fatalf("mail.organize grants %v and the narrow scopes %v, want %v", group, slices.Sorted(maps.Keys(scopes)), organizeGroup)
		}
		for name, count := range scopes {
			if (count == 2) != (name == listSenderAddressesTool) || count > 2 {
				t.Fatalf("%s is in %d narrow scopes", name, count)
			}
		}
	})
}
