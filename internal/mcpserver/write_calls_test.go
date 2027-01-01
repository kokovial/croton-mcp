//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"testing"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// connectMail connects a client whose grant includes mail.read to an HTTP
// server on adapter with exportDir as the owner's. Only the send tools need the
// server to have SMTP configured.
type connectMail func(t *testing.T, adapter *bridge.Adapter, exportDir string) *mcp.ClientSession

// writeCalls makes one successful call to each writer, and to
// list_sender_addresses, on its own synthetic Bridge. A writer succeeds only
// once the server's write dispatch has admitted it.
var writeCalls = map[string]func(*testing.T, connectMail){
	"mark_read":          uidCall("mark_read", triageSeeds, 101, triageArgs([]uint32{101}, "")),
	"mark_unread":        uidCall("mark_unread", triageSeeds, 102, triageArgs([]uint32{102}, "")),
	"star_mail":          uidCall("star_mail", starSeeds, 101, triageArgs([]uint32{101}, "")),
	"unstar_mail":        uidCall("unstar_mail", starSeeds, 102, triageArgs([]uint32{102}, "")),
	"move_mail":          uidCall("move_mail", triageSeeds, 101, triageArgs([]uint32{101}, "Folders/Existing")),
	"archive_mail":       uidCall("archive_mail", triageSeeds, 101, triageArgs([]uint32{101}, "")),
	"trash_mail":         uidCall("trash_mail", triageSeeds, 101, triageArgs([]uint32{101}, "")),
	"restore_from_trash": uidCall("restore_from_trash", restoreSeeds, 301, restoreArgs([]uint32{301}, "INBOX")),
	"mark_spam":          uidCall("mark_spam", spamSeeds, 101, triageArgs([]uint32{101}, "")),
	"unmark_spam":        uidCall("unmark_spam", spamSeeds, 401, junkArgs(401)),
	"create_mailbox":     mailboxCall("create_mailbox", map[string]any{"name": "Folders/New"}),
	"rename_mailbox":     mailboxCall("rename_mailbox", map[string]any{"name": "Folders/Work", "newName": "Folders/New"}),
	"delete_mailbox":     mailboxCall("delete_mailbox", map[string]any{"name": "Folders/Work"}),
	"apply_label": func(t *testing.T, connect connectMail) {
		_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: unlabelSeeds()})
		id := labelIDs(t, adapter, "INBOX")[103]
		requireLabelOutcome(t, callTool(t, connect(t, adapter, ""), "apply_label", labelArgs(id, "Labels/Work")), "applied")
	},
	"remove_label": func(t *testing.T, connect connectMail) {
		_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: unlabelSeeds()})
		id := labelIDs(t, adapter, "Labels/Clash")[102]
		requireLabelOutcome(t, callTool(t, connect(t, adapter, ""), "remove_label", unlabelArgs(id)), "applied")
	},
	"apply_cleanup": func(t *testing.T, connect connectMail) {
		remote, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: starSeeds()})
		session, uids := connect(t, adapter, ""), []uint32{101}
		plan := previewPlan(t, session, uids, starMailTool)
		requireOutcomes(t, callTool(t, session, "apply_cleanup", applyArgs(plan, uids, starMailTool)), uids, "applied")
		requireStores(t, remote, `UID STORE 101 +FLAGS.SILENT (\Flagged)`)
	},
	"save_attachment": func(t *testing.T, connect connectMail) {
		f, dir, payload := draftFixture(t), newExportDir(t), exportPayload(600)
		body := wrappedBase64(payload)
		f.setAttachment(leafStructure("base64", "attachment", len(body)), body)
		session := connect(t, f.store.adapter, dir)
		name := requireSaved(t, callTool(t, session, "save_attachment", saveArgs(listPart(t, session, f.id))), dir, len(payload))
		if files := takeExports(t, dir); len(files) != 1 || !bytes.Equal(files[name], payload) {
			t.Fatal("the save did not publish the attachment")
		}
	},
	"create_draft": func(t *testing.T, connect connectMail) {
		f := draftFixture(t)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "create_draft", draftArgs("Status", "Hello")), "accepted")
		f.requireOneAppend(t)
	},
	"create_forward_draft": func(t *testing.T, connect connectMail) {
		f := draftFixture(t)
		requireForwardOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "create_forward_draft", map[string]any{"messageId": f.id}), "accepted", 0, 0)
		f.requirePartsAppend(t, plainSourceRead)
	},
	"edit_draft": func(t *testing.T, connect connectMail) {
		f, id := editDraftFixture(t, true)
		requireEdit(t, callTool(t, connect(t, f.store.adapter, ""), "edit_draft", editDraftArgs(id, draftSubject, draftText)), "accepted", bridge.OutcomeApplied, "")
	},
	"discard_draft": func(t *testing.T, connect connectMail) {
		f, id := editDraftFixture(t, true)
		requireDiscard(t, callTool(t, connect(t, f.store.adapter, ""), "discard_draft", discardArgs(id)), bridge.OutcomeApplied)
	},
	"list_sender_addresses": func(t *testing.T, connect connectMail) {
		f := draftFixture(t)
		requireSenders(t, f, connect(t, listingAdapter(t, f, true, aliasSender), ""), forwardLogin, draftAlias)
	},
	"send_forward": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "send_forward", f.arguments(false)), "accepted")
	},
	"send_mail": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "send_mail", sendArgs(forwardTo, "Status", "Hello")), "accepted")
	},
	"send_mail_with_attachments": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		f.setParts(exportPayload(57))
		args := attachArgs(f.partIDs(t)...)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "send_mail_with_attachments", args), "accepted")
	},
	"reply_mail": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "reply_mail", replyArgs(f.id, forwardTo, "Thanks")), "accepted")
	},
	"reply_mail_with_attachments": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		f.setParts(exportPayload(57))
		args := replyAttachArgs(f.id, f.partIDs(t)...)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "reply_mail_with_attachments", args), "accepted")
	},
	"forward_with_attachments": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		f.setForward(exportPayload(57))
		args := forwardAttachArgs(f.id, f.partIDs(t)...)
		requireForwardOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "forward_with_attachments", args), "accepted", 0, 0)
	},
	"reply_all_mail": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		f.setHeader(replyAllSimple)
		args := replyAllArgs(f.id, "source@sender.test", []string{}, "Thanks")
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "reply_all_mail", args), "accepted")
	},
	"send_draft": func(t *testing.T, connect connectMail) {
		f, id := draftSendFixture(t, bridge.BoundsPatch{})
		args := sendDraftArgs(id, forwardTo, draftSubject, draftText)
		requireRemoteOutcome(t, callTool(t, connect(t, f.store.adapter, ""), "send_draft", args), "accepted")
	},
	"unsubscribe": func(t *testing.T, connect connectMail) {
		f := plainForwardFixture(t)
		f.setHeader(listHeader("List-Unsubscribe: <mailto:leave@list.test>\r\n"))
		result := callTool(t, connect(t, f.store.adapter, ""), "unsubscribe", map[string]any{"messageId": f.id})
		if text := resultText(t, result); text != `{"method":"mailto","outcome":"accepted"}` {
			t.Fatalf("result = %s, want an accepted mailto", text)
		}
	},
}

func uidCall(name string, seeds func() *testkit.StatefulOptions, uid uint32, args map[string]any) func(*testing.T, connectMail) {
	return func(t *testing.T, connect connectMail) {
		_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: seeds()})
		requireOutcomes(t, callTool(t, connect(t, adapter, ""), name, args), []uint32{uid}, "applied")
	}
}

func mailboxCall(name string, args map[string]any) func(*testing.T, connectMail) {
	return func(t *testing.T, connect connectMail) {
		_, adapter := startIntegrationAdapter(t, testkit.Options{Stateful: mailboxSeeds()})
		requireMailboxOutcome(t, callTool(t, connect(t, adapter, ""), name, args), "applied")
	}
}
