//go:build linux || darwin

package mcpserver

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	bolt "go.etcd.io/bbolt"
)

// storedGrants is testdata/stored_grants.json: every record a build of
// ff1a920, the last commit before the narrower organize scopes, left in
// oauth.db after synthetic clients paired, with writes and SMTP on. For each
// scope one client redeemed its code and refreshed once, and another left its
// code unredeemed. Values are the stored bytes; Family names a record's nested
// bucket.
type storedGrants struct {
	Now     time.Time
	Clients []struct{ Scope, Client, Access, Refresh, CodeClient, Code string }
	Records []struct {
		Bucket      string
		Family, Key []byte
		Value       string
	}
}

// open returns a fresh state directory holding exactly the stored records.
func (stored storedGrants) open(t *testing.T) string {
	t.Helper()
	dir := ownerStateDir(t)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := bolt.Open(filepath.Join(dir, "oauth.db"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Update(func(tx *bolt.Tx) error {
		for _, record := range stored.Records {
			bucket, err := tx.CreateBucketIfNotExists([]byte(record.Bucket))
			if err == nil && record.Family != nil {
				bucket, err = bucket.CreateBucketIfNotExists(record.Family)
			}
			if err != nil {
				return err
			}
			if err := bucket.Put(record.Key, []byte(record.Value)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// authorityEndpoint serves adapter at origin with a's real bearer checks and
// write dispatch. Grants name origin, so its host reaches this listener.
func authorityEndpoint(t *testing.T, a *owneroauth.Authority, origin string, settings owneroauth.Settings, adapter *bridge.Adapter, smtp bridge.ForwardConfig, exportDir string) *httptest.Server {
	t.Helper()
	handler, err := NewHTTP(origin, settings, false, adapter, a.DispatchWrite, &smtp, exportDir, nil, nil, 10*time.Second, bridge.Bounds{}, a.Access, a)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	address := server.Listener.Addr().String()
	server.Client().Transport.(*http.Transport).DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	server.URL = "http://" + strings.TrimPrefix(origin, "https://")
	return server
}

// requireWriteCalls makes a valid call to each writer with token, which must
// pass a's dispatch.
func requireWriteCalls(t *testing.T, a *owneroauth.Authority, origin string, settings owneroauth.Settings, token string, writers []string) {
	t.Helper()
	for _, name := range writers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			writeCalls[name](t, func(t *testing.T, adapter *bridge.Adapter, exportDir string) *mcp.ClientSession {
				t.Helper()
				return seenClient(t, authorityEndpoint(t, a, origin, settings, adapter, newSMTPPeer(t, "", "").config, exportDir), token, "2026-07-28")
			})
		})
	}
}

// postToken sends form to a's token endpoint.
func postToken(a *owneroauth.Authority, origin string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, origin+"/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	return w
}

// Grants an earlier build stored keep their scopes and tools across an
// upgrade, a refresh and a restart, and none gains a narrower scope.
func TestStoredGrantsUnchanged(t *testing.T) {
	const origin, redirect = "https://127.0.0.1:8787", "http://127.0.0.1/callback?source=test"
	data, err := os.ReadFile("testdata/stored_grants.json")
	if err != nil {
		t.Fatal(err)
	}
	var stored storedGrants
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}

	// A stored grant to read and send gains preview_forward,
	// preview_reply_all and preview_unsubscribe without pairing again.
	sendReads := append(slices.Clone(readTools), previewForwardTool, previewReplyAllTool, previewUnsubscribeTool)
	tools := map[string][]string{
		"mail.read mail.organize": slices.Concat(readTools, organizeGroup),
		"mail.read mail.send":     slices.Concat(sendReads, sendTools),
		"mail.read mail.draft":    slices.Concat(readTools, []string{createDraftTool, listSenderAddressesTool}),
		"mail.read":               readTools,
	}
	if len(stored.Clients) != len(tools) {
		t.Fatalf("%d stored clients, want %d", len(stored.Clients), len(tools))
	}

	f := draftFixture(t)
	adapter := listingAdapter(t, f, true, aliasSender)
	settings := owneroauth.Defaults()
	settings.SetWrites(bridge.WritesConfig{Enabled: new(true)})
	settings.RemoteForward = true
	settings.Now = func() time.Time { return stored.Now }
	exportDir, dir := newExportDir(t), stored.open(t)

	var a *owneroauth.Authority
	narrower := slices.AppendSeq(slices.Collect(maps.Keys(narrowTools)), maps.Keys(narrowSendTools))
	var server *httptest.Server
	start := func() {
		t.Helper()
		if a, err = owneroauth.Open(dir, origin, settings); err != nil {
			t.Fatal(err)
		}
		server = authorityEndpoint(t, a, origin, settings, adapter, newSMTPPeer(t, "", "").config, exportDir)
	}
	start()
	t.Cleanup(func() { _ = a.Close() })

	requireGrant := func(token, scope string) {
		t.Helper()
		if access, ok := a.Access(token); !ok || strings.Join(access.Scopes, " ") != scope {
			t.Fatalf("bearer has %v, want %q", access.Scopes, scope)
		}
		session := seenClient(t, server, token, "2026-07-28")
		requireCatalog(t, session, tools[scope]...)
		for _, name := range slices.Concat(sendReads, organizeGroup, sendTools) {
			// A granted tool's handler refuses this argument.
			want := errAccessDenied
			if slices.Contains(tools[scope], name) {
				want = errInvalidArgument
			}
			requireToolError(t, callTool(t, session, name, map[string]any{"unknown": true}), want)
		}
		for _, group := range []string{owneroauth.ScopeOrganize, owneroauth.ScopeSend, owneroauth.ScopeDraft} {
			if a.DispatchWrite(group, token, func() {}) != slices.Contains(strings.Fields(scope), group) {
				t.Fatalf("a %q bearer dispatches wrongly under %s", scope, group)
			}
		}
		for _, narrow := range narrower {
			if a.DispatchWrite(narrow, token, func() {}) {
				t.Fatalf("a %q bearer dispatched under %s", scope, narrow)
			}
		}
	}
	// issue exchanges form for tokens with scope, once every narrower scope
	// is refused.
	issue := func(form url.Values, scope string) (access, refresh string) {
		t.Helper()
		for _, narrow := range narrower {
			for _, wider := range []string{narrow, scope + " " + narrow} {
				form.Set("scope", wider)
				if w := postToken(a, origin, form); w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != `{"error":"invalid_scope"}` {
					t.Fatalf("a %q grant asking for %q returned HTTP %d", scope, wider, w.Code)
				}
			}
		}
		form.Del("scope")
		w := postToken(a, origin, form)
		var pair struct {
			Scope   string `json:"scope"`
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pair) != nil || pair.Scope != scope {
			t.Fatalf("a %q grant was issued %q (HTTP %d)", scope, pair.Scope, w.Code)
		}
		return pair.Access, pair.Refresh
	}
	refresh := func(client, token, scope string) (string, string) {
		t.Helper()
		return issue(url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {token}, "resource": {origin + "/mcp"}}, scope)
	}

	for i := range stored.Clients {
		c := &stored.Clients[i]
		requireGrant(c.Access, c.Scope)
		c.Access, c.Refresh = refresh(c.Client, c.Refresh, c.Scope)
		requireGrant(c.Access, c.Scope)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	start()
	for _, c := range stored.Clients {
		requireGrant(c.Access, c.Scope)
		// A valid call to each granted writer passes the authority's dispatch
		// with the bearer refreshed before the restart.
		t.Run(c.Scope, func(t *testing.T) {
			writers := slices.DeleteFunc(slices.Clone(tools[c.Scope]), func(name string) bool { return slices.Contains(sendReads, name) })
			requireWriteCalls(t, a, origin, settings, c.Access, writers)
		})
		access, _ := refresh(c.Client, c.Refresh, c.Scope)
		requireGrant(access, c.Scope)

		access, token := issue(url.Values{
			"grant_type": {"authorization_code"}, "code": {c.Code}, "client_id": {c.CodeClient}, "redirect_uri": {redirect},
			"resource": {origin + "/mcp"}, "code_verifier": {"synthetic.test-verifier-0123456789abcdef0123456789abcdef"},
		}, c.Scope)
		requireGrant(access, c.Scope)
		access, _ = refresh(c.CodeClient, token, c.Scope)
		requireGrant(access, c.Scope)
	}
	f.requireNoBridge(t, "a stored grant's check")
}
