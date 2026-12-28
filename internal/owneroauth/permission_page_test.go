//go:build linux || darwin

package owneroauth

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/html"
)

func attribute(n *html.Node, key string) (string, bool) {
	for _, attr := range n.Attr {
		if attr.Key == key {
			return attr.Val, true
		}
	}
	return "", false
}

// elements returns the elements inside n with the tag, or the class when
// selector starts with a dot, in document order.
func elements(n *html.Node, selector string) []*html.Node {
	var found []*html.Node
	for child := range n.Descendants() {
		class, _ := attribute(child, "class")
		if child.Type == html.ElementNode && (child.Data == selector || strings.HasPrefix(selector, ".") && slices.Contains(strings.Fields(class), selector[1:])) {
			found = append(found, child)
		}
	}
	return found
}

// element returns the only such element inside n.
func element(t *testing.T, n *html.Node, selector string) *html.Node {
	t.Helper()
	found := elements(n, selector)
	if len(found) != 1 {
		t.Fatalf("found %d %s elements in <%s>, want 1", len(found), selector, n.Data)
	}
	return found[0]
}

// visibleText is n's text with its white space collapsed.
func visibleText(n *html.Node) string {
	var text strings.Builder
	for child := range n.Descendants() {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	}
	return strings.Join(strings.Fields(text.String()), " ")
}

