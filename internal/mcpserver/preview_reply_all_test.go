//go:build linux || darwin

package mcpserver

import (
	"encoding/json"
	"fmt"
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
)

// replyAllTwoReplies has two Reply-To mailboxes, so it names no one primary
// recipient.
const replyAllTwoReplies = "From: source@sender.test\r\nReply-To: replies@sender.test, other@sender.test\r\n" +
	"To: owner@bridge.test\r\nSubject: Hello\r\nMessage-ID: " + replyParent + "\r\n\r\n"

func TestPreviewReplyAll(t *testing.T) {
	const previewer = "mail.read,mail.send.messages"
	settings := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true}
	full := grantAccess(settings)
	// requireEnvelope requires the complete result to be the login, to and cc.
	requireEnvelope := func(t *testing.T, result *mcp.CallToolResult, to string, cc []string) {
		t.Helper()
		copies, err := json.Marshal(cc)
		requireForwardSetup(t, err)
		text, err := json.Marshal(`{"from":"` + forwardLogin + `","to":"` + to + `","cc":` + string(copies) + `}`)
		requireForwardSetup(t, err)
		requireWholeResult(t, result, `{"content":[{"type":"text","text":`+string(text)+`}],"resultType":"complete"}`)
	}

	t.Run("Envelope", func(t *testing.T) {
		f := plainForwardFixture(t)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		args := map[string]any{"messageId": f.id}
		f.setHeader(replyAllHeader)
		requireEnvelope(t, callTool(t, session, previewReplyAllTool, args), replyAllTo, replyAllCc)
		f.setHeader(replyAllSimple)
		requireEnvelope(t, callTool(t, session, previewReplyAllTool, args), "source@sender.test", []string{})
	})

	t.Run("Agreement", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setHeader(replyAllHeader)
		p := newSMTPPeer(t, "", "")
		endpoint := forwardEndpoint(t, f, p.config, nil, full)
		var preview replyAllPreview
		callJSON(t, seenClient(t, endpoint, previewer, "2026-07-28"), previewReplyAllTool, map[string]any{"messageId": f.id}, &preview)

		sender := seenClient(t, endpoint, "mail.send", "2026-07-28")
		requireRemoteOutcome(t, callTool(t, sender, replyAllMailTool, replyAllArgs(f.id, preview.To, preview.Cc, "Thanks")), "accepted")
		got := <-p.deliveries
		if got.from != "MAIL FROM:<"+preview.From+">\r\n" || got.to != rcptLines(slices.Concat([]string{preview.To}, preview.Cc)...) ||
			got.to != rcptLines(slices.Concat([]string{replyAllTo}, replyAllCc)...) {
			t.Fatalf("SMTP envelope %q %q differs from the preview %+v", got.from, got.to, preview)
		}

		swapped := slices.Clone(preview.Cc)
		swapped[0], swapped[1] = swapped[1], swapped[0]
		requireToolError(t, callTool(t, sender, replyAllMailTool, replyAllArgs(f.id, preview.To, swapped, "Thanks")), errInvalidArgument)
		if p.connections.Load() != 1 || p.data.Load() != 1 {
			t.Fatal("swapped copies reached SMTP")
		}
	})

	t.Run("Access", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setHeader(replyAllSimple)
		p := newSMTPPeer(t, "", "")
		args := map[string]any{"messageId": f.id}
		var audit auditLog
		auditor := audit.Auditor()
		noSMTP := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true}
		endpoint := forwardEndpoint(t, f, p.config, auditor, full)
		withoutSMTP := httpEndpoint(t, f.store.adapter, noSMTP, nil, "", nil, auditor, full, 10*time.Second)
		// The bearer keeps its send scope, so only the listener's setting refuses it.
		withoutWrites := httpEndpoint(t, f.store.adapter, owneroauth.Settings{}, &p.config, "", nil, auditor, full, 10*time.Second)

		for _, token := range []string{previewer, "mail.read,mail.send"} {
			session := seenClient(t, endpoint, token, "2026-07-28")
			hints := listedTool(t, session, previewReplyAllTool).Annotations
			if !hints.ReadOnlyHint || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
				t.Fatalf("preview_reply_all annotations = %+v, want a closed-world read", hints)
			}
			requireEnvelope(t, callTool(t, session, previewReplyAllTool, args), "source@sender.test", []string{})
		}

		f.takeLog()
		connections := bridgeConnections(f)
		for _, tc := range []struct {
			name, token string
			server      *httptest.Server
		}{
			{"read", "mail.read", endpoint},
			{"send alone", "mail.send", endpoint},
			{"send messages alone", "mail.send.messages", endpoint},
			{"unsubscribe", "mail.read,mail.send.unsubscribe", endpoint},
			{"without SMTP", previewer, withoutSMTP},
			{"without writes", previewer, withoutWrites},
		} {
			t.Run(tc.name, func(t *testing.T) {
				session := seenClient(t, tc.server, tc.token, "2026-07-28")
				list, err := session.ListTools(t.Context(), nil)
				requireForwardSetup(t, err)
				if slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == previewReplyAllTool }) {
					t.Fatal("preview_reply_all is listed")
				}
				audit.Reset()
				requirePreviewError(t, callTool(t, session, previewReplyAllTool, args), errAccessDenied)
				requireNoBridgeTraffic(t, f, connections, "a refused preview")
				const refused = `{"event":"tool_call","tool":"preview_reply_all","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"
				if audit.String() != refused {
					t.Fatalf("audit = %q, want %q", audit.String(), refused)
				}
			})
		}

		for name, scopes := range map[string]string{"revoked": "", "send dropped": "mail.read,mail.send.unsubscribe", "read dropped": "mail.send.messages"} {
			t.Run(name+" while queued", func(t *testing.T) {
				result, _ := previewAfterWait(t, settings, previewReplyAllTool, previewer, scopes, func(f *forwardFixture) map[string]any { return map[string]any{"messageId": f.id} })
				requirePreviewError(t, result, errAccessDenied)
			})
		}

		// HTTP admission, the tool gate and the Bridge worker each check the
		// bearer once. The fourth check follows the header read, and refuses a
		// result and a code the header caused alike.
		for name, header := range map[string]string{"result": replyAllHeader, "code": replyAllTwoReplies} {
			t.Run(name+" after the read", func(t *testing.T) {
				f := plainForwardFixture(t)
				f.setHeader(header)
				var armed atomic.Bool
				var checks atomic.Int32
				session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, func(token string) (owneroauth.BearerAccess, bool) {
					if armed.Load() && checks.Add(1) > 3 {
						token = "mail.read"
					}
					return full(token)
				}), previewer, "2026-07-28")
				f.resetCommands()
				armed.Store(true)
				requirePreviewError(t, callTool(t, session, previewReplyAllTool, map[string]any{"messageId": f.id}), errAccessDenied)
				f.requireHeaderPeek(t, 1)
			})
		}
	})

	t.Run("ReadOnly", func(t *testing.T) {
		const limit = 1024
		f := newForwardFixture(t, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(limit)})
		f.set(plainStructure("Hello"), "1", "Hello")
		p := newSMTPPeer(t, "", "")
		var audit auditLog
		session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), full), previewer, "2026-07-28")
		args := map[string]any{"messageId": f.id}
		before := p.stateFiles(t)

		// The PEEK names no size, so only a header over a lowered limit shows
		// that the configured one applies.
		padded := func(extra string) string {
			field := "X-Padding: " + extra + "\r\n"
			padding := strings.Repeat("p", limit-len(f.mimeFields["HEADER"]+replyAllSimple+"X-Padding: \r\n"))
			return strings.Replace(field, ": ", ": "+padding, 1) + replyAllSimple
		}
		for _, tc := range []struct{ name, header, code string }{
			{"valid", replyAllSimple, ""},
			{"ambiguous", replyAllTwoReplies, errUnsupported},
			{"repeated", "Reply-To: replies@sender.test\r\nReply-To: replies@sender.test\r\n" + replyAllSimple, errUnsupported},
			{"at the limit", padded(""), ""},
			{"over the limit", padded("p"), errBoundsExceeded},
		} {
			f.setHeader(tc.header)
			f.resetCommands()
			audit.Reset()
			result := callTool(t, session, previewReplyAllTool, args)
			outcome := `"ok"`
			if tc.code == "" {
				requireEnvelope(t, result, "source@sender.test", []string{})
			} else {
				outcome = `"error","code":"` + tc.code + `"`
				requirePreviewError(t, result, tc.code)
			}
			f.requireHeaderPeek(t, 1)
			if want := `{"event":"tool_call","tool":"preview_reply_all","outcome":` + outcome + `,"client_id":"n","client_name":""}` + "\n"; audit.String() != want {
				t.Fatalf("%s: audit = %q, want %q", tc.name, audit.String(), want)
			}
			// The writer refuses the same header with the same code.
			if tc.code != "" {
				requireToolError(t, callTool(t, session, replyAllMailTool, replyAllArgs(f.id, "source@sender.test", []string{}, "Thanks")), tc.code)
			}
		}

		f.takeLog()
		for _, bad := range []map[string]any{{"messageId": f.id, "to": "source@sender.test"}, {"MessageId": f.id}} {
			requirePreviewError(t, callTool(t, session, previewReplyAllTool, bad), errInvalidArgument)
		}
		f.requireNoBridgeCommands(t, "a preview with an unknown or wrongly cased argument")

		f.locked(func() {
			if f.seen {
				t.Fatal("a preview marked the message read")
			}
		})
		if p.connections.Load() != 0 {
			t.Fatal("a preview opened SMTP")
		}
		if !maps.Equal(p.stateFiles(t), before) {
			t.Fatal("a preview changed the state directory")
		}
	})

	t.Run("Bcc", func(t *testing.T) {
		f := plainForwardFixture(t)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		const hidden = "Bcc: hidden@blind.test\r\n"
		without := strings.Replace(replyAllHeader, hidden, "", 1)
		if without == replyAllHeader {
			t.Fatal("the parent has no Bcc to remove")
		}
		for _, bcc := range []string{"", hidden, "Bcc: first@blind.test, first@copy.test,\r\n second@blind.test\r\n", "Bcc: \r\n"} {
			f.setHeader(bcc + without)
			requireEnvelope(t, callTool(t, session, previewReplyAllTool, map[string]any{"messageId": f.id}), replyAllTo, replyAllCc)
		}
	})

	t.Run("Bounds", func(t *testing.T) {
		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		session := seenClient(t, forwardEndpoint(t, f, p.config, nil, full), previewer, "2026-07-28")
		args := map[string]any{"messageId": f.id}
		var cc []string
		for i := range 10 {
			cc = append(cc, fmt.Sprintf("copy%d@copy.test", i))
		}
		// From takes one of the ten places.
		serve := func(cc []string) {
			f.setHeader("Cc: " + strings.Join(cc, ",\r\n ") + "\r\n" + replyAllSimple)
		}

		serve(cc[:9])
		requireEnvelope(t, callTool(t, session, previewReplyAllTool, args), "source@sender.test", cc[:9])
		requireRemoteOutcome(t, callTool(t, session, replyAllMailTool, replyAllArgs(f.id, "source@sender.test", cc[:9], "Thanks")), "accepted")

		serve(cc)
		requirePreviewError(t, callTool(t, session, previewReplyAllTool, args), errBoundsExceeded)
		requireToolError(t, callTool(t, session, replyAllMailTool, replyAllArgs(f.id, "source@sender.test", cc, "Thanks")), errBoundsExceeded)
		if p.connections.Load() != 1 {
			t.Fatal("eleven recipients reached SMTP")
		}
	})

	t.Run("Guidance", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setHeader(replyAllHeader)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		// No field is a handle, token or approval.
		var fields map[string]any
		callJSON(t, session, previewReplyAllTool, map[string]any{"messageId": f.id}, &fields)
		if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, []string{"cc", "from", "to"}) {
			t.Fatalf("result fields = %q, want only from, to and cc", got)
		}
	})
}
