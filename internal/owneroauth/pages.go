package owneroauth

import (
	"hash/crc32"
	"html/template"
	"net/http"
	"strconv"
	"strings"
)

type pageData struct {
	review
	Title, Nonce   string
	FormOwner      string // the approval form's finish proof
	TailnetApprove string // private approval URL when the owner opted in
	TailnetOnly    bool   // sign-in can complete without a terminal window
	Next           string // the same-tab path's next address, with its proof as the fragment
	Decision       string // the same-tab review's proof
	Callback       string // the origin the finishing page may reach through its form
	Reviews        []review
	Upload         DraftUpload // the files the upload page kept
}

// choiceStyles reach only choicePage, the one page with offers. On a short
// screen its request scrolls with the groups, to leave them room.
const choiceStyles = `.choice { min-height: 100dvh; padding: .5rem; line-height: 1.4; }
.choice main { display: flex; flex-direction: column; height: min(100dvh - 1rem, 46rem); padding: 1rem; }
.choice h1 { margin-bottom: .5rem; font-size: 1.25rem; }
.choice p { margin: 0 0 .5rem; }
.choice dl { margin: 0; }
.choice dd { max-height: 4.9em; overflow-y: auto; margin: 0 0 .375rem; }
.choice dl, .choice p, .choice .row { font-size: .875rem; }
#choice, .request { flex: 1; display: flex; flex-direction: column; min-height: 0; }
.read { --tint: #65a6f6; }
.write { --tint: #34b87b; }
.destructive { --tint: #ed9145; }
.key { display: flex; flex-wrap: wrap; gap: 0 1rem; }
.key span::before {
	content: ""; display: inline-block; width: .75rem; height: .75rem; margin-right: .375rem;
	background: var(--tint); border-radius: .25rem; vertical-align: -.05rem;
}
.groups { flex: 1; min-height: 0; overflow-y: auto; scrollbar-gutter: stable; }
details { border: 1px solid var(--border); border-left: .25rem solid var(--tint); border-radius: .5rem; }
details + details { margin-top: .375rem; }
summary { display: flex; align-items: center; gap: .75rem; min-height: 2.5rem; padding: .25rem .75rem; cursor: pointer; list-style: none; }
summary::-webkit-details-marker { display: none; }
summary:focus-visible { outline: 2px solid var(--accent); outline-offset: -3px; }
.count { margin-left: auto; font-size: .875rem; }
.chevron { width: .5rem; height: .5rem; border: solid; border-width: 0 2px 2px 0; transform: rotate(45deg); }
[open] .chevron { transform: rotate(225deg); }
.row { display: flex; align-items: center; gap: .75rem; padding: .5rem .75rem; border-top: 1px solid var(--border); font-weight: 400; }
label.row { cursor: pointer; }
.row svg {
	flex: none; width: 1.75rem; height: 1.75rem; padding: .3rem; background: var(--tint); border-radius: .4rem;
	fill: none; stroke: #14261a; stroke-width: 2; stroke-linecap: round; stroke-linejoin: round;
}
.permission { flex: 1; min-width: 0; }
.permission strong, .allows { display: block; }
.allows::first-letter { text-transform: uppercase; }
.required { font-weight: 600; }
.row input {
	flex: none; appearance: none; width: 2.75rem; height: 1.5rem; margin: 0; padding: .125rem; cursor: pointer;
	border: 2px solid var(--text); border-radius: .75rem;
}
.row input::before { content: ""; display: block; width: 1rem; height: 1rem; background: var(--text); border-radius: 50%; }
.row input:checked { background: var(--tint); }
.row input:checked::before { margin-left: auto; background: #14261a; }
.row input:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.actions { display: flex; gap: .75rem; padding-top: .75rem; }
.actions button { flex: 1; margin: 0; }
@media (max-height: 40rem) {
	.request { display: block; overflow-y: auto; }
	.groups { overflow: visible; }
}
@media (forced-colors: active) { .row input { appearance: auto; } }
`