func parsePage(t *testing.T, page string) *html.Node {
	t.Helper()
	root, err := html.Parse(strings.NewReader(page))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// submission is what a browser without script posts when the owner selects
// the button with this text after flipping the named switches: the button's
// form's action, and that form's enabled hidden and checked fields as rendered.
func submission(t *testing.T, page, button string, flipped ...string) (string, url.Values) {
	t.Helper()
	root := parsePage(t, page)
	i := slices.IndexFunc(elements(root, "button"), func(n *html.Node) bool { return visibleText(n) == button })
	if i < 0 {
		t.Fatalf("the page has no %s button", button)
	}
	form := elements(root, "button")[i]
	if id, ok := attribute(form, "form"); ok {
		form = elements(root, "form")[slices.IndexFunc(elements(root, "form"), func(n *html.Node) bool { got, _ := attribute(n, "id"); return got == id })]
	} else {
		for form.Data != "form" {
			form = form.Parent
		}
	}
	if method, _ := attribute(form, "method"); method != "post" {
		t.Fatalf("%s does not post its form", button)
	}

	fields := url.Values{}
	found := 0
	for _, input := range elements(form, "input") {
		name, _ := attribute(input, "name")
		value, valued := attribute(input, "value")
		if !valued {
			value = "on"
		}
		kind, _ := attribute(input, "type")
		_, disabled := attribute(input, "disabled")
		_, checked := attribute(input, "checked")
		if kind == "checkbox" && !disabled && slices.Contains(flipped, name) {
			checked = !checked
			found++
		}
		if !disabled && (kind == "hidden" || kind == "checkbox" && checked) {
			fields.Add(name, value)
		}
	}
	if found != len(flipped) {
		t.Fatalf("the owner can flip %d of the switches %q", found, flipped)
	}
	action, _ := attribute(form, "action")
	return action, fields
}

type permissionRow struct {
	text string
	name string // of its switch, empty without one
	on   bool
	note string // shown in place of a switch
}

type permissionSection struct {
	name, kind, count string
	open              bool
	rows              []permissionRow
}

func permissionSections(t *testing.T, page string) []permissionSection {
	t.Helper()
	var sections []permissionSection
	for _, group := range elements(parsePage(t, page), "details") {
		summary := element(t, group, "summary")
		section := permissionSection{name: visibleText(element(t, summary, "strong")), count: visibleText(element(t, summary, ".count"))}
		section.kind, _ = attribute(group, "class")
		_, section.open = attribute(group, "open")
		for _, row := range elements(group, ".row") {
			got := permissionRow{text: visibleText(element(t, row, ".permission"))}
			if notes := elements(row, ".required"); len(notes) != 0 {
				got.note = visibleText(notes[0])
			}
			if inputs := elements(row, "input"); len(inputs) != 0 {
				// The whole row is the label of its one switch.
				if kind, _ := attribute(inputs[0], "type"); len(inputs) != 1 || row.Data != "label" || kind != "checkbox" {
					t.Fatalf("%q is not a labelled switch", got.text)
				}
				got.name, _ = attribute(inputs[0], "name")
				_, got.on = attribute(inputs[0], "checked")
			}
			element(t, row, "svg")
			section.rows = append(section.rows, got)
		}
		if len(elements(group, "input")) != len(slices.DeleteFunc(slices.Clone(section.rows), func(r permissionRow) bool { return r.name == "" })) {
			t.Fatalf("%s has a switch outside its rows", section.name)
		}
		sections = append(sections, section)
	}
	return sections
}

// The page on which the owner chooses permissions sorts them into groups
// around the fields that choose reads.
func TestPermissionPage(t *testing.T) {
	t.Run("Groups", func(t *testing.T) {
		sentences := permissionSentences()
		section := func(name, kind string, on bool, scopes ...string) permissionSection {
			want := permissionSection{name: name, kind: kind, count: strconv.Itoa(len(scopes)) + " total"}
			for _, scope := range scopes {
				want.rows = append(want.rows, permissionRow{text: scope + " lets this client " + sentences[scope] + ".", name: scope, on: on})
			}
			return want
		}
		read := permissionSection{name: "Read", kind: "read", count: "1 total", open: true,
			rows: []permissionRow{{text: "mail.read lets this client read your mail.", note: "Required"}}}
		organize := section("Organize", "write", true, keptScopes[:6]...)
		send := section("Send", "write", true, "mail.send.messages")

		for scope, want := range map[string][]permissionSection{
			broadScopes:                         {read, organize, send, section("Destructive", "destructive", false, destructiveScopes...)},
			"mail.read mail.send":               {read, send, section("Destructive", "destructive", false, "mail.send.unsubscribe")},
			"mail.organize.labels":              {section("Organize", "write", true, "mail.organize.labels")},
			"mail.read mail.organize.trash":     {read, section("Destructive", "destructive", false, "mail.organize.trash")},
			"mail.read mail.send mail.organize": {read, organize, send, section("Destructive", "destructive", false, destructiveScopes...)},
		} {
			_, page := newDraftFixture(t, "").ask(t, scope)
			if got := permissionSections(t, page); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: grouped as %+v\nwant %+v", scope, got, want)
			}
		}
		_, page := newDraftFixture(t, "").ask(t, broadScopes)
		if key := visibleText(element(t, parsePage(t, page), ".key")); key != "Read Write Destructive" {
			t.Errorf("the key reads %q", key)
		}
		testSelectedCounts(t, page)
	})

	t.Run("Summary", func(t *testing.T) {
		p, page := newDraftFixture(t, "").ask(t, broadScopes)
		root := parsePage(t, page)
		// On a short screen .request scrolls in place of .groups.
		request := element(t, root, ".request")
		summary, groups := element(t, root, "dl"), element(t, request, ".groups")

		var values []string
		for _, value := range elements(summary, "dd") {
			values = append(values, visibleText(value))
		}
		if want := []string{`"Broad\x1b.test"`, `"` + p.redirect + `"`, broadScopes}; !slices.Equal(values, want) {
			t.Errorf("the summary shows %q, want %q", values, want)
		}
		order := slices.Collect(root.Descendants())
		if slices.Index(order, summary) > slices.Index(order, groups) {
			t.Error("the summary does not stand above the groups")
		}
		if len(elements(groups, "details")) != len(elements(root, "details")) {
			t.Error("a group stands outside the scrolling list")
		}
		var buttons []string
		for _, button := range elements(element(t, root, ".actions"), "button") {
			buttons = append(buttons, visibleText(button))
		}
		if !slices.Equal(buttons, []string{"Deny", "Continue"}) || len(elements(root, "button")) != 2 || len(elements(request, ".actions")) != 0 {
			t.Errorf("the buttons outside the scrolling list are %q", buttons)
		}
		if renderedComparison.MatchString(page) || renderedOwner.MatchString(page) {
			t.Error("the comparison code or finish proof precedes the choice")
		}
	})

	t.Run("Fields", func(t *testing.T) {
		f := newDraftFixture(t, "")
		p, page := f.ask(t, broadScopes)
		action, fields := submission(t, page, "Continue")
		if want := p.selection(keptScopes...); action != "signin" || !reflect.DeepEqual(fields, want) {
			t.Fatalf("Continue posts %v to %s, want %v", fields, action, want)
		}
		// Flipping every switch proves what each one submits.
		_, fields = submission(t, page, "Continue", slices.Concat(keptScopes, destructiveScopes)...)
		if want := p.selection(destructiveScopes...); !reflect.DeepEqual(fields, want) {
			t.Fatalf("every switch flipped posts %v, want %v", fields, want)
		}
		_, fields = submission(t, page, "Continue", "mail.organize.labels", "mail.organize.trash")
		w := publicRequest(f.a, "POST", "/owner/signin", fields, p.cookies, nil)
		if want := "mail.read mail.draft mail.organize.move mail.organize.folders mail.organize.attachments mail.organize.forward_drafts mail.organize.trash mail.send.messages"; w.Code != http.StatusOK || f.listed(t).Scopes != want {
			t.Fatalf("the submitted selection returned %d and chose %q", w.Code, f.listed(t).Scopes)
		}
		if !strings.Contains(page, choiceStyles) || strings.Contains(w.Body.String(), choiceStyles) {
			t.Error("the choice's styles are not on its page alone")
		}
	})

	t.Run("Deny", func(t *testing.T) {
		for _, chosen := range []bool{false, true} {
			f := newDraftFixture(t, "")
			var last AuditEvent
			f.a.settings.Audit = func(event AuditEvent) { last = event }
			p, page := f.ask(t, broadScopes)
			other := f.authorize(t, registerClient(t, f.a, registration{Name: "Other.test", Redirects: []string{nativeRedirect}, Grants: []string{"authorization_code", "refresh_token"}}), broadScopes)
			if chosen {
				f.choose(t, p, "mail.organize.labels")
			}
			action, form := submission(t, page, "Deny")
			if action != "signin" {
				t.Fatalf("Deny posts to %s", action)
			}

			for name, refused := range map[string]struct {
				cookies []*http.Cookie
				headers http.Header
			}{
				"no cookie":       {nil, nil},
				"another request": {other.cookies, nil},
				"another browser": {[]*http.Cookie{{Name: p.cookies[0].Name, Value: other.cookies[0].Value}}, nil},
				"another origin":  {p.cookies, http.Header{"Origin": {"https://site.test"}}},
				"no origin":       {p.cookies, http.Header{"Origin": nil}},
			} {
				if w := publicRequest(f.a, "POST", "/owner/signin", form, refused.cookies, refused.headers); w.Code != http.StatusForbidden {
					t.Errorf("%s: Deny returned %d", name, w.Code)
				}
			}
			pending := pendingRequest(t, f.a, p.clientID) // still there

			w := publicRequest(f.a, "POST", "/owner/signin", form, p.cookies, nil)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<h1>Request denied</h1>") {
				t.Fatalf("Deny returned %d", w.Code)
			}
			if want := (AuditEvent{Event: "oauth_deny", ClientID: p.clientID, ClientName: "Broad\x1b.test", Redirect: "http://127.0.0.1:9876"}); last != want {
				t.Errorf("audited %+v, want %+v", last, want)
			}
			if f.a.approve(t.Context(), "", pending.comparison, []string{pending.listing}, false) == nil || storedDeliveries(t, f.a) != 0 {
				t.Fatal("approved a denied request")
			}
			if _, err := f.a.finish(pending.owner, pending.browser); err == nil {
				t.Fatal("collected a code for a denied request")
			}
			for _, late := range []url.Values{p.selection("mail.organize.labels"), form, {"request": {p.request}}} {
				if w := publicRequest(f.a, "POST", "/owner/signin", late, p.cookies, nil); w.Code != http.StatusForbidden {
					t.Errorf("a denied request still answers with %d", w.Code)
				}
			}

			// The other request goes on, and the window still admits the client.
			f.choose(t, other, "mail.send.messages")
			f.terminalApprove(t, other)
			requireScope(t, f.a, f.collect(t, other), "mail.read mail.send.messages")
			if name, known := f.a.lookupName(p.clientID); !known || name != "Broad\x1b.test" {
				t.Error("the audit lost the name of a client its window still admits")
			}
			p = f.authorize(t, p.clientID, broadScopes)

			// Once another window opens, a denied request leaves nothing behind.
			form.Set("request", p.request)
			f.a.start()
			if w := publicRequest(f.a, "POST", "/owner/signin", form, p.cookies, nil); w.Code != http.StatusOK {
				t.Fatalf("Deny after the window closed returned %d", w.Code)
			}
			if _, known := f.a.lookupName(p.clientID); known {
				t.Error("the audit still names a client no window admits")
			}
		}
	})

	t.Run("Escaped", func(t *testing.T) {
		f := newDraftFixture(t, "")
		f.a.start()
		const name = `</code><img src=x onerror="alert(1)"><script>alert(2)</script>`
		const redirect = `https://client.test/callback?tag=</code><b style="top:0">'x'</b>`
		id := registerClient(t, f.a, registration{Name: name, Redirects: []string{redirect}})
		q := authorizationQuery(id, redirect)
		q.Set("scope", broadScopes)
		cookies := publicRequest(f.a, "GET", "/authorize?"+q.Encode(), nil, nil, nil).Result().Cookies()
		w := publicRequest(f.a, "POST", "/owner/signin", url.Values{"request": {pendingRequest(t, f.a, id).requestID}}, cookies, nil)
		root := parsePage(t, w.Body.String())

		values := elements(element(t, root, "dl"), "dd")
		if visibleText(values[0]) != strconv.QuoteToASCII(name) || visibleText(values[1]) != strconv.QuoteToASCII(redirect) {
			t.Errorf("the summary shows %s and %s", visibleText(values[0]), visibleText(values[1]))
		}
		if len(elements(root, "img")) != 0 || len(elements(root, "b")) != 0 {
			t.Error("the client's markup reached the page")
		}

		policy := w.Header().Get("Content-Security-Policy")
		nonce := regexp.MustCompile(`^default-src 'none'; script-src 'nonce-([A-Za-z0-9_-]+)'; style-src 'nonce-([A-Za-z0-9_-]+)'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'$`).FindStringSubmatch(policy)
		if nonce == nil || nonce[1] != nonce[2] {
			t.Fatalf("the page's policy is %q", policy)
		}
		for _, tag := range []string{"style", "script"} {
			if got, _ := attribute(element(t, root, tag), "nonce"); got != nonce[1] {
				t.Errorf("the page's %s lacks the response's nonce", tag)
			}
		}
		for n := range root.Descendants() {
			for _, attr := range n.Attr {
				if attr.Key == "style" || attr.Key == "src" || strings.HasPrefix(attr.Key, "on") {
					t.Errorf("<%s> carries the %s attribute", n.Data, attr.Key)
				}
			}
		}
	})
}

