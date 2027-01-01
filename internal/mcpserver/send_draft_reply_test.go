//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/forwardpolicy"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// linked returns a copy of args that replies to original.
func linked(args map[string]any, original any) map[string]any {
	args = maps.Clone(args)
	args["replyToMessageId"] = original
	return args
}

// requireLinks requires message to carry In-Reply-To and References naming
// exactly parent.
func requireLinks(t *testing.T, message, parent string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(message))
	requireForwardSetup(t, err)
	for _, field := range []string{"In-Reply-To", "References"} {
		if got := msg.Header[field]; !slices.Equal(got, []string{parent}) {
			t.Fatalf("%s = %q, want %q", field, got, parent)
		}
	}
}

// requireOneSlot requires the sends so far to have spent one of the two slots
// peer was given.
func requireOneSlot(t *testing.T, peer *smtpPeer) {
	t.Helper()
	if forwardpolicy.ReserveQuota(t.Context(), peer.config, forwardLogin) != nil ||
		forwardpolicy.ReserveQuota(t.Context(), peer.config, forwardLogin) != forwardpolicy.ErrLimit {
		t.Fatal("the send did not spend exactly one of two slots")
	}
}

// linkServer serves originals in INBOX and drafts in the localized Drafts
// mailbox, each from UID 1, and its SMTP peer allows two sends.
type linkServer struct {
	*testkit.Server
	adapter   *bridge.Adapter
	peer      *smtpPeer
	session   *mcp.ClientSession
	audit     auditLog
	login     func(t *testing.T, address string)
	conn      atomic.Value // the last net.Conn to Bridge
	originals []string     // message IDs in UID order
	drafts    []string
}

func newLinkServer(t *testing.T, fault string, originals, drafts []string) *linkServer {
	t.Helper()
	seed := func(bodies []string) []testkit.MessageSeed {
		var messages []testkit.MessageSeed
		for _, body := range bodies {
			messages = append(messages, testkit.MessageSeed{Body: body})
		}
		return messages
	}
	s := &linkServer{peer: newSMTPPeer(t, "", fault)}
	requireForwardSetup(t, forwardpolicy.SetLimit(s.peer.config, forwardLogin, 2))
	var err error
	s.Server, err = testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Move: true, UIDPlus: true, MaxAppendBytes: 4096, RefuseEmptyUIDSearch: true, Mailboxes: []testkit.MailboxSeed{
		{Name: "INBOX", Messages: seed(originals)},
		{Name: "Entw&APw-rfe", Attributes: []string{`\Drafts`}, UIDValidity: 9100, Messages: seed(drafts)},
		{Name: "Papierkorb", Attributes: []string{`\Trash`}},
	}}})
	requireForwardSetup(t, err)
	t.Cleanup(func() { _ = s.Close() })
	// A draft's From needs a login that is a mailbox.
	credentials := plainForwardFixture(t)
	s.login = credentials.login
	config := integrationConfig(t, s.Server, bridge.BoundsPatch{})
	config.IMAP.CredentialCommand = credentials.config.IMAP.CredentialCommand
	config.IMAP.WrapTransport = func(conn net.Conn) net.Conn {
		s.conn.Store(&conn)
		return conn
	}
	s.adapter, err = bridge.NewAdapter(config)
	requireForwardSetup(t, err)
	t.Cleanup(func() { _ = s.adapter.Close() })
	forward := NewForwardPreviews(s.adapter)
	forward.Submission = s.peer.config
	groups := bridge.WriteGroups{bridge.WriteGroupOrganize, bridge.WriteGroupSend}
	s.session = connectTestClient(t, Options{Mail: s.adapter, Forward: forward, Audit: s.audit.Auditor(), Writes: true, WriteGroups: &groups})

	ids := func(mailbox string, count int) []string {
		ids := make([]string, count)
		if count == 0 {
			return ids
		}
		var found wireSearch
		callJSON(t, s.session, "search_mail", map[string]any{"mailbox": mailbox}, &found)
		if len(found.Results) != count {
			t.Fatalf("%s lists %d messages, want %d", mailbox, len(found.Results), count)
		}
		for _, item := range found.Results {
			ids[item.UID-1] = item.ID
		}
		return ids
	}
	s.originals, s.drafts = ids("INBOX", len(originals)), ids(draftsMailbox, len(drafts))
	return s
}

