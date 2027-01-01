//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"mime"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
)

// setSource serves, while INBOX is selected, another message whose sections
// from 2 are each content as a named base64 attachment, after a plain text
// section 1. It returns the encoded sections.
func (f *forwardFixture) setSource(contents ...[]byte) []string {
	children := []string{plainStructure("Hello")}
	encoded := make([]string, len(contents))
	bodies := map[string]string{}
	for index, content := range contents {
		encoded[index] = wrappedBase64(content)
		name := fmt.Sprintf("source-%d.bin", index+1)
		children = append(children, fmt.Sprintf(`("application" "octet-stream" ("name" %q) NIL NIL "base64" %d NIL ("attachment" ("filename" %q)) NIL NIL)`, name, len(encoded[index]), name))
		bodies[strconv.Itoa(index+2)] = encoded[index]
	}
	f.locked(func() { f.sourceStructure, f.sourceBodies = multiStructure("mixed", children...), bodies })
	return encoded
}

// listedPartIDs returns the part IDs session lists for id.
func (f *forwardFixture) listedPartIDs(t *testing.T, id string) []string {
	t.Helper()
	var ids []string
	for _, part := range listParts(t, f.client, id) {
		ids = append(ids, part.PartID)
	}
	f.takeLog()
	return ids
}

// editPartsFixture serves, with native MOVE and the Trash role, one draft
// holding files and, in INBOX, another message holding sources. It returns
// the draft's ID and part IDs and the source's part IDs and encoded sections.
func editPartsFixture(t *testing.T, files []draftPart, sources ...[]byte) (*forwardFixture, string, []string, []string, []string) {
	t.Helper()
	f, id := editDraftFixture(t, true)
	f.setDraftParts("Hello", files...)
	encoded := f.setSource(sources...)
	return f, id, f.listedPartIDs(t, id), f.listedPartIDs(t, f.id), encoded
}

func keep(partID string) map[string]any {
	return map[string]any{"keep": partID}
}

func add(messageID, partID string) map[string]any {
	return map[string]any{"add": map[string]any{"messageId": messageID, "partId": partID}}
}

func editPartsArgs(id string, files ...any) map[string]any {
	args := editDraftArgs(id, "Files", "New text")
	args["attachments"] = append([]any{}, files...)
	return args
}

// wholeDraftReads returns the draft's selection, size probe, whole read and
// Trash copy check before APPEND.
func (f *forwardFixture) wholeDraftReads() []string {
	f.mu.Lock()
	sections := slices.Sorted(maps.Keys(f.bodies))
	reads := []string{`LIST "" "*"`, `SELECT "Entw&APw-rfe"`, "UID SEARCH UID 1", "UID FETCH 1 (UID BODYSTRUCTURE)",
		sizeProbe, "UID FETCH 1 (UID BODY.PEEK[HEADER])"}
	for _, section := range sections {
		reads = append(reads, "UID FETCH 1 (UID BODY.PEEK["+section+".MIME])")
	}
	for _, section := range sections {
		reads = append(reads, sectionPeek(section, len(f.bodies[section])))
	}
	f.mu.Unlock()
	return append(reads, f.trashCheck()...)
}

// stagedDraftReads is wholeDraftReads for an edit that takes an upload, which
// opens Drafts read-only before APPEND, so a refusal clears no \Recent flag.
func (f *forwardFixture) stagedDraftReads() []string {
	reads := f.wholeDraftReads()
	for index, line := range reads {
		if mailbox, ok := strings.CutPrefix(line, "SELECT "); ok {
			reads[index] = "EXAMINE " + mailbox
		}
	}
	return reads
}

// requireEditParts requires the Bridge commands since the last check to be
// exactly reads, one APPEND to Drafts with only the \Draft flag and then
// after, all on one connection, and returns the one complete literal.
func (f *forwardFixture) requireEditParts(t *testing.T, reads []string, after ...string) string {
	t.Helper()
	log, appended := f.takeLog()
	if len(appended) != 1 {
		t.Fatalf("Bridge commands = %q with %d complete literals, want one APPEND", commandLines(log), len(appended))
	}
	want := slices.Concat(reads, []string{fmt.Sprintf("%s%d}", draftAppendPrefix, len(appended[0]))}, after)
	if lines := commandLines(log); !slices.Equal(lines, want) {
		t.Fatalf("Bridge commands = %q, want %q", lines, want)
	}
	for _, c := range log {
		if c.session != log[0].session {
			t.Fatal("the edit crossed connections")
		}
	}
	return appended[0]
}

// requireEditRefused requires the Bridge commands since the last check to be
// exactly want, none of them a write.
func (f *forwardFixture) requireEditRefused(t *testing.T, want []string) {
	t.Helper()
	if lines := f.requireNoEditWrite(t); !slices.Equal(lines, want) {
		t.Fatalf("Bridge commands = %q, want %q", lines, want)
	}
}

// requireReopenedFiles requires the listed fingerprints of a replacement to be
// those of files, in order.
func requireReopenedFiles(t *testing.T, listed []map[string]any, files []sentFile) {
	t.Helper()
	if len(listed) != len(files) {
		t.Fatalf("%d files reopened, want %d", len(listed), len(files))
	}
	for index, file := range files {
		sum := sha256.Sum256(file.content)
		if got := listed[index]; got["filename"] != file.filename || got["contentType"] != file.contentType || got["sha256"] != hex.EncodeToString(sum[:]) {
			t.Fatalf("file %d reopened as %v", index, got)
		}
	}
}