// testSelectedCounts runs the page's script in a Node VM against its elements:
// once shown, and after each change, every group states its selected count.
func testSelectedCounts(t *testing.T, page string) {
	t.Helper()
	type node struct {
		Tag      string
		Attrs    map[string]string
		Children []node
	}
	var convert func(*html.Node) node
	convert = func(n *html.Node) node {
		converted := node{Tag: n.Data, Attrs: make(map[string]string)}
		for _, attr := range n.Attr {
			converted.Attrs[attr.Key] = attr.Val
		}
		for child := range n.ChildNodes() {
			if child.Type == html.ElementNode {
				converted.Children = append(converted.Children, convert(child))
			}
		}
		return converted
	}
	root := parsePage(t, page)
	input, err := json.Marshal(map[string]any{"body": convert(element(t, root, "body")), "script": element(t, root, "script").FirstChild.Data})
	if err != nil {
		t.Fatal(err)
	}

	const driver = `
import assert from "node:assert/strict";
import {readFileSync} from "node:fs";
import {createContext, runInContext} from "node:vm";

const page = JSON.parse(readFileSync(0, "utf8"));
class Element extends EventTarget {
    constructor({Tag, Attrs, Children}) {
        super();
        Object.assign(this, {tag: Tag, attrs: Attrs, checked: "checked" in Attrs});
        this.descendants = (Children ?? []).map(child => new Element(child)).flatMap(child => [child, ...child.descendants]);
    }
    matches(selector) {
        return selector.split(", ").some(part => {
            const [, tag, name, checked] = part.match(/^([a-z]*)(?:\.([a-z]+))?(:checked)?$/);
            return (!tag || tag === this.tag) && (!name || (this.attrs.class ?? "").split(" ").includes(name)) && (!checked || this.checked);
        });
    }
    querySelectorAll(selector) { return this.descendants.filter(element => element.matches(selector)); }
    querySelector(selector) { return this.querySelectorAll(selector)[0]; }
}

const body = new Element(page.body);
const byAttribute = (key, value) => body.descendants.find(element => element.attrs[key] === value);
const window = new EventTarget();
runInContext(page.script, createContext({
    document: {getElementById: id => byAttribute("id", id)},
    addEventListener: window.addEventListener.bind(window),
}));
const counts = () => body.querySelectorAll(".count").map(element => element.textContent);
const turn = (name, on) => {
    byAttribute("name", name).checked = on;
    byAttribute("id", "choice").dispatchEvent(new Event("change"));
};

window.dispatchEvent(new Event("pageshow"));
assert.deepEqual(counts(), ["1 of 1 selected", "6 of 6 selected", "1 of 1 selected", "0 of 4 selected"]);
turn("mail.draft", false);
turn("mail.organize.trash", true);
assert.deepEqual(counts(), ["1 of 1 selected", "5 of 6 selected", "1 of 1 selected", "1 of 4 selected"]);

// Going back shows the page again with whatever the browser restored.
byAttribute("name", "mail.send.messages").checked = false;
window.dispatchEvent(new Event("pageshow"));
assert.deepEqual(counts(), ["1 of 1 selected", "5 of 6 selected", "0 of 1 selected", "1 of 4 selected"]);
`
	cmd := exec.CommandContext(t.Context(), "node", "--input-type=module", "-e", driver)
	cmd.Stdin = bytes.NewReader(input)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("selected counts: %v\n%s", err, output)
	}
}
