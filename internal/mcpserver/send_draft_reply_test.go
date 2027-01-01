//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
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

// originalRead is the Bridge transcript of a linked send's original.
var originalRead = []string{"EXAMINE INBOX", "UID SEARCH UID 1", "UID FETCH 1 (UID BODY.PEEK[HEADER])"}

// linked returns a copy of args that replies to original.
func linked(args map[string]any, original any) map[string]any {
	args = maps.Clone(args)
	args["replyToMessageId"] = original
	return args
}

// requireLinks requires message to carry In-Reply-To and References naming
// exactly parent, or neither when it is empty.
func requireLinks(t *testing.T, message, parent string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(message))
	requireForwardSetup(t, err)
	var want []string
	if parent != "" {
		want = []string{parent}
	}
	for _, field := range []string{"In-Reply-To", "References"} {
		if got := msg.Header[field]; !slices.Equal(got, want) {
			t.Fatalf("%s = %q, want %q", field, got, want)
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
// mailbox, each from UID 1.
type linkServer struct {
	*testkit.Server
	adapter   *bridge.Adapter
	peer      *smtpPeer
	session   *mcp.ClientSession
	login     func(t *testing.T, address string)
	conn      atomic.Value // the last net.Conn to Bridge
	originals []string     // message IDs in UID order
	drafts    []string
}

func newLinkServer(t *testing.T, originals, drafts []string) *linkServer {
	t.Helper()
	seed := func(bodies []string) []testkit.MessageSeed {
		var messages []testkit.MessageSeed
		for _, body := range bodies {
			messages = append(messages, testkit.MessageSeed{Body: body})
		}
		return messages
	}
	s := &linkServer{peer: newSMTPPeer(t, "", "")}
	var err error
	s.Server, err = testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Move: true, UIDPlus: true, MaxAppendBytes: 4096, Mailboxes: []testkit.MailboxSeed{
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
	s.session = connectTestClient(t, Options{Mail: s.adapter, Forward: forward, Writes: true, WriteGroups: &groups})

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
		s := newLinkServer(t, []string{original("<first@sender.test>"), original(chosen)}, nil)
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
		var fetched []string
		for _, c := range s.commandsAfter(seen) {
			_, command, _ := strings.Cut(strings.TrimSpace(c.Raw), " ")
			fetched = append(fetched, command)
		}
		want := []string{"EXAMINE INBOX", "UID SEARCH UID 2", "UID FETCH 2 (UID BODY.PEEK[HEADER])"}
		if n := len(fetched) - len(want); n < 0 || !slices.Equal(fetched[n:], want) || slices.Contains(fetched[:n], want[0]) {
			t.Fatalf("Bridge commands = %q, want them to end with one read %q", fetched, want)
		}
		if after := s.Snapshot(); !slices.EqualFunc(before, after, func(a, b testkit.MailboxState) bool {
			left, _ := json.Marshal(a)
			right, _ := json.Marshal(b)
			return string(left) == string(right)
		}) {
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
		changed := []map[string]any{maps.Clone(files[0]), files[1]}
		changed[0]["sha256"] = files[1]["sha256"]
		other := sendPartsArgs(id, files)
		other["subject"] = partsSubject + "."
		for _, args := range []map[string]any{
			sendPartsArgs(id, []map[string]any{files[1], files[0]}),
			sendPartsArgs(id, files[:1]),
			sendPartsArgs(id, changed),
			other,
		} {
			requireToolError(t, callTool(t, session, sendDraftTool, linked(args, f.id)), errInvalidArgument)
			f.requireInspectionReads(t, "1", "2", "3")
		}
		requireNoSMTP(t, p, "a mismatched approval")

		for _, format := range []string{"normal", "plain"} {
			args := sendPartsArgs(id, files)
			args["format"] = format
			requireRemoteOutcome(t, callTool(t, session, sendDraftTool, linked(args, f.id)), "accepted")
			f.requireNoWrite(t)
			got := <-p.deliveries
			if got.to != rcptLines(forwardTo) {
				t.Fatalf("SMTP envelope %q differs from the approved To", got.to)
			}
			requireFiles(t, requireMixedParts(t, got.message, format == "normal", forwardTo),
				[]sentFile{{"report.pdf", "application/pdf", report}, {"notes.txt", "text/plain", notes}})
			requireLinks(t, got.message, replyParent)
		}

		// The largest file that fits unlinked leaves no room for the links.
		fields, ok := fileHeaders("large.bin", "application/octet-stream")
		if !ok {
			t.Fatal("setup: file headers")
		}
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
		requireLinks(t, (<-p.deliveries).message, "")
	})

	// Each original that cannot be linked returns its code alone, before SMTP
	// and the quota, and is never sent unlinked.
	t.Run("Refuse", func(t *testing.T) {
		original := func(fields string) string {
			return "From: source@sender.test\r\nSubject: Status\r\n" + fields + plainMIME + "\r\nOriginal text\r\n"
		}
		draft := serializeForward(forwardPreview{From: forwardLogin, To: forwardTo, Subject: draftSubject, Body: strings.ReplaceAll(draftText, "\n", "\r\n")}, time.Now())
		s := newLinkServer(t, []string{
			original("Message-ID: " + replyParent + "\r\n"),
			original(""),
			original("Message-ID: original@sender.test\r\n"),
			original("Message-ID: " + replyParent + "\r\nMessage-ID: <second@sender.test>\r\n"),
			original("Message-ID: " + replyParent + " <second@sender.test>\r\n"),
			original("Message-ID: " + internalParent + "\r\n"),
			original("Message-ID: <oversize@sender.test>\r\n"),
			original("Message-ID: <gone@sender.test>\r\n"),
		}, []string{draft, draft})
		requireForwardSetup(t, forwardpolicy.SetLimit(s.peer.config, forwardLogin, 2))
		requireForwardSetup(t, s.SetMessageBody("INBOX", 7, original("Message-ID: <oversize@sender.test>\r\n"+strings.Repeat("X-Filler: synthetic\r\n", 1<<14))))
		requireForwardSetup(t, s.RemoveMessage("INBOX", 8))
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
		for index, code := range []string{errUnsupported, errUnsupported, errUnsupported, errUnsupported, errUnsupported, errBoundsExceeded, errStaleID} {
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
	})

	// Over HTTP the original needs mail.read beside the send grant, before any
	// Bridge traffic and again once a session is held for it.
	t.Run("Access", func(t *testing.T) {
		f, id := draftSendFixture(t, bridge.BoundsPatch{})
		f.locked(func() { f.sourceHeader = replyAllHeader })
		p := newSMTPPeer(t, "", "")
		// revoked ends the read grant once the draft's text has been read.
		var revoked atomic.Bool
		access := func(token string) (owneroauth.BearerAccess, bool) {
			f.locked(func() {
				if revoked.Load() && len(f.log) != 0 && strings.Contains(f.log[len(f.log)-1].command, "BODY.PEEK[1]") {
					token = strings.TrimPrefix(token, "mail.read,")
				}
			})
			return grantAccess(owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true})(token)
		}
		server := forwardEndpoint(t, f, p.config, nil, access)
		args := sendDraftArgs(id, forwardTo, draftSubject, draftText)
		for index, scope := range []string{"mail.send", "mail.send.messages"} {
			sender, reader := seenClient(t, server, scope, "2026-07-28"), seenClient(t, server, "mail.read,"+scope, "2026-07-28")
			sends := int32(2 * index)
			requireToolError(t, callTool(t, sender, sendDraftTool, linked(args, f.id)), errAccessDenied)
			f.requireNoBridge(t, "a linked send without mail.read")

			revoked.Store(true)
			requireToolError(t, callTool(t, reader, sendDraftTool, linked(args, f.id)), errAccessDenied)
			revoked.Store(false)
			f.requireDraftReads(t, 1)
			if p.connections.Load() != sends {
				t.Fatal("a linked send without mail.read reached SMTP")
			}

			requireRemoteOutcome(t, callTool(t, sender, sendDraftTool, args), "accepted")
			f.requireDraftReads(t, 1)
			requireLinks(t, (<-p.deliveries).message, "")
			requireRemoteOutcome(t, callTool(t, reader, sendDraftTool, linked(args, f.id)), "accepted")
			requireLinks(t, (<-p.deliveries).message, replyParent)
			f.requireNoWrite(t)
		}
	})

	// The original's own addresses never join the envelope or headers, and a
	// lost final reply is unknown and never resent.
	t.Run("Outcome", func(t *testing.T) {
		for outcome, fault := range map[string]string{"accepted": "", "unknown": "lost final reply"} {
			t.Run(outcome, func(t *testing.T) {
				f, id := draftSendFixture(t, bridge.BoundsPatch{})
				f.locked(func() { f.sourceHeader = replyAllHeader })
				p := newSMTPPeer(t, "", fault)
				requireForwardSetup(t, forwardpolicy.SetLimit(p.config, forwardLogin, 2))
				var audit auditLog
				session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), authorizeGroupToken), "all.test", "2026-07-28")
				requireRemoteOutcome(t, callTool(t, session, sendDraftTool, linked(sendDraftArgs(id, forwardTo, draftSubject, draftText), f.id)), outcome)
				time.Sleep(100 * time.Millisecond) // a resend would arrive by now

				got := <-p.deliveries
				if p.connections.Load() != 1 || p.data.Load() != 1 || len(p.deliveries) != 0 {
					t.Fatal("expected exactly one SMTP transaction")
				}
				requireOneSlot(t, p)
				if got.from != "MAIL FROM:<"+forwardLogin+">\r\n" || got.to != rcptLines(forwardTo) {
					t.Fatalf("SMTP envelope %q, %q differs from the approved draft", got.from, got.to)
				}
				requireDraftTo(t, got.message, []string{forwardTo})
				requireLinks(t, got.message, replyParent)
				if strings.Contains(got.message, "copy.test") || strings.Contains(strings.ReplaceAll(got.message, replyParent, ""), "sender.test") {
					t.Fatal("the send took an address from the original")
				}
				log, appended := f.takeLog()
				if n := len(log) - len(originalRead); n < 0 || !slices.Equal(commandLines(log[n:]), originalRead) || len(appended) != 0 ||
					log[0].session != log[len(log)-1].session {
					t.Fatalf("Bridge commands = %q, want the draft's reads then %q on one session", commandLines(log), originalRead)
				}
				if want := `{"event":"tool_call","tool":"send_draft","outcome":"` + outcome + `","client_id":"a","client_name":""}` + "\n"; audit.String() != want {
					t.Fatalf("audit = %q, want %q", audit.String(), want)
				}
			})
		}
	})
}
