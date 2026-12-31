//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/internal/owneroauth"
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

		// A send held at its SMTP greeting keeps every Bridge connection, so
		// the preview waits in the public read queue while its bearer changes.
		for name, scopes := range map[string]string{"revoked": "", "unsubscribe dropped": "mail.read,mail.send.messages", "read dropped": "mail.send.unsubscribe"} {
			t.Run(name+" while queued", func(t *testing.T) {
				f := plainForwardFixture(t)
				p := newSMTPPeer(t, "", holdGreeting)
				var changed atomic.Bool
				access := func(token string) (owneroauth.BearerAccess, bool) {
					if token == "waiting.test" {
						if token = previewer; changed.Load() {
							token = scopes
						}
					}
					return full(token)
				}
				endpoint := httptest.NewUnstartedServer(nil)
				handler, err := NewHTTP("http://"+endpoint.Listener.Addr().String(), settings, true, f.store.adapter, func(_, _ string, send func()) bool {
					send()
					return true
				}, &p.config, "", nil, nil, 10*time.Second, publicReads, access, http.NotFoundHandler())
				requireForwardSetup(t, err)
				endpoint.Config.Handler = handler
				endpoint.Start()
				t.Cleanup(endpoint.Close)

				sender, waiting := seenClient(t, endpoint, "mail.send", "2026-07-28"), seenClient(t, endpoint, "waiting.test", "2026-07-28")
				sent := startForward(t, sender, f.arguments(false), func() bool { return p.connections.Load() != 0 },
					"the forward did not reach SMTP", "the held forward", "the held forward has no result")
				f.takeLog()
				connections := bridgeConnections(f)
				previewed := startPreview(t, waiting, previewUnsubscribeTool, map[string]any{"messageId": f.id})
				for deadline := time.Now().Add(2 * time.Second); !waitingForLease(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the preview did not wait for a Bridge worker")
					}
				}
				changed.Store(true)
				close(p.hold)
				requireRemoteOutcome(t, sent(), "accepted")
				result := receiveWithin(t, previewed, "the waiting preview")
				if result == nil {
					t.Fatal("the waiting preview has no result")
				}
				requirePreviewError(t, result, errAccessDenied)
				requireNoBridgeTraffic(t, f, connections, "a preview whose bearer changed")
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
		state := func() map[string]string {
			t.Helper()
			files := map[string]string{}
			entries, err := os.ReadDir(p.config.StateDir)
			requireForwardSetup(t, err)
			for _, entry := range entries {
				data, err := os.ReadFile(filepath.Join(p.config.StateDir, entry.Name()))
				requireForwardSetup(t, err)
				files[entry.Name()] = string(data)
			}
			return files
		}
		before := state()
		if before["quota.db"] == "" {
			t.Fatal("the state directory has no quota to compare")
		}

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
		f.locked(func() {
			if f.seen {
				t.Fatal("a preview marked the message read")
			}
		})
		if lookups.Load() != 0 || list.connections.Load() != 0 || p.connections.Load() != 0 {
			t.Fatalf("previews made %d DNS lookups, %d list and %d SMTP connections", lookups.Load(), list.connections.Load(), p.connections.Load())
		}
		if !maps.Equal(state(), before) {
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
		for _, fields := range []string{"List-Unsubscribe: <https://unsubscribe.list.test/one-click>\r\n" + oneClickPost, "List-Unsubscribe: <mailto:leave@list.test>\r\n"} {
			f.setHeader(listHeader(fields))
			var result map[string]json.RawMessage
			callJSON(t, session, previewUnsubscribeTool, map[string]any{"messageId": f.id}, &result)
			if names := slices.Sorted(maps.Keys(result)); !slices.Equal(names, []string{"destination", "method"}) {
				t.Fatalf("result fields = %s, want no handle, token or approval", strings.Join(names, ", "))
			}
		}
	})
}
