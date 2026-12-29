//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"encoding/json"
	"html/template"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func TestOwnerPages(t *testing.T) {
	request := func(a *Authority, method, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, issuer+path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", issuer)
		for _, c := range cookies {
			r.AddCookie(c)
		}

		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w
	}

	contains := func(t *testing.T, body string, parts ...string) {
		t.Helper()
		for _, part := range parts {
			if !strings.Contains(body, part) {
				t.Errorf("missing %q", part)
			}
		}
	}

	checkPage := func(t *testing.T, w *httptest.ResponseRecorder, status int, scripted bool, parts ...string) string {
		t.Helper()

		if w.Code != status || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Fatalf("expected an HTML page with status %d, got %d %s", status, w.Code, w.Header().Get("Content-Type"))
		}

		body := w.Body.String()
		style := regexp.MustCompile(`<style nonce="([A-Za-z0-9_-]+)">`).FindStringSubmatch(body)
		if style == nil || !strings.Contains(body, "<main>") || !strings.Contains(body, "prefers-color-scheme") {
			t.Fatal("missing shared layout or style nonce")
		}
		policy := strings.Split(w.Header().Get("Content-Security-Policy"), "; ")
		for _, rule := range []string{"default-src 'none'", "script-src 'nonce-" + style[1] + "'", "style-src 'nonce-" + style[1] + "'"} {
			if !slices.Contains(policy, rule) {
				t.Fatalf("missing CSP directive %s", strings.Fields(rule)[0])
			}
		}
		if scripted && !strings.Contains(body, `<script nonce="`+style[1]+`">`) {
			t.Fatal("missing script with the response nonce")
		}

		contains(t, body, parts...)
		return body
	}

	t.Run("Approve", func(t *testing.T) {
		a := openTest(t, privateDir(t), Defaults())
		a.start()

		const name = "Reader <em>sample.test</em>\n"
		redirect := "https://client.test/callback?tag=" + strings.Repeat("x", 1700) + "&source=owner"
		id := registerClient(t, a, registration{Name: name, Redirects: []string{redirect}})
		auth := request(a, "GET", "/authorize?"+authorizationQuery(id, redirect).Encode(), nil)
		if auth.Code != http.StatusOK {
			t.Fatal("authorization request failed")
		}
		req := pendingRequest(t, a, id)

		form := url.Values{"request": {req.requestID}}
		w := request(a, "POST", "/owner/signin", form, auth.Result().Cookies()...)
		body := checkPage(t, w, http.StatusOK, true)
		if strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action") {
			t.Error("approval form must allow /owner/finish to redirect to the client's origin")
		}

		contains(t, html.UnescapeString(body), strconv.QuoteToASCII(name), strconv.QuoteToASCII(redirect))
		if strings.Contains(body, "<em>sample.test</em>") {
			t.Error("unescaped client name")
		}
		contains(t, body, `id="comparison-code"><strong>`+req.comparison+"</strong></code>", `type="button" id="copy-code">Copy code</button>`,
			`action="finish"`, `name="request" value="`+req.requestID+`"`, `name="owner" value="`+req.owner+`"`, "Continue after approval</button>")
		testCopyCode(t, body, req.comparison)
	})

	t.Run("Layout", func(t *testing.T) {
		a := openTest(t, privateDir(t), Defaults())
		a.start()
		id := registerClient(t, a, registration{Redirects: []string{nativeRedirect}})
		w := request(a, "GET", "/authorize?"+authorizationQuery(id, nativeRedirect).Encode(), nil)
		signin := checkPage(t, w, http.StatusOK, true)
		contains(t, signin, `method="post" action="owner/signin"`, `name="request" value="`+pendingRequest(t, a, id).requestID+`"`,
			"document.forms[0].submit()")
	})

	t.Run("Refused", func(t *testing.T) {
		const base = "/croton"
		settings := Defaults()
		settings.BasePath = base
		a := openTest(t, privateDir(t), settings)

		const detail = "private-client.test"
		checkRefused := func(w *httptest.ResponseRecorder, sensitive ...string) {
			t.Helper()
			body := checkPage(t, w, http.StatusForbidden, false, "Sign-in was refused",
				"Run <code>croton-mcp pair</code> in your terminal, then start sign-in again from your MCP client.")
			for _, value := range append(sensitive, detail) {
				if strings.Contains(body, value) {
					t.Fatal("refusal disclosed request details")
				}
			}
		}
		checkRefused(request(a, "GET", base+"/authorize?client_id="+detail, nil))

		register := httptest.NewRequest("POST", issuer+base+"/register", strings.NewReader(`{"redirect_uris":["https://client.test/callback"],"token_endpoint_auth_method":"none"}`))
		register.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, register)
		if w.Code != http.StatusForbidden || w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != `{"error":"access_denied"}` {
			t.Error("register denial changed")
		}
		w = request(a, "POST", base+"/token", url.Values{"grant_type": {"authorization_code"}})
		if w.Code != http.StatusBadRequest || w.Header().Get("Content-Type") != "application/json" || strings.TrimSpace(w.Body.String()) != `{"error":"invalid_grant"}` {
			t.Error("token denial changed")
		}

		a.start()
		const owner = "owner-proof.test"
		form := url.Values{"request": {detail}, "owner": {owner}}
		checkRefused(request(a, "POST", base+"/owner/signin", form), owner)
		checkRefused(request(a, "POST", base+"/owner/finish", form), owner)
	})
}

