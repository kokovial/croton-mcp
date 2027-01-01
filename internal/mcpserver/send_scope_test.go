//go:build linux || darwin

package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/forwardpolicy"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// narrowSendTools is what each scope narrower than mail.send grants, written
// out rather than read from owneroauth.NarrowScopes.
var narrowSendTools = map[string][]string{
	"mail.send.messages": {
		"send_mail", "send_mail_with_attachments", "reply_mail", "reply_mail_with_attachments",
		"reply_all_mail", "send_forward", "forward_with_attachments", "send_draft",
	},
	"mail.send.unsubscribe": {"unsubscribe"},
}

func TestSendScopes(t *testing.T) {
	settings := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true}
	full := grantAccess(settings)

	// mail.read with one scope offers the reads and that scope's tools. Every
	// other writer is refused and audited before Bridge or SMTP.
	t.Run("Catalog", func(t *testing.T) {
		f := draftFixture(t)
		var audit auditLog
		server, p := fullDraftEndpoint(t, f, audit.Auditor(), full)
		noSMTP, noWrites := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true}, owneroauth.Settings{}
		withoutSMTP := httpEndpoint(t, f.store.adapter, noSMTP, nil, "", nil, nil, grantAccess(noSMTP), 10*time.Second)
		withoutWrites := httpEndpoint(t, f.store.adapter, noWrites, &p.config, "", nil, nil, grantAccess(noWrites), 10*time.Second)

		for scope, tools := range narrowSendTools {
			t.Run(scope, func(t *testing.T) {
				session := seenClient(t, server, "mail.read,"+scope, "2026-07-28")
				sends, quota, reads := slices.Contains(tools, sendDraftTool), "", append(slices.Clone(readTools), previewUnsubscribeTool)
				if sends {
					quota, reads = "checked", append(slices.Clone(readTools), previewForwardTool, previewReplyAllTool)
				}
				requireCatalog(t, session, slices.Concat(reads, tools)...)
				requireWithheld(t, f, p, &audit, session, scopedWriters, tools)
				requireStatus(t, session, false, false, sends, quota)

				// Alone, the scope brings no reads.
				session = seenClient(t, server, scope, "2026-07-28")
				requireCatalog(t, session, tools...)
				requireToolError(t, callTool(t, session, "list_folders", map[string]any{}), errAccessDenied)

				// Without SMTP, or with writes off, the grant keeps only its reads.
				for _, server := range []*httptest.Server{withoutSMTP, withoutWrites} {
					session := seenClient(t, server, "mail.read,"+scope, "2026-07-28")
					requireCatalog(t, session, readTools...)
					requireRefused(t, session, scopedWriters...)
					requireStatus(t, session, false, false, false, "")
				}
			})
		}
	})

	// A valid call to each tool passes the write dispatch, and a send keeps
	// every limit it has under mail.send.
	t.Run("Dispatch", func(t *testing.T) {
		for scope, tools := range narrowSendTools {
			for _, name := range tools {
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					writeCalls[name](t, func(t *testing.T, adapter *bridge.Adapter, exportDir string) *mcp.ClientSession {
						t.Helper()
						smtp := newSMTPPeer(t, "", "").config
						server := httpEndpoint(t, adapter, settings, &smtp, exportDir, nil, nil, full, 10*time.Second)
						return seenClient(t, server, "mail.read,"+scope, "2026-07-28")
					})
				})
			}
		}

		args := sendArgs(forwardTo, "Status", "Hello")
		t.Run("Quota", func(t *testing.T) {
			f := plainForwardFixture(t)
			p := newSMTPPeer(t, "", "")
			requireForwardSetup(t, forwardpolicy.SetLimit(p.config, forwardLogin, 2))
			server := forwardEndpoint(t, f, p.config, nil, full)
			whole, messages := seenClient(t, server, "mail.send", "2026-07-28"), seenClient(t, server, "mail.send.messages", "2026-07-28")
			for _, session := range []*mcp.ClientSession{whole, messages} {
				requireRemoteOutcome(t, callTool(t, session, sendMailTool, args), "accepted")
			}
			for _, session := range []*mcp.ClientSession{whole, messages} {
				requireToolError(t, callTool(t, session, sendMailTool, args), "quota_reached")
			}
			if p.connections.Load() != 2 || p.data.Load() != 2 {
				t.Fatal("a send past the shared quota opened SMTP")
			}
		})

		t.Run("Unknown", func(t *testing.T) {
			f := plainForwardFixture(t)
			p := newSMTPPeer(t, "", "lost final reply")
			requireForwardSetup(t, forwardpolicy.SetLimit(p.config, forwardLogin, 2))
			session := seenClient(t, forwardEndpoint(t, f, p.config, nil, full), "mail.send.messages", "2026-07-28")
			requireRemoteOutcome(t, callTool(t, session, sendMailTool, args), "unknown")
			if p.connections.Load() != 1 || p.data.Load() != 1 || len(p.deliveries) != 1 {
				t.Fatal("expected one submission attempt and no resend")
			}
			// The uncertain send keeps its slot, and a resend had one to spend.
			if forwardpolicy.ReserveQuota(t.Context(), p.config, forwardLogin) != nil ||
				forwardpolicy.ReserveQuota(t.Context(), p.config, forwardLogin) != forwardpolicy.ErrLimit {
				t.Fatal("expected the uncertain send to spend one of two slots")
			}
		})

		// The grant ends once the message's text reached Bridge, so only its
		// last dot remains. An earlier check holds the text back, so the wait
		// ends without it and the grant stands.
		t.Run("Revoked", func(t *testing.T) {
			f := plainForwardFixture(t)
			p := newSMTPPeer(t, "", "")
			access := func(token string) (owneroauth.BearerAccess, bool) {
				if p.data.Load() != 0 {
					select {
					case <-p.text:
						return owneroauth.BearerAccess{}, false
					case <-time.After(3 * time.Second):
					}
				}
				return full(token)
			}
			session := seenClient(t, forwardEndpoint(t, f, p.config, nil, access), "mail.send.messages", "2026-07-28")
			requireToolError(t, callTool(t, session, sendMailTool, args), errAccessDenied)
			// A dot sent before the refusal counts once the peer has read it.
			p.serving.Wait()
			if p.data.Load() != 1 || len(p.deliveries) != 0 {
				t.Fatal("a revoked bearer completed the message, or never reached DATA")
			}
		})
	})

	// Each tool of mail.send is in exactly one of the two scopes.
	t.Run("Complete", func(t *testing.T) {
		requireNarrowed(t, owneroauth.ScopeSend, narrowSendTools, sendTools)
	})
}

