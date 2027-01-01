//go:build linux || darwin

package mcpserver

import (
	"context"
	"maps"
	"net"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPreviewUnsubscribe(t *testing.T) {
	const previewer = "mail.read,mail.send.unsubscribe"
	settings := owneroauth.Settings{RemoteWrites: true, ExplicitWrites: true, RemoteForward: true}
	full := grantAccess(settings)
	// requireTarget requires the complete result to be method and destination.
	requireTarget := func(t *testing.T, result *mcp.CallToolResult, method, destination string) {
		t.Helper()
		requireWholeResult(t, result, `{"content":[{"type":"text","text":"{\"method\":\"`+method+`\",\"destination\":\"`+destination+`\"}"}],"resultType":"complete"}`)
	}

	t.Run("HTTPS", func(t *testing.T) {
		f := plainForwardFixture(t)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		for link, host := range map[string]string{
			"https://Unsubscribe.List.test:8443/one-click?token=abc#fragment": "unsubscribe.list.test:8443",
			"https://unsubscribe.list.test/one-click?token=abc":               "unsubscribe.list.test",
			"https://unsubscribe.list.test:/one-click":                        "unsubscribe.list.test",
			"https://B%C3%BCcher.list.test:8443/one-click":                    "xn--bcher-kva.list.test:8443",
			"https://[2001:DB8::1]:8443/one-click":                            "[2001:db8::1]:8443",
		} {
			f.setHeader(listHeader("List-Unsubscribe: <mailto:leave@other.test>, <"+link+">\r\n", oneClickPost))
			requireTarget(t, callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id}), "one_click", host)
		}
		for _, link := range []string{
			"https://login:secret@unsubscribe.list.test/one-click",
			// A host that could carry a query or free text is not shown.
			"https://token=abc&user=leave.list.test/one-click",
			"https://[2001:db8::1%25free%20text]/one-click",
			"https://" + strings.Repeat("a", 255) + "/one-click",
			"https://unsubscribe.list.test:99999/one-click",
		} {
			f.setHeader(listHeader("List-Unsubscribe: <"+link+">\r\n", oneClickPost))
			requirePreviewError(t, callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id}), errUnsupported)
		}
	})

	t.Run("Mail", func(t *testing.T) {
		f := plainForwardFixture(t)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		args := map[string]any{"messageId": f.id}
		for address, domain := range map[string]string{
			"leave%2Blist@List.test?subject=SIG%20example&body=unsubscribe%20example": "list.test",
			"?to=leave@b%C3%BCcher.list.test&subject=SIG":                             "xn--bcher-kva.list.test",
		} {
			f.setHeader(listHeader("List-Unsubscribe: <mailto:" + address + ">\r\n"))
			requireTarget(t, callTool(t, session, previewUnsubscribeTool, args), "mailto", domain)
		}

		const web = "List-Unsubscribe: <https://unsubscribe.list.test/page>\r\n"
		for _, tc := range []struct{ header, code string }{
			{listHeader(web), errNoOneClick},
			{listHeader(web, web, oneClickPost), errUnsupported},
			// A command unsubscribe would not send is refused here too.
			{listHeader("List-Unsubscribe: <mailto:leave@list.test?subject=a%0D%0ABcc:%20b@list.test>\r\n"), errUnsupported},
		} {
			f.setHeader(tc.header)
			requirePreviewError(t, callTool(t, session, previewUnsubscribeTool, args), tc.code)
		}

		f.takeLog()
		requirePreviewError(t, callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id, "url": "https://list.test"}), errInvalidArgument)
		f.requireNoBridgeCommands(t, "a preview with an unknown argument")
	})

	t.Run("Access", func(t *testing.T) {
		f := plainForwardFixture(t)
		f.setHeader(listHeader("List-Unsubscribe: <mailto:leave@list.test>\r\n"))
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
			hints := listedTool(t, session, previewUnsubscribeTool).Annotations
			if !hints.ReadOnlyHint || hints.OpenWorldHint == nil || *hints.OpenWorldHint {
				t.Fatalf("preview_unsubscribe annotations = %+v, want a closed-world read", hints)
			}
			requireTarget(t, callTool(t, session, previewUnsubscribeTool, args), "mailto", "list.test")
		}

		f.takeLog()
		connections := bridgeConnections(f)
		for _, tc := range []struct {
			name, token string
			server      *httptest.Server
		}{
			{"read", "mail.read", endpoint},
			{"send alone", "mail.send", endpoint},
			{"unsubscribe alone", "mail.send.unsubscribe", endpoint},
			{"messages", "mail.read,mail.send.messages", endpoint},
			{"without SMTP", previewer, withoutSMTP},
			{"without writes", previewer, withoutWrites},
		} {
			t.Run(tc.name, func(t *testing.T) {
				session := seenClient(t, tc.server, tc.token, "2026-07-28")
				list, err := session.ListTools(t.Context(), nil)
				requireForwardSetup(t, err)
				if slices.ContainsFunc(list.Tools, func(tool *mcp.Tool) bool { return tool.Name == previewUnsubscribeTool }) {
					t.Fatal("preview_unsubscribe is listed")
				}
				audit.Reset()
				requirePreviewError(t, callTool(t, session, previewUnsubscribeTool, args), errAccessDenied)
				requireNoBridgeTraffic(t, f, connections, "a refused preview")
				const refused = `{"event":"tool_call","tool":"preview_unsubscribe","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"
				if audit.String() != refused {
					t.Fatalf("audit = %q, want %q", audit.String(), refused)
				}
			})
		}

		for name, scopes := range map[string]string{"revoked": "", "unsubscribe dropped": "mail.read,mail.send.messages", "read dropped": "mail.send.unsubscribe"} {
			t.Run(name+" while queued", func(t *testing.T) {
				result, _ := previewAfterWait(t, settings, previewUnsubscribeTool, previewer, scopes, func(f *forwardFixture) map[string]any { return map[string]any{"messageId": f.id} })
				requirePreviewError(t, result, errAccessDenied)
			})
		}

		// HTTP admission, the tool gate and the Bridge worker each check the
		// bearer once. The fourth check follows the header read, and refuses a
		// result and a code the header caused alike.
		for name, header := range map[string]string{
			"result": "List-Unsubscribe: <mailto:leave@list.test>\r\n",
			"code":   "List-Unsubscribe: <https://unsubscribe.list.test/page>\r\n",
			// The read itself refuses this header.
			"read error": "not a field\r\n",
		} {
			t.Run(name+" after the read", func(t *testing.T) {
				f := plainForwardFixture(t)
				f.setHeader(listHeader(header))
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
				requirePreviewError(t, callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id}), errAccessDenied)
				f.requireHeaderPeek(t, 1)
			})
		}

		// The sender sets how long a header takes to parse, so the last check
		// must follow the parsing. That allocates at least once for each entry
		// of this offer, so fewer allocations after the check mean none was left.
		t.Run("checked after parsing", func(t *testing.T) {
			const entries = 9000
			f := newForwardFixture(t, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(65536)})
			f.set(plainStructure("Hello"), "1", "Hello")
			f.setHeader(listHeader("List-Unsubscribe: " + strings.Repeat(strings.Repeat("<a:b>,", 100)+"\r\n ", entries/100) + "<mailto:leave@list.test>\r\n"))
			var armed atomic.Bool
			var checks atomic.Int32
			var checked, returned runtime.MemStats
			session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, func(token string) (owneroauth.BearerAccess, bool) {
				if armed.Load() && checks.Add(1) == 4 {
					runtime.ReadMemStats(&checked)
				}
				return full(token)
			}), previewer, "2026-07-28")
			armed.Store(true)
			result := callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id})
			runtime.ReadMemStats(&returned)
			requireTarget(t, result, "mailto", "list.test")
			if allocations := returned.Mallocs - checked.Mallocs; checks.Load() != 4 || allocations >= entries {
				t.Fatalf("%d bearer checks and %d allocations after the last, want 4 checks and the header already parsed", checks.Load(), allocations)
			}
		})
	})

	t.Run("Offline", func(t *testing.T) {
		// Every lookup through the default resolver, as unsubscribe makes,
		// dials here. Restored last, once the endpoint below is closed.
		var lookups atomic.Int32
		resolver := net.DefaultResolver
		t.Cleanup(func() { net.DefaultResolver = resolver })
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			lookups.Add(1)
			return nil, net.ErrClosed
		}}

		f := plainForwardFixture(t)
		p := newSMTPPeer(t, "", "")
		list := newListServer(t)
		var audit auditLog
		session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), full), previewer, "2026-07-28")
		before := p.stateFiles(t)

		address := list.Listener.Addr().String()
		for _, tc := range []struct{ fields, method, destination string }{
			{"List-Unsubscribe: <mailto:leave@list.test>, <https://unsubscribe.list.test/one-click?token=abc>\r\n" + oneClickPost, "one_click", "unsubscribe.list.test"},
			// This link reaches the list server without a lookup.
			{"List-Unsubscribe: <mailto:leave@list.test>, <https://" + address + "/one-click?token=abc>\r\n" + oneClickPost, "one_click", address},
			{"List-Unsubscribe: <mailto:leave@list.test?subject=SIG>\r\n", "mailto", "list.test"},
		} {
			f.setHeader(listHeader(tc.fields))
			f.resetCommands()
			audit.Reset()
			requireTarget(t, callTool(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id}), tc.method, tc.destination)
			f.requireHeaderPeek(t, 1)
			if want := `{"event":"tool_call","tool":"preview_unsubscribe","outcome":"ok","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
				t.Fatalf("audit = %q, want %q", audit.String(), want)
			}
		}

		// The PEEK names no size, so only a header over a lowered limit shows
		// that the configured one applies.
		const limit = 512
		narrow := newForwardFixture(t, bridge.BoundsPatch{MaxHeaderBytes: bridge.Int(limit)})
		narrow.set(plainStructure("Hello"), "1", "Hello")
		narrowSession := seenClient(t, forwardEndpoint(t, narrow, p.config, nil, full), previewer, "2026-07-28")
		const offer = "List-Unsubscribe: <mailto:leave@list.test>\r\n"
		padding := strings.Repeat("p", limit-len(narrow.mimeFields["HEADER"]+listHeader(offer, "X-Padding: \r\n")))
		narrow.setHeader(listHeader(offer, "X-Padding: "+padding+"\r\n"))
		requireTarget(t, callTool(t, narrowSession, previewUnsubscribeTool, map[string]any{"messageId": narrow.id}), "mailto", "list.test")
		narrow.setHeader(listHeader(offer, "X-Padding: "+padding+"p\r\n"))
		requirePreviewError(t, callTool(t, narrowSession, previewUnsubscribeTool, map[string]any{"messageId": narrow.id}), errBoundsExceeded)

		f.locked(func() {
			if f.seen {
				t.Fatal("a preview marked the message read")
			}
		})
		if lookups.Load() != 0 || list.connections.Load() != 0 || p.connections.Load() != 0 {
			t.Fatalf("previews made %d DNS lookups, %d list and %d SMTP connections", lookups.Load(), list.connections.Load(), p.connections.Load())
		}
		if !maps.Equal(p.stateFiles(t), before) {
			t.Fatal("a preview changed the state directory")
		}

		// The lookup unsubscribe makes is counted, so the zero above means none.
		if _, err := dialPublicTLS(t.Context(), "tcp", "unsubscribe.list.test:443"); err == nil || lookups.Load() == 0 {
			t.Fatalf("a real one-click dial made %d counted lookups: %v", lookups.Load(), err)
		}
	})

	t.Run("Guidance", func(t *testing.T) {
		f := plainForwardFixture(t)
		session := seenClient(t, forwardEndpoint(t, f, newSMTPPeer(t, "", "").config, nil, full), previewer, "2026-07-28")
		// The complete result has no handle, token or approval.
		args := map[string]any{"messageId": f.id}
		f.setHeader(listHeader("List-Unsubscribe: <https://unsubscribe.list.test/one-click>\r\n", oneClickPost))
		requireTarget(t, callTool(t, session, previewUnsubscribeTool, args), "one_click", "unsubscribe.list.test")
		f.setHeader(listHeader("List-Unsubscribe: <mailto:leave@list.test>\r\n"))
		requireTarget(t, callTool(t, session, previewUnsubscribeTool, args), "mailto", "list.test")
	})
}