// The sign-in page shows one next step: the same-tab review when the request
// has one, with the code steps closed below it, and those steps otherwise.
func TestSignInSteps(t *testing.T) {
	// requireSteps checks that n's one list has the first step, then the code
	// and the finish.
	requireSteps := func(t *testing.T, n *html.Node, p *tailnetPending, first string) {
		t.Helper()
		var steps []string
		for _, step := range elements(element(t, n, "ol"), "li") {
			steps = append(steps, visibleText(step))
		}
		want := []string{
			first,
			"Check the client and return address there, then enter this code. " + p.comparison + " Copy code",
			"Come back to this tab and select Continue after approval. Continue after approval",
		}
		if !slices.Equal(steps, want) {
			t.Errorf("the steps are %q, want %q", steps, want)
		}
	}

	t.Run("SameTab", func(t *testing.T) {
		const fallback = "Page didn't open? Use a code"
		for scope, access := range map[string]string{
			ScopeRead: "this client can read mail. It cannot create drafts, or send, move or delete mail.",
			readDraft: "this client can read mail and create drafts. It cannot send, move or delete mail.",
		} {
			t.Run(scope, func(t *testing.T) {
				f := newSameTabFixture(t, draftCallback, nil)
				root := parsePage(t, f.connectDraft(t, false, scope).approvePage)
				want := `Self-reported client name"Drafter.test" Redirect URI (return address)"` + draftCallback + `" With your approval, ` + access + " " + reviewButton + " " + fallback + " Open " + f.private + "/owner/approve in a browser"
				if !strings.Contains(visibleText(root), want) {
					t.Errorf("the page does not show %q in order", want)
				}
				details := element(t, root, "details")
				if _, open := attribute(details, "open"); open || visibleText(element(t, details, "summary")) != fallback {
					t.Error("the disclosure starts open or has the wrong title")
				}
				details.Parent.RemoveChild(details)
				if links := elements(root, "a"); len(links) != 1 || visibleText(links[0]) != reviewButton || len(elements(root, "button")) != 0 {
					t.Errorf("%s is not the only action in view", reviewButton)
				}
			})
		}
	})

	// The owner finishes with only what the disclosure holds, without script.
	t.Run("Fallback", func(t *testing.T) {
		f := newSameTabFixture(t, "", nil)
		p := f.connectDraft(t, false, ScopeRead)
		details := element(t, parsePage(t, p.approvePage), "details")
		address := f.private + "/owner/approve"
		requireSteps(t, details, p, "Open "+address+" in a browser on another of your tailnet devices. Open approval page in new tab")
		if href, _ := attribute(element(t, details, "a"), "href"); href != address {
			t.Errorf("the private link opens %q", href)
		}

		// Any other attribute or control could stop the button from submitting,
		// or change what it posts.
		var finish strings.Builder
		if err := html.Render(&finish, element(t, details, "form")); err != nil {
			t.Fatal(err)
		}
		want := `<form method="post" action="finish"> <input type="hidden" name="request" value="` + p.request + `"/> <input type="hidden" name="owner" value="` + p.owner + `"/> <button>Continue after approval</button> </form>`
		if got := strings.Join(strings.Fields(finish.String()), " "); got != want {
			t.Errorf("the finish form is %q, want %q", got, want)
		}
		action, form := submission(t, finish.String(), "Continue after approval")
		f.approve(t, p, "approve", http.StatusOK)
		w := publicRequest(f.a, "POST", "/owner/"+action, form, p.cookies, nil)
		callback, err := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || err != nil {
			t.Fatalf("the rendered form returned %d", w.Code)
		}
		f.exchange(t, p, callback)
	})

	t.Run("CodeOnly", func(t *testing.T) {
		const terminal = "Run croton-mcp approve in your terminal."
		for _, test := range []struct {
			name, callback string
			window         bool
			first          string // with PRIVATE for the private address
		}{
			{"tailnet", draftCallback, false, "Open PRIVATE in a browser on another of your tailnet devices. Open approval page in new tab"},
			{"terminal", "", true, terminal},
			{"both", draftCallback, true, terminal + " To approve read and draft access from a browser on your tailnet instead, open PRIVATE. Open approval page in new tab"},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newDraftFixture(t, test.callback)
				p := f.connectDraft(t, test.window, readDraft)
				root := parsePage(t, p.approvePage)
				if len(elements(root, "details")) != 0 {
					t.Error("the page has a disclosure")
				}
				requireSteps(t, root, p, strings.ReplaceAll(test.first, "PRIVATE", f.private+"/owner/approve"))
			})
		}
	})

	// Each path and scope is checked by itself, since the template branches
	// between them.
	t.Run("Checks", func(t *testing.T) {
		for _, scope := range []string{ScopeRead, readDraft} {
			// With a tailnet page, a read request is never terminal only.
			terminal := newDraftFixture(t, "")
			terminal.a.settings.Tailnet = Tailnet{}
			for name, p := range map[string]*tailnetPending{
				"same tab": newSameTabFixture(t, draftCallback, nil).connectDraft(t, false, scope),
				"tailnet":  newDraftFixture(t, draftCallback).connectDraft(t, false, scope),
				"terminal": terminal.connectDraft(t, true, scope),
				"both":     newDraftFixture(t, draftCallback).connectDraft(t, true, scope),
			} {
				t.Run(name+" "+scope, func(t *testing.T) {
					root := parsePage(t, p.approvePage)
					beside := visibleText(element(t, root, ".comparison").Parent)
					if want := "Check the client and return address there, then enter this code. " + p.comparison; !strings.HasPrefix(beside, want) {
						t.Errorf("beside the code the page says %q, want %q", beside, want)
					}
					for _, details := range elements(root, "details") {
						details.Parent.RemoveChild(details)
					}
					text := visibleText(root)
					if want := `Self-reported client name"Drafter.test" Redirect URI (return address)"` + draftCallback + `"`; !strings.Contains(text, want) {
						t.Errorf("the page does not show %q in view", want)
					}
					if strings.Contains(text, "this client can read mail and create drafts.") != (scope == readDraft) ||
						strings.Contains(text, "this client can read mail. It cannot create drafts") != (scope == ScopeRead && name == "same tab") {
						t.Error("the page describes the wrong access")
					}
				})
			}
		}
	})
}

