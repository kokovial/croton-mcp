//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The fake Tailscale CLI reports a running daemon in the owner's tailnet and
// answers whois from a file, by default the owner's other device.
const (
	uploadTailscale = `#!/bin/sh
cd "${0%/*}"
case "$*" in
  'status --json --peers=false') exec cat status ;;
  'whois --json '*) exec cat whois ;;
  *) exit 2 ;;
esac
`
	uploadStatus  = `{"BackendState":"Running","Self":{"ID":"nodeServer.test"},"CurrentTailnet":{"StableID":"Towner.test"}}`
	ownerWhois    = `{"Node":{"StableID":"nodeLaptop.test","User":7},"UserProfile":{"ID":7}}`
	strangerWhois = `{"Node":{"StableID":"nodeGuest.test","User":8},"UserProfile":{"ID":8}}`
	uploadPath    = "/owner/draft-upload"
)

var uploadTo = []string{"a@example.test", "b@example.test", "c@example.test", "d@example.test"}

// uploadFixture serves the private upload page and the HTTP MCP endpoint
// over one synthetic TLS Bridge and one upload slot. The endpoint's OAuth
// handler is the owner's authority.
type uploadFixture struct {
	*forwardFixture
	uploads  *DraftUploads
	cli      string
	settings owneroauth.Settings
	origin   string // the private HTTPS origin
	private  *httptest.Server
	public   *httptest.Server
}

// newUploadFixture serves the upload page and endpoint over an adapter with
// senders as writes.draftSenders, when any are given.
func newUploadFixture(t *testing.T, senders ...bridge.DraftSender) *uploadFixture {
	t.Helper()
	f := draftFixture(t)
	if senders != nil {
		f.useDraftSenders(t, senders...)
	}
	x := &uploadFixture{forwardFixture: f, uploads: NewDraftUploads(f.store.adapter, []string{owneroauth.UploadPrivatePicker}), cli: t.TempDir()}
	for name, data := range map[string]string{"tailscale": uploadTailscale, "status": uploadStatus, "whois": ownerWhois} {
		x.write(t, name, data)
	}
	x.private = httptest.NewUnstartedServer(nil)
	t.Cleanup(x.private.Close)
	x.origin = "https://" + x.private.Listener.Addr().String()
	x.settings = owneroauth.Defaults()
	x.settings.SetWrites(bridge.WritesConfig{})
	x.settings.Tailnet = owneroauth.Tailnet{Origin: x.origin, CLI: filepath.Join(x.cli, "tailscale"), TailnetID: "Towner.test", Owner: 7}

	x.public = httptest.NewUnstartedServer(nil)
	t.Cleanup(x.public.Close)
	origin := "http://" + x.public.Listener.Addr().String()
	a := x.authority(t, origin, x.settings)
	x.private.Config.Handler = a.PrivateHandler(x.uploads)
	x.private.StartTLS()
	x.public.Config.Handler = x.handler(t, origin, x.uploads, nil, a)
	x.public.Start()
	return x
}

func (x *uploadFixture) write(t *testing.T, name, data string) {
	t.Helper()
	requireForwardSetup(t, os.WriteFile(filepath.Join(x.cli, name), []byte(data), 0700))
}

func (x *uploadFixture) authority(t *testing.T, origin string, settings owneroauth.Settings) *owneroauth.Authority {
	t.Helper()
	a, err := owneroauth.Open(ownerStateDir(t), origin, settings)
	requireForwardSetup(t, err)
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// handler serves HTTP MCP with writes on for the group tokens, over uploads.
// Each write dispatch first asks before, when set, whether the bearer is
// still authorized.
func (x *uploadFixture) handler(t *testing.T, origin string, uploads *DraftUploads, before func() bool, oauth http.Handler) http.Handler {
	t.Helper()
	handler, err := NewHTTP(origin, x.settings, false, x.store.adapter, func(group, token string, send func()) bool {
		grant, ok := authorizeGroupToken(token)
		if before != nil && !before() || !ok || grant.Client == "" || !grant.Scopes.Has(group) {
			return false
		}
		send()
		return true
	}, nil, "", uploads, nil, 10*time.Second, bridge.Bounds{}, authorizeGroupToken, oauth)
	requireForwardSetup(t, err)
	return handler
}

// endpoint serves handler on its own listener, with its own write slot.
func (x *uploadFixture) endpoint(t *testing.T, uploads *DraftUploads, before func() bool) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(nil)
	s.Config.Handler = x.handler(t, "http://"+s.Listener.Addr().String(), uploads, before, http.NotFoundHandler())
	s.Start()
	t.Cleanup(s.Close)
	return s
}

// form is a multipart body holding name and content as the file field,
// then each extra field.
func form(name string, content []byte, extra ...string) (string, []byte) {
	return batchForm([]sentFile{{filename: name, content: content}}, extra...)
}

// batchForm is a multipart body holding each file, in order, as a file
// field, then each extra field.
func batchForm(files []sentFile, extra ...string) (string, []byte) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, f := range files {
		file, _ := writer.CreateFormFile("file", f.filename)
		_, _ = file.Write(f.content)
	}
	for _, field := range extra {
		_ = writer.WriteField(field, "synthetic")
	}
	_ = writer.Close()
	return writer.FormDataContentType(), body.Bytes()
}

// send returns the status and page of r sent by the owner's browser, or zero
// when the connection ended before a response.
func send(t *testing.T, client *http.Client, r *http.Request) (int, string) {
	t.Helper()
	resp, err := client.Do(r)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	page, err := io.ReadAll(resp.Body)
	requireForwardSetup(t, err)
	if resp.StatusCode != http.StatusNotFound && resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatal("the upload page may be stored")
	}
	return resp.StatusCode, string(page)
}

// request builds a request for the private page from the owner's origin.
func (x *uploadFixture) request(t *testing.T, method, contentType string, body io.Reader) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, x.origin+uploadPath, body)
	requireForwardSetup(t, err)
	if method == http.MethodPost {
		r.Header.Set("Origin", x.origin)
		r.Header.Set("Content-Type", contentType)
	}
	return r
}

// upload posts name and content from the owner's device.
func (x *uploadFixture) upload(t *testing.T, name string, content []byte, extra ...string) (int, string) {
	t.Helper()
	return x.uploadBatch(t, []sentFile{{filename: name, content: content}}, extra...)
}

// uploadBatch posts files together from the owner's device.
func (x *uploadFixture) uploadBatch(t *testing.T, files []sentFile, extra ...string) (int, string) {
	t.Helper()
	contentType, body := batchForm(files, extra...)
	return send(t, x.private.Client(), x.request(t, http.MethodPost, contentType, bytes.NewReader(body)))
}

var (
	sharedID     = regexp.MustCompile(`<dt>Upload ID</dt><dd><code class="handle">([^<]+)</code>`)
	sharedName   = regexp.MustCompile(`<dt>Filename</dt><dd><code>([^<]+)</code>`)
	sharedSize   = regexp.MustCompile(`<dt>Decoded size</dt><dd><code>([0-9]+) bytes</code>`)
	sharedDigest = regexp.MustCompile(`<dt>SHA-256</dt><dd><code>([0-9a-f]{64})</code>`)
	sharedExpiry = regexp.MustCompile(`<dt>Expires</dt><dd><code>([^<]+)</code>`)
)

// share uploads name and content as shareBatch does.
func (x *uploadFixture) share(t *testing.T, name string, content []byte) string {
	t.Helper()
	return x.shareBatch(t, []sentFile{{filename: name, content: content}})
}