const pageHeader = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style nonce="{{.Nonce}}">
:root {
	color-scheme: light;
	--background: #f1f4f1; --card: #fff; --text: #1d2b25; --border: #c9d3cc;
	--accent: #245d44; --on-accent: #fff;
}
@media (prefers-color-scheme: dark) {
	:root {
		color-scheme: dark;
		--background: #141b17; --card: #202a24; --text: #edf4ee; --border: #46554b;
		--accent: #a1dbb8; --on-accent: #14261a;
	}
}
* { box-sizing: border-box; }
body {
	margin: 0; min-height: 100vh; display: grid; place-items: center; padding: 1rem;
	font: 1rem/1.5 system-ui, sans-serif; background: var(--background); color: var(--text);
}
main {
	width: min(100%, 32rem); min-width: 0; padding: clamp(1.25rem, 5vw, 2.5rem);
	background: var(--card); border: 1px solid var(--border); border-radius: 1rem;
}
h1 { font-size: 1.6rem; line-height: 1.2; margin: 0 0 1rem; }
main > :last-child { margin-bottom: 0; }
dt { font-weight: 600; }
dd { margin: .125rem 0 .75rem; }
.client { display: flex; align-items: center; gap: .5rem; }
.mark {
	flex: none; display: grid; place-items: center; width: 1.75rem; height: 1.75rem;
	font-size: 1rem; line-height: 1; color: #fff; border-radius: .4rem;
}
.neutral { background: #5a6560; }
.violet { background: #6941b0; }
.magenta { background: #9b2d7f; }
.teal { background: #17697a; }
.olive { background: #6a5f12; }
code { font-family: ui-monospace, monospace; overflow-wrap: anywhere; }
button, .button {
	font: inherit; font-weight: 600; cursor: pointer; border-radius: .5rem; padding: .5rem .9rem;
	color: var(--on-accent); background: var(--accent); border: 1px solid var(--accent);
}
.button { display: inline-block; text-decoration: none; }
button:focus-visible, .button:focus-visible { outline: 2px solid var(--accent); outline-offset: 3px; }
.comparison {
	display: flex; align-items: center; flex-wrap: wrap; gap: .75rem; padding: .75rem 1rem;
	background: var(--background); border: 1px solid var(--border); border-radius: .5rem;
}
#comparison-code { font-size: 1.5rem; letter-spacing: .06em; }
#copy-code, .secondary { margin-left: auto; color: var(--accent); background: var(--card); }
.steps { margin: 0; padding-left: 1.5rem; }
.steps > li + li { margin-top: 1rem; }
.steps p, .steps .comparison { margin: 0 0 .5rem; }
.fallback { border-top: 1px solid var(--border); }
.fallback summary { padding: .75rem 0; font-weight: 600; cursor: pointer; }
.fallback summary:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
label { display: block; font-weight: 600; }
input[name="code"], input[type="file"] { font: inherit; margin: .25rem 0 1rem; padding: .4rem; width: 100%; }
.handle { user-select: all; }
.files { padding-left: 1.25rem; }
.preview { margin: 0 0 1rem; overflow-wrap: anywhere; }
.preview li + li { margin-top: .5rem; }
.preview-row { display: flex; align-items: center; gap: .75rem; }
.preview-row > :last-child { min-width: 0; }
.preview code { display: block; }
.thumb {
	flex: none; display: grid; place-items: center; width: 3rem; height: 3rem; font-size: .75rem; font-weight: 600;
	background: var(--background); border: 1px solid var(--border); border-radius: .25rem;
}
.thumb canvas { display: block; max-width: 100%; max-height: 100%; }
[role="status"] { font-size: .9rem; }
{{if .Offers}}` + choiceStyles + `{{end}}</style>
</head>
<body{{if .Offers}} class="choice"{{end}}>
<main>
<h1>{{.Title}}</h1>
`

func page(title, content string) *template.Template {
	return template.Must(template.New(title).Funcs(template.FuncMap{"quote": strconv.QuoteToASCII, "href": href}).Parse(pageHeader + content + "\n</main></body></html>"))
}

// href links to exactly the address. In a plain href, html/template
// percent-encodes quotes and parentheses, which the base path may hold and
// the private listener matches literally.
func href(address string) template.HTMLAttr {
	return template.HTMLAttr(`href="` + template.HTMLEscapeString(address) + `"`)
}

var signinPage = page("Sign in to Croton", `
<form method="post" action="owner/signin">
	<input type="hidden" name="request" value="{{.RequestID}}">
</form>
<script nonce="{{.Nonce}}">
document.forms[0].submit();
</script>`)

// clientMark is the tile beside a client's name on choicePage and reviewPage.
// It says no more than that name, which the client reports itself.
type clientMark struct{ Text, Tone string }

// markTones are the styled tones a name may get, apart from the permission
// colors.
var markTones = []string{"violet", "magenta", "teal", "olive"}

// Mark is the first letter of the client's name, in a tone that stays with
// the name, or a neutral dot when the name starts with anything but an ASCII
// letter.
func (r review) Mark() clientMark {
	name := strings.TrimSpace(r.Name)
	initial := strings.ToUpper(name[:min(1, len(name))])
	if initial < "A" || initial > "Z" {
		return clientMark{Text: "•", Tone: "neutral"}
	}
	return clientMark{Text: initial, Tone: markTones[crc32.ChecksumIEEE([]byte(name))%uint32(len(markTones))]}
}

// clientName keeps the tile on the label's line. Beside the name it would
// narrow it, and on choicePage a name that then has to scroll takes a Tab stop.
const clientName = `<dt class="client"><span class="mark {{.Mark.Tone}}" aria-hidden="true">{{.Mark.Text}}</span> Self-reported client name</dt><dd><code>{{quote .Name}}</code></dd>`

// permissionGroup is one collapsible section of choicePage. Its icon is the
// path of a 24 by 24 outline.
type permissionGroup struct {
	Name, Kind, Icon string
	Required         bool // its permissions come with the request, so they have no switch
	Permissions      []NarrowScope
}

// Groups sorts the permissions of a request for choicePage, which leaves out
// each group without any.
func (r review) Groups() []permissionGroup {
	read := permissionGroup{Name: "Read", Kind: "read", Icon: "M3 5h18v14H3zM3 7l9 6 9-6", Required: true}
	organize := permissionGroup{Name: "Organize", Kind: "write", Icon: "M3 5h6l2 3h10v11H3z"}
	send := permissionGroup{Name: "Send", Kind: "write", Icon: "M21 3 10 14M21 3l-7 18-4-7-7-4z"}
	destructive := permissionGroup{Name: "Destructive", Kind: "destructive", Icon: "M12 3 2 20h20zM12 9v5M12 17v.1"}

	if r.Reads {
		read.Permissions = []NarrowScope{{Scope: ScopeRead, Allows: "read your mail"}}
	}
	for _, offer := range r.Offers {
		group := &organize
		switch {
		case offer.Destructive:
			group = &destructive
		case offer.Group == ScopeSend:
			group = &send
		}
		group.Permissions = append(group.Permissions, offer)
	}
	return []permissionGroup{read, organize, send, destructive}
}

// choicePage precedes approvePage when a client asks for mail writes that need
// the terminal. Each switch is named for its scope, because the form reader
// refuses a repeat. Without script a group shows only its total, since a
// selected count would go stale. Deny has its own form, so that pressing Enter
// in the choice continues.
var choicePage = page("Choose permissions", `
<form id="deny" method="post" action="signin">
	<input type="hidden" name="request" value="{{.RequestID}}">
	<input type="hidden" name="decision" value="deny">
</form>
<form id="choice" method="post" action="signin" autocomplete="off">
	<input type="hidden" name="request" value="{{.RequestID}}">
	<input type="hidden" name="choice" value="on">
	<div class="request">
		<dl>
			`+clientName+`
			<dt>Redirect URI</dt><dd><code>{{quote .Redirect}}</code></dd>
			<dt>Requested scopes</dt><dd><code>{{.Scopes}}</code></dd>
		</dl>
		<p>Choose which permissions to allow. Nothing is granted until you approve your choice in the terminal.</p>
		<p class="key"><span class="read">Read</span> <span class="write">Write</span> <span class="destructive">Destructive</span></p>
		<div class="groups">
{{range $group := .Groups}}{{if .Permissions}}			<details class="{{.Kind}}"{{if .Required}} open{{end}}>
				<summary><strong>{{.Name}}</strong> <span class="count">{{len .Permissions}} total</span> <span class="chevron"></span></summary>
{{range .Permissions}}				{{if $group.Required}}<div class="row">{{else}}<label class="row">{{end}}
					<svg viewBox="0 0 24 24" aria-hidden="true"><path d="{{$group.Icon}}"/></svg>
					<span class="permission"><strong><code>{{.Scope}}</code></strong> <span class="allows">lets this client {{.Allows}}.</span></span>
					{{if $group.Required}}<span class="required">Required</span>{{else}}<input type="checkbox" name="{{.Scope}}"{{if not .Destructive}} checked{{end}}>{{end}}
				{{if $group.Required}}</div>{{else}}</label>{{end}}
{{end}}			</details>
{{end}}{{end}}		</div>
	</div>
	<div class="actions">
		<button class="secondary" form="deny">Deny</button>
		<button>Continue</button>
	</div>
</form>
<script nonce="{{.Nonce}}">
const choice = document.getElementById("choice");

function count() {
	for (const group of choice.querySelectorAll("details")) {
		const total = group.querySelectorAll(".row").length;
		const selected = group.querySelectorAll("input:checked, .required").length;
		group.querySelector(".count").textContent = selected + " of " + total + " selected";
	}
}

choice.addEventListener("change", count);
// This also follows any switches the browser restores on going back.
addEventListener("pageshow", count);
</script>`)

var choiceDeniedPage = page("Request denied", `
<p>The request is closed and grants nothing. To try again, start sign-in again from your MCP client. If the pairing window has closed, run <code>croton-mcp pair</code> in your terminal first.</p>`)

const draftAccess = `<p>With your approval, this client can read mail and create drafts. It cannot send, move or delete mail.</p>`

const readAccess = `<p>With your approval, this client can read mail. It cannot create drafts, or send, move or delete mail.</p>`

// approvePage leads with the same-tab review when the request has one, and
// closes the code steps below it. The page cannot tell whether that review
// opens in this browser, so the title of those steps stays visible.
var approvePage = page("Approve Croton client", `
<dl>
	<dt>Self-reported client name</dt><dd><code>{{quote .Name}}</code></dd>
	<dt>Redirect URI (return address)</dt><dd><code>{{quote .Redirect}}</code></dd>
</dl>
{{if .Draft}}`+draftAccess+`
{{else if .Next}}`+readAccess+`
{{end}}{{with .Next}}<p><a class="button" {{href .}}>Review permissions</a></p>
<details class="fallback">
<summary>Page didn't open? Use a code</summary>
{{end}}<ol class="steps">
	<li>
		{{if .TailnetOnly}}<p>Open <code>{{.TailnetApprove}}</code> in a browser on another of your tailnet devices.</p>
		{{else}}<p>Run <code>croton-mcp approve</code> in your terminal.</p>
		{{with .TailnetApprove}}<p>To approve read {{if $.Draft}}and draft {{end}}access from a browser on your tailnet instead, open <code>{{.}}</code>.</p>
		{{end}}{{end}}{{with .TailnetApprove}}<a class="button" {{href .}} target="_blank" rel="noopener noreferrer">Open approval page in new tab</a>
	{{end}}</li>
	<li>
		<p>Check the client and return address there, then enter this code.</p>
		<div class="comparison">
			<code id="comparison-code"><strong>{{.Code}}</strong></code>
			<button type="button" id="copy-code">Copy code</button>
		</div>
		<p role="status" id="copy-status"></p>
	</li>
	<li>
		<p>Come back to this tab and select <strong>Continue after approval</strong>.</p>
		<form method="post" action="finish">
			<input type="hidden" name="request" value="{{.RequestID}}">
			<input type="hidden" name="owner" value="{{.FormOwner}}">
			<button>Continue after approval</button>
		</form>
	</li>
</ol>
{{if .Next}}</details>
{{end}}<script nonce="{{.Nonce}}">
document.getElementById("copy-code").addEventListener("click", async () => {
	const code = document.getElementById("comparison-code");
	const status = document.getElementById("copy-status");
	try {
		await navigator.clipboard.writeText(code.textContent);
		status.textContent = "Code copied.";
	} catch {
		const range = document.createRange();
		range.selectNodeContents(code);
		const selection = window.getSelection();
		selection.removeAllRanges();
		selection.addRange(range);
		status.textContent = "Code selected. Copy it using your browser.";
	}
});
</script>`)

const privateApproveForms = `
{{range .Reviews}}<dl>
	<dt>Self-reported client name</dt><dd><code>{{quote .Name}}</code></dd>
	<dt>Client ID</dt><dd><code>{{quote .Client}}</code></dd>
	<dt>Redirect URI</dt><dd><code>{{quote .Redirect}}</code></dd>
	<dt>Resource</dt><dd><code>{{quote .Resource}}</code></dd>
	<dt>Requested scopes</dt><dd><code>{{.Scopes}}</code></dd>
</dl>
{{if .Draft}}` + draftAccess + `
{{end}}<form method="post">
	<input type="hidden" name="request" value="{{.RequestID}}">
	<label for="code-{{.RequestID}}">Comparison code shown in the browser that started sign-in</label>
	<input id="code-{{.RequestID}}" name="code" autocomplete="off" required>
	<button name="decision" value="approve">Approve read {{if .Draft}}and draft {{end}}access</button>
	<button class="secondary" name="decision" value="deny" formnovalidate>Deny</button>
</form>
{{end}}`

var privateApprovePage = page("Approve read access", privateApproveForms)

// privateDraftApprovePage lists a draft request, with any read-only ones.
var privateDraftApprovePage = page("Approve mail access", privateApproveForms)

const privateApprovedReturn = `
<p>Return to the browser that started sign-in and select <strong>Continue after approval</strong>.</p>`

var privateApprovedPage = page("Read access approved", privateApprovedReturn)

var privateDraftApprovedPage = page("Read and draft access approved", `
`+draftAccess+privateApprovedReturn)

var privateDeniedPage = page("Request denied", `
{{if .TailnetOnly}}<p>The request is closed. Start sign-in again from your MCP client to retry.</p>
{{else}}<p>The pairing window is closed. Run <code>croton-mcp pair</code> in your terminal to start again.</p>
{{end}}`)

// postFragment takes a proof from the fragment, which browsers send to no
// server, and clears it from the address before posting it.
const postFragment = `
<script nonce="{{.Nonce}}">
const form = document.forms[0];
const proof = location.hash.slice(1);
if (proof) {
	history.replaceState(null, "", location.pathname);
	form.elements[0].value = proof;
	form.submit();
}
</script>`

var handoffPage = page("Opening the request", `
<p>Croton opens the request you selected with <strong>Review permissions</strong>. If this page stays, go back to the sign-in page and use its comparison code, or start sign-in again from your MCP client.</p>
<form method="post" action="review">
	<input type="hidden" name="handoff">
</form>`+postFragment)

// reviewPage sends one decision: a second tap would replace the first answer,
// which alone carries the receipt.
var reviewPage = page("Review permissions", `
<dl>
	`+clientName+`
	<dt>Redirect URI</dt><dd><code>{{quote .Redirect}}</code></dd>
	<dt>Requested scopes</dt><dd><code>{{.Scopes}}</code></dd>
</dl>
{{if .Draft}}`+draftAccess+`
{{else}}`+readAccess+`
{{end}}<p>Approve only a request you started yourself. If you did not just connect this app, select Deny.</p>
<form method="post" action="review">
	<input type="hidden" name="review" value="{{.Decision}}">
	<button name="decision" value="approve">Approve</button>
	<button class="secondary" name="decision" value="deny">Deny</button>
</form>
<script nonce="{{.Nonce}}">
let sent = false;
document.forms[0].addEventListener("submit", event => {
	if (sent) event.preventDefault();
	sent = true;
});
// The browser may restore this page on going back.
addEventListener("pageshow", () => { sent = false; });
</script>`)

// sameTabApprovedPage opens its one link, whose fragment carries the receipt.
var sameTabApprovedPage = page("Request approved", `
<p>Croton is returning you to the app. If this page stays, select <strong>Return to the app</strong>.</p>
<p><a class="button" {{href .Next}}>Return to the app</a></p>
<script nonce="{{.Nonce}}">
location.replace(document.querySelector("a").href);
</script>`)

var returnPage = page("Finishing sign-in", `
<p>Croton is returning you to the app. If this page stays, start sign-in again from your MCP client.</p>
<form method="post" action="finish">
	<input type="hidden" name="receipt">
</form>`+postFragment)

var uploadPage = page("Share files with one draft", `
<p>Choose one to ten nonempty files totaling at most 18,000,000 bytes, each named with letters, digits, dots, hyphens and underscores. Croton keeps them in memory only, for one MCP client you authorized to save in one new draft or one replacement of an existing draft, in the order the next page lists them.</p>
<p>The complete encoded draft, including its body, headers and attachments, may be at most 24,000,000 bytes. Files within the upload limit may still exceed the draft limit when encoded.</p>
<form method="post" enctype="multipart/form-data">
	<label for="file">Files to attach</label>
	<input id="file" name="file" type="file" multiple required>
	<ol class="files preview" id="file-preview" hidden></ol>
	<p role="status" id="file-status"></p>
	<button>Upload</button>
</form>
<script nonce="{{.Nonce}}">
// The preview reads the chosen files in this browser only, shows every name
// as text and decodes one thumbnail at a time.
const picker = document.getElementById("file");
const preview = document.getElementById("file-preview");
const announcement = document.getElementById("file-status");
const drawable = ["image/png", "image/jpeg", "image/webp"];
const thumbnail = 96;
let selection = 0;
let decoding = Promise.resolve();

function show() {
	const current = ++selection;
	const files = Array.from(picker.files);
	const images = [];
	preview.replaceChildren(...files.map(file => {
		const thumb = document.createElement("span");
		thumb.className = "thumb";
		if (file.type === "application/pdf") {
			thumb.setAttribute("role", "img");
			thumb.setAttribute("aria-label", "PDF document");
			thumb.textContent = "PDF";
		} else if (drawable.includes(file.type) && file.size <= 96 * 1024) {
			images.push([file, thumb]);
		}
		const name = document.createElement("code");
		name.textContent = file.name;
		const details = document.createElement("span");
		details.textContent = (file.type || "unknown") + ", " + file.size + " bytes";
		const meta = document.createElement("span");
		meta.append(name, details);
		const row = document.createElement("div");
		row.className = "preview-row";
		row.append(thumb, meta);
		const item = document.createElement("li");
		item.append(row);
		return item;
	}));
	preview.hidden = files.length === 0;
	announcement.textContent = files.length === 0 ? "No files selected." : files.length === 1 ? "1 file selected." : files.length + " files selected.";
	decoding = decoding.then(() => draw(current, images));
}

// draw never rejects, so a later selection still gets its turn.
async function draw(current, images) {
	for (const [file, thumb] of images) {
		if (current !== selection) return;
		try {
			const bitmap = await createImageBitmap(file);
			try {
				if (current !== selection) return;
				const scale = Math.min(1, thumbnail / bitmap.width, thumbnail / bitmap.height);
				const canvas = document.createElement("canvas");
				canvas.width = Math.max(1, Math.round(bitmap.width * scale));
				canvas.height = Math.max(1, Math.round(bitmap.height * scale));
				canvas.setAttribute("aria-hidden", "true");
				canvas.getContext("2d").drawImage(bitmap, 0, 0, canvas.width, canvas.height);
				thumb.replaceChildren(canvas);
			} finally {
				bitmap.close();
			}
		} catch {
			// A file the browser cannot draw keeps its name, type and size.
		}
	}
}

picker.addEventListener("change", show);
</script>`)

var uploadedPage = page("Files ready for one draft", `
<ol class="files">
{{range .Upload.Files}}	<li><dl>
		<dt>Filename</dt><dd><code>{{.Filename}}</code></dd>
		<dt>Decoded size</dt><dd><code>{{.DecodedSize}} bytes</code></dd>
		<dt>SHA-256</dt><dd><code>{{.SHA256}}</code></dd>
	</dl></li>
{{end}}</ol>
<dl>
	<dt>Expires</dt><dd><code>{{.Upload.Expires.UTC.Format "2006-01-02 15:04:05 UTC"}}</code></dd>
	<dt>Upload ID</dt><dd><code class="handle">{{.Upload.ID}}</code></dd>
</dl>
<p>Give this upload ID to your MCP client yourself, with the exact draft you approve. Sharing it permits one client you authorized to save these files, in this order, in one new draft or one replacement of an existing draft, once. It does not permit sending that draft.</p>
<p>Croton forgets the files when a draft uses them, when they expire, when Bridge disconnects or when Croton restarts. Until then, no other files can be uploaded.</p>`)

var uploadRefusedPage = page("Upload refused", `
<p>Croton kept no file. It takes one to ten files of up to 18,000,000 bytes together at a time, from your own tailnet device, and only while mail writes are on. If files are already waiting, use them in a draft or let them expire, then try again.</p>`)

var refusedPage = page("Sign-in was refused", `
<p>Run <code>croton-mcp pair</code> in your terminal, then start sign-in again from your MCP client.</p>
{{if .TailnetOnly}}<p>With tailnet approval and no terminal window open, you can instead start sign-in again from your MCP client without running <code>croton-mcp pair</code>.</p>
{{end}}`)

func renderPage(w http.ResponseWriter, status int, tmpl *template.Template, data pageData) {
	data.Title = tmpl.Name()
	data.Nonce = secret()
	source := "'nonce-" + data.Nonce + "'"
	policy := "default-src 'none'; script-src " + source + "; style-src " + source + "; frame-ancestors 'none'; base-uri 'none'"
	// The approval form posts to /owner/finish, which redirects to the client's origin.
	if tmpl != approvePage {
		policy += "; form-action 'self'"
	}
	// So does the finishing page's form, to the one configured callback.
	if tmpl == returnPage {
		policy += " " + data.Callback
	}

	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = tmpl.Execute(w, data)
}