// The pages on which the owner decides mark the client's name with a tile that
// is decoration only.
func TestClientMark(t *testing.T) {
	tile := func(name string, want clientMark) string {
		return `<dt class="client"><span class="mark ` + want.Tone + `" aria-hidden="true">` + want.Text + `</span> Self-reported client name</dt><dd><code>` + template.HTMLEscapeString(strconv.QuoteToASCII(name)) + `</code></dd>`
	}
	// claim finds words or check marks that vouch for the client, however the
	// page's markup or styles write them, or in the text the owner reads.
	claim := func(page string) string {
		return regexp.MustCompile(`(?i)verified|official|trusted|[✓✔☑✅]|\\0*(2713|2714|2611|2705)`).FindString(html.UnescapeString(page) + "\n" + visibleText(parsePage(t, page)))
	}
	for name, want := range map[string]clientMark{
		"Hermes Agent":  {"H", "teal"},
		" atlas":        {"A", "olive"},
		"zoo":           {"Z", "magenta"},
		"Claude":        {"C", "violet"},
		" \t\n":         {"•", "neutral"},
		"7zip":          {"•", "neutral"},
		"@atlas":        {"•", "neutral"},
		"[atlas":        {"•", "neutral"},
		"\u0410tlas":    {"•", "neutral"},
		"<b>Hermes</b>": {"•", "neutral"},
	} {
		for _, tmpl := range []*template.Template{choicePage, reviewPage} {
			w := httptest.NewRecorder()
			renderPage(w, http.StatusOK, tmpl, pageData{review: review{Name: name}})
			page := w.Body.String()
			if !strings.Contains(page, tile(name, want)) || strings.Count(page, `class="mark`) != 1 {
				t.Errorf("%s: %q does not stand with its one tile %q", tmpl.Name(), name, want)
			}
			if !strings.Contains(page, "\n."+want.Tone+" { background: #") {
				t.Errorf("no style gives a tile the tone %q", want.Tone)
			}
			if claim := claim(page); claim != "" {
				t.Errorf("%s claims %q", tmpl.Name(), claim)
			}
		}
	}

	// A client that returns to the configured address, on each page as served.
	t.Run("Review", func(t *testing.T) {
		const name = "Hermes Agent"
		f := newSameTabFixture(t, "", nil)
		signin := func(scope string) (*tailnetPending, *httptest.ResponseRecorder) {
			t.Helper()
			q := authorizationQuery(registerClient(t, f.a, registration{Name: name, Redirects: []string{draftCallback}}), draftCallback)
			q.Set("scope", scope)
			w := publicRequest(f.a, "GET", "/authorize?"+q.Encode(), nil, nil, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("authorize returned %d", w.Code)
			}
			p := &tailnetPending{cookies: w.Result().Cookies(), request: renderedRequest.FindStringSubmatch(w.Body.String())[1]}
			return p, publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {p.request}}, p.cookies, nil)
		}
		check := func(page string, header http.Header, scopes string, decisions ...string) {
			t.Helper()
			root := parsePage(t, page)
			var values, buttons []string
			for _, value := range elements(root, "dd") {
				values = append(values, visibleText(value))
			}
			for _, button := range elements(root, "button") {
				buttons = append(buttons, visibleText(button))
			}
			if want := []string{`"` + name + `"`, `"` + draftCallback + `"`, scopes}; !slices.Equal(values, want) || !slices.Equal(buttons, decisions) {
				t.Errorf("the page shows %q with the buttons %q", values, buttons)
			}
			if !strings.Contains(page, tile(name, clientMark{"H", "teal"})) || claim(page) != "" {
				t.Error("the configured client lacks its ordinary tile, or the page vouches for it")
			}
			// Only a permission's row has an icon, and the page's own words follow
			// the summary at once.
			next := element(t, root, "dl").NextSibling
			for next.Type == html.TextNode && strings.TrimSpace(next.Data) == "" {
				next = next.NextSibling
			}
			if len(elements(root, "svg")) != len(elements(root, ".row")) || next.Data != "p" || !regexp.MustCompile(`^(With your approval|Choose which)`).MatchString(visibleText(next)) {
				t.Errorf("an icon or <%s> stands by the client's summary", next.Data)
			}
			if image := regexp.MustCompile(`(?i)<(img|image|picture|link)\b|\bsrc=|url\(|image-set\(`).FindString(page); image != "" {
				t.Errorf("the page requests an image with %q", image)
			}
			nonce, _ := attribute(element(t, root, "style"), "nonce")
			source := "'nonce-" + nonce + "'"
			if policy := header.Get("Content-Security-Policy"); nonce == "" || policy != "default-src 'none'; script-src "+source+"; style-src "+source+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'" {
				t.Errorf("the page's policy is %q", policy)
			}
		}

		p, w := signin(ScopeRead)
		p.approvePage = w.Body.String()
		resp, page := f.sendReview(t, p, f.reach(t, p, "handoff"), f.private, nil)
		check(page, resp.Header, ScopeRead, "Approve", "Deny")

		f.a.start()
		const scopes = ScopeRead + " " + ScopeOrganize
		_, w = signin(scopes)
		check(w.Body.String(), w.Header(), scopes, "Deny", "Continue")
	})
}