// sortAndSendScope is reads, drafts, sends and every non-destructive organize
// scope.
const sortAndSendScope = "mail.read mail.draft mail.organize.labels mail.organize.move mail.organize.folders " +
	"mail.organize.attachments mail.organize.forward_drafts mail.send.messages"

func TestSortAndSendGrant(t *testing.T) {
	testSortAndSend(t, sortAndSendScope)
}

// A client that can ask only for the broad scopes gets the same grant.
func TestBroadRequestReduced(t *testing.T) {
	testSortAndSend(t, "mail.read mail.organize mail.send")
}

// testSortAndSend pairs a client that asks for requested, its owner submitting
// the sign-in page's choice as it is. The grant must be sortAndSendScope and
// offer all of those tools and no destructive one, also once the authority has
// refreshed it and restarted.
func testSortAndSend(t *testing.T, requested string) {
	const origin = "https://127.0.0.1:8787"
	granted := []string{
		"create_draft", "list_sender_addresses",
		"send_mail", "send_mail_with_attachments", "reply_mail", "reply_mail_with_attachments",
		"reply_all_mail", "send_forward", "forward_with_attachments", "send_draft",
		"mark_read", "mark_unread", "star_mail", "unstar_mail", "apply_label", "remove_label", "apply_cleanup",
		"move_mail", "archive_mail", "restore_from_trash", "unmark_spam",
		"create_mailbox", "rename_mailbox", "save_attachment", "create_forward_draft",
	}
	destructive := []string{"trash_mail", "mark_spam", "delete_mailbox", "edit_draft", "discard_draft"}

	f := draftFixture(t)
	// The list's address is only in this header, so a call that never reads
	// Bridge has no web request to make.
	f.setHeader(listHeader("List-Unsubscribe: <https://unsubscribe.list.test/one-click>\r\n", oneClickPost))
	adapter, p, exportDir := listingAdapter(t, f, true, aliasSender), newSMTPPeer(t, "", ""), newExportDir(t)
	settings := owneroauth.Defaults()
	settings.SetWrites(bridge.WritesConfig{Enabled: new(true)})
	settings.RemoteForward = true
	dir := ownerStateDir(t)
	open := func() *owneroauth.Authority {
		t.Helper()
		a, err := owneroauth.Open(dir, origin, settings)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = a.Close() })
		return a
	}

	requireGrant := func(label string, a *owneroauth.Authority, token string) {
		t.Helper()
		if access, ok := a.Access(token); !ok || strings.Join(access.Scopes, " ") != sortAndSendScope {
			t.Fatalf("%s: bearer has %v, want %q", label, access.Scopes, sortAndSendScope)
		}
		session := seenClient(t, authorityEndpoint(t, a, origin, settings, adapter, p.config, exportDir), token, "2026-07-28")
		requireCatalog(t, session, slices.Concat(readTools, []string{previewForwardTool, previewReplyAllTool}, granted)...)
		connections := bridgeConnections(f)
		requireRefused(t, session, destructive...)
		requireToolError(t, callTool(t, session, unsubscribeTool, map[string]any{"messageId": f.id}), errAccessDenied)
		f.requireNoBridge(t, label+": a refused tool")
		if bridgeConnections(f) != connections || p.connections.Load() != 0 {
			t.Fatalf("%s: a refused tool connected to Bridge or SMTP", label)
		}

		t.Run(label, func(t *testing.T) {
			requireWriteCalls(t, a, origin, settings, token, granted)
		})
	}

	a := open()
	client, token, refresh := pairOwner(t, a, dir, origin, requested, true)
	requireGrant("Paired", a, token)

	w := postToken(a, origin, url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}, "resource": {origin + "/mcp"}})
	var pair struct {
		Access string `json:"access_token"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pair) != nil || pair.Access == "" || pair.Access == token {
		t.Fatalf("refresh returned HTTP %d", w.Code)
	}
	requireGrant("Refreshed", a, pair.Access)

	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	requireGrant("Restarted", open(), pair.Access)
}