func TestEditDraftParts(t *testing.T) {
	report, notes, substitute := exportPayload(700), []byte("synthetic notes\r\n"), []byte(strings.Repeat("synthetic substitute\r\n", 40))
	two := []draftPart{filePart("report.pdf", "application/pdf", report), filePart("notes.txt", "text/plain", notes)}

	t.Run("HTTP", func(t *testing.T) {
		f, id, kept, added, encoded := editPartsFixture(t, two, substitute)
		p := newSMTPPeer(t, "", "")
		var audit auditLog
		session := seenClient(t, forwardEndpoint(t, f, p.config, audit.Auditor(), authorizeGroupToken), "organize.test", "2026-07-28")

		// The selected source file takes the first file's place and the
		// second is kept. The source is read first, then the original whole,
		// and only after the APPEND's tagged OK is the original moved.
		requireEdit(t, callTool(t, session, editDraftTool, editPartsArgs(id, add(f.id, added[0]), keep(kept[1]))), "accepted", bridge.OutcomeApplied, "")
		reads := slices.Concat(filesRead(sectionPeek("2", len(encoded[0]))), f.wholeDraftReads())
		literal := f.requireEditParts(t, reads, f.editMoved()...)

		decoded := decodeAttached(t, literal)
		subject, err := new(mime.WordDecoder).DecodeHeader(decoded.header.Get("Subject"))
		requireForwardSetup(t, err)
		if decoded.header.Get("From") != forwardLogin || len(decoded.header["To"]) != 0 || subject != "Files" || decoded.text != "New text" {
			t.Fatal("the replacement differs from the explicit fields")
		}
		if len(decoded.attachments) != 2 || !bytes.Equal(decoded.attachments[0], substitute) || !bytes.Equal(decoded.attachments[1], notes) {
			t.Fatal("the replacement's files differ from the chosen bytes in order")
		}
		for _, inherited := range []string{base64.StdEncoding.EncodeToString(report)[:64], "report.pdf", "notes.txt", "source-1.bin", "files@bridge.test"} {
			if strings.Contains(literal, inherited) {
				t.Fatalf("the replacement inherited %q", inherited)
			}
		}
		var seen bool
		f.locked(func() { seen = f.seen })
		if seen {
			t.Fatal("reading the files set \\Seen")
		}
		const event = `{"event":"tool_call","tool":"edit_draft","outcome":"accepted","client_id":"o","client_name":""}` + "\n"
		if audit.String() != event {
			t.Fatalf("unexpected audit fields: %s", audit.String())
		}
		if p.connections.Load() != 0 {
			t.Fatal("edit_draft reached SMTP")
		}
	})

	t.Run("Choice", func(t *testing.T) {
		f, id, kept, added, encoded := editPartsFixture(t, two, substitute)
		organize := bridge.WriteGroups{bridge.WriteGroupOrganize}
		local := connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true, WriteGroups: &organize})
		structure := []string{`LIST "" "*"`, `SELECT "Entw&APw-rfe"`, "UID SEARCH UID 1", "UID FETCH 1 (UID BODYSTRUCTURE)"}

		// Without attachments, a multipart original is refused once its
		// structure is read.
		requireToolError(t, callTool(t, local, editDraftTool, editDraftArgs(id, "Files", "New text")), errInvalidArgument)
		f.requireEditRefused(t, structure)
		f.locked(func() {
			f.structure = multiStructure("alternative", plainStructure("Hello"), textStructure("html", "8bit", utf8Params, 5))
		})
		requireToolError(t, callTool(t, local, editDraftTool, editDraftArgs(id, "Files", "New text")), errInvalidArgument)
		f.requireEditRefused(t, structure)
		requireToolError(t, callTool(t, local, editDraftTool, editPartsArgs(id)), errUnsupported)
		f.requireEditRefused(t, structure)

		// An empty list drops every file and saves plain text.
		f.setDraftParts("Hello", two...)
		requireEdit(t, callTool(t, local, editDraftTool, editPartsArgs(id)), "accepted", bridge.OutcomeApplied, "")
		literal := f.requireEditParts(t, f.wholeDraftReads(), f.editMoved()...)
		msg, err := mail.ReadMessage(strings.NewReader(literal))
		requireForwardSetup(t, err)
		if msg.Header.Get("Content-Type") != "text/plain; charset=UTF-8" || strings.Contains(literal, "attachment") {
			t.Fatal("an empty list did not save plain text")
		}

		// A plain original still needs no attachments, and adding a file to
		// it saves multipart.
		f.setDraft(forwardTo, draftSubject, draftText)
		f.takeLog()
		requireEdit(t, callTool(t, local, editDraftTool, editDraftArgs(id, draftSubject, draftText)), "accepted", bridge.OutcomeApplied, "")
		f.requireEditWire(t, 1, f.editMoved()...)
		requireEdit(t, callTool(t, local, editDraftTool, editPartsArgs(id, add(f.id, added[0]))), "accepted", bridge.OutcomeApplied, "")
		literal = f.requireEditParts(t, slices.Concat(filesRead(sectionPeek("2", len(encoded[0]))), f.editReads()), f.editMoved()...)
		if decoded := decodeAttached(t, literal); decoded.text != "New text" || len(decoded.attachments) != 1 || !bytes.Equal(decoded.attachments[0], substitute) {
			t.Fatal("adding to a plain original did not save the file as multipart")
		}
		// A part ID of the original that is no longer a file is refused.
		requireToolError(t, callTool(t, local, editDraftTool, editPartsArgs(id, keep(kept[0]))), errUnsupported)
		f.requireEditRefused(t, f.editReads())
	})

	t.Run("Names", func(t *testing.T) {
		payload := exportPayload(900)
		named := []draftPart{filePart("payload.bin", "application/octet-stream", payload), filePart("report.pdf", "application/pdf", report)}
		f, id, kept, added, _ := editPartsFixture(t, named, substitute)
		organize := bridge.WriteGroups{bridge.WriteGroupOrganize}
		local := connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true, WriteGroups: &organize})
		named0 := map[string]any{"keep": kept[0], "filename": "payload.bin"}

		// A named keep reopens under its name, type and bytes, beside a
		// generated name for an unnamed keep.
		requireEdit(t, callTool(t, local, editDraftTool, editPartsArgs(id, named0, keep(kept[1]))), "accepted", bridge.OutcomeApplied, "")
		literal := f.requireEditParts(t, f.wholeDraftReads(), f.editMoved()...)
		g := draftFixture(t)
		g.serveSavedDraft(t, literal)
		requireReopenedFiles(t, listFingerprints(t, g.client, g.draftID(t, g.client)),
			[]sentFile{{"payload.bin", "application/octet-stream", payload}, {"attachment-2.bin", "application/octet-stream", report}})

		// Without filename, a first kept file still saves as
		// attachment-1.bin.
		requireEdit(t, callTool(t, local, editDraftTool, editPartsArgs(id, keep(kept[0]))), "accepted", bridge.OutcomeApplied, "")
		literal = f.requireEditParts(t, f.wholeDraftReads(), f.editMoved()...)
		if decoded := decodeAttached(t, literal); len(decoded.attachments) != 1 || !bytes.Equal(decoded.attachments[0], payload) ||
			!strings.Contains(literal, `filename="attachment-1.bin"`) || strings.Contains(literal, "payload.bin") {
			t.Fatal("an unnamed keep did not save under attachment-1.bin")
		}

		// A name the original part does not carry exactly, or a part that
		// is not application/octet-stream, is refused after the read.
		for _, choice := range []map[string]any{
			{"keep": kept[0], "filename": "other.bin"},
			{"keep": kept[0], "filename": "Payload.bin"},
			{"keep": kept[1], "filename": "report.pdf"},
		} {
			requireToolError(t, callTool(t, local, editDraftTool, editPartsArgs(id, choice)), errInvalidArgument)
			f.requireEditRefused(t, f.wholeDraftReads())
		}

		// An unsafe or colliding name, or a filename beside add, is refused
		// before any Bridge command.
		for _, files := range [][]any{
			{map[string]any{"keep": kept[0], "filename": "../payload.bin"}},
			{map[string]any{"keep": kept[0], "filename": "dir/payload.bin"}},
			{map[string]any{"keep": kept[0], "filename": ".payload.bin"}},
			{map[string]any{"keep": kept[0], "filename": ""}},
			{map[string]any{"keep": kept[0], "filename": "p" + strings.Repeat("a", 100)}},
			{named0, map[string]any{"keep": kept[1], "filename": "PAYLOAD.BIN"}},
			{map[string]any{"keep": kept[0], "filename": "Attachment-2.bin"}, keep(kept[1])},
			{named0, add(f.id, added[0]), map[string]any{"keep": kept[1], "filename": "attachment-2.bin"}},
			{map[string]any{"add": map[string]any{"messageId": f.id, "partId": added[0]}, "filename": "source-1.bin"}},
		} {
			requireToolError(t, callTool(t, local, editDraftTool, editPartsArgs(id, files...)), errInvalidArgument)
			f.requireEditRefused(t, nil)
		}
	})

	t.Run("Types", func(t *testing.T) {
		pdf, png, heic, octet := "application/pdf", "image/png", "image/heic", "application/octet-stream"
		chart, payload, stored := exportPayload(800), exportPayload(900), exportPayload(600)
		dotted, upper := pngBytes(t, 3, 2), pngBytes(t, 5, 4)
		to, cc := []string{"a@example.test"}, []string{"c@example.test"}
		f, _ := editDraftFixture(t, true)
		f.useDraftSenders(t, aliasSender)
		// serve serves parts as the files of a draft from the approved
		// alternate, to one To and one Cc mailbox.
		serve := func(parts ...draftPart) {
			f.setDraftParts("Original", parts...)
			f.locked(func() {
				from := "From: " + forwardLogin + "\r\n"
				alias := "From: " + draftAlias + "\r\nTo: " + to[0] + "\r\nCc: " + cc[0] + "\r\n"
				f.header, f.message = strings.Replace(f.header, from, alias, 1), strings.Replace(f.message, from, alias, 1)
			})
		}
		serve(filePart("report.pdf", pdf, report), filePart("data.v2.bin", octet, payload), filePart("notes.txt", "text/plain", notes),
			filePart("stored.pdf", octet, stored), filePart("plot.v2.png", png, dotted), filePart("plot.PNG", png, upper),
			filePart("plot.PNG", octet, upper))
		id := f.draftID(t, f.client)
		kept := f.listedPartIDs(t, id)
		sources := []sourceFile{
			namedFile(png, "chart.png", chart),
			namedFile(octet, "stored.pdf", stored),
			// A name and filename that differ, a filename that BODYSTRUCTURE
			// truncated after a gap, and one only its MIME header truncated.
			{png, `("name" "chart.png")`, `("filename" "graph.png")`, chart, fileFields(`image/png; name="chart.png"`, `filename="graph.png"`)},
			{png, `("name" "chart.png")`, `("filename*0" "chart.png" "filename*2" ".exe")`, chart, fileFields(`image/png; name="chart.png"`, `filename="chart.png"`)},
			{png, `("name" "chart.png")`, `("filename" "chart.png")`, chart, fileFields(`image/png; name="chart.png"`, `filename*0="chart.png"; filename*2=".exe"`)},
		}
		encoded := make([]string, len(sources))
		for index, file := range sources {
			encoded[index] = wrappedBase64(file.content)
		}
		structure, _, bodies, fields := filesStructure(sources, encoded)
		f.locked(func() { f.sourceStructure, f.sourceBodies, f.sourceMIME = structure, bodies, fields })
		added := f.listedPartIDs(t, f.id)
		organize := bridge.WriteGroups{bridge.WriteGroupOrganize}
		local := connectTestClient(t, Options{Mail: f.store.adapter, Forward: NewForwardPreviews(f.store.adapter), Writes: true, WriteGroups: &organize})
		typed := func(choice map[string]any, filename, contentType string) map[string]any {
			typed := maps.Clone(choice)
			typed["filename"], typed["contentType"] = filename, contentType
			return typed
		}
		args := func(files ...any) map[string]any {
			args := editPartsArgs(id, files...)
			args["from"], args["to"], args["cc"], args["text"] = draftAlias, to, cc, partsText
			return args
		}
		reportPair, chartPair := typed(keep(kept[0]), "report.pdf", pdf), typed(add(f.id, added[0]), "chart.png", png)

		// The kept PDF and PNGs and the added PNG keep their approved pairs,
		// beside a dotted name kept alone and a generated name, in selection
		// order.
		requireEdit(t, callTool(t, local, editDraftTool, args(reportPair, chartPair, map[string]any{"keep": kept[1], "filename": "data.v2.bin"}, keep(kept[2]),
			typed(keep(kept[5]), "plot.PNG", png), typed(keep(kept[4]), "plot.v2.png", png))),
			"accepted", bridge.OutcomeApplied, "")
		literal := f.requireEditParts(t, slices.Concat(filesRead(mimeRead("2"), sectionPeek("2", len(encoded[0]))), f.wholeDraftReads()), f.editMoved()...)
		want := []sentFile{{"report.pdf", pdf, report}, {"chart.png", png, chart}, {"data.v2.bin", octet, payload}, {"attachment-4.bin", octet, notes},
			{"plot.PNG", png, upper}, {"plot.v2.png", png, dotted}}
		requireFiles(t, requireComposedParts(t, requireCc(t, requireAlias(t, literal), to, cc), to...), want)
		g := draftFixture(t)
		g.useDraftSenders(t, aliasSender)
		g.serveSavedDraft(t, literal)
		requireReopenedFiles(t, listFingerprints(t, g.client, g.draftID(t, g.client)), want)

		// A .pdf or .PNG stored as application/octet-stream is not approved
		// as application/pdf or image/png, nor a PDF or PNG under another
		// spelling: a keep is refused after the original's whole read, and an
		// add, or a pair its declarations do not give whole and alike, after
		// its BODYSTRUCTURE or MIME header.
		for _, choice := range []map[string]any{
			typed(keep(kept[0]), "re.port.pdf", pdf),
			typed(keep(kept[0]), "report.PDF", pdf),
			typed(keep(kept[3]), "stored.pdf", pdf),
			typed(keep(kept[5]), "plot.png", png),
			typed(keep(kept[6]), "plot.PNG", png),
		} {
			requireToolError(t, callTool(t, local, editDraftTool, args(choice)), errInvalidArgument)
			f.requireEditRefused(t, f.wholeDraftReads())
		}
		for index, reads := range [][]string{filesRead(), filesRead(), filesRead(), filesRead(mimeRead("6"))} {
			choice := typed(add(f.id, added[index+1]), "stored.pdf", pdf)
			if index > 0 {
				choice = typed(add(f.id, added[index+1]), "chart.png", png)
			}
			requireToolError(t, callTool(t, local, editDraftTool, args(choice)), errInvalidArgument)
			f.requireEditRefused(t, reads)
		}

		// Incomplete pairs, a dotted or HEIC typed add, a kept name with a path
		// separator or an unknown suffix, an empty type, mismatched typed
		// names, a contentType inside add, and names alike in any case,
		// generated ones included, are refused before any Bridge command.
		for _, files := range [][]any{
			{map[string]any{"keep": kept[0], "contentType": pdf}},
			{map[string]any{"add": map[string]any{"messageId": f.id, "partId": added[0]}, "filename": "chart.png"}},
			{map[string]any{"add": map[string]any{"messageId": f.id, "partId": added[0]}, "contentType": png}},
			{map[string]any{"add": map[string]any{"messageId": f.id, "partId": added[0], "filename": "chart.png", "contentType": png}}},
			{typed(add(f.id, added[0]), "chart.v2.png", png)},
			{typed(add(f.id, added[0]), "chart.heic", heic)},
			{typed(keep(kept[5]), "dir/plot.PNG", png)},
			{typed(keep(kept[0]), "report.pdf", png)},
			{typed(keep(kept[0]), "report.PDF", "")},
			{typed(keep(kept[0]), "report.v2.exe", pdf)},
			{typed(keep(kept[0]), "report.v2.exe", "")},
			{typed(keep(kept[0]), ".pdf", pdf)},
			{typed(keep(kept[1]), "data.bin", octet)},
			{typed(keep(kept[0]), strings.Repeat("r", 97)+".pdf", pdf)},
			{typed(keep(kept[0]), "report.pdf", "application/pdf; name=report.pdf")},
			{reportPair, map[string]any{"keep": kept[3], "filename": "Report.pdf"}},
			{reportPair, typed(add(f.id, added[0]), "REPORT.pdf", pdf)},
			{reportPair, add(f.id, added[0]), map[string]any{"keep": kept[1], "filename": "Attachment-2.bin"}},
		} {
			requireToolError(t, callTool(t, local, editDraftTool, args(files...)), errInvalidArgument)
			f.requireEditRefused(t, nil)
		}

		// Beside keep, every approved type allows internal dots and any suffix
		// case, here chosen in the reverse of their stored order.
		want = []sentFile{{"report.v2.PDF", pdf, report}, {"photo.v2.JPG", "image/jpeg", chart}, {"scan.JpEg", "image/jpeg", payload}, {"memo.TXT", "text/plain", notes}, {"plot.v2.PNG", png, dotted}, {"IMG.1.HEIC", heic, stored}}
		var parts []draftPart
		var pairs []any
		for index, file := range want {
			parts = append(parts, filePart(file.filename, file.contentType, file.content))
			pairs = append(pairs, typed(keep(kept[index]), file.filename, file.contentType))
		}
		serve(parts...)
		f.takeLog()

		// The stored PDF, JPEG and HEIC are refused, after the whole read, under
		// another spelling or as application/octet-stream, which is what a
		// filename alone approves.
		for index, spelling := range map[int]string{0: "report.v2.pdf", 1: "photo.v2.jpg", 5: "IMG.1.heic"} {
			for _, choice := range []map[string]any{
				typed(keep(kept[index]), spelling, want[index].contentType),
				{"keep": kept[index], "filename": want[index].filename},
			} {
				requireToolError(t, callTool(t, local, editDraftTool, args(choice)), errInvalidArgument)
				f.requireEditRefused(t, f.wholeDraftReads())
			}
			// Spelled out beside such a name, that type is refused at once.
			requireToolError(t, callTool(t, local, editDraftTool, args(typed(keep(kept[index]), want[index].filename, octet))), errInvalidArgument)
			f.requireEditRefused(t, nil)
		}

		slices.Reverse(want)
		slices.Reverse(pairs)
		requireEdit(t, callTool(t, local, editDraftTool, args(pairs...)), "accepted", bridge.OutcomeApplied, "")
		literal = f.requireEditParts(t, f.wholeDraftReads(), f.editMoved()...)
		requireFiles(t, requireComposedParts(t, requireCc(t, requireAlias(t, literal), to, cc), to...), want)

		// A kept pair whose filename BODYSTRUCTURE truncated is refused,
		// though the same file is kept under a generated name; a kept name
		// and filename that differ refuse the original itself.
		serve(draftPart{
			structure: fmt.Sprintf(`("application" "pdf" ("name" "report.pdf") NIL NIL "base64" %d NIL ("attachment" ("filename*0" "report.pdf" "filename*2" ".exe")) NIL NIL)`, len(wrappedBase64(report))),
			mime:      "Content-Type: application/pdf; name=\"report.pdf\"\r\nContent-Disposition: attachment; filename=\"report.pdf\"\r\nContent-Transfer-Encoding: base64\r\n",
			section:   wrappedBase64(report),
		})
		f.takeLog()
		requireToolError(t, callTool(t, local, editDraftTool, args(reportPair)), errInvalidArgument)
		f.requireEditRefused(t, f.wholeDraftReads())
		requireEdit(t, callTool(t, local, editDraftTool, args(keep(kept[0]))), "accepted", bridge.OutcomeApplied, "")
		f.requireEditParts(t, f.wholeDraftReads(), f.editMoved()...)
		conflict := filePart("report.pdf", pdf, report)
		conflict.structure = strings.Replace(conflict.structure, `("filename" "report.pdf")`, `("filename" "other.pdf")`, 1)
		conflict.mime = strings.Replace(conflict.mime, `filename="report.pdf"`, `filename="other.pdf"`, 1)
		serve(conflict)
		f.takeLog()
		requireToolError(t, callTool(t, local, editDraftTool, args(reportPair)), errUnsupported)
		f.requireEditRefused(t, f.wholeDraftReads()[:4])
	})

	t.Run("Guard", func(t *testing.T) {
		large, small, source := exportPayload(49152), []byte("synthetic notes\r\n"), exportPayload(49153)
		f, id, kept, added, encoded := editPartsFixture(t, []draftPart{filePart("large.bin", "application/octet-stream", large), filePart("notes.txt", "text/plain", small)}, source, large)
		session := seenClient(t, timedEndpoint(t, f.store.adapter, true, nil, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		fitsRead := filesRead(sectionPeek("3", len(encoded[1])))

		// The same part listed again, and under another spelling of INBOX.
		again := f.listedPartIDs(t, id)
		var lower wireSearch
		callJSON(t, f.client, "search_mail", map[string]any{"mailbox": "inbox"}, &lower)
		if len(lower.Results) != 1 {
			t.Fatal("expected the source under inbox")
		}
		lowerParts := f.listedPartIDs(t, lower.Results[0].ID)
		for _, tc := range []struct {
			args map[string]any
			want string
		}{
			// A foreign keep, and an add whose part is of another message.
			{editPartsArgs(id, keep(added[0])), errInvalidArgument},
			{editPartsArgs(id, add(f.id, kept[0])), errInvalidArgument},
			{editPartsArgs(id, add(id, added[0])), errInvalidArgument},
			{editPartsArgs(id, keep(f.id)), errStaleID},
			// One part twice, under any spelling or form.
			{editPartsArgs(id, keep(kept[0]), keep(kept[0])), errInvalidArgument},
			{editPartsArgs(id, keep(kept[0]), keep(again[0])), errInvalidArgument},
			{editPartsArgs(id, keep(kept[1]), add(id, again[1])), errInvalidArgument},
			{editPartsArgs(id, add(f.id, added[0]), add(lower.Results[0].ID, lowerParts[0])), errInvalidArgument},
			// Eleven files.
			{editPartsArgs(id, slices.Repeat([]any{keep(kept[0])}, 11)...), errBoundsExceeded},
			// Anything but exactly keep or exactly add with messageId and
			// partId.
			{editPartsArgs(id, map[string]any{"keep": kept[0], "add": map[string]any{"messageId": f.id, "partId": added[0]}}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{"Keep": kept[0]}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{"keep": ""}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{"add": map[string]any{"messageId": f.id}}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{"add": map[string]any{"messageId": f.id, "partId": added[0], "filename": "x.pdf"}}), errInvalidArgument},
			{editPartsArgs(id, map[string]any{"add": map[string]any{"MessageId": f.id, "partId": added[0]}}), errInvalidArgument},
			{editPartsArgs(id, kept[0]), errInvalidArgument},
			{map[string]any{"messageId": id, "subject": "Files", "text": "New text", "attachments": nil}, errInvalidArgument},
		} {
			requireToolError(t, callTool(t, session, editDraftTool, tc.args), tc.want)
			f.requireEditRefused(t, nil)
		}

		// A stale source or original.
		f.locked(func() { f.generation++ })
		requireToolError(t, callTool(t, session, editDraftTool, editPartsArgs(id, add(f.id, added[1]))), errStaleID)
		f.requireEditRefused(t, []string{"EXAMINE INBOX"})
		f.locked(func() { f.generation--; f.expunged = true })
		requireToolError(t, callTool(t, session, editDraftTool, editPartsArgs(id, keep(kept[0]))), errStaleID)
		f.requireEditRefused(t, f.wholeDraftReads()[:3])
		f.locked(func() { f.expunged = false })

		// A source or kept file that does not decode.
		f.locked(func() { f.sourceBodies["3"] = "!" + encoded[1][1:] })
		requireToolError(t, callTool(t, session, editDraftTool, editPartsArgs(id, add(f.id, added[1]))), errUnsupported)
		f.requireEditRefused(t, fitsRead)
		f.locked(func() { f.sourceBodies["3"] = encoded[1]; f.bodies["2"] = "!" + f.bodies["2"][1:] })
		requireToolError(t, callTool(t, session, editDraftTool, editPartsArgs(id, keep(kept[0]))), errUnsupported)
		f.requireEditRefused(t, f.wholeDraftReads()[:11])
	})

	// Staged files follow a kept typed PDF in the replacement, which reopens
	// by its returned ID, and the original moves only once Bridge has it.
	t.Run("Upload", func(t *testing.T) {
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: &testkit.StatefulOptions{Move: true, UIDPlus: true, MaxAppendBytes: 65536, Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX"},
			{Name: "Entw&APw-rfe", Attributes: []string{`\Drafts`}, UIDValidity: 9100},
			{Name: "Papierkorb", Attributes: []string{`\Trash`}},
		}}})
		requireForwardSetup(t, err)
		t.Cleanup(func() { _ = server.Close() })
		config := integrationConfig(t, server, bridge.BoundsPatch{})
		config.IMAP.CredentialCommand = plainForwardFixture(t).config.IMAP.CredentialCommand
		adapter, err := bridge.NewAdapter(config)
		requireForwardSetup(t, err)
		t.Cleanup(func() { _ = adapter.Close() })
		p := newSMTPPeer(t, "", "")
		settings := owneroauth.Settings{RemoteWrites: true, RemoteForward: true}
		uploads := NewDraftUploads(adapter, nil)
		session := seenClient(t, httpEndpoint(t, adapter, settings, &p.config, "", uploads, nil, authorizeGroupToken, 10*time.Second), "both.test", "2026-07-28")

		original := []sentFile{{"notes.txt", "application/octet-stream", notes}, {"report.v2.PDF", "application/pdf", pdfBytes(700)}}
		photos := []sentFile{{"zebra.png", "image/png", pngBytes(t, 3, 2)}, {"IMG.1.HEIC", "image/heic", heicPhoto()}, {"Alpha.JPG", "image/jpeg", jpegBytes(5, 4)}}
		args := uploadArgs(stageBatch(t, uploads, original))
		args["returnId"] = true
		saved := requireReceipt(t, callTool(t, session, createDraftTool, args))
		listed := listFingerprints(t, session, saved)
		if len(listed) != 2 {
			t.Fatalf("%d files listed, want 2", len(listed))
		}

		args = uploadArgs(stageBatch(t, uploads, photos))
		args["messageId"], args["returnId"] = saved, true
		args["attachments"] = []any{map[string]any{"keep": listed[1]["partId"], "filename": "report.v2.PDF", "contentType": "application/pdf"}}
		id := requireEditReceipt(t, callTool(t, session, editDraftTool, args), bridge.OutcomeApplied, "")
		want := append(original[1:2:2], photos...)
		appended := server.Appended()
		if len(appended) != 2 {
			t.Fatalf("%d APPENDs, want the original and one replacement", len(appended))
		}
		requireFiles(t, requireComposedParts(t, appended[1], uploadTo...), want)
		var reopened wireFingerprints
		decodeResult(t, callTool(t, session, "list_attachments", fingerprintArgs(id)), &reopened)
		if id == saved || reopened.UIDValidity != 9100 || reopened.UID != 2 {
			t.Fatalf("reopened UID %d of %d", reopened.UID, reopened.UIDValidity)
		}
		requireReopenedFiles(t, reopened.Attachments, want)
		if drafts, _ := server.MailboxSnapshot("Entw&APw-rfe"); len(drafts.Messages) != 1 {
			t.Fatalf("Drafts holds %d messages, want only the replacement", len(drafts.Messages))
		}

		// Without Bridge's tagged OK the original stays, and the files are
		// spent.
		f, draft, kept, _, _ := editPartsFixture(t, two)
		uploads = NewDraftUploads(f.store.adapter, nil)
		session = seenClient(t, httpEndpoint(t, f.store.adapter, settings, &p.config, "", uploads, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		f.locked(func() { f.appendReply = "drop" })
		args = editPartsArgs(draft, keep(kept[0]))
		args["uploadId"] = stageBatch(t, uploads, photos)
		requireEdit(t, callTool(t, session, editDraftTool, args), bridge.OutcomeUnknown, bridge.OutcomeNotAttempted, "")
		f.requireEditParts(t, f.stagedDraftReads())
		requireToolError(t, callTool(t, session, editDraftTool, args), errNotFound)
		f.requireNoBridge(t, "a repeated staged edit")
		if p.connections.Load() != 0 {
			t.Fatal("a staged edit reached SMTP")
		}
	})

	t.Run("UploadLimits", func(t *testing.T) {
		f, id, kept, added, _ := editPartsFixture(t, two, substitute)
		uploads := NewDraftUploads(f.store.adapter, nil)
		session := seenClient(t, httpEndpoint(t, f.store.adapter, owneroauth.Settings{RemoteWrites: true}, nil, "", uploads, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28")
		staged := func(uploadID any, files ...any) map[string]any {
			args := editPartsArgs(id, files...)
			args["text"], args["uploadId"] = partsText, uploadID
			return args
		}
		batch := func(names ...string) []sentFile {
			files := make([]sentFile, len(names))
			for index, name := range names {
				files[index] = sentFile{name, "application/octet-stream", exportPayload(100 + index)}
			}
			return files
		}
		reportPair := map[string]any{"keep": kept[0], "filename": "report.pdf", "contentType": "application/pdf"}
		numbered := strings.Fields("1.bin 2.bin 3.bin 4.bin 5.bin 6.bin 7.bin 8.bin 9.bin")

		// An empty list retains no file of the original, and ten files are
		// allowed in all.
		files := batch("new.bin", "REPORT.PDF")
		requireEdit(t, callTool(t, session, editDraftTool, staged(stageBatch(t, uploads, files))), "accepted", bridge.OutcomeApplied, "")
		requireFiles(t, requireComposedParts(t, f.requireEditParts(t, f.stagedDraftReads(), f.editMoved()...)), files)
		files = batch(numbered[:8]...)
		requireEdit(t, callTool(t, session, editDraftTool, staged(stageBatch(t, uploads, files), reportPair, keep(kept[1]))), "accepted", bridge.OutcomeApplied, "")
		requireFiles(t, requireComposedParts(t, f.requireEditParts(t, f.stagedDraftReads(), f.editMoved()...)),
			append([]sentFile{{"report.pdf", "application/pdf", report}, {"attachment-2.bin", "application/octet-stream", notes}}, files...))

		// These are refused before the upload is taken or any command.
		for name, tc := range map[string]struct {
			batch []string
			args  func(uploadID string) map[string]any
			want  string
		}{
			"no list": {numbered[:1], func(uploadID string) map[string]any {
				args := staged(uploadID)
				delete(args, "attachments")
				return args
			}, errInvalidArgument},
			"addition":      {numbered[:1], func(uploadID string) map[string]any { return staged(uploadID, keep(kept[0]), add(f.id, added[0])) }, errInvalidArgument},
			"short ID":      {numbered[:1], func(uploadID string) map[string]any { return staged(uploadID[1:]) }, errInvalidArgument},
			"null ID":       {numbered[:1], func(string) map[string]any { return staged(nil) }, errInvalidArgument},
			"another ID":    {numbered[:1], func(string) map[string]any { return staged(strings.Repeat("A", draftUploadIDLength)) }, errNotFound},
			"sender":        {numbered[:1], func(uploadID string) map[string]any { args := staged(uploadID); args["from"] = draftAlias; return args }, errSenderNotApproved},
			"repeated keep": {numbered[:1], func(uploadID string) map[string]any { return staged(uploadID, keep(kept[0]), keep(kept[0])) }, errInvalidArgument},
			"unlisted keep": {numbered[:1], func(uploadID string) map[string]any { return staged(uploadID, keep(id)) }, errStaleID},
			"foreign keep":  {numbered[:1], func(uploadID string) map[string]any { return staged(uploadID, keep(added[0])) }, errInvalidArgument},
			"unlisted draft": {numbered[:1], func(uploadID string) map[string]any {
				args := staged(uploadID)
				args["messageId"] = kept[0]
				return args
			}, errStaleID},
			"kept name":        {[]string{"1.bin", "Report.PDF"}, func(uploadID string) map[string]any { return staged(uploadID, reportPair) }, errInvalidArgument},
			"generated name":   {[]string{"Attachment-2.BIN"}, func(uploadID string) map[string]any { return staged(uploadID, reportPair, keep(kept[1])) }, errInvalidArgument},
			"names in a batch": {[]string{"a.bin", "A.bin"}, func(uploadID string) map[string]any { return staged(uploadID) }, errInvalidArgument},
			"eleven files":     {numbered, func(uploadID string) map[string]any { return staged(uploadID, keep(kept[0]), keep(kept[1])) }, errBoundsExceeded},
		} {
			files := batch(tc.batch...)
			uploadID := stageBatch(t, uploads, files)
			requireToolError(t, callTool(t, session, editDraftTool, tc.args(uploadID)), tc.want)
			f.requireNoBridge(t, name)
			if held, _, code := uploads.take(uploadID, f.store.adapter, nil, nil); code != "" || len(held.contents) != len(files) {
				t.Fatalf("%s spent the upload", name)
			}
		}

		// So is an edit through a server without MOVE.
		plain, original := editDraftFixture(t, false)
		slot := NewDraftUploads(plain.store.adapter, nil)
		uploadID := stageBatch(t, slot, batch("1.bin"))
		args := staged(uploadID)
		args["messageId"] = original
		requireToolError(t, callTool(t, seenClient(t, httpEndpoint(t, plain.store.adapter, owneroauth.Settings{RemoteWrites: true}, nil, "", slot, nil, authorizeGroupToken, 10*time.Second), "organize.test", "2026-07-28"), editDraftTool, args), errUnsupported)
		plain.requireNoBridge(t, "no MOVE")
		if _, _, code := slot.take(uploadID, plain.store.adapter, nil, nil); code != "" {
			t.Fatal("an edit without MOVE spent the upload")
		}

		// Only the read of the original finds these, after the take.
		for _, choice := range []map[string]any{
			{"keep": kept[0], "filename": "other.pdf", "contentType": "application/pdf"},
			{"keep": kept[1], "filename": "notes.txt"},
		} {
			args := staged(stageBatch(t, uploads, batch("1.bin")), choice)
			requireToolError(t, callTool(t, session, editDraftTool, args), errInvalidArgument)
			f.requireEditRefused(t, f.stagedDraftReads())
			requireToolError(t, callTool(t, session, editDraftTool, args), errNotFound)
		}

		// The kept file alone, and the staged one alone, fit the encoded limit.
		f.setDraftParts("Hello", filePart("large.bin", "application/octet-stream", exportPayload(1_000_000)))
		large := []sentFile{{"staged.bin", "application/octet-stream", exportPayload(17_000_000)}}
		var refusal struct {
			Error struct {
				Code         string `json:"code"`
				EncodedBytes int    `json:"encodedBytes"`
			} `json:"error"`
		}
		result := callTool(t, session, editDraftTool, staged(stageBatch(t, uploads, large), keep(kept[0])))
		if err := json.Unmarshal([]byte(resultText(t, result)), &refusal); err != nil || !result.IsError || refusal.Error.Code != errBoundsExceeded || refusal.Error.EncodedBytes <= bridge.MaxDraftMIMEBytes {
			t.Fatalf("result = %s, want bounds_exceeded with the encoded size", resultText(t, result))
		}
		f.requireEditRefused(t, f.stagedDraftReads())
		requireEdit(t, callTool(t, session, editDraftTool, staged(stageBatch(t, uploads, large))), "accepted", bridge.OutcomeApplied, "")
		requireFiles(t, requireComposedParts(t, f.requireEditParts(t, f.stagedDraftReads(), f.editMoved()...)), large)
	})
}