func testCopyCode(t *testing.T, body, comparison string) {
	t.Helper()

	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	page := struct {
		Elements map[string]string
		Scripts  []string
	}{Elements: make(map[string]string)}
	for element := range doc.Descendants() {
		if element.Type != html.ElementNode {
			continue
		}
		if element.Data == "script" && element.FirstChild != nil {
			page.Scripts = append(page.Scripts, element.FirstChild.Data)
		}
		for _, attr := range element.Attr {
			if attr.Key != "id" {
				continue
			}
			var content strings.Builder
			for child := range element.Descendants() {
				if child.Type == html.TextNode {
					content.WriteString(child.Data)
				}
			}
			page.Elements[attr.Val] = content.String()
		}
	}

	input, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}

	const driver = `
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {setImmediate} from "node:timers/promises";
import {createContext, runInContext} from "node:vm";

const [scenario, comparison] = process.argv.slice(1);
const page = JSON.parse(readFileSync(0, "utf8"));
const elements = new Map(Object.entries(page.Elements).map(([id, textContent]) =>
    [id, Object.assign(new EventTarget(), {textContent})]));
const document = {
    getElementById: id => elements.get(id) ?? null,
    createRange: () => ({selectNodeContents(node) { this.node = node; }}),
};
const ranges = [{node: {textContent: "previous selection"}}];
const selection = {
    removeAllRanges() { ranges.length = 0; },
    addRange(range) { ranges.push(range); },
};
const writes = [];
const navigator = {};
if (scenario !== "Unavailable") {
    navigator.clipboard = {
        async writeText(text) {
            writes.push(text);
            if (scenario === "Rejected") throw new Error("clipboard permission denied");
        }
    };
}

const context = createContext({document, window: {getSelection: () => selection}, navigator});
for (const script of page.Scripts) runInContext(script, context);
elements.get("copy-code").dispatchEvent(new Event("click"));
await setImmediate(); // Let the async click listener finish after writeText settles.

assert.deepEqual(writes, scenario === "Unavailable" ? [] : [comparison]);
const copied = scenario === "Success";
assert.deepEqual(ranges.map(range => range.node.textContent), [copied ? "previous selection" : comparison]);
assert.equal(elements.get("copy-status").textContent, copied ? "Code copied." : "Code selected. Copy it using your browser.");
`
	for _, scenario := range []string{"Success", "Rejected", "Unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", driver, "--", scenario, comparison)
			cmd.Stdin = bytes.NewReader(input)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("copy button click failed: %v\n%s", err, output)
			}
		})
	}
}