// commandsAfter returns the commands past the first seen, without the idle
// checks before a session is reused.
func (s *linkServer) commandsAfter(seen int) []testkit.Command {
	return slices.DeleteFunc(s.Commands()[seen:], func(c testkit.Command) bool { return c.Name == "NOOP" || c.Name == "CAPABILITY" })
}

func TestSendDraftReply(t *testing.T) {
	// A draft saved, edited under another subject and reopened answers the one
	// of two same-subject originals that the caller selects.
	t.Run("Edited", func(t *testing.T) {
		original := func(id string) string {
			return "From: Sender <source@sender.test>\r\nTo: owner@bridge.test\r\nSubject: Status\r\nMessage-ID: " + id + "\r\n" +
				"In-Reply-To: <older@sender.test>\r\nReferences: <older@sender.test>\r\n" + plainMIME + "\r\nOriginal text\r\n"
		}
		const chosen = "<chosen@sender.test>"
		s := newLinkServer(t, "", []string{original("<first@sender.test>"), original(chosen)}, nil)
		to, cc := []string{forwardTo, "second@recipient.test"}, []string{"copy@copy.test"}
		const subject, text = "An unrelated subject", "Edited line\nLast"

		save := receiptArgs("Re: Status", "First version")
		save["to"], save["cc"] = to, cc
		saved := requireReceipt(t, callTool(t, s.session, createDraftTool, save))
		edit := editReceiptArgs(saved, subject, text)
		edit["to"], edit["cc"] = to, cc
		id := requireEditReceipt(t, callTool(t, s.session, editDraftTool, edit), bridge.OutcomeApplied, "")
		var reopened getMessageResult
		callJSON(t, s.session, "get_message", map[string]any{"messageId": id}, &reopened)
		if reopened.Headers.Subject != subject {
			t.Fatalf("reopened subject = %q", reopened.Headers.Subject)
		}

		args := sendDraftArgs(id, "", subject, text)
		args["to"], args["cc"], args["format"] = to, cc, "plain"
		before, seen := s.Snapshot(), len(s.Commands())
		requireRemoteOutcome(t, callTool(t, s.session, sendDraftTool, linked(args, s.originals[1])), "accepted")

		// The original is read last, by its header alone, and nothing changes.
		var sentCommands []string
		for _, c := range s.commandsAfter(seen) {
			_, command, _ := strings.Cut(strings.TrimSpace(c.Raw), " ")
			sentCommands = append(sentCommands, command)
		}
		read := []string{"EXAMINE INBOX", "UID SEARCH UID 2", "UID FETCH 2 (UID BODY.PEEK[HEADER])"}
		if n := len(sentCommands) - len(read); n < 0 || !slices.Equal(sentCommands[n:], read) || slices.Contains(sentCommands[:n], read[0]) {
			t.Fatalf("Bridge commands = %q, want them to end with one read %q", sentCommands, read)
		}
		if !reflect.DeepEqual(s.Snapshot(), before) {
			t.Fatal("the send changed a flag, the draft or the original")
		}

		got := <-s.peer.deliveries
		if s.peer.connections.Load() != 1 || s.peer.data.Load() != 1 || len(s.peer.deliveries) != 0 {
			t.Fatal("expected one DATA")
		}
		if got.to != rcptLines(slices.Concat(to, cc)...) {
			t.Fatalf("SMTP envelope %q differs from the approved addresses", got.to)
		}
		requireDraftTo(t, got.message, to, cc...)
		requireLinks(t, got.message, chosen)
		msg, err := mail.ReadMessage(strings.NewReader(got.message))
		requireForwardSetup(t, err)
		sent, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
		requireForwardSetup(t, err)
		body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
		requireForwardSetup(t, err)
		if sent != subject || string(body) != strings.ReplaceAll(text, "\n", "\r\n") {
			t.Fatalf("sent subject %q and text %q, want the edited draft's", sent, body)
		}
	})

	t.Run("Files", func(t *testing.T) {
		report, notes := exportPayload(700), []byte("synthetic notes\r\n")
		f, id := partsFixture(t, filePart("report.pdf", "application/pdf", report), filePart("notes.txt", "text/plain", notes))
		f.locked(func() { f.sourceHeader = replyAllHeader })
		p := newSMTPPeer(t, "", "")
		requireForwardSetup(t, forwardpolicy.SetLimit(p.config, forwardLogin, 3))
		session := seenClient(t, forwardEndpoint(t, f, p.config, nil, authorizeGroupToken), "all.test", "2026-07-28")
		files := listFingerprints(t, session, id)
		f.takeLog()

		// A mismatched approval is refused before the original is read.
		requireToolError(t, callTool(t, session, sendDraftTool, linked(sendPartsArgs(id, files[:1]), f.id)), errInvalidArgument)
		f.requireInspectionReads(t, "1", "2", "3")

		for _, format := range []string{"normal", "plain"} {
			args := sendPartsArgs(id, files)
			args["format"] = format
			requireRemoteOutcome(t, callTool(t, session, sendDraftTool, linked(args, f.id)), "accepted")
			f.requireNoWrite(t)
			got := <-p.deliveries
			requireFiles(t, requireMixedParts(t, got.message, format == "normal", forwardTo),
				[]sentFile{{"report.pdf", "application/pdf", report}, {"notes.txt", "text/plain", notes}})
			requireLinks(t, got.message, replyParent)
		}

		// The largest file that fits unlinked leaves no room for the links.
		fields, _ := fileHeaders("large.bin", "application/octet-stream")
		message := forwardPreview{From: forwardLogin, To: forwardTo, Subject: partsSubject, Body: partsText,
			HTML: normalHTML(partsText), Attachments: [][]byte{{}}, FileHeaders: []string{fields}}
		base := len(serializeForward(message, time.Now()))
		message.Parent = replyParent
		links := len(serializeForward(message, time.Now())) - base
		size := (bridge.MaxDraftMIMEBytes-base)/78*57 - 57
		for base+base64WireLen(size+3) <= bridge.MaxDraftMIMEBytes {
			size += 3
		}
		f.setSendParts(partsHeader, partsText, filePart("large.bin", "application/octet-stream", exportPayload(size)))
		args := sendPartsArgs(id, listFingerprints(t, session, id))
		f.takeLog()
		requireOversize(t, callTool(t, session, sendDraftTool, linked(args, f.id)), base+base64WireLen(size)+links)
		f.requireNoWrite(t)
		if p.connections.Load() != 2 {
			t.Fatal("a message over the limit reached SMTP")
		}
		// No refusal spent the last of three slots.
		requireRemoteOutcome(t, callTool(t, session, sendDraftTool, args), "accepted")
	})

	// Each original that cannot be linked returns its code alone, before SMTP
	// and the quota, and is never sent unlinked.
	t.Run("Refuse", func(t *testing.T) {
		original := func(fields string) string {
			return "From: source@sender.test\r\nSubject: Status\r\n" + fields + plainMIME + "\r\nOriginal text\r\n"
		}
		draft := serializeForward(forwardPreview{From: forwardLogin, To: forwardTo, Subject: draftSubject, Body: strings.ReplaceAll(draftText, "\n", "\r\n")}, time.Now())
		s := newLinkServer(t, "", []string{
			original("Message-ID: " + replyParent + "\r\n"),
			original(""),
			original("Message-ID: original@sender.test\r\n"),
			original("Message-ID: " + replyParent + "\r\nMessage-ID: <second@sender.test>\r\n"),
			original("Message-ID: " + replyParent + " <second@sender.test>\r\n"),
			original("Message-ID: " + internalParent + "\r\n"),
			original("Message-ID: <gone@sender.test>\r\n"),
		}, []string{draft, draft})
		requireForwardSetup(t, s.RemoveMessage("INBOX", 7))
		args := sendDraftArgs(s.drafts[0], forwardTo, draftSubject, draftText)
		refuse := func(args map[string]any, code string, traffic bool) {
			t.Helper()
			seen := len(s.Commands())
			requireToolError(t, callTool(t, s.session, sendDraftTool, args), code)
			if sent := s.commandsAfter(seen); (len(sent) != 0) != traffic {
				t.Fatalf("the refused send reached Bridge with %v", sent)
			}
		}

		miscased := maps.Clone(args)
		miscased["ReplyToMessageId"] = s.originals[0]
		refuse(miscased, errInvalidArgument, false)
		for _, malformed := range []any{nil, "", 1, []string{s.originals[0]}, strings.Repeat("m", maxMessageIDArgumentBytes+1)} {
			refuse(linked(args, malformed), errInvalidArgument, false)
		}
		refuse(linked(args, replyParent), errStaleID, false)
		for _, id := range s.drafts {
			refuse(linked(args, id), errUnsupported, false)
		}
		for index, code := range []string{errUnsupported, errUnsupported, errUnsupported, errUnsupported, errUnsupported, errStaleID} {
			refuse(linked(args, s.originals[index+1]), code, true)
		}

		// between sends with change run once the draft has been read and a
		// session is held for the original.
		between := func(code string, change func()) {
			t.Helper()
			checks := 0
			ctx := context.WithValue(t.Context(), callerToolsKey{}, func() func(string) bool {
				if checks++; checks == 2 {
					change()
				}
				return func(string) bool { return true }
			})
			encoded, err := json.Marshal(linked(args, s.originals[0]))
			requireForwardSetup(t, err)
			var audit auditLog
			requireToolError(t, sendDraft(ctx, s.adapter, s.peer.config, encoded, audit.Auditor()), code)
			// A later refusal, at submission, is audited as refused.
			if checks < 2 || !strings.Contains(audit.String(), `"outcome":"error","code":"`+code+`"`) {
				t.Fatalf("the original's read did not refuse the send: %s", audit.String())
			}
		}
		drop := func(closed <-chan struct{}) {
			_ = (*s.conn.Load().(*net.Conn)).Close()
			waitFor(t, closed, "the session's end")
		}
		_, closed, err := s.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		between(errUnavailable, func() { drop(closed) })

		requireNoSMTP(t, s.peer, "a refused original")
		requireRemoteOutcome(t, callTool(t, s.session, sendDraftTool, linked(args, s.originals[0])), "accepted")
		requireLinks(t, (<-s.peer.deliveries).message, replyParent)

		// IDs never outlive their generation, or a session of another login.
		requireForwardSetup(t, s.ReplaceUIDValidity("INBOX", 4242))
		refuse(linked(args, s.originals[0]), errStaleID, true)
		requireForwardSetup(t, s.ReplaceUIDValidity("INBOX", 1001))
		_, closed, err = s.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		between(errStaleID, func() {
			s.login(t, "other@bridge.test")
			drop(closed)
		})
		if s.peer.connections.Load() != 1 {
			t.Fatal("a refused original reached SMTP")
		}
		requireOneSlot(t, s.peer)

		// Bridge refuses a UID SEARCH in the mailbox that its last message left.
		s = newLinkServer(t, "", []string{original("Message-ID: " + replyParent + "\r\n")}, []string{draft})
		requireForwardSetup(t, s.RemoveMessage("INBOX", 1))
		refuse(linked(sendDraftArgs(s.drafts[0], forwardTo, draftSubject, draftText), s.originals[0]), errStaleID, true)
		requireNoSMTP(t, s.peer, "an original gone from an emptied mailbox")
		// With one slot taken here, one of two is left only if none was spent.
		requireForwardSetup(t, forwardpolicy.ReserveQuota(t.Context(), s.peer.config, forwardLogin))
		requireOneSlot(t, s.peer)
	})

	// Over HTTP the original needs mail.read beside either send grant, before
	// the write slot and any Bridge traffic, again before each command of its
	// read and again after the last.
	t.Run("Access", func(t *testing.T) {
		f, id := draftSendFixture(t, bridge.BoundsPatch{})
		f.locked(func() { f.sourceHeader = replyAllHeader })
		p := newSMTPPeer(t, "", "")
		grant := grantAccess(owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true})
		// revokeAt, when set, ends the read grant once Bridge has been sent
		// those commands.
		var revokeAt atomic.Value
		revokeAt.Store("")
		access := func(token string) (owneroauth.BearerAccess, bool) {
			f.locked(func() {
				if at := revokeAt.Load().(string); at != "" && strings.Contains(strings.Join(commandLines(f.log), "\n"), at) {
					token = strings.TrimPrefix(token, "mail.read,")
				}
			})
			return grant(token)
		}
		server := forwardEndpoint(t, f, p.config, nil, access)
		args := sendDraftArgs(id, forwardTo, draftSubject, draftText)
		draftRead := fmt.Sprintf("UID FETCH 1 (UID BODY.PEEK[1]<0.%d>)", len(f.body)+1)
		scopes := []string{"mail.send", "mail.send.messages"}
		for index, scope := range scopes {
			sender, reader := seenClient(t, server, scope, "2026-07-28"), seenClient(t, server, "mail.read,"+scope, "2026-07-28")
			requireToolError(t, callTool(t, sender, sendDraftTool, linked(args, f.id)), errAccessDenied)
			f.requireNoBridge(t, "a linked send without mail.read")

			// Revoked while any reply is pending, the original's next command is
			// not sent, nor is the replay of a lost EXAMINE or the retry of a
			// header that a FLAGS update displaced. A header read is not used, and
			// one that cannot be linked does not say so.
			examined := draftRead + "\nEXAMINE INBOX"
			searched := examined + "\nUID SEARCH UID 1"
			fetched := searched + "\nUID FETCH 1 (UID BODY.PEEK[HEADER])"
			for _, tc := range []struct {
				last             string
				lost, flagsFirst bool
				header           string
			}{
				{last: draftRead, header: replyAllHeader},
				{last: examined, header: replyAllHeader},
				{last: examined, lost: true, header: replyAllHeader},
				{last: searched, header: replyAllHeader},
				{last: fetched, header: "Subject: Status\r\n\r\n"},
				{last: fetched, flagsFirst: true, header: replyAllHeader},
				{last: fetched, header: replyAllHeader},
			} {
				last := tc.last
				f.locked(func() { f.dropSource, f.sourceFlagsFirst, f.sourceHeader = tc.lost, tc.flagsFirst, tc.header })
				revokeAt.Store(last)
				requireToolError(t, callTool(t, reader, sendDraftTool, linked(args, f.id)), errAccessDenied)
				revokeAt.Store("")
				if log, _ := f.takeLog(); !strings.HasSuffix(strings.Join(commandLines(log), "\n"), last) {
					t.Fatalf("Bridge commands = %q, want them to end with %q", commandLines(log), last)
				}
			}
			if p.connections.Load() != int32(2*index) {
				t.Fatal("a linked send without mail.read reached SMTP")
			}

			requireRemoteOutcome(t, callTool(t, sender, sendDraftTool, args), "accepted")
			f.requireDraftReads(t, 1)
			requireRemoteOutcome(t, callTool(t, reader, sendDraftTool, linked(args, f.id)), "accepted")
			f.requireNoWrite(t)
			<-p.deliveries
			requireLinks(t, (<-p.deliveries).message, replyParent)
		}

		// The refusal does not wait on the write slot, which another send holds
		// here until SMTP replies.
		slow := newSMTPPeer(t, "", holdFinalReply)
		server = forwardEndpoint(t, f, slow.config, nil, grant)
		holder := seenClient(t, server, "mail.send", "2026-07-28")
		sent := make(chan *mcp.CallToolResult, 1)
		go func() {
			result, _ := holder.CallTool(context.Background(), &mcp.CallToolParams{Name: sendDraftTool, Arguments: args})
			sent <- result
		}()
		waitFor(t, slow.text, "the first send reaching SMTP")
		f.takeLog()
		var contended, busy []*mcp.CallToolResult
		for _, scope := range scopes {
			sender := seenClient(t, server, scope, "2026-07-28")
			contended = append(contended, callTool(t, sender, sendDraftTool, linked(args, f.id)))
			busy = append(busy, callTool(t, sender, sendDraftTool, args))
		}
		close(slow.finalReply)
		result := <-sent
		for index := range scopes {
			requireToolError(t, contended[index], errAccessDenied)
			requireToolError(t, busy[index], errBusy)
		}
		f.requireNoBridge(t, "a contended send")
		if result == nil {
			t.Fatal("the first send failed")
		}
		requireRemoteOutcome(t, result, "accepted")
	})

	// The original's own addresses never join the envelope or headers, a lost
	// final reply is unknown and never resent, and the draft stays in Drafts
	// although Bridge could move it to Trash.
	t.Run("Outcome", func(t *testing.T) {
		draft := serializeForward(forwardPreview{From: forwardLogin, To: forwardTo, Subject: draftSubject, Body: strings.ReplaceAll(draftText, "\n", "\r\n")}, time.Now())
		for outcome, fault := range map[string]string{"accepted": "", "unknown": "lost final reply"} {
			t.Run(outcome, func(t *testing.T) {
				s := newLinkServer(t, fault, []string{replyAllHeader + "Original text\r\n"}, []string{draft})
				before, audited := s.Snapshot(), len(s.audit.String())
				requireRemoteOutcome(t, callTool(t, s.session, sendDraftTool, linked(sendDraftArgs(s.drafts[0], forwardTo, draftSubject, draftText), s.originals[0])), outcome)
				time.Sleep(100 * time.Millisecond) // a resend would arrive by now

				got := <-s.peer.deliveries
				if s.peer.connections.Load() != 1 || s.peer.data.Load() != 1 || len(s.peer.deliveries) != 0 {
					t.Fatal("expected exactly one SMTP transaction")
				}
				requireOneSlot(t, s.peer)
				if got.from != "MAIL FROM:<"+forwardLogin+">\r\n" || got.to != rcptLines(forwardTo) {
					t.Fatalf("SMTP envelope %q, %q differs from the approved draft", got.from, got.to)
				}
				requireDraftTo(t, got.message, []string{forwardTo})
				requireLinks(t, got.message, replyParent)
				if strings.Contains(got.message, "copy.test") || strings.Contains(strings.ReplaceAll(got.message, replyParent, ""), "sender.test") {
					t.Fatal("the send took an address from the original")
				}
				if !reflect.DeepEqual(s.Snapshot(), before) {
					t.Fatal("the send changed a flag, the draft or the original")
				}
				if sent := s.Commands(); !strings.HasSuffix(strings.TrimSpace(sent[len(sent)-1].Raw), "UID FETCH 1 (UID BODY.PEEK[HEADER])") {
					t.Fatalf("Bridge was sent %q after the original's header", sent[len(sent)-1].Raw)
				}
				if got := s.audit.String()[audited:]; strings.Count(got, "\n") != 1 || !strings.Contains(got, `"tool":"send_draft","outcome":"`+outcome+`"`) {
					t.Fatalf("audit = %q, want one %s send", got, outcome)
				}
			})
		}
	})
}
