//go:build linux || darwin

package mcpserver

import (
	"bytes"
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

// organizeGroup is every tool mail.organize grants.
var organizeGroup = slices.Concat(organizeTools, []string{saveAttachmentTool, listSenderAddressesTool, applyCleanupTool})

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
					settings := owneroauth.Settings{RemoteForward: true}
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
						absent = writers
					}
					export := settings.SetExport(bridge.AttachmentsConfig{ExportDir: dir})
					endpoints = append(endpoints, endpoint{httpEndpoint(t, adapter, settings, &smtp, export, nil, nil, grantAccess(settings), 10*time.Second), absent})
				}
			}
		}

		for scope, tools := range narrowTools {
			t.Run(scope, func(t *testing.T) {
				for _, e := range endpoints {
					want := slices.Concat(readTools, slices.DeleteFunc(slices.Clone(tools), func(name string) bool { return slices.Contains(e.absent, name) }))
					session := seenClient(t, e.server, "mail.read,"+scope, "2026-07-28")
					requireCatalog(t, session, want...)
					for _, name := range slices.Concat(readTools, writers) {
						// An offered tool's handler refuses this argument.
						code := errAccessDenied
						if slices.Contains(want, name) {
							code = errInvalidArgument
						}
						requireToolError(t, callTool(t, session, name, map[string]any{"unknown": true}), code)
					}
					requireStatus(t, session, false, false, "")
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
		// scope the bearer holds.
		t.Run("Dispatch", func(t *testing.T) {
			stateful := func(t *testing.T, seeds *testkit.StatefulOptions, scope string) (*bridge.Adapter, *mcp.ClientSession) {
				t.Helper()
				_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: seeds})
				return adapter, seenClient(t, seenEndpoint(t, adapter, true, nil, full), "mail.read,"+scope, "2026-07-28")
			}
			// Only Archive and Trash need explicit writes.
			var omitted owneroauth.Settings
			omitted.SetWrites(bridge.WritesConfig{})
			drafts := func(t *testing.T, mail Mail, exportDir, scope string) *mcp.ClientSession {
				t.Helper()
				return seenClient(t, httpEndpoint(t, mail, omitted, nil, exportDir, nil, nil, grantAccess(omitted), 10*time.Second), "mail.read,"+scope, "2026-07-28")
			}
			one := []uint32{101}
			junk := testkit.MailboxSeed{Name: junkWire, UIDValidity: 7200, Attributes: []string{`\Junk`}, Messages: spamMessages()}

			t.Run("mail.organize.labels", func(t *testing.T) {
				adapter, session := stateful(t, unlabelSeeds(), "mail.organize.labels")
				unlabeled, labeled := labelIDs(t, adapter, "INBOX")[103], labelIDs(t, adapter, "Labels/Clash")[102]
				for _, name := range []string{"mark_unread", "mark_read", "unstar_mail", "star_mail", "unstar_mail"} {
					requireOutcomes(t, callTool(t, session, name, triageArgs(one, "")), one, "applied")
				}
				plan := previewPlan(t, session, one, starMailTool)
				requireOutcomes(t, callTool(t, session, "apply_cleanup", applyArgs(plan, one, starMailTool)), one, "applied")
				requireLabelOutcome(t, callTool(t, session, "apply_label", labelArgs(unlabeled, "Labels/Work")), "applied")
				requireLabelOutcome(t, callTool(t, session, "remove_label", unlabelArgs(labeled)), "applied")
			})
			t.Run("mail.organize.move", func(t *testing.T) {
				seeds := restoreSeeds()
				seeds.Mailboxes = append(seeds.Mailboxes, junk)
				_, session := stateful(t, seeds, "mail.organize.move")
				requireOutcomes(t, callTool(t, session, "move_mail", triageArgs(one, "Folders/Existing")), one, "applied")
				requireOutcomes(t, callTool(t, session, "archive_mail", triageArgs([]uint32{102}, "")), []uint32{102}, "applied")
				requireOutcomes(t, callTool(t, session, "restore_from_trash", restoreArgs([]uint32{301}, "INBOX")), []uint32{301}, "applied")
				requireOutcomes(t, callTool(t, session, "unmark_spam", junkArgs(401)), []uint32{401}, "applied")
			})
			t.Run("mail.organize.trash", func(t *testing.T) {
				_, session := stateful(t, spamSeeds(), "mail.organize.trash")
				requireOutcomes(t, callTool(t, session, "trash_mail", triageArgs(one, "")), one, "applied")
				requireOutcomes(t, callTool(t, session, "mark_spam", triageArgs([]uint32{102}, "")), []uint32{102}, "applied")
			})
			t.Run("mail.organize.folders", func(t *testing.T) {
				_, session := stateful(t, mailboxSeeds(), "mail.organize.folders")
				requireMailboxOutcome(t, callTool(t, session, "create_mailbox", map[string]any{"name": "Folders/New"}), "applied")
				requireMailboxOutcome(t, callTool(t, session, "rename_mailbox", map[string]any{"name": "Folders/New", "newName": "Folders/Newer"}), "applied")
			})
			t.Run("mail.organize.delete_folders", func(t *testing.T) {
				_, session := stateful(t, mailboxSeeds(), "mail.organize.delete_folders")
				requireMailboxOutcome(t, callTool(t, session, "delete_mailbox", map[string]any{"name": "Folders/Work"}), "applied")
			})
			t.Run("mail.organize.attachments", func(t *testing.T) {
				f, dir, payload := draftFixture(t), newExportDir(t), exportPayload(600)
				body := wrappedBase64(payload)
				f.setAttachment(leafStructure("base64", "attachment", len(body)), body)
				session := drafts(t, f.store.adapter, dir, "mail.organize.attachments")
				name := requireSaved(t, callTool(t, session, "save_attachment", saveArgs(listPart(t, session, f.id))), dir, len(payload))
				if files := takeExports(t, dir); len(files) != 1 || !bytes.Equal(files[name], payload) {
					t.Fatal("the save did not publish the attachment")
				}
			})
			t.Run("mail.organize.forward_drafts", func(t *testing.T) {
				f := draftFixture(t)
				session := drafts(t, f.store.adapter, "", "mail.organize.forward_drafts")
				requireForwardOutcome(t, callTool(t, session, "create_forward_draft", map[string]any{"messageId": f.id}), "accepted", 0, 0)
				f.requirePartsAppend(t, plainSourceRead)
				session = drafts(t, listingAdapter(t, f, true, aliasSender), "", "mail.organize.forward_drafts")
				requireSenders(t, f, session, forwardLogin, draftAlias)
			})
			t.Run("mail.organize.replace_drafts", func(t *testing.T) {
				f, id := editDraftFixture(t, true)
				session := drafts(t, f.store.adapter, "", "mail.organize.replace_drafts")
				requireEdit(t, callTool(t, session, "edit_draft", editDraftArgs(id, draftSubject, draftText)), "accepted", bridge.OutcomeApplied, "")
				requireDiscard(t, callTool(t, session, "discard_draft", discardArgs(id)), bridge.OutcomeApplied)
			})
		})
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
		var covered []string
		for _, narrow := range owneroauth.NarrowScopes {
			if !slices.Equal(slices.Sorted(slices.Values(narrow.Tools)), slices.Sorted(slices.Values(want[narrow.Scope]))) {
				t.Fatalf("%s grants %v, want %v", narrow.Scope, narrow.Tools, want[narrow.Scope])
			}
			covered = append(covered, narrow.Tools...)
		}
		slices.Sort(covered)
		covered = slices.Compact(covered)

		var group []string
		for name, granted := range mailGroups {
			if granted == bridge.WriteGroupOrganize {
				group = append(group, name)
			}
		}
		slices.Sort(group)
		if len(organizeGroup) != 22 || !slices.Equal(group, slices.Sorted(slices.Values(organizeGroup))) || !slices.Equal(group, covered) {
			t.Fatalf("mail.organize grants %v and the narrow scopes %v, want %v", group, covered, organizeGroup)
		}
	})
}