// TestUploadPreview runs the rendered upload page's script in a Node VM
// against a DOM built from the page, with files, decodes and every network,
// submit and markup API stubbed so that any use of them is seen.
func TestUploadPreview(t *testing.T) {
	w := httptest.NewRecorder()
	renderPage(w, http.StatusOK, uploadPage, pageData{})
	doc, err := html.Parse(w.Body)
	if err != nil {
		t.Fatal(err)
	}

	type node struct {
		Tag      string            `json:"tag,omitempty"`
		Attrs    map[string]string `json:"attrs,omitempty"`
		Text     string            `json:"text,omitempty"`
		Children []node            `json:"children,omitempty"`
	}
	var nonces, scripts []string
	var form *node
	var convert func(*html.Node) node
	convert = func(n *html.Node) node {
		if n.Type == html.TextNode {
			return node{Text: n.Data}
		}
		converted := node{Tag: n.Data, Attrs: make(map[string]string)}
		for _, attr := range n.Attr {
			if strings.HasPrefix(attr.Key, "on") || attr.Key == "style" {
				t.Errorf("<%s> carries the %s attribute", n.Data, attr.Key)
			}
			converted.Attrs[attr.Key] = attr.Val
		}
		if n.Data == "script" || n.Data == "style" {
			nonces = append(nonces, converted.Attrs["nonce"])
			if n.Data == "script" && n.FirstChild != nil {
				scripts = append(scripts, n.FirstChild.Data)
			}
			return converted
		}
		for child := range n.ChildNodes() {
			if child.Type == html.ElementNode || child.Type == html.TextNode {
				converted.Children = append(converted.Children, convert(child))
			}
		}
		if n.Data == "form" {
			form = &converted
		}
		return converted
	}
	tree := convert(doc.LastChild)

	nonce := regexp.MustCompile(`'nonce-([A-Za-z0-9_-]+)'`).FindStringSubmatch(w.Header().Get("Content-Security-Policy"))
	if nonce == nil || len(scripts) != 1 || slices.ContainsFunc(nonces, func(n string) bool { return n != nonce[1] }) {
		t.Fatal("the upload page needs one script, and every script and style must carry the response's CSP nonce")
	}
	input, err := json.Marshal(map[string]any{"tree": tree, "scripts": scripts})
	if err != nil {
		t.Fatal(err)
	}

	const driver = `
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {setImmediate} from "node:timers/promises";
import {createContext, runInContext} from "node:vm";

const [scenario] = process.argv.slice(1);
const page = JSON.parse(readFileSync(0, "utf8"));

// misuse records every network request, submit, markup injection or
// change to the chosen files the script makes.
const misuse = [];
const created = [];
const draws = [];

class Text {
    constructor(data) { this.data = String(data); }
    get textContent() { return this.data; }
}
class Element extends EventTarget {
    constructor(tag, attrs = {}) {
        super();
        this.tagName = tag;
        this.attrs = new Map(Object.entries(attrs));
        this.childNodes = [];
    }
    get children() { return this.childNodes.filter(node => node instanceof Element); }
    get hidden() { return this.attrs.has("hidden"); }
    set hidden(value) { if (value) this.attrs.set("hidden", ""); else this.attrs.delete("hidden"); }
    getAttribute(name) { return this.attrs.get(name) ?? null; }
    setAttribute(name, value) {
        if (/^(on|style$|src$|href$|action$|formaction$|method$|enctype$|disabled$)/.test(name)) misuse.push("setAttribute " + name);
        this.attrs.set(name, String(value));
    }
    removeAttribute(name) { misuse.push("removeAttribute " + name); this.attrs.delete(name); }
    append(...nodes) { this.childNodes.push(...nodes); }
    replaceChildren(...nodes) { this.childNodes = []; this.append(...nodes); }
    get textContent() { return this.childNodes.map(node => node.textContent).join(""); }
    set textContent(value) { this.replaceChildren(new Text(value)); }
    set innerHTML(value) { misuse.push("innerHTML"); }
    set outerHTML(value) { misuse.push("outerHTML"); }
    insertAdjacentHTML() { misuse.push("insertAdjacentHTML"); }
    submit() { misuse.push("submit"); }
    requestSubmit() { misuse.push("requestSubmit"); }
    getContext(kind) {
        assert.equal(this.tagName, "canvas");
        return kind === "2d" ? {drawImage: (bitmap, ...box) => draws.push({closed: bitmap.closed, box})} : null;
    }
}
const build = node => node.tag === undefined ? new Text(node.text ?? "") :
    Object.assign(new Element(node.tag, node.attrs), {childNodes: (node.children ?? []).map(build)});
const root = build(page.tree);
const descendants = function* (element) {
    for (const child of element.children) {
        yield child;
        yield* descendants(child);
    }
};
const find = (element, match) => descendants(element).find(match) ?? null;
const byId = id => find(root, element => element.getAttribute("id") === id);

const picker = byId("file");
const preview = byId("file-preview");
const announcement = byId("file-status");
const form = find(root, element => element.tagName === "form");
let chosen = [];
Object.defineProperty(picker, "files", {get: () => chosen, set: () => misuse.push("files assigned")});
Object.defineProperty(picker, "value", {get: () => chosen.length ? "C:\\fakepath\\" + chosen[0].name : "", set: () => misuse.push("value assigned")});
const choose = files => {
    chosen = files;
    picker.dispatchEvent(new Event("change"));
};
const file = (name, type, size) => ({name, type, size});
const flush = () => setImmediate();

// Decodes settle only when the test settles them.
const decodes = [];
const createImageBitmap = file => new Promise((resolve, reject) => {
    decodes.push({
        file,
        resolve(width, height) {
            const bitmap = {width, height, closed: false, close() { this.closed = true; }};
            resolve(bitmap);
            return bitmap;
        },
        reject: () => reject(new Error("decode failed")),
    });
});

const request = name => function () { misuse.push(name); };
const document = {
    getElementById: byId,
    createElement(tag) {
        created.push(tag);
        return new Element(tag);
    },
    write: request("document.write"),
};
const context = createContext({
    document, createImageBitmap,
    fetch: request("fetch"), XMLHttpRequest: request("XMLHttpRequest"), WebSocket: request("WebSocket"),
    EventSource: request("EventSource"), Image: request("Image"), FileReader: request("FileReader"),
    URL: {createObjectURL: request("createObjectURL")}, navigator: {sendBeacon: request("sendBeacon")},
});
for (const script of page.scripts) runInContext(script, context);

// rows lists the preview as a reader sees it.
const rows = () => preview.children.map(item => {
    const canvas = find(item, element => element.tagName === "canvas");
    const icon = find(item, element => element.getAttribute("role") === "img");
    return {
        name: find(item, element => element.tagName === "code").textContent,
        details: find(item, element => element.children.length === 0 && / bytes$/.test(element.textContent)).textContent,
        thumbnail: canvas ? "canvas " + canvas.width + "x" + canvas.height : icon ? "icon " + icon.getAttribute("aria-label") + " " + icon.textContent : "none",
    };
});
const submitted = () => {
    const event = new Event("submit", {cancelable: true});
    form.dispatchEvent(event);
    return !event.defaultPrevented;
};

switch (scenario) {
case "Selection": {
    const png = file("photo.png", "image/png", 1200);
    choose([png, file("report.pdf", "application/pdf", 3000), file("notes.txt", "text/plain", 42)]);
    await flush();
    assert.equal(preview.hidden, false);
    assert.equal(announcement.textContent, "3 files selected.");
    assert.deepEqual(decodes.map(decode => decode.file), [png]);
    const bitmap = decodes[0].resolve(400, 200);
    await flush();
    assert.equal(bitmap.closed, true);
    assert.deepEqual(rows(), [
        {name: "photo.png", details: "image/png, 1200 bytes", thumbnail: "canvas 96x48"},
        {name: "report.pdf", details: "application/pdf, 3000 bytes", thumbnail: "icon PDF document PDF"},
        {name: "notes.txt", details: "text/plain, 42 bytes", thumbnail: "none"},
    ]);
    assert.deepEqual(draws, [{closed: false, box: [0, 0, 96, 48]}]);
    break;
}
case "Replace": {
    choose([file("a.png", "image/png", 10), file("b.jpg", "image/jpeg", 20)]);
    await flush();
    choose([file("c.webp", "image/webp", 30), file("d.txt", "text/plain", 40)]);
    await flush();
    assert.deepEqual(rows().map(row => row.name), ["c.webp", "d.txt"]);
    assert.equal(decodes.length, 1, "the next decode waits for the pending one");
    const late = decodes[0].resolve(64, 64);
    await flush();
    assert.equal(late.closed, true);
    assert.equal(draws.length, 0);
    assert.deepEqual(decodes.map(decode => decode.file.name), ["a.png", "c.webp"]);
    decodes[1].resolve(50, 50);
    await flush();
    assert.deepEqual(rows().map(row => row.thumbnail), ["canvas 50x50", "none"]);

    // Clearing while a decode is pending leaves nothing to draw into.
    choose([file("e.png", "image/png", 50)]);
    await flush();
    choose([]);
    await flush();
    assert.equal(preview.hidden, true);
    assert.equal(preview.children.length, 0);
    assert.equal(announcement.textContent, "No files selected.");
    const cleared = decodes[2].resolve(10, 10);
    await flush();
    assert.equal(cleared.closed, true);
    assert.equal(draws.length, 1);

    // A stale failure still lets the next selection draw.
    choose([file("f.png", "image/png", 60), file("f2.png", "image/png", 65)]);
    await flush();
    choose([file("g.png", "image/png", 70)]);
    decodes[3].reject();
    await flush();
    assert.deepEqual(decodes.slice(3).map(decode => decode.file.name), ["f.png", "g.png"]);
    decodes[4].resolve(20, 10);
    await flush();
    assert.deepEqual(rows(), [{name: "g.png", details: "image/png, 70 bytes", thumbnail: "canvas 20x10"}]);
    break;
}
case "Fallback": {
    const markup = "<img src=x onerror=alert(1)><b>.png";
    choose([file(markup, "image/png", 64), file("logo.svg", "image/svg+xml", 80), file("README", "", 12), file("big.png", "image/png", 96 * 1024 + 1)]);
    await flush();
    assert.deepEqual(decodes.map(decode => decode.file.name), [markup]);
    decodes[0].reject();
    await flush();
    assert.deepEqual(rows(), [
        {name: markup, details: "image/png, 64 bytes", thumbnail: "none"},
        {name: "logo.svg", details: "image/svg+xml, 80 bytes", thumbnail: "none"},
        {name: "README", details: "unknown, 12 bytes", thumbnail: "none"},
        {name: "big.png", details: "image/png, 98305 bytes", thumbnail: "none"},
    ]);
    assert.equal(decodes.length, 1, "neither the SVG nor the oversized PNG is decoded");
    assert.ok(submitted());
    break;
}
case "Submit": {
    const files = [file("b.txt", "text/plain", 5), file("a.png", "image/png", 6), file("c.pdf", "application/pdf", 7)];
    choose(files);
    await flush();
    decodes[0].resolve(8, 8);
    await flush();
    assert.ok(submitted());
    assert.deepEqual(chosen, files);
    assert.deepEqual(Object.fromEntries(form.attrs), {method: "post", enctype: "multipart/form-data"});
    break;
}
}
assert.deepEqual(misuse, []);
assert.deepEqual([...new Set(created)].sort(), scenario === "Fallback" ? ["code", "div", "li", "span"] : ["canvas", "code", "div", "li", "span"]);
`
	for _, scenario := range []string{"Selection", "Replace", "Fallback", "Submit"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "Submit" {
				// The page posts its own multipart form back to its own URL,
				// in this order: picker, preview, polite status, Upload.
				// Without a script the preview stays hidden and empty.
				want := "default-src 'none'; script-src 'nonce-" + nonce[1] + "'; style-src 'nonce-" + nonce[1] + "'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
				if policy := w.Header().Get("Content-Security-Policy"); policy != want {
					t.Fatalf("CSP = %q, want %q", policy, want)
				}
				if !maps.Equal(form.Attrs, map[string]string{"method": "post", "enctype": "multipart/form-data"}) {
					t.Fatalf("form attributes = %q, want one multipart POST to this page", form.Attrs)
				}
				var fields []string
				for _, child := range form.Children {
					if child.Tag != "" {
						fields = append(fields, child.Tag+"#"+child.Attrs["id"]+"#"+child.Attrs["name"]+"#"+child.Attrs["role"])
					}
				}
				if !slices.Equal(fields, []string{"label###", "input#file#file#", "ol#file-preview##", "p#file-status##status", "button###"}) {
					t.Fatalf("form fields = %q", fields)
				}
				preview := form.Children[slices.IndexFunc(form.Children, func(n node) bool { return n.Attrs["id"] == "file-preview" })]
				if _, hidden := preview.Attrs["hidden"]; !hidden || preview.Children != nil {
					t.Fatal("the preview must start hidden and empty")
				}
			}
			cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", driver, "--", scenario)
			cmd.Stdin = bytes.NewReader(input)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("upload preview failed: %v\n%s", err, output)
			}
		})
	}
}