// shareBatch uploads files together, requires the owner's card to show
// exactly their names, sizes and digests in order, one 15-minute expiry and
// one selectable ID, and returns that ID. Bridge sees nothing but the login
// check.
func (x *uploadFixture) shareBatch(t *testing.T, files []sentFile) string {
	t.Helper()
	started := x.clock()
	status, page := x.uploadBatch(t, files)
	if status != http.StatusOK {
		t.Fatalf("upload returned HTTP %d", status)
	}
	fields := func(pattern *regexp.Regexp, want int) []string {
		t.Helper()
		matches := pattern.FindAllStringSubmatch(page, -1)
		if len(matches) != want {
			t.Fatalf("the owner card shows %s %d times, want %d", pattern, len(matches), want)
		}
		values := make([]string, 0, want)
		for _, match := range matches {
			values = append(values, match[1])
		}
		return values
	}
	names, sizes, digests := fields(sharedName, len(files)), fields(sharedSize, len(files)), fields(sharedDigest, len(files))
	for index, file := range files {
		sum := sha256.Sum256(file.content)
		if names[index] != file.filename || sizes[index] != strconv.Itoa(len(file.content)) || digests[index] != hex.EncodeToString(sum[:]) {
			t.Fatalf("the owner card shows file %d as %q, %s bytes, %s", index, names[index], sizes[index], digests[index])
		}
	}
	expires, err := time.Parse("2006-01-02 15:04:05 UTC", fields(sharedExpiry, 1)[0])
	requireForwardSetup(t, err)
	id := fields(sharedID, 1)[0]
	if expires.Before(started.Add(15*time.Minute).Truncate(time.Second)) || expires.After(x.clock().Add(15*time.Minute)) ||
		!regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`).MatchString(id) || !strings.Contains(page, "not permit sending") {
		t.Fatal("the owner card differs from the upload")
	}
	x.requireNoBridge(t, "an upload")
	return id
}

// clock reads the slot's clock.
func (x *uploadFixture) clock() time.Time {
	x.uploads.mu.Lock()
	defer x.uploads.mu.Unlock()
	return x.uploads.now()
}

// setClock makes the slot read the time as now.
func (x *uploadFixture) setClock(now func() time.Time) {
	x.uploads.mu.Lock()
	defer x.uploads.mu.Unlock()
	x.uploads.now = now
}

// requireEmpty requires the slot to hold no file and no reservation.
func (x *uploadFixture) requireEmpty(t *testing.T, label string) {
	t.Helper()
	x.uploads.mu.Lock()
	defer x.uploads.mu.Unlock()
	if x.uploads.held != nil || x.uploads.reserved {
		t.Fatalf("%s left the upload slot occupied", label)
	}
}

// requireHeld requires the slot to still hold the file id names.
func (x *uploadFixture) requireHeld(t *testing.T, id, label string) {
	t.Helper()
	x.uploads.mu.Lock()
	defer x.uploads.mu.Unlock()
	if x.uploads.held == nil || x.uploads.held.id != id {
		t.Fatalf("%s spent the upload", label)
	}
}

func uploadArgs(id string) map[string]any {
	return map[string]any{"to": uploadTo, "subject": partsSubject, "text": partsText, "uploadId": id}
}

// uploadedReport is the synthetic report.pdf of one upload.
func uploadedReport(index int) []byte {
	return append([]byte("%PDF-1.4\n% synthetic report "+strconv.Itoa(index)+"\n"), exportPayload(4000+index)...)
}

func TestDraftUpload(t *testing.T) {
	// Two mail.organize clients, one after the other, each save a draft
	// from their own upload. Bridge then serves each saved draft back over
	// TLS IMAP with its four To addresses in order and the owner's file
	// under its name, size and digest.
	t.Run("RoundTrip", func(t *testing.T) {
		x := newUploadFixture(t)
		for index, token := range []string{"organize.test", "both.test"} {
			report := uploadedReport(index)
			id := x.share(t, "report.pdf", report)
			session := seenClient(t, x.public, token, "2026-07-28")
			if schema, _ := json.Marshal(listedTool(t, session, createDraftTool).InputSchema); !strings.Contains(string(schema), `"uploadId"`) {
				t.Fatal("upload-enabled create_draft does not advertise uploadId")
			}
			requireRemoteOutcome(t, callTool(t, session, createDraftTool, uploadArgs(id)), "accepted")
			literal, _ := x.requireOneAppend(t)
			x.requireEmpty(t, "a saved draft")

			x.serveSavedDraft(t, literal)
			var found wireSearch
			callJSON(t, x.client, "search_mail", map[string]any{"mailbox": draftsMailbox}, &found)
			if len(found.Results) != 1 {
				t.Fatal("saved draft not found")
			}
			var opened struct {
				Headers struct {
					To string `json:"to"`
				} `json:"headers"`
			}
			callJSON(t, x.client, "get_message", map[string]any{"messageId": found.Results[0].ID}, &opened)
			if opened.Headers.To != strings.Join(uploadTo, ", ") {
				t.Fatalf("reopened To = %q, want all four addresses in order", opened.Headers.To)
			}
			requireFingerprints(t, x.client, found.Results[0].ID, []string{"report.pdf"}, []string{"application/octet-stream"}, report)
			x.takeLog()
		}
	})

	// Only the owner's own device, reaching the private origin's Host with
	// exactly that Origin while writes are on, may upload.
	t.Run("Owner", func(t *testing.T) {
		x := newUploadFixture(t)
		report := uploadedReport(0)
		contentType, body := form("report.pdf", report)
		status, page := send(t, x.private.Client(), x.request(t, http.MethodGet, "", nil))
		if status != http.StatusOK || !strings.Contains(page, `<label for="file">Files to attach</label>`) || !strings.Contains(page, `<input id="file" name="file" type="file" multiple required>`) ||
			!strings.Contains(page, `enctype="multipart/form-data"`) || !strings.Contains(page, "<button>Upload</button>") {
			t.Fatal("the upload page lacks its labelled picker and Upload button")
		}

		beforeUpload, _, _ := strings.Cut(page, "<button>Upload</button>")
		if !strings.Contains(beforeUpload, "18,000,000 bytes") || !strings.Contains(beforeUpload, "24,000,000 bytes") {
			t.Fatal("the upload page lacks its staging and encoded draft limits before Upload")
		}

		refuse := func(label string, want int, r *http.Request, client *http.Client) {
			t.Helper()
			if status, _ := send(t, client, r); status != want {
				t.Fatalf("%s returned HTTP %d, want %d", label, status, want)
			}
			x.requireEmpty(t, label)
			x.requireNoBridge(t, label)
		}
		// The public listener serves no upload route.
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			r, err := http.NewRequestWithContext(t.Context(), method, x.public.URL+uploadPath, bytes.NewReader(body))
			requireForwardSetup(t, err)
			r.Header.Set("Origin", x.public.URL)
			r.Header.Set("Content-Type", contentType)
			refuse("the public "+method, http.StatusNotFound, r, x.public.Client())
		}
		wrongHost := x.request(t, http.MethodPost, contentType, bytes.NewReader(body))
		_, port, _ := net.SplitHostPort(x.private.Listener.Addr().String())
		wrongHost.Host = "croton.test:" + port
		refuse("another Host", http.StatusForbidden, wrongHost, x.private.Client())
		missing := x.request(t, http.MethodPost, contentType, bytes.NewReader(body))
		missing.Header.Del("Origin")
		refuse("a missing Origin", http.StatusForbidden, missing, x.private.Client())
		for _, origin := range []string{"https://sender.test", x.public.URL, strings.Replace(x.origin, "https", "http", 1)} {
			foreign := x.request(t, http.MethodPost, contentType, bytes.NewReader(body))
			foreign.Header.Set("Origin", origin)
			refuse("a foreign Origin", http.StatusForbidden, foreign, x.private.Client())
		}
		twice := x.request(t, http.MethodPost, contentType, bytes.NewReader(body))
		twice.Header.Add("Origin", x.origin)
		refuse("a repeated Origin", http.StatusForbidden, twice, x.private.Client())

		x.write(t, "whois", strangerWhois)
		refuse("another tailnet user's GET", http.StatusForbidden, x.request(t, http.MethodGet, "", nil), x.private.Client())
		refuse("another tailnet user", http.StatusForbidden, x.request(t, http.MethodPost, contentType, bytes.NewReader(body)), x.private.Client())
		x.write(t, "whois", ownerWhois)

		// With writes off, the private listener serves no upload route.
		off := x.settings
		off.SetWrites(bridge.WritesConfig{Enabled: new(false)})
		closed := httptest.NewUnstartedServer(nil)
		t.Cleanup(closed.Close)
		off.Tailnet.Origin = "https://" + closed.Listener.Addr().String()
		closed.Config.Handler = x.authority(t, x.public.URL, off).PrivateHandler(x.uploads)
		closed.StartTLS()
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			r, err := http.NewRequestWithContext(t.Context(), method, closed.URL+uploadPath, bytes.NewReader(body))
			requireForwardSetup(t, err)
			r.Header.Set("Origin", off.Tailnet.Origin)
			r.Header.Set("Content-Type", contentType)
			refuse("disabled writes", http.StatusNotFound, r, closed.Client())
		}

		x.share(t, "report.pdf", report)
	})

	// A nonempty file under a safe basename fills a free slot. Invalid
	// names and fields keep nothing.
	t.Run("Bounds", func(t *testing.T) {
		x := newUploadFixture(t)
		exact := exportPayload(10)
		id := x.share(t, "exact.bin", exact)
		if status, _ := x.upload(t, "other.bin", exportPayload(10)); status != http.StatusConflict {
			t.Fatalf("an occupied slot returned HTTP %d", status)
		}
		x.requireNoBridge(t, "a refused second upload")
		x.requireHeldBatch(t, id, []sentFile{{content: exact}})

		refuse := func(label string, status int) {
			t.Helper()
			if status != http.StatusBadRequest {
				t.Fatalf("%s returned HTTP %d, want %d", label, status, http.StatusBadRequest)
			}
			x.requireEmpty(t, label)
			x.requireNoBridge(t, label)
		}

		status, _ := x.upload(t, "empty.bin", nil)
		refuse("an empty file", status)
		for _, name := range []string{"../report.pdf", "dir/report.pdf", `dir\report.pdf`, ".report.pdf", "-report.pdf", "report pdf", "rapport-é.pdf", "report.pdf\x00", strings.Repeat("a", 101), ""} {
			status, _ := x.upload(t, name, exportPayload(10))
			refuse(fmt.Sprintf("the name %q", name), status)
		}
		status, _ = x.upload(t, "report.pdf", exportPayload(10), "note")
		refuse("a second part", status)
		status, _ = send(t, x.private.Client(), x.request(t, http.MethodPost, "application/octet-stream", bytes.NewReader(exportPayload(10))))
		refuse("a bare body", status)

		// The longest safe name is 100 characters.
		x.share(t, "a"+strings.Repeat("b", 98)+".", exportPayload(1))
	})

	// The file is bound to the Bridge login and session it was uploaded
	// under, not to any bearer, and only an upload-enabled HTTP create_draft
	// with a mail.organize grant takes it.
	t.Run("Binding", func(t *testing.T) {
		x := newUploadFixture(t)
		id := x.share(t, "report.pdf", uploadedReport(0))
		organize := seenClient(t, x.public, "organize.test", "2026-07-28")

		requireToolError(t, callTool(t, seenClient(t, x.public, "reader.test", "2026-07-28"), createDraftTool, uploadArgs(id)), errAccessDenied)
		local := connectTestClient(t, Options{Mail: x.store.adapter, Forward: x.store, Writes: true})
		if schema, _ := json.Marshal(listedTool(t, local, createDraftTool).InputSchema); strings.Contains(string(schema), "uploadId") {
			t.Fatal("stdio create_draft advertises uploadId")
		}
		requireToolError(t, callTool(t, local, createDraftTool, uploadArgs(id)), errInvalidArgument)
		with := func(change func(map[string]any)) map[string]any {
			args := uploadArgs(id)
			change(args)
			return args
		}
		for _, args := range []map[string]any{
			with(func(args map[string]any) { args["messageId"], args["partIds"] = x.id, []string{x.id} }),
			with(func(args map[string]any) { args["messageId"] = x.id }),
			with(func(args map[string]any) { args["partIds"] = []string{x.id} }),
			with(func(args map[string]any) { args["uploadId"] = id + "A" }),
			with(func(args map[string]any) { args["uploadId"] = id[:21] }),
			with(func(args map[string]any) { args["uploadId"] = id + "==" }),
			with(func(args map[string]any) { args["uploadId"] = "" }),
			with(func(args map[string]any) { args["uploadId"] = nil }),
			with(func(args map[string]any) { args["uploadId"] = []string{id} }),
			with(func(args map[string]any) { args["UploadId"] = id; delete(args, "uploadId") }),
		} {
			requireToolError(t, callTool(t, organize, createDraftTool, args), errInvalidArgument)
		}
		x.requireNoBridge(t, "a refused redemption")
		x.requireHeld(t, id, "a refused redemption")

		// A bearer revoked by its write dispatch saves nothing.
		revoked := seenClient(t, x.endpoint(t, x.uploads, func() bool { return false }), "organize.test", "2026-07-28")
		requireToolError(t, callTool(t, revoked, createDraftTool, uploadArgs(id)), errAccessDenied)
		x.requireNoAppend(t, []string{`LIST "" "*"`})
		x.requireEmpty(t, "a revoked redemption")

		// A file outlives neither its session nor its process nor its 15
		// minutes.
		id = x.share(t, "report.pdf", uploadedReport(1))
		_, closed, err := x.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		x.locked(func() { x.conn.Close() })
		waitFor(t, closed, "the Bridge client closing its session")
		requireToolError(t, callTool(t, organize, createDraftTool, uploadArgs(id)), errNotFound)
		x.requireNoBridge(t, "a redemption after reconnecting")
		x.requireEmpty(t, "a reconnect")

		id = x.share(t, "report.pdf", uploadedReport(2))
		restarted := seenClient(t, x.endpoint(t, NewDraftUploads(x.store.adapter, x.uploads.routes), nil), "organize.test", "2026-07-28")
		requireToolError(t, callTool(t, restarted, createDraftTool, uploadArgs(id)), errNotFound)
		x.requireNoBridge(t, "a redemption after a restart")

		x.uploads.take(id, x.store.adapter, nil, nil)

		// Under a frozen clock, a file uploaded at uploaded saves a draft
		// until just before 15 minutes have passed, and not at 15 minutes.
		uploaded := time.Now()
		x.setClock(func() time.Time { return uploaded })
		id = x.share(t, "report.pdf", uploadedReport(4))
		x.setClock(func() time.Time { return uploaded.Add(15*time.Minute - time.Nanosecond) })
		requireRemoteOutcome(t, callTool(t, organize, createDraftTool, uploadArgs(id)), "accepted")
		x.requireOneAppend(t)
		x.setClock(func() time.Time { return uploaded })
		id = x.share(t, "report.pdf", uploadedReport(5))
		x.setClock(func() time.Time { return uploaded.Add(15 * time.Minute) })
		requireToolError(t, callTool(t, organize, createDraftTool, uploadArgs(id)), errNotFound)
		x.requireNoBridge(t, "an expired redemption")
		x.requireEmpty(t, "an expired redemption")
		x.setClock(time.Now)

		// A login change after the file is taken, before the APPEND
		// starts, saves nothing.
		id = x.share(t, "report.pdf", uploadedReport(3))
		_, closing, err := x.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		x.takeLog()
		switched := seenClient(t, x.endpoint(t, x.uploads, func() bool {
			x.login(t, "other@bridge.test")
			x.locked(func() { x.conn.Close() })
			<-closing
			return true
		}), "organize.test", "2026-07-28")
		requireToolError(t, callTool(t, switched, createDraftTool, uploadArgs(id)), errUnavailable)
		x.requireNoAppend(t, []string{`LIST "" "*"`})
		x.requireEmpty(t, "a redemption across a login change")

		// A session that closes once the APPEND starts, before its final
		// byte, saves nothing either.
		id = x.share(t, "report.pdf", uploadedReport(6))
		_, closing, err = x.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)
		x.takeLog()
		dispatches := 0
		dropped := seenClient(t, x.endpoint(t, x.uploads, func() bool {
			if dispatches++; dispatches == 2 {
				x.locked(func() { x.conn.Close() })
				<-closing
			}
			return true
		}), "organize.test", "2026-07-28")
		requireToolError(t, callTool(t, dropped, createDraftTool, uploadArgs(id)), errUnavailable)
		x.requireIncompleteAppend(t)
		x.requireEmpty(t, "a redemption across a closed session")
	})
}

// uploadBatch is n synthetic files, in the order the owner picks them, as
// any draft or message carries them.
func uploadBatch(n int) []sentFile {
	names := []string{"report.pdf", "notes.txt", "photo.jpg"}
	files := make([]sentFile, n)
	for index := range n {
		files[index] = sentFile{names[index], "application/octet-stream", uploadedReport(index)}
	}
	return files
}

// stageBatch keeps files in the free slot, as every upload route does, and
// returns their upload ID.
func stageBatch(t *testing.T, uploads *DraftUploads, files []sentFile) string {
	t.Helper()
	names, contents := make([]string, len(files)), make([][]byte, len(files))
	for index, file := range files {
		names[index], contents[index] = file.filename, file.content
	}
	if !uploads.Reserve() {
		t.Fatal("the upload slot is occupied")
	}
	upload, ok := uploads.Keep(t.Context(), names, contents, nil)
	if !ok {
		t.Fatal("the upload was refused")
	}
	return upload.ID
}

// requireHeldBatch takes the batch id names and requires it to hold
// exactly the contents of files, in order.
func (x *uploadFixture) requireHeldBatch(t *testing.T, id string, files []sentFile) {
	t.Helper()
	held, _, code := x.uploads.take(id, x.store.adapter, nil, nil)
	if code != "" || !slices.EqualFunc(held.contents, files, func(content []byte, file sentFile) bool { return bytes.Equal(content, file.content) }) {
		t.Fatal("the slot holds other files than the upload")
	}
}

func TestDraftUploadBatch(t *testing.T) {
	// The card wraps long names and digests within it.
	t.Run("Receipt", func(t *testing.T) {
		x := newUploadFixture(t)
		long := []sentFile{{filename: strings.Repeat("n", 96) + ".pdf", content: exportPayload(1)}, {filename: "b.bin", content: exportPayload(2)}}
		status, page := x.uploadBatch(t, long)
		id := sharedID.FindStringSubmatch(page)
		if status != http.StatusOK || id == nil || !strings.Contains(page, "<code>"+long[0].filename+"</code>") ||
			!strings.Contains(page, "code { font-family: ui-monospace, monospace; overflow-wrap: anywhere; }") {
			t.Fatal("the card does not wrap long names and digests")
		}
		x.requireHeldBatch(t, id[1], long)
	})

	// Three files and four To addresses saved by one HTTP create_draft are
	// sent by exactly that send_draft approval, and by no shorter one.
	t.Run("Submit", func(t *testing.T) {
		x := newUploadFixture(t)
		files := uploadBatch(3)
		id := x.shareBatch(t, files)
		requireRemoteOutcome(t, callTool(t, seenClient(t, x.public, "organize.test", "2026-07-28"), createDraftTool, uploadArgs(id)), "accepted")
		literal, _ := x.requireOneAppend(t)
		requireFiles(t, requireComposedParts(t, literal, uploadTo...), files)
		x.requireEmpty(t, "a saved batch")

		x.serveSavedDraft(t, literal)
		var found wireSearch
		callJSON(t, x.client, "search_mail", map[string]any{"mailbox": draftsMailbox}, &found)
		if len(found.Results) != 1 {
			t.Fatal("saved draft not found")
		}
		draft := found.Results[0].ID
		p := newSMTPPeer(t, "", "")
		session := seenClient(t, forwardEndpoint(t, x.forwardFixture, p.config, nil, authorizeGroupToken), "all.test", "2026-07-28")
		listed := listFingerprints(t, session, draft)
		if len(listed) != 3 {
			t.Fatalf("%d files listed, want 3", len(listed))
		}
		approve := func(files []map[string]any) map[string]any {
			args := sendPartsArgs(draft, files)
			args["to"] = uploadTo
			return args
		}
		x.takeLog()
		requireToolError(t, callTool(t, session, sendDraftTool, approve(listed[:2])), errInvalidArgument)
		requireNoSMTP(t, p, "a two-file approval")

		requireRemoteOutcome(t, callTool(t, session, sendDraftTool, approve(listed)), "accepted")
		requireFiles(t, requireSentParts(t, <-p.deliveries, uploadTo...), files)
		time.Sleep(100 * time.Millisecond)
		if p.connections.Load() != 1 || p.data.Load() != 1 || len(p.deliveries) != 0 {
			t.Fatal("expected exactly one SMTP transaction")
		}
		x.requireNoWrite(t)
	})

	// partMetadata names only mail parts: beside an uploadId it is refused
	// before the batch is taken, which then saves as before.
	t.Run("Metadata", func(t *testing.T) {
		x := newUploadFixture(t)
		files := uploadBatch(2)
		id := x.shareBatch(t, files)
		session := seenClient(t, x.public, "organize.test", "2026-07-28")
		args := uploadArgs(id)
		args["partMetadata"] = []map[string]any{{"partId": id, "filename": "report.pdf", "contentType": "application/pdf"}}
		requireToolError(t, callTool(t, session, createDraftTool, args), errInvalidArgument)
		x.requireHeld(t, id, "partMetadata beside an uploadId")
		x.requireNoBridge(t, "partMetadata beside an uploadId")

		requireRemoteOutcome(t, callTool(t, session, createDraftTool, uploadArgs(id)), "accepted")
		literal, _ := x.requireOneAppend(t)
		requireFiles(t, requireComposedParts(t, literal, uploadTo...), files)
		x.requireEmpty(t, "a saved batch")
	})

	// A bad later name or another field keeps no file, and the next
	// upload still succeeds.
	t.Run("Bounds", func(t *testing.T) {
		x := newUploadFixture(t)
		refuse := func(label string, status int) {
			t.Helper()
			if status != http.StatusBadRequest {
				t.Fatalf("%s returned HTTP %d, want %d", label, status, http.StatusBadRequest)
			}
			x.requireEmpty(t, label)
			x.requireNoBridge(t, label)
			next := uploadBatch(2)
			x.requireHeldBatch(t, x.shareBatch(t, next), next)
		}

		bad := uploadBatch(2)
		bad[1].filename = "../bad.bin"
		status, _ := x.uploadBatch(t, bad)
		refuse("an unsafe later name", status)
		var other bytes.Buffer
		writer := multipart.NewWriter(&other)
		for _, field := range []string{"file", "attachment"} {
			file, err := writer.CreateFormFile(field, "a.bin")
			requireForwardSetup(t, err)
			_, err = file.Write(exportPayload(10))
			requireForwardSetup(t, err)
		}
		requireForwardSetup(t, writer.Close())
		status, _ = send(t, x.private.Client(), x.request(t, http.MethodPost, writer.FormDataContentType(), &other))
		refuse("a later file under another field", status)
	})

	// Taking a batch is atomic and comes before the APPEND, so racing calls
	// save every file at most once, and an unconfirmed save is never
	// replayed.
	t.Run("Once", func(t *testing.T) {
		x := newUploadFixture(t)
		files := uploadBatch(3)
		id := x.shareBatch(t, files)
		taken := make(chan bool, 8)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				_, _, code := x.uploads.take(id, x.store.adapter, nil, nil)
				taken <- code == ""
			})
		}
		wg.Wait()
		close(taken)
		wins := 0
		for ok := range taken {
			if ok {
				wins++
			}
		}
		if wins != 1 {
			t.Fatalf("%d racing takes won, want 1", wins)
		}

		// Three listeners, each with its own write slot, race to redeem one
		// batch: one saves it and the others are refused before Bridge.
		id = x.shareBatch(t, files)
		sessions := []*mcp.ClientSession{
			seenClient(t, x.public, "organize.test", "2026-07-28"),
			seenClient(t, x.endpoint(t, x.uploads, nil), "both.test", "2026-07-28"),
			seenClient(t, x.endpoint(t, x.uploads, nil), "all.test", "2026-07-28"),
		}
		texts := make([]string, len(sessions))
		start := make(chan struct{})
		for index, session := range sessions {
			wg.Go(func() {
				<-start
				result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: createDraftTool, Arguments: uploadArgs(id)})
				if err == nil && len(result.Content) == 1 {
					texts[index] = result.Content[0].(*mcp.TextContent).Text
				}
			})
		}
		close(start)
		wg.Wait()
		slices.Sort(texts)
		if !slices.Equal(texts, []string{`{"error":{"code":"not_found"}}`, `{"error":{"code":"not_found"}}`, `{"outcome":"accepted"}`}) {
			t.Fatalf("racing redemptions = %q, want one accepted and two not_found", texts)
		}
		literal, _ := x.requireOneAppend(t)
		requireFiles(t, requireComposedParts(t, literal, uploadTo...), files)
		x.requireEmpty(t, "racing redemptions")

		// A save whose completion is lost is unknown, and the batch is gone.
		id = x.shareBatch(t, files)
		x.locked(func() { x.appendReply = "drop" })
		session := sessions[0]
		requireRemoteOutcome(t, callTool(t, session, createDraftTool, uploadArgs(id)), "unknown")
		_, appended := x.takeLog()
		if len(appended) != 1 {
			t.Fatalf("%d complete APPENDs, want 1", len(appended))
		}
		requireFiles(t, requireComposedParts(t, appended[0], uploadTo...), files)
		x.locked(func() { x.appendReply = "" })
		requireToolError(t, callTool(t, session, createDraftTool, uploadArgs(id)), errNotFound)
		x.requireNoBridge(t, "a retry after an unknown save")
		x.requireEmpty(t, "an unknown save")
	})

	// edit_draft takes a batch only for a caller that may also create a draft,
	// checked before the take and as each command is dispatched.
	t.Run("EditAuthority", func(t *testing.T) {
		f, draft := editDraftFixture(t, true)
		f.setDraftParts("Hello", filePart("report.pdf", "application/pdf", uploadedReport(0)))
		x := &uploadFixture{forwardFixture: f, uploads: NewDraftUploads(f.store.adapter, nil)}
		const replaces, writes = "mail.read,mail.organize.replace_drafts", "mail.organize.replace_drafts,mail.draft"
		// Bearer checks past the first passes, when it is not negative, see
		// only the grants narrowed names.
		var narrowed atomic.Value
		var passes, checks atomic.Int32
		// Once late is set the slot's clock reads past a batch's expiry, and
		// once ended is set a paired Mac's grant is gone. The next bearer check
		// runs lapse.
		var late, ended atomic.Bool
		var lapse atomic.Pointer[func()]
		narrow := func(left string, after int32) {
			narrowed.Store(left)
			checks.Store(0)
			passes.Store(after)
		}
		narrow("", -1)
		settings := owneroauth.Settings{RemoteWrites: true}
		access := func(token string) (owneroauth.BearerAccess, bool) {
			if during := lapse.Swap(nil); during != nil {
				(*during)()
			}
			if after := passes.Load(); checks.Add(1) > after && after >= 0 {
				token = narrowed.Load().(string)
			}
			return grantAccess(settings)(token)
		}
		var audit auditLog
		server := httpEndpoint(t, f.store.adapter, settings, nil, "", x.uploads, audit.Auditor(), access, 10*time.Second)
		editor, writer, both := seenClient(t, server, replaces, "2026-07-28"), seenClient(t, server, writes, "2026-07-28"), seenClient(t, server, "mail.read,"+writes, "2026-07-28")
		files := uploadBatch(2)
		staged := func(id string) map[string]any {
			args := editPartsArgs(draft)
			args["text"], args["uploadId"] = partsText, id
			return args
		}
		receipt := func(id string) map[string]any {
			args := staged(id)
			args["returnId"] = true
			return args
		}

		id := stageBatch(t, x.uploads, files)
		for label, refuse := range map[string]func() *mcp.CallToolResult{
			"an edit-only caller":            func() *mcp.CallToolResult { return callTool(t, editor, editDraftTool, staged(id)) },
			"returnId without read access":   func() *mcp.CallToolResult { return callTool(t, writer, editDraftTool, receipt(id)) },
			"returnId from an edit-only one": func() *mcp.CallToolResult { return callTool(t, editor, editDraftTool, receipt(id)) },
		} {
			audit.Reset()
			requireToolError(t, refuse(), errAccessDenied)
			if want := `{"event":"tool_call","tool":"edit_draft","outcome":"error","code":"access_denied","client_id":"n","client_name":""}` + "\n"; audit.String() != want {
				t.Fatalf("audit = %q, want %q", audit.String(), want)
			}
			x.requireHeld(t, id, label)
			x.requireNoBridge(t, label)
		}

		// The refused batch still works once, and an edit-only caller is
		// refused without waiting on the write slot.
		var contended *mcp.CallToolResult
		f.locked(func() {
			f.afterAppend = func() {
				contended, _ = editor.CallTool(context.Background(), &mcp.CallToolParams{Name: editDraftTool, Arguments: staged(id)})
			}
		})
		requireEditReceipt(t, callTool(t, both, editDraftTool, receipt(id)), bridge.OutcomeApplied, "")
		f.locked(func() { f.afterAppend = nil })
		requireToolError(t, contended, errAccessDenied)
		requireFiles(t, requireComposedParts(t, x.requireEditParts(t, x.stagedDraftReads(), x.editMoved()...)), files)
		requireToolError(t, callTool(t, both, editDraftTool, receipt(id)), errNotFound)
		x.requireNoBridge(t, "a replay")

		// Expiry, a closed session and another login each end a batch.
		id = stageBatch(t, x.uploads, files)
		x.setClock(func() time.Time { return time.Now().Add(draftUploadLifetime) })
		requireToolError(t, callTool(t, writer, editDraftTool, staged(id)), errNotFound)
		x.requireNoBridge(t, "an expired batch")
		x.setClock(time.Now)
		for _, login := range []string{forwardLogin, draftAlias, forwardLogin} {
			id = stageBatch(t, x.uploads, files)
			f.login(t, login)
			_, closed, err := f.store.adapter.Sender(t.Context())
			requireForwardSetup(t, err)
			f.locked(func() { f.conn.Close() })
			waitFor(t, closed, "the Bridge client closing its session")
			requireToolError(t, callTool(t, writer, editDraftTool, staged(id)), errNotFound)
			x.requireNoBridge(t, "a batch of a closed session")
			_, _, err = f.store.adapter.Sender(t.Context())
			requireForwardSetup(t, err)
		}
		// The first draft ID predates those logins, which a live batch
		// survives. The search below reaches Bridge, so check this first.
		id = stageBatch(t, x.uploads, files)
		requireToolError(t, callTool(t, writer, editDraftTool, staged(id)), errStaleID)
		x.requireNoBridge(t, "a draft ID of an earlier login")
		draft = x.draftID(t, f.client)
		requireEdit(t, callTool(t, writer, editDraftTool, staged(id)), "accepted", bridge.OutcomeApplied, "")
		x.takeLog()

		// So does another login as the batch is taken, before the APPEND or
		// before its final byte: nothing is saved from it.
		for at, want := range []string{errNotFound, errUnavailable, errUnavailable} {
			id = stageBatch(t, x.uploads, files)
			_, closing, err := f.store.adapter.Sender(t.Context())
			requireForwardSetup(t, err)
			dispatches := 0
			switched := seenClient(t, x.endpoint(t, x.uploads, func() bool {
				if dispatches++; dispatches == at+1 {
					f.login(t, draftAlias)
					f.locked(func() { f.conn.Close() })
					<-closing
				}
				return true
			}), "organize.test", "2026-07-28")
			requireToolError(t, callTool(t, switched, editDraftTool, staged(id)), want)
			if _, appended := x.takeLog(); len(appended) != 0 || dispatches != at+1 {
				t.Fatalf("a login change at dispatch %d saved %d drafts after %d", at+1, len(appended), dispatches)
			}
			x.requireEmpty(t, "an edit across a login change")
			f.login(t, forwardLogin)
		}

		// Checking that a paired Mac's batch is live takes time, and so does
		// checking the bearer. A bearer that loses a grant or expires meanwhile
		// leaves the batch to a caller that still holds both. A batch whose own
		// grant or time ends during any of those checks is gone.
		x.setClock(func() time.Time {
			if late.Load() {
				return time.Now().Add(draftUploadLifetime)
			}
			return time.Now()
		})
		loses := func(left string) func() { return func() { narrow(left, 0) } }
		revoked, expired := func() { ended.Store(true) }, func() { late.Store(true) }
		for _, tc := range []struct {
			// lookup is the liveness check that lapses, or that the lapsing
			// bearer check follows: Keep looks once, then the edit before it
			// checks the files and twice as it takes them.
			lookup int
			bearer bool
			lapses func()
			want   string
		}{
			{3, false, loses(replaces), errAccessDenied},
			{3, false, loses("mail.read,mail.draft"), errAccessDenied},
			{3, false, loses(""), errAccessDenied},
			{3, false, revoked, errNotFound},
			{3, false, expired, errNotFound},
			{3, true, revoked, errNotFound},
			{3, true, expired, errNotFound},
			{4, false, revoked, errNotFound},
			{4, false, expired, errNotFound},
		} {
			lookups := 0
			if !x.uploads.Reserve() {
				t.Fatal("the upload slot is occupied")
			}
			upload, ok := x.uploads.Keep(t.Context(), []string{"paired.bin"}, [][]byte{exportPayload(100)}, func() bool {
				if lookups++; lookups == tc.lookup {
					if tc.bearer {
						lapse.Store(&tc.lapses)
					} else {
						tc.lapses()
					}
				}
				return !ended.Load()
			})
			if !ok {
				t.Fatal("the upload was refused")
			}
			requireToolError(t, callTool(t, writer, editDraftTool, staged(upload.ID)), tc.want)
			narrow("", -1)
			late.Store(false)
			ended.Store(false)
			x.requireNoBridge(t, "a lapse before the take")
			if tc.want == errNotFound {
				x.requireEmpty(t, "a batch whose grant or time ended")
				continue
			}
			requireEdit(t, callTool(t, writer, editDraftTool, staged(upload.ID)), "accepted", bridge.OutcomeApplied, "")
			x.takeLog()
		}

		// A caller that loses either grant is refused by the next check,
		// wherever that falls. Until the APPEND completes nothing is saved,
		// and after it only the MOVE is withheld.
		for _, left := range []string{replaces, "mail.read,mail.draft"} {
			kept, spent, partial := 0, 0, 0
			for after := int32(2); ; after++ {
				id = stageBatch(t, x.uploads, files)
				narrow(left, after)
				result := callTool(t, writer, editDraftTool, staged(id))
				narrow("", -1)
				log, appended := x.takeLog()
				moved := slices.ContainsFunc(log, func(c sessionCommand) bool { return strings.HasPrefix(c.command, "UID MOVE") })
				if moved {
					requireEdit(t, result, "accepted", bridge.OutcomeApplied, "")
					break
				}
				if len(appended) != 0 {
					requireEdit(t, result, "accepted", bridge.OutcomeNotAttempted, errAccessDenied)
					partial++
					continue
				}
				requireToolError(t, result, errAccessDenied)
				if _, _, code := x.uploads.take(id, f.store.adapter, nil, nil); code == "" {
					if spent != 0 || len(log) != 0 {
						t.Fatalf("with %s left after %d checks, a started edit kept the batch", left, after)
					}
					kept++
				} else {
					spent++
				}
			}
			if kept == 0 || spent == 0 || partial == 0 {
				t.Fatalf("losing all but %s kept %d batches, spent %d and stopped %d moves", left, kept, spent, partial)
			}
		}
		if strings.Contains(audit.String(), id) || strings.Contains(audit.String(), draft) || strings.Contains(audit.String(), files[0].filename) {
			t.Fatal("audit carried an identifier or filename")
		}
	})

	// A call that runs out of time or is canceled while the grants are checked
	// leaves the batch for a retry.
	t.Run("EditDeadline", func(t *testing.T) {
		f, draft := editDraftFixture(t, true)
		x := &uploadFixture{forwardFixture: f, uploads: NewDraftUploads(f.store.adapter, nil)}
		for _, tc := range []struct {
			bearer bool
			want   string
		}{{false, errTimedOut}, {true, errTimedOut}, {false, errCanceled}, {true, errCanceled}} {
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			ends := func() {
				if tc.want == errCanceled {
					cancel()
				}
				<-ctx.Done()
			}
			// The third liveness check and bearer check are the first of each
			// as the batch is taken.
			lookups, checks := 0, 0
			if !x.uploads.Reserve() {
				t.Fatal("the upload slot is occupied")
			}
			upload, ok := x.uploads.Keep(t.Context(), []string{"paired.bin"}, [][]byte{exportPayload(100)}, func() bool {
				if lookups++; !tc.bearer && lookups == 3 {
					ends()
				}
				return true
			})
			if !ok {
				t.Fatal("the upload was refused")
			}
			call := context.WithValue(ctx, callerToolsKey{}, func() func(string) bool {
				if checks++; tc.bearer && checks == 3 {
					ends()
				}
				return func(string) bool { return true }
			})
			args := editPartsArgs(draft)
			args["text"], args["uploadId"] = partsText, upload.ID
			encoded, err := json.Marshal(args)
			requireForwardSetup(t, err)
			requireToolError(t, editDraft(call, f.store.adapter, x.uploads, encoded, nil), tc.want)
			cancel()
			if lookups < 3 || checks < 3 {
				t.Fatalf("the call ended after %d liveness and %d bearer checks, before the take", lookups, checks)
			}
			x.requireNoBridge(t, "a call that ended before the take")
			x.requireHeld(t, upload.ID, "a call that ended before the take")
			requireEdit(t, editDraft(t.Context(), f.store.adapter, x.uploads, encoded, nil), "accepted", bridge.OutcomeApplied, "")
			x.takeLog()
		}
	})

	// With two sessions, another login can become current on one while the
	// batch's own stays open on the other. The edit is refused and gives up the
	// slot, as no call can use the batch again.
	t.Run("EditOldLogin", func(t *testing.T) {
		f := newForwardFixture(t, bridge.BoundsPatch{ReadSessions: bridge.Int(2)})
		x := &uploadFixture{forwardFixture: f, uploads: NewDraftUploads(f.store.adapter, nil), settings: owneroauth.Settings{RemoteWrites: true}}
		session := seenClient(t, x.endpoint(t, x.uploads, nil), "organize.test", "2026-07-28")
		id := stageBatch(t, x.uploads, uploadBatch(1))
		_, bound, err := f.store.adapter.Sender(t.Context())
		requireForwardSetup(t, err)

		// The outer lease keeps the batch's session busy and sends nothing, so
		// the inner one logs in on the other.
		_, _, _ = f.store.adapter.Sender(bridge.WithReadAdmission(t.Context(), func() bool {
			f.login(t, draftAlias)
			login, _, err := f.store.adapter.Sender(t.Context())
			if err != nil || login != draftAlias {
				t.Errorf("the second session's login = %q, %v", login, err)
			}
			return false
		}))
		x.takeLog()
		x.requireHeld(t, id, "a login on the other session")
		args := editPartsArgs(f.id)
		args["text"], args["uploadId"] = partsText, id
		requireToolError(t, callTool(t, session, editDraftTool, args), errUnavailable)
		x.requireNoBridge(t, "a batch of an earlier login")
		x.requireEmpty(t, "a batch of an earlier login")
		select {
		case <-bound:
			t.Fatal("the batch's session closed, so its login was not what ended it")
		default:
		}
	})

	// Every caller offered edit_draft where files can be staged sees uploadId
	// and what it needs. Nowhere else is it a field.
	t.Run("EditDiscovery", func(t *testing.T) {
		f, draft := editDraftFixture(t, true)
		settings := owneroauth.Settings{RemoteWrites: true}
		staging := httpEndpoint(t, f.store.adapter, settings, nil, "", NewDraftUploads(f.store.adapter, nil), nil, grantAccess(settings), 10*time.Second)
		plain := httpEndpoint(t, f.store.adapter, settings, nil, "", nil, nil, grantAccess(settings), 10*time.Second)
		advertised := func(session *mcp.ClientSession) (bool, string) {
			t.Helper()
			tool := listedTool(t, session, editDraftTool)
			schema, err := json.Marshal(tool.InputSchema)
			requireForwardSetup(t, err)
			return strings.Contains(string(schema), `"uploadId"`), tool.Description
		}
		for _, token := range []string{"mail.organize.replace_drafts", "mail.read,mail.organize"} {
			if listed, description := advertised(seenClient(t, staging, token, "2026-07-28")); !listed || !strings.Contains(description, "It needs both the edit_draft and the create_draft grant") {
				t.Fatalf("with staging, edit_draft for %s does not advertise uploadId and both grants", token)
			}
		}

		args := editPartsArgs(draft)
		args["uploadId"] = strings.Repeat("A", draftUploadIDLength)
		for label, session := range map[string]*mcp.ClientSession{
			"stdio":               organizeStdio(t, f.store.adapter, nil),
			"HTTP":                seenClient(t, plain, "mail.read,mail.organize", "2026-07-28"),
			"an edit-only caller": seenClient(t, plain, "mail.organize.replace_drafts", "2026-07-28"),
		} {
			if listed, description := advertised(session); listed || strings.Contains(description, "uploadId") {
				t.Fatalf("without staging, edit_draft over %s advertises uploadId", label)
			}
			for _, returnID := range []bool{false, true} {
				args["returnId"] = returnID
				requireToolError(t, callTool(t, session, editDraftTool, args), errInvalidArgument)
			}
			f.requireNoBridge(t, "uploadId without staging")
		}
	})
}

// pngBytes is a valid synthetic PNG of width by height pixels.
func pngBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	var encoded bytes.Buffer
	requireForwardSetup(t, png.Encode(&encoded, image.NewPaletted(image.Rect(0, 0, width, height), color.Palette{color.Black, color.White})))
	return encoded.Bytes()
}

// pngBatch is a valid PNG, text and a valid PNG with an uppercase suffix, as
// a draft or message carries them, not in alphabetical order.
func pngBatch(t *testing.T) []sentFile {
	t.Helper()
	return []sentFile{
		{"zebra.png", "image/png", pngBytes(t, 3, 2)},
		{"notes.txt", "application/octet-stream", []byte("synthetic notes\r\n")},
		{"Alpha.PNG", "image/png", pngBytes(t, 5, 4)},
	}
}

// saveBatch uploads files, saves them by uploadId and returns the draft that
// Bridge received, which must carry exactly files in order.
func (x *uploadFixture) saveBatch(t *testing.T, files []sentFile) string {
	t.Helper()
	id := x.shareBatch(t, files)
	requireRemoteOutcome(t, callTool(t, seenClient(t, x.public, "organize.test", "2026-07-28"), createDraftTool, uploadArgs(id)), "accepted")
	literal, _ := x.requireOneAppend(t)
	requireFiles(t, requireComposedParts(t, literal, uploadTo...), files)
	return literal
}

// requireApproval requires send_draft to refuse the reopened draft, before
// any SMTP, when the approved type of any one file is changed, and to deliver
// exactly files, in order, once its listed fingerprints are approved.
func (x *uploadFixture) requireApproval(t *testing.T, draft string, files []sentFile) {
	t.Helper()
	p := newSMTPPeer(t, "", "")
	session := seenClient(t, forwardEndpoint(t, x.forwardFixture, p.config, nil, authorizeGroupToken), "all.test", "2026-07-28")
	approve := func(files []map[string]any) map[string]any {
		args := sendPartsArgs(draft, files)
		args["to"] = uploadTo
		return args
	}
	x.takeLog()
	for index, file := range files {
		changed := listFingerprints(t, session, draft)
		changed[index]["contentType"] = "application/octet-stream"
		if file.contentType == "application/octet-stream" {
			changed[index]["contentType"] = "text/plain"
		}
		requireToolError(t, callTool(t, session, sendDraftTool, approve(changed)), errInvalidArgument)
		requireNoSMTP(t, p, "a changed type of "+file.filename)
	}

	requireRemoteOutcome(t, callTool(t, session, sendDraftTool, approve(listFingerprints(t, session, draft))), "accepted")
	requireFiles(t, requireSentParts(t, <-p.deliveries, uploadTo...), files)
	time.Sleep(100 * time.Millisecond)
	if p.connections.Load() != 1 || p.data.Load() != 1 || len(p.deliveries) != 0 {
		t.Fatal("expected exactly one SMTP transaction")
	}
	x.requireNoWrite(t)
}

func TestUploadPNG(t *testing.T) {
	// Verified PNGs are saved as image/png beside a generic file, in order
	// and unchanged.
	t.Run("Batch", func(t *testing.T) {
		newUploadFixture(t).saveBatch(t, pngBatch(t))
	})

	// Only a whole PNG within the limits, here exactly at both, under a
	// .png name is image/png. Every other file is kept as a generic one. The
	// oversized PNGs are otherwise valid, so only the limits exclude them.
	t.Run("Fallback", func(t *testing.T) {
		small, octets := pngBytes(t, 3, 2), "application/octet-stream"
		iend := len(small) - 12 // the IEND chunk is 12 bytes
		newUploadFixture(t).saveBatch(t, []sentFile{
			{"exact.png", "image/png", pngBytes(t, 8192, 1024)},
			{"truncated.png", octets, small[:iend]},
			{"signature.png", octets, small[:8]},
			{"trailing.png", octets, append(slices.Clone(small), 0)},
			{"wide.png", octets, pngBytes(t, 8193, 1)},
			{"tall.png", octets, pngBytes(t, 1, 8193)},
			{"large.png", octets, pngBytes(t, 4096, 2049)},
			{"photo.bin", octets, small},
		})
	})

	// The reopened draft lists the saved types, and only an approval of
	// exactly those types sends it.
	t.Run("Approval", func(t *testing.T) {
		x := newUploadFixture(t)
		files := pngBatch(t)
		x.serveSavedDraft(t, x.saveBatch(t, files))
		draft := x.draftID(t, x.client)
		requireReopened(t, x.client, draft, files)
		x.requireApproval(t, draft, files)
	})
}

// jpegBytes is a valid synthetic baseline JPEG of width by height pixels.
func jpegBytes(width, height int) []byte {
	var encoded bytes.Buffer
	_ = jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, width, height)), nil)
	return encoded.Bytes()
}

// jpegSegment is one JPEG marker segment holding payload.
func jpegSegment(marker byte, payload ...byte) []byte {
	return append(binary.BigEndian.AppendUint16([]byte{0xFF, marker}, uint16(2+len(payload))), payload...)
}

// scannedJPEG is a synthetic JPEG of 2 by 3 pixels under the SOF marker, whose
// two scans hold data, with fill bytes, stuffed bytes and restart markers, and
// whose Exif segment holds a whole thumbnail with its own EOI.
func scannedJPEG(sof byte, data []byte) []byte {
	return slices.Concat([]byte{0xFF, 0xD8}, jpegSegment(0xE1, jpegBytes(1, 1)...), jpegSegment(sof, 8, 0, 3, 0, 2, 1, 1, 0x11, 0),
		[]byte{0xFF, 0xFF}, jpegSegment(0xDA, 1, 1, 0, 0, 0, 0), []byte{0x5A, 0xFF, 0x00, 0xFF, 0xD0}, data,
		jpegSegment(0xC4, 0), jpegSegment(0xDA, 1, 1, 0, 1, 63, 0), []byte{0x5A, 0xFF, 0xFF, 0xD9})
}

// pdfBytes is a synthetic PDF with size bytes between its header and end.
func pdfBytes(size int) []byte {
	return slices.Concat([]byte("%PDF-1.7\n"), exportPayload(size), []byte("\nstartxref\n9\n%%EOF\r\n"))
}

// isoBox is one ISO BMFF box of kind holding parts.
func isoBox(kind string, parts ...[]byte) []byte {
	body := slices.Concat(parts...)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), []byte(kind), body)
}

// heicItem is one item of a synthetic HEIC.
type heicItem struct {
	id   uint16
	kind string
}

// heicReference is the iref entry of kind from one item to others.
func heicReference(kind string, from uint16, to ...uint16) []byte {
	body := binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, from), uint16(len(to)))
	for _, id := range to {
		body = binary.BigEndian.AppendUint16(body, id)
	}
	return isoBox(kind, body)
}

// heicFile is a synthetic HEIC of primary, items and references, whose mdat
// holds size bytes.
func heicFile(size int, primary uint16, items []heicItem, references ...[]byte) []byte {
	entries := binary.BigEndian.AppendUint16([]byte{0, 0, 0, 0}, uint16(len(items)))
	for _, item := range items {
		entries = append(entries, isoBox("infe", []byte{2, 0, 0, 0}, binary.BigEndian.AppendUint16(nil, item.id), []byte{0, 0}, []byte(item.kind+"\x00"))...)
	}
	return slices.Concat(isoBox("ftyp", []byte("heic\x00\x00\x00\x00mif1heic")),
		isoBox("meta", make([]byte, 4), isoBox("hdlr", make([]byte, 8), []byte("pict"), make([]byte, 13)),
			isoBox("pitm", make([]byte, 4), binary.BigEndian.AppendUint16(nil, primary)),
			isoBox("iinf", entries), isoBox("iprp", isoBox("ipco", isoBox("ispe", make([]byte, 12))), isoBox("ipma", make([]byte, 8))),
			isoBox("iref", make([]byte, 4), slices.Concat(references...))),
		isoBox("mdat", exportPayload(size)))
}

// heicTiles is n hvc1 items from id first, and their IDs.
func heicTiles(first uint16, n int) ([]heicItem, []uint16) {
	items, ids := make([]heicItem, n), make([]uint16, n)
	for index := range n {
		ids[index] = first + uint16(index)
		items[index] = heicItem{ids[index], "hvc1"}
	}
	return items, ids
}

// heicPhoto is a synthetic HEIC of one directly coded image.
func heicPhoto() []byte {
	return heicFile(500, 1, []heicItem{{1, "hvc1"}})
}

// heicGrid is a synthetic HEIC of a 48-tile grid beside its Exif item, whose
// mdat holds size bytes.
func heicGrid(size int) []byte {
	items, tiles := heicTiles(1, 48)
	return heicFile(size, 49, append(items, heicItem{49, "grid"}, heicItem{50, "Exif"}),
		heicReference("dimg", 49, tiles...), heicReference("cdsc", 50, 49))
}

// heicGainMap is heicGrid with a thumbnail and a gain map, itself a grid.
func heicGainMap() []byte {
	items, tiles := heicTiles(1, 48)
	gain, gainTiles := heicTiles(60, 12)
	items = append(append(items, heicItem{49, "grid"}, heicItem{50, "hvc1"}, heicItem{51, "grid"}), gain...)
	return heicFile(700, 49, items, heicReference("dimg", 49, tiles...), heicReference("thmb", 50, 49),
		heicReference("dimg", 51, gainTiles...), heicReference("auxl", 51, 49))
}

// heicWide is a synthetic HEIC grid of two tiles with 32-bit item IDs and
// counts, a 64-bit box size and heic only as a compatible brand.
func heicWide() []byte {
	entry := func(id byte, kind string) []byte {
		return isoBox("infe", []byte{3, 0, 0, 0, 0, 1, 0, id, 0, 0}, []byte(kind+"\x00"))
	}
	return slices.Concat(isoBox("ftyp", []byte("mif1\x00\x00\x00\x00mif1heic")),
		isoBox("meta", make([]byte, 4), isoBox("pitm", []byte{1, 0, 0, 0, 0, 1, 0, 3}),
			isoBox("iinf", []byte{1, 0, 0, 0, 0, 0, 0, 3}, entry(1, "hvc1"), entry(2, "hvc1"), entry(3, "grid")),
			isoBox("iref", []byte{1, 0, 0, 0}, isoBox("dimg", []byte{0, 1, 0, 3, 0, 2, 0, 1, 0, 1, 0, 1, 0, 2}))),
		[]byte{0, 0, 0, 1}, []byte("mdat"), []byte{0, 0, 0, 0, 0, 0, 0, 20}, exportPayload(4))
}

// requireReopened requires session to list exactly files, in order, for id.
func requireReopened(t *testing.T, session *mcp.ClientSession, id string, files []sentFile) {
	t.Helper()
	var names, types []string
	var contents [][]byte
	for _, file := range files {
		names, types, contents = append(names, file.filename), append(types, file.contentType), append(contents, file.content)
	}
	requireFingerprints(t, session, id, names, types, contents...)
}

// largeBatch is 18,000,000 bytes of recognized files other than PNG, in which
// the JPEG scan is one long run of stuffed bytes.
func largeBatch() []sentFile {
	const share = 4_500_000
	files := []sentFile{
		{"scan.jpg", "image/jpeg", scannedJPEG(0xC0, bytes.Repeat([]byte{0xFF, 0x00}, share/2))},
		{"grid.heic", "image/heic", heicGrid(share)},
		{"report.pdf", "application/pdf", pdfBytes(share)},
		{"pair.jpeg", "image/jpeg", jpegBytes(64, 64)},
	}
	total := 0
	for _, file := range files {
		total += len(file.content)
	}
	files[3].content = append(files[3].content, make([]byte, owneroauth.MaxUploadBytes-total)...)
	return files
}

// requireRecognized requires each of files to be recognized as its type.
func requireRecognized(t testing.TB, files []sentFile) {
	for _, file := range files {
		if got := uploadType(file.filename, file.content); got != file.contentType {
			t.Fatalf("%s is recognized as %s, want %s", file.filename, got, file.contentType)
		}
	}
}

func TestUploadTypes(t *testing.T) {
	// Phone photos, documents and text saved together keep their order, names,
	// bytes and types in the APPEND and in the draft reopened by the ID that a
	// client with read access asked for, and only an approval of exactly those
	// types sends them.
	t.Run("Batch", func(t *testing.T) {
		x := newUploadFixture(t)
		x.locked(func() { x.appendReply = "OK [APPENDUID 42 1] done" })
		session := seenClient(t, x.public, "both.test", "2026-07-28")
		const octets = "application/octet-stream"
		for _, files := range [][]sentFile{
			{
				{"IMG_2.JPG", "image/jpeg", slices.Concat(jpegBytes(3, 2), jpegBytes(5, 4))},
				{"IMG.1.HEIC", "image/heic", heicPhoto()},
				{"report.pdf", "application/pdf", pdfBytes(700)},
				{"notes.txt", octets, []byte("synthetic notes\r\n")},
				{"IMG_3.heic", "image/heic", heicGrid(900)},
				{"plot.png", "image/png", pngBytes(t, 3, 2)},
			},
			{
				{"notes.v2.txt", octets, []byte("more synthetic notes\n")},
				{"IMG_4.HeIc", "image/heic", heicGainMap()},
				{"plot.v2.PNG", "image/png", pngBytes(t, 5, 4)},
				{"scan.JpEg", "image/jpeg", jpegBytes(9, 8)},
				{"progressive.jpg", "image/jpeg", scannedJPEG(0xC2, nil)},
				{"report.v2.PDF", "application/pdf", []byte("%PDF-2.0\r%%EOF")},
				{"wide.heic", "image/heic", heicWide()},
			},
		} {
			args := uploadArgs(x.shareBatch(t, files))
			args["returnId"] = true
			id := requireReceipt(t, callTool(t, session, createDraftTool, args))
			literal, _ := x.requireOneAppend(t)
			requireFiles(t, requireComposedParts(t, literal, uploadTo...), files)
			x.serveSavedDraft(t, literal)
			requireReopened(t, session, id, files)
			x.requireApproval(t, id, files)
			x.takeLog()
		}
	})

	// A file whose name and content disagree, or whose content is not wholly a
	// layout Croton recognizes, is saved unchanged as a generic one.
	t.Run("Fallback", func(t *testing.T) {
		const octets = "application/octet-stream"
		// edit replaces the one old in content.
		edit := func(content []byte, old, new string) []byte {
			t.Helper()
			if bytes.Count(content, []byte(old)) != 1 {
				t.Fatalf("the fixture does not hold one %q", old)
			}
			return bytes.Replace(content, []byte(old), []byte(new), 1)
		}
		photo, scan, report := jpegBytes(3, 2), scannedJPEG(0xC2, nil), pdfBytes(20)
		direct, grid := heicPhoto(), heicGrid(100)
		three, tiles := heicTiles(1, 3)
		pair := append(three[:2:2], heicItem{3, "grid"})
		frame, mdat := "\xFF\xC2\x00\x0B\x08\x00\x03\x00\x02\x01", "\x00\x00\x01\xFCmdat"
		pitm := string(isoBox("pitm", []byte{0, 0, 0, 0, 0, 1}))
		// rescan is a JPEG whose one scan is data.
		rescan := func(data ...byte) []byte {
			return slices.Concat(photo[:2], jpegSegment(0xC0, 8, 0, 3, 0, 2, 1, 1, 0x11, 0), jpegSegment(0xDA, 1, 1, 0, 0, 63, 0), data, []byte{0xFF, 0xD9})
		}
		// two is a JPEG whose one scan selects both components of its frame.
		two := slices.Concat(photo[:2], jpegSegment(0xC0, 8, 0, 3, 0, 2, 2, 1, 0x11, 0, 2, 0x11, 0), jpegSegment(0xDA, 2, 1, 0, 2, 0, 0, 63, 0), []byte{0x5A, 0xFF, 0xD9})
		// wideUUID is a uuid box of size bytes with a 64-bit size.
		wideUUID := func(size byte) []byte {
			return slices.Concat([]byte("\x00\x00\x00\x01uuid\x00\x00\x00\x00\x00\x00\x00"), []byte{size}, make([]byte, size-16))
		}
		files := []sentFile{
			// Mismatched suffixes.
			{"jpeg.png", octets, photo}, {"jpeg.heic", octets, photo}, {"jpeg.jpg.bin", octets, photo}, {"jpeg", octets, photo},
			{"heic.jpg", octets, direct}, {"heic.heif", octets, direct}, {"pdf.jpeg", octets, report}, {"pdf.txt", octets, report}, {"png.jpg", octets, pngBytes(t, 3, 2)}, {"text.pdf", octets, []byte("synthetic notes\n")},
			// JPEG: no EOI, scan, frame or SOI at byte zero, a scan of nothing
			// or only restart markers, an unsupported or empty frame, segments
			// that are too long or too short, and a fill byte before a stuffed
			// one, which is no marker.
			{"eoi.jpg", octets, photo[:len(photo)-2]}, {"cut.jpg", octets, photo[:len(photo)-1]}, {"soi.jpg", octets, photo[:2]}, {"late.jpg", octets, append([]byte{0}, photo...)},
			{"unscanned.jpg", octets, slices.Concat(photo[:2], jpegSegment(0xC0, 8, 0, 3, 0, 2, 1, 1, 0x11, 0), []byte{0xFF, 0xD9})},
			{"frameless.jpg", octets, slices.Concat(photo[:2], jpegSegment(0xDA, 1, 1, 0, 0, 63, 0), []byte{0x5A, 0xFF, 0xD9})},
			{"empty-scan.jpg", octets, rescan()}, {"restart.jpg", octets, rescan(0xFF, 0xD0)}, {"restarts.jpg", octets, rescan(0xFF, 0xFF, 0xD0, 0xFF, 0xD1)},
			{"lossless.jpg", octets, scannedJPEG(0xC3, nil)}, {"arithmetic.jpg", octets, scannedJPEG(0xC9, nil)},
			{"flat.jpg", octets, edit(scan, frame, "\xFF\xC2\x00\x0B\x08\x00\x00\x00\x02\x01")},
			{"thin.jpg", octets, edit(scan, frame, "\xFF\xC2\x00\x0B\x08\x00\x03\x00\x00\x01")},
			{"deep.jpg", octets, edit(scan, frame, "\xFF\xC2\x00\x0B\x0C\x00\x03\x00\x02\x01")},
			{"components.jpg", octets, edit(scan, frame, "\xFF\xC2\x00\x0B\x08\x00\x03\x00\x02\x02")},
			{"long.jpg", octets, edit(scan, frame, "\xFF\xC2\xFF\xFF\x08\x00\x03\x00\x02\x01")},
			{"short.jpg", octets, edit(scan, frame, "\xFF\xC2\x00\x01\x08\x00\x03\x00\x02\x01")},
			{"filled-stuffing.jpg", octets, scannedJPEG(0xC2, []byte{0xFF, 0xFF, 0x00, 0x5A})},
			{"two-frames.jpg", octets, edit(scan, frame, string(jpegSegment(0xC2, 8, 0, 3, 0, 2, 1, 1, 0x11, 0))+frame)},
			// A scan that selects a component its frame does not declare, or one
			// twice.
			{"undeclared.jpg", octets, edit(rescan(0x5A), "\xFF\xDA\x00\x08\x01\x01", "\xFF\xDA\x00\x08\x01\x02")},
			{"repeated.jpg", octets, edit(two, "\xFF\xDA\x00\x0A\x02\x01\x00\x02", "\xFF\xDA\x00\x0A\x02\x01\x00\x01")},
			// PDF: no end, more after it, an end only in a comment, and no
			// version at byte zero.
			{"cut.pdf", octets, bytes.TrimSuffix(report, []byte("%%EOF\r\n"))}, {"trailing.pdf", octets, append(slices.Clone(report), 'x')},
			{"comment.pdf", octets, edit(report, "\n%%EOF", "\n% example token: %%EOF")},
			{"late.pdf", octets, append([]byte("\n"), report...)}, {"version.pdf", octets, edit(report, "%PDF-1.7", "%PDF-x.7")},
			// HEIC boxes that do not end exactly at the end of the file.
			{"cut.heic", octets, direct[:len(direct)-1]}, {"trailing.heic", octets, append(slices.Clone(direct), 0)}, {"boxless.heic", octets, direct[:4]},
			{"long.heic", octets, edit(direct, mdat, "\x00\x00\x01\xFDmdat")}, {"short.heic", octets, edit(direct, mdat, "\x00\x00\x00\x07mdat")},
			{"open.heic", octets, edit(direct, mdat, "\x00\x00\x00\x00mdat")}, {"huge.heic", octets, edit(direct, mdat, "\x00\x00\x00\x01mdat")},
			{"inner.heic", octets, edit(direct, "\x00\x00\x00\x0Epitm", "\x00\x00\x00\xFFpitm")},
			// A uuid box, with either kind of size, one byte too short for its
			// user type.
			{"uuid.heic", octets, slices.Concat(direct, isoBox("uuid", make([]byte, 15)))}, {"wide-uuid.heic", octets, slices.Concat(direct, wideUUID(31))},
			// Property boxes that do not end exactly at the end of their parent.
			{"long-property.heic", octets, edit(direct, "\x00\x00\x00\x14ispe", "\x00\x00\x00\x15ispe")}, {"short-property.heic", octets, edit(direct, "\x00\x00\x00\x14ispe", "\x00\x00\x00\x13ispe")},
			{"long-properties.heic", octets, edit(direct, "\x00\x00\x00\x1Cipco", "\x00\x00\x00\x2Dipco")},
			// Another brand, no metadata, or metadata before the brand.
			{"brand.heic", octets, edit(direct, "heic\x00\x00\x00\x00mif1heic", "avif\x00\x00\x00\x00mif1avif")},
			{"bare.heic", octets, slices.Concat(isoBox("ftyp", []byte("heic\x00\x00\x00\x00mif1")), isoBox("mdat", exportPayload(20)))},
			{"late.heic", octets, slices.Concat(isoBox("free"), direct)},
			// No primary, two, one unlisted, one listed twice, or one of
			// another codec.
			{"no-primary.heic", octets, edit(direct, "pitm", "free")}, {"two-primaries.heic", octets, edit(direct, string(isoBox("hdlr", make([]byte, 8), []byte("pict"), make([]byte, 13))), pitm+"\x00\x00\x00\x13free"+strings.Repeat("\x00", 11))},
			{"unlisted.heic", octets, heicFile(20, 2, []heicItem{{1, "hvc1"}})}, {"listed-twice.heic", octets, heicFile(20, 1, []heicItem{{1, "hvc1"}, {1, "hvc1"}})},
			{"two-metas.heic", octets, append(slices.Clone(direct), direct[24:len(direct)-508]...)}, {"codec.heic", octets, heicFile(20, 1, []heicItem{{1, "av01"}})},
			{"untyped.heic", octets, edit(direct, "infe\x02", "infe\x01")}, {"count.heic", octets, edit(direct, "iinf\x00\x00\x00\x00\x00\x01", "iinf\x00\x00\x00\x00\x00\x02")},
			// An item entry that ends before the terminator of its name.
			{"unterminated.heic", octets, edit(direct, "hvc1\x00", "hvc1x")},
			// A grid with no tile, an unlisted one, one of another type or
			// itself, tiles given twice, and a reference count that is wrong.
			{"no-reference.heic", octets, heicFile(20, 3, pair)}, {"no-tile.heic", octets, heicFile(20, 3, pair, heicReference("dimg", 3))},
			{"other-grid.heic", octets, heicFile(20, 3, pair, heicReference("dimg", 2, 1))},
			{"unresolved.heic", octets, heicFile(20, 3, pair, heicReference("dimg", 3, 1, 2, 4))}, {"nested.heic", octets, heicFile(20, 3, pair, heicReference("dimg", 3, tiles...))},
			{"mixed.heic", octets, heicFile(20, 3, []heicItem{{1, "hvc1"}, {2, "av01"}, {3, "grid"}}, heicReference("dimg", 3, 1, 2))},
			{"two-references.heic", octets, heicFile(20, 3, pair, heicReference("dimg", 3, 1), heicReference("dimg", 3, 2))},
			{"references.heic", octets, edit(grid, "dimg\x00\x31\x00\x30", "dimg\x00\x31\x00\x2F")},
			// The unedited layouts are recognized, so only each edit excludes
			// one. A scan may start with a restart marker or hold only a stuffed
			// byte, and fill bytes may come before a restart marker.
			{"scan.jpg", "image/jpeg", scan}, {"restarted.jpg", "image/jpeg", rescan(0xFF, 0xD0, 0x5A)}, {"stuffed.jpg", "image/jpeg", rescan(0xFF, 0x00)},
			{"filled.jpg", "image/jpeg", scannedJPEG(0xC2, []byte{0x5A, 0xFF, 0xFF, 0xD1, 0x5A, 0xFF, 0xFF, 0xFF, 0xD2, 0x5A})},
			{"two.jpg", "image/jpeg", two}, {"crlf.pdf", "application/pdf", []byte("%PDF-1.7\r\n%%EOF \x00\t\f\r\n")},
			{"whole-uuids.heic", "image/heic", slices.Concat(direct, isoBox("uuid", make([]byte, 16)), wideUUID(32))},
			{"report.pdf", "application/pdf", report}, {"direct.heic", "image/heic", direct}, {"grid.heic", "image/heic", grid},
			{"pair.heic", "image/heic", heicFile(20, 3, pair, heicReference("dimg", 3, 1, 2))},
			// The heix brand, as the major or only as a compatible one.
			{"heix.heic", "image/heic", edit(direct, "heic\x00\x00\x00\x00mif1heic", "heix\x00\x00\x00\x00mif1miaf")},
			{"compatible-heix.heic", "image/heic", edit(direct, "heic\x00\x00\x00\x00mif1heic", "mif1\x00\x00\x00\x00miafheix")},
		}
		x := newUploadFixture(t)
		for batch := range slices.Chunk(files, owneroauth.MaxUploadFiles) {
			x.saveBatch(t, batch)
		}
	})

	// Recognizing a full batch, once warmed, copies none of it.
	t.Run("Memory", func(t *testing.T) {
		files := largeBatch()
		requireRecognized(t, files)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		requireRecognized(t, files)
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= 2<<20 {
			t.Fatalf("recognizing 18,000,000 bytes allocated %d bytes", allocated)
		}
	})
}

// One operation recognizes one 18,000,000-byte batch other than PNG.
func BenchmarkUploadTypes(b *testing.B) {
	files := largeBatch()
	b.SetBytes(owneroauth.MaxUploadBytes)
	b.ReportAllocs()
	for b.Loop() {
		requireRecognized(b, files)
	}
}
