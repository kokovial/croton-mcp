package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/bridge"
	"github.com/kokovial/croton-mcp/internal/owneroauth"
	"github.com/kokovial/croton-mcp/internal/testkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// inventoryFile is a message with a text part, then one base64 part of
// contentType with the disposition and file name, holding content.
func inventoryFile(subject, contentType, disposition, file, content string) string {
	return "From: Sender <sender@example.test>\r\nTo: Owner <owner@croton.test>\r\nSubject: " + subject + "\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n" +
		"Content-Type: multipart/mixed; boundary=inventory\r\n\r\n--inventory\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSynthetic body\r\n" +
		"--inventory\r\nContent-Type: " + contentType + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + disposition + "; filename=\"" + file + "\"\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte(content)) + "\r\n--inventory--\r\n"
}

// partsBody is a message of one base64 part per content type and disposition.
func partsBody(parts [][2]string) string {
	body := "From: Sender <sender@example.test>\r\nSubject: Parts\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nContent-Type: multipart/mixed; boundary=parts\r\n\r\n"
	for _, part := range parts {
		body += "--parts\r\nContent-Type: " + part[0] + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + part[1] + "\r\n\r\nU3ludGhldGlj\r\n"
	}
	return body + "--parts--\r\n"
}

// listInventory calls list_attachments with ids and requires a bounded result
// that always carries truncated, whose rows keep the requested IDs in order
// and hold exactly the keys of their status.
func listInventory(t *testing.T, session *mcp.ClientSession, ids ...string) attachmentInventoryResult {
	t.Helper()
	called := callTool(t, session, "list_attachments", map[string]any{"messageIds": ids})
	return requireInventory(t, resultText(t, called), ids...)
}

func requireInventory(t *testing.T, text string, ids ...string) attachmentInventoryResult {
	t.Helper()
	var result attachmentInventoryResult
	var fields struct {
		Results   []map[string]json.RawMessage `json:"results"`
		Truncated *bool                        `json:"truncated"`
	}
	if json.Unmarshal([]byte(text), &result) != nil || json.Unmarshal([]byte(text), &fields) != nil || len(text) > maxToolResultBytes || fields.Truncated == nil || len(result.Results) != len(ids) {
		t.Fatalf("inventory of %d IDs = %d bytes: %.300s", len(ids), len(text), text)
	}
	for index, row := range result.Results {
		want := 3
		if row.Status == selectedMessageSkipped {
			want = 2
		}
		if row.MessageID != ids[index] || len(fields.Results[index]) != want || (row.Status == selectedMessageOK) != (row.Listing != nil) ||
			(row.Status == selectedMessageError) != (row.Code != "") || row.Listing != nil && row.Listing.ID != row.MessageID {
			t.Fatalf("row %d = %+v, want messageId %q and %d keys", index, row, ids[index], want)
		}
	}
	return result
}

func inventoryStatuses(result attachmentInventoryResult) string {
	var statuses []string
	for _, row := range result.Results {
		statuses = append(statuses, strings.TrimSuffix(row.Status+":"+row.Code, ":"))
	}
	return strings.Join(statuses, " ")
}

func TestAttachmentInventory(t *testing.T) {
	t.Parallel()

	// A named inline image, a message without files and two PDFs in the same
	// MIME section come back in request order, each the listing messageId
	// alone returns, from one structure read each. Each part ID still selects
	// its own message's file.
	t.Run("Read", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8501, Messages: []testkit.MessageSeed{
				{UID: 1, Body: inventoryFile("Report", "application/pdf", "attachment", "report.pdf", "synthetic report")},
				{UID: 2, Body: selectedBody("Empty", "")},
				{UID: 3, Body: inventoryFile("Chart", "image/png", "inline", "chart.png", "synthetic chart")},
			}},
			{Name: "Folders", Attributes: []string{`\Noselect`}},
			{Name: "Folders/Work", UIDValidity: 8502, Messages: []testkit.MessageSeed{{UID: 1, Body: inventoryFile("Invoice", "application/pdf", "attachment", "invoice.pdf", "synthetic invoice")}}},
		}}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		found := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX", "Folders/Work")
		ids := []string{found["INBOX"][3], found["INBOX"][2], found["Folders/Work"][1], found["INBOX"][1]}
		snapshot := f.server.Snapshot()

		before := len(f.server.Commands())
		result := listInventory(t, session, ids...)
		requireWire(t, f.server, before, false)
		batched := fetchTranscript(f.server, before)
		if inventoryStatuses(result) != "ok ok ok ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
		}

		// The same reads as one call per message.
		before = len(f.server.Commands())
		for index, id := range ids {
			var single listAttachmentsResult
			callJSON(t, session, "list_attachments", map[string]any{"messageId": id}, &single)
			if !reflect.DeepEqual(&single, result.Results[index].Listing) {
				t.Fatalf("row %d = %+v, messageId alone = %+v", index, result.Results[index].Listing, single)
			}
		}
		if singles := fetchTranscript(f.server, before); !slices.Equal(batched, singles) {
			t.Fatalf("batch sent %q, single calls sent %q", batched, singles)
		}

		for index, want := range []struct{ file, contentType, disposition, content string }{
			{"chart.png", "image/png", "inline", ""}, {}, {"invoice.pdf", "application/pdf", "attachment", "synthetic invoice"}, {"report.pdf", "application/pdf", "attachment", "synthetic report"},
		} {
			listing := result.Results[index].Listing
			if want.file == "" {
				if listing.Attachments == nil || len(listing.Attachments) != 0 || listing.Truncated {
					t.Fatalf("empty message listing = %+v", listing)
				}
				continue
			}
			if len(listing.Attachments) != 1 || listing.Attachments[0].Filename != want.file || listing.Attachments[0].ContentType != want.contentType ||
				listing.Attachments[0].Disposition != want.disposition || (listing.Attachments[0].PartID != "") != (want.content != "") {
				t.Fatalf("row %d attachments = %+v, want %+v", index, listing.Attachments, want)
			}
			if want.content != "" {
				if content, err := f.adapter.ReadAttachment(t.Context(), listing.Attachments[0].PartID); err != nil || string(content) != want.content {
					t.Fatalf("row %d part = %q, %v, want %q", index, content, err, want.content)
				}
			}
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("list_attachments changed mailbox state")
		}
	})

	// A stale, a missing and an oversized selection, and one whose mailbox is
	// gone, each fail their own row, and their neighbours are still listed.
	t.Run("Isolation", func(t *testing.T) {
		t.Parallel()

		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9103); err != nil {
			t.Fatal(err)
		}
		if err := f.server.RemoveMessage("INBOX", 2); err != nil {
			t.Fatal(err)
		}
		// A file name beyond the 128 KiB structure response budget.
		if err := f.server.SetMessageBody("INBOX", 3, selectedBody("Inbox three", "Synthetic", strings.Repeat("f", 140<<10))); err != nil {
			t.Fatal(err)
		}

		result := listInventory(t, session, ids["Folders/Work/1"], ids["Folders/Old/1"], ids["INBOX/1"])
		if got := inventoryStatuses(result); got != "ok error:stale_id ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if files := result.Results[0].Listing.Attachments; len(files) != 1 || files[0].Filename != "invoice.pdf" || result.Results[2].Listing.UID != 1 {
			t.Fatalf("neighbours = %+v and %+v", result.Results[0].Listing, result.Results[2].Listing)
		}

		result = listInventory(t, session, ids["INBOX/2"], ids["INBOX/3"], ids["Folders/Work/1"])
		if got := inventoryStatuses(result); got != "error:not_found error:bounds_exceeded ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}

		if err := f.server.RemoveMailbox("Folders/Gone"); err != nil {
			t.Fatal(err)
		}
		result = listInventory(t, session, ids["Folders/Work/1"], ids["Folders/Gone/1"], ids["INBOX/1"])
		if got := inventoryStatuses(result); got != "ok error:not_found ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if files := result.Results[0].Listing.Attachments; len(files) != 1 || files[0].Filename != "invoice.pdf" || result.Results[2].Listing.UID != 1 {
			t.Fatalf("neighbours = %+v and %+v", result.Results[0].Listing, result.Results[2].Listing)
		}
		requireToolError(t, callTool(t, session, "list_attachments", map[string]any{"messageId": ids["Folders/Gone/1"]}), errUnavailable)
	})

	// A held message times out at its own cap and the next one is still
	// listed. Once the call's deadline has passed, later ones are skipped,
	// unread.
	t.Run("Deadline", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, _ := holdSlow(options, &server, &armed)
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		ids := selectedIDs(t, connectTestClient(t, Options{Mail: f.adapter}))
		armed.Store(true)

		capped := connectTestClient(t, Options{Mail: f.adapter, messageReadTimeout: time.Second})
		if result := listInventory(t, capped, ids["Folders/Slow/1"], ids["INBOX/1"]); inventoryStatuses(result) != "error:timed_out ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
		}

		// Under the 4s item cap, so only the deadline ends the held read.
		session := connectTestClient(t, Options{Mail: f.adapter, messagesDeadline: 2 * time.Second})
		before := len(f.server.Commands())
		result := listInventory(t, session, ids["Folders/Work/1"], ids["Folders/Slow/1"], ids["INBOX/1"], ids["INBOX/4"])
		if got := inventoryStatuses(result); got != "ok error:timed_out skipped skipped" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", got, result.Truncated)
		}
		if got := fmt.Sprint(examined(f.server, before)); got != "[Folders/Work Folders/Slow]" {
			t.Fatalf("examined %s; a skipped message was read", got)
		}
	})

	// Shrinking halves the longest attachment lists by whole entries, marks
	// each cut listing and leaves a genuinely empty one complete. A listing
	// that cannot fit even empty becomes a bounds_exceeded row.
	t.Run("Shrink", func(t *testing.T) {
		t.Parallel()

		files := make([]string, 100)
		for index := range files {
			files[index] = fmt.Sprintf("%03d-%s.bin", index, strings.Repeat("f", 200))
		}
		many := selectedBody("Many", "Synthetic", files...)
		_, session, ids := findFixture(t, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)},
			many, selectedBody("Empty", "Synthetic"), many, many, selectedBody("One", "Synthetic", "one.pdf"))
		result := listInventory(t, session, ids...)
		if inventoryStatuses(result) != "ok ok ok ok ok" || !result.Truncated {
			t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
		}
		cut := 0
		for index, row := range result.Results {
			var single listAttachmentsResult
			callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[index]}, &single)
			kept := len(row.Listing.Attachments)
			shortened := kept < len(single.Attachments)
			if shortened {
				cut++
			}
			if single.Truncated || shortened && kept == 0 || !reflect.DeepEqual(row.Listing.Attachments, single.Attachments[:kept]) ||
				row.Listing.Truncation != (attachmentListTruncation{Output: shortened}) || row.Listing.Truncated != shortened {
				t.Fatalf("row %d kept %d of %d attachments, truncation %+v", index, kept, len(single.Attachments), row.Listing.Truncation)
			}
		}
		if cut == 0 || len(result.Results[1].Listing.Attachments) != 0 || len(result.Results[4].Listing.Attachments) != 1 {
			t.Fatalf("%d lists were cut", cut)
		}

		// A listing cut by the attachment limit also sets the overall
		// truncated.
		_, limited, few := findFixture(t, bridge.BoundsPatch{MaxAttachmentCount: bridge.Int(1)}, selectedBody("Two", "Synthetic", "a.bin", "b.bin"), selectedBody("Empty", "Synthetic"))
		result = listInventory(t, limited, few...)
		if inventoryStatuses(result) != "ok ok" || !result.Truncated || result.Results[0].Listing.Truncation != (attachmentListTruncation{Attachments: true}) || result.Results[1].Listing.Truncated {
			t.Fatalf("limited rows = %+v, truncated %v", result.Results, result.Truncated)
		}

		listing := func(id, mailbox string) *listAttachmentsResult {
			return &listAttachmentsResult{ID: id, Mailbox: mailbox, UIDValidity: 3001, UID: 7, Attachments: []attachmentResult{}}
		}
		encoded, truncated, err := encodeBounded(&attachmentInventoryResult{Results: []attachmentInventoryRow{
			{MessageID: "opaque-kept", Status: selectedMessageOK, Listing: listing("opaque-kept", "INBOX")},
			{MessageID: "opaque-huge", Status: selectedMessageOK, Listing: listing("opaque-huge", strings.Repeat("m", maxToolResultBytes))},
			{MessageID: "opaque-stale", Status: selectedMessageError, Code: errStaleID},
		}})
		if err != nil || !truncated {
			t.Fatalf("replacing shrink = %v, %v", truncated, err)
		}
		result = requireInventory(t, string(encoded), "opaque-kept", "opaque-huge", "opaque-stale")
		if got := inventoryStatuses(result); got != "ok error:bounds_exceeded error:stale_id" || !result.Truncated || !reflect.DeepEqual(result.Results[0].Listing, listing("opaque-kept", "INBOX")) {
			t.Fatalf("replacing shrink = %s, truncated %v", got, result.Truncated)
		}
	})

	// attachmentName keeps only matching files before shrinking, so PDFs the
	// whole batch loses come back in request order with their own part IDs,
	// from the same reads. Each row is the listing messageId alone returns,
	// also from its ordinary read. Every filtered listing says so, and no
	// ordinary one does.
	t.Run("Filter", func(t *testing.T) {
		t.Parallel()

		files := make([]string, 100)
		for index := range files {
			files[index] = fmt.Sprintf("%03d-%s.bin", index, strings.Repeat("f", 200))
		}
		files[99] = "Invoice.PDF"
		many := selectedBody("Many", "Synthetic", files...)
		f, session, found := findFixture(t, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)},
			many, selectedBody("Empty", "Synthetic"), many, selectedBody("Other", "Synthetic", "other.bin"), many)
		ids := []string{found[4], found[3], found[0], found[1], found[2]}
		matches := []int{1, 0, 1, 0, 1}

		before := len(f.server.Commands())
		text := resultText(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": ids}))
		reads := fetchTranscript(f.server, before)
		if whole := requireInventory(t, text, ids...); strings.Contains(text, `"filtered"`) || !whole.Truncated || strings.Count(text, "Invoice.PDF") == 3 {
			t.Fatalf("unfiltered batch kept every late PDF or was marked filtered: %.300s", text)
		}

		before = len(f.server.Commands())
		result := requireInventory(t, resultText(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": ids, "attachmentName": ".pdf"})), ids...)
		if got := fetchTranscript(f.server, before); !slices.Equal(got, reads) {
			t.Fatalf("filtered batch sent %q, want the ordinary reads %q", got, reads)
		}
		if inventoryStatuses(result) != "ok ok ok ok ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
		}

		for index, row := range result.Results {
			var whole, single listAttachmentsResult
			before = len(f.server.Commands())
			called := callTool(t, session, "list_attachments", map[string]any{"messageId": ids[index]})
			ordinary := fetchTranscript(f.server, before)
			decodeResult(t, called, &whole)
			if text := resultText(t, called); strings.Contains(text, `"filtered"`) {
				t.Fatalf("row %d ordinary listing carried filtered: %.300s", index, text)
			}
			before = len(f.server.Commands())
			callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[index], "attachmentName": ".pdf"}, &single)
			requireWire(t, f.server, before, false)
			if got := fetchTranscript(f.server, before); !slices.Equal(got, ordinary) {
				t.Fatalf("row %d messageId alone sent %q, want the ordinary read %q", index, got, ordinary)
			}
			if !reflect.DeepEqual(&single, row.Listing) {
				t.Fatalf("row %d = %+v, messageId alone = %+v", index, row.Listing, single)
			}
			want := whole.Attachments[len(whole.Attachments)-matches[index]:]
			if !row.Listing.Filtered || row.Listing.Truncated || !reflect.DeepEqual(row.Listing.Attachments, want) {
				t.Fatalf("row %d = %+v, want %+v", index, row.Listing, want)
			}
			if matches[index] == 1 && (want[0].Filename != "Invoice.PDF" || want[0].PartID == "") {
				t.Fatalf("row %d match = %+v", index, want[0])
			}
		}
	})

	// A file name matches whatever its part is, literally and in any case, in
	// listing order. An unnamed file never matches.
	t.Run("FilterNames", func(t *testing.T) {
		t.Parallel()

		_, session, ids := findFixture(t, bridge.BoundsPatch{}, partsBody([][2]string{
			{"image/png", `inline; filename="Chart.png"`}, {"application/pdf", "attachment"},
			{"application/pdf", `attachment; filename="b.pdf"`}, {"application/pdf", `attachment; filename="a.Pdf"`},
		}))
		var whole listAttachmentsResult
		callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0]}, &whole)
		if len(whole.Attachments) != 4 || whole.Attachments[1].Filename != "" || whole.Attachments[1].PartID == "" {
			t.Fatalf("ordinary listing = %+v, want four files, the second unnamed", whole.Attachments)
		}

		for name, want := range map[string][]int{"cHART": {0}, ".PDF": {2, 3}, "*.pdf": {}, "application": {}} {
			files := []attachmentResult{}
			for _, index := range want {
				files = append(files, whole.Attachments[index])
			}
			var single listAttachmentsResult
			callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0], "attachmentName": name}, &single)
			if !single.Filtered || single.Truncated || !reflect.DeepEqual(single.Attachments, files) {
				t.Fatalf("%q = %+v, want %+v", name, single, files)
			}
		}
	})

	// A match past the attachment limit, or one whose name is cut before its
	// end, leaves an empty list that still says it is incomplete, under
	// selectableOnly too.
	t.Run("FilterHidden", func(t *testing.T) {
		t.Parallel()

		_, session, ids := findFixture(t, bridge.BoundsPatch{MaxAttachmentCount: bridge.Int(1)},
			selectedBody("Two", "Synthetic", "a.bin", "b.pdf"), selectedBody("Empty", "Synthetic"), selectedBody("Long", "Synthetic", strings.Repeat("n", 300)+".pdf"))
		// Each is its batch's only cut listing, before a complete one.
		for _, hidden := range []string{ids[0], ids[2]} {
			selected := []string{hidden, ids[1]}
			arguments := map[string]any{"messageIds": selected, "attachmentName": ".pdf"}
			text := resultText(t, callTool(t, session, "list_attachments", arguments))
			result := requireInventory(t, text, selected...)
			if inventoryStatuses(result) != "ok ok" || !result.Truncated {
				t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
			}
			for index, want := range []attachmentListTruncation{{Attachments: true}, {}} {
				listing := result.Results[index].Listing
				if listing.Attachments == nil || len(listing.Attachments) != 0 || !listing.Filtered || listing.Truncation != want || listing.Truncated != want.any() {
					t.Fatalf("row %d = %+v, want truncation %+v", index, listing, want)
				}
			}
			arguments["selectableOnly"] = true
			if got := resultText(t, callTool(t, session, "list_attachments", arguments)); got != text {
				t.Fatalf("selectableOnly = %s, want %s", got, text)
			}
		}
	})

	// selectableOnly keeps exactly the files with a partId, as the ordinary
	// listing gives them, from the same structure reads. A named inline image,
	// or an attached one in an encoding Croton does not select, is left out,
	// with attachmentName too.
	t.Run("Selectable", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, partsBody([][2]string{
			{"image/png", `inline; filename="logo.png"`}, {"image/png", `attachment; filename="chart.png"`}, {"application/pdf", `attachment; filename="report.pdf"`},
		}),
			strings.Replace(inventoryFile("Encoded", "image/png", "attachment", "encoded.png", "synthetic image"), "base64", "quoted-printable", 1))
		snapshot := f.server.Snapshot()

		before := len(f.server.Commands())
		ordinary := listInventory(t, session, ids...)
		reads := fetchTranscript(f.server, before)
		whole := ordinary.Results[0].Listing.Attachments
		if len(whole) != 3 || whole[0].Filename != "logo.png" || whole[0].PartID != "" || whole[1].Filename != "chart.png" || whole[1].PartID == "" ||
			whole[2].Filename != "report.pdf" || whole[2].PartID == "" || len(ordinary.Results[1].Listing.Attachments) != 1 {
			t.Fatalf("ordinary listings = %+v", ordinary.Results)
		}

		for name, want := range map[string][]attachmentResult{"": whole[1:], ".png": whole[1:2]} {
			arguments := map[string]any{"messageIds": ids, "selectableOnly": true}
			if name != "" {
				arguments["attachmentName"] = name
			}
			before = len(f.server.Commands())
			result := requireInventory(t, resultText(t, callTool(t, session, "list_attachments", arguments)), ids...)
			requireWire(t, f.server, before, false)
			if got := fetchTranscript(f.server, before); !slices.Equal(got, reads) {
				t.Fatalf("%q batch sent %q, want the ordinary reads %q", name, got, reads)
			}
			if inventoryStatuses(result) != "ok ok" || result.Truncated {
				t.Fatalf("%q rows = %s, truncated %v", name, inventoryStatuses(result), result.Truncated)
			}

			delete(arguments, "messageIds")
			for index, files := range [][]attachmentResult{want, {}} {
				var single listAttachmentsResult
				arguments["messageId"] = ids[index]
				before = len(f.server.Commands())
				callJSON(t, session, "list_attachments", arguments, &single)
				requireWire(t, f.server, before, false)
				if !single.Filtered || single.Truncated || !reflect.DeepEqual(single.Attachments, files) || !reflect.DeepEqual(&single, result.Results[index].Listing) {
					t.Fatalf("%q row %d alone = %+v, in a batch %+v, want %+v", name, index, single, result.Results[index].Listing, files)
				}
			}
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("selectableOnly changed mailbox state")
		}
	})

	// selectableOnly filters what the same call without it returns: its error
	// rows, cuts and order stay, and a selectable file it lost stays lost, even
	// when that leaves an empty list with room to spare, with attachmentName
	// too. The audit event says the result was cut.
	t.Run("SelectableCut", func(t *testing.T) {
		t.Parallel()

		// Inline images first, so a cut list loses its selectable files first.
		// Each & takes six bytes in the result and one in the structure.
		files := func(inline int) string {
			name := `; filename="` + strings.Repeat("&", 200) + `.png"`
			return partsBody(append(slices.Repeat([][2]string{{"image/png", "inline" + name}}, inline), slices.Repeat([][2]string{{"image/png", "attachment" + name}}, 100-inline)...))
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8601, Messages: []testkit.MessageSeed{{UID: 1, Body: files(60)}, {UID: 2, Body: selectedBody("Huge", "Synthetic")}, {UID: 3, Body: files(5)}}},
			{Name: "Folders", Attributes: []string{`\Noselect`}},
			{Name: "Folders/Old", UIDValidity: 8602, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Old", "Synthetic", "old.pdf")}}},
		}}, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)}, 0)
		var audit auditLog
		session := connectTestClient(t, Options{Mail: f.adapter, Audit: audit.Auditor()})
		found := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX", "Folders/Old")
		// A file name beyond the 128 KiB structure response budget.
		if err := f.server.SetMessageBody("INBOX", 2, selectedBody("Huge", "Synthetic", strings.Repeat("f", 140<<10))); err != nil {
			t.Fatal(err)
		}
		if err := f.server.ReplaceUIDValidity("Folders/Old", 9602); err != nil {
			t.Fatal(err)
		}
		ids := []string{found["INBOX"][1], found["Folders/Old"][1], found["INBOX"][3], found["INBOX"][2]}

		// selectable is a cut listing as selectableOnly must return it, without
		// its first inline entries.
		selectable := func(listing listAttachmentsResult, inline int) *listAttachmentsResult {
			if !listing.Truncation.Output {
				t.Fatalf("equivalent listing of %d files was not cut", len(listing.Attachments))
			}
			listing.Attachments, listing.Filtered = listing.Attachments[min(inline, len(listing.Attachments)):], true
			return &listing
		}
		// filtered adds selectableOnly to arguments and requires a cut audited.
		filtered := func(arguments map[string]any) string {
			arguments["selectableOnly"] = true
			audit.Reset()
			text := resultText(t, callTool(t, session, "list_attachments", arguments))
			if got := audit.String(); got != `{"event":"tool_call","tool":"list_attachments","outcome":"ok","truncated":true}`+"\n" {
				t.Fatalf("cut listing audited %s", got)
			}
			return text
		}
		for _, name := range []string{"", ".png"} {
			batch, alone := map[string]any{"messageIds": ids}, map[string]any{"messageId": ids[0]}
			if name != "" {
				batch["attachmentName"], alone["attachmentName"] = name, name
			}
			want := requireInventory(t, resultText(t, callTool(t, session, "list_attachments", batch)), ids...)
			if inventoryStatuses(want) != "ok error:stale_id ok error:bounds_exceeded" || len(want.Results[2].Listing.Attachments) <= 5 {
				t.Fatalf("%q equivalent rows = %s, want selectable files in the last", name, inventoryStatuses(want))
			}
			want.Results[0].Listing, want.Results[2].Listing = selectable(*want.Results[0].Listing, 60), selectable(*want.Results[2].Listing, 5)
			text := filtered(batch)
			if got := requireInventory(t, text, ids...); len(got.Results[0].Listing.Attachments) != 0 || !reflect.DeepEqual(got, want) {
				t.Fatalf("%q batch = %.600s, want %+v", name, text, want)
			}

			var whole, single listAttachmentsResult
			callJSON(t, session, "list_attachments", alone, &whole)
			if err := json.Unmarshal([]byte(filtered(alone)), &single); err != nil {
				t.Fatal(err)
			}
			if len(single.Attachments) != 0 || !reflect.DeepEqual(&single, selectable(whole, 60)) {
				t.Fatalf("%q messageId alone kept %d files, truncation %+v", name, len(single.Attachments), single.Truncation)
			}
		}
	})

	// An ordinary result of exactly the output limit is returned whole, and one
	// byte more is cut, with selectableOnly omitted or false. True filters
	// either, keeping every selectable file and truncation reason, as dropping
	// the inline image in each message makes room for filtered. With every file
	// selectable, the filtered keys alone can pass the limit, which cuts the
	// first longest listing once more.
	t.Run("SelectableLimit", func(t *testing.T) {
		t.Parallel()

		const count = 80
		f, session, ids := findFixture(t, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(count)},
			selectedBody("One", "Synthetic"), selectedBody("Two", "Synthetic"), selectedBody("Three", "Synthetic"))
		for _, test := range []struct {
			name      string
			arguments map[string]any
			messages  int
			base      string
		}{
			{"batch", map[string]any{"messageIds": ids}, 3, "f"},
			// Each & takes six bytes in the result.
			{"alone", map[string]any{"messageId": ids[0]}, 1, strings.Repeat("&", 160)},
		} {
			// list names the files so that they take padding more bytes than
			// base alone, gives each message's first one the disposition, and
			// returns the call's text, without selectableOnly if it is nil.
			list := func(disposition string, padding int, selectableOnly any) string {
				files := count * test.messages
				for message := range test.messages {
					names := make([]string, count)
					for index := range names {
						extra := padding / files
						if message*count+index < padding%files {
							extra++
						}
						names[index] = test.base + strings.Repeat("f", extra)
					}
					body := strings.Replace(selectedBody("Full", "Synthetic", names...), "Content-Disposition: attachment", "Content-Disposition: "+disposition, 1)
					if err := f.server.SetMessageBody("INBOX", uint32(message+1), body); err != nil {
						t.Fatal(err)
					}
				}
				delete(test.arguments, "selectableOnly")
				if selectableOnly != nil {
					test.arguments["selectableOnly"] = selectableOnly
				}
				return resultText(t, callTool(t, session, "list_attachments", test.arguments))
			}

			// decode returns a messageId listing as an inventory's only row.
			decode := func(text string) attachmentInventoryResult {
				if test.messages == 1 {
					text = `{"results":[{"listing":` + text + `}]}`
				}
				var result attachmentInventoryResult
				if err := json.Unmarshal([]byte(text), &result); err != nil {
					t.Fatal(err)
				}
				return result
			}
			fits := maxToolResultBytes - test.messages*len(`"filtered":true,`)
			for _, limit := range []struct {
				disposition string
				size        int
				cut, again  bool
			}{
				{"inline", maxToolResultBytes, false, false}, {"inline", maxToolResultBytes + 1, true, false},
				{"attachment", fits, false, false}, {"attachment", fits + 1, false, true}, {"attachment", maxToolResultBytes, false, true},
			} {
				padding := limit.size - len(list(limit.disposition, 0, nil))
				ordinary, selectable := list(limit.disposition, padding, nil), list(limit.disposition, padding, true)
				if off := list(limit.disposition, padding, false); off != ordinary {
					t.Fatalf("%s %+v returned %d bytes with selectableOnly false, %d without it", test.name, limit, len(off), len(ordinary))
				}
				if len(ordinary) > maxToolResultBytes || limit.cut == (len(ordinary) == limit.size) || limit.cut != strings.Contains(ordinary, `"output":true`) {
					t.Fatalf("%s %+v returned %d bytes: %.300s", test.name, limit, len(ordinary), ordinary)
				}
				want, got := decode(ordinary), decode(selectable)
				for _, row := range want.Results {
					row.Listing.Filtered = true
					if limit.disposition == "inline" {
						row.Listing.Attachments = row.Listing.Attachments[1:]
					}
				}
				if limit.again {
					cut := want.Results[0].Listing
					cut.Attachments, cut.Truncation.Output, cut.Truncated, want.Truncated = cut.Attachments[:count/2], true, true, test.messages > 1
				}
				if len(selectable) > maxToolResultBytes || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %+v with selectableOnly returned %d bytes: %.300s", test.name, limit, len(selectable), selectable)
				}
			}
		}
	})

	// A malformed selectableOnly, or any beside draftFingerprints, is refused
	// before any Bridge command, and false alone is the call without it.
	t.Run("SelectableInput", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, inventoryFile("Chart", "image/png", "inline", "chart.png", "synthetic chart"), selectedBody("One", "Synthetic", "one.pdf"))
		schema, err := json.Marshal(listedTool(t, session, "list_attachments").InputSchema)
		if err != nil || !strings.Contains(string(schema), `"selectableOnly":{"type":"boolean"}`) {
			t.Fatalf("schema = %s, %v", schema, err)
		}

		selections := []string{`"messageId":"` + ids[0] + `"`, `"messageIds":["` + ids[0] + `","` + ids[1] + `"]`}
		before := len(f.server.Commands())
		for _, selection := range selections {
			for _, option := range []string{
				`"selectableOnly":null`, `"selectableOnly":1`, `"selectableOnly":0`, `"selectableOnly":"true"`,
				`"SelectableOnly":true`, `"selectableonly":false`, `"selectable":true`, `"selectableOnly":true,"SelectableOnly":true`,
				`"selectableOnly":true,"draftFingerprints":true`, `"selectableOnly":true,"draftFingerprints":false`,
				`"selectableOnly":false,"draftFingerprints":true`, `"selectableOnly":false,"draftFingerprints":false`,
			} {
				arguments := "{" + selection + "," + option + "}"
				called := callTool(t, session, "list_attachments", json.RawMessage(arguments))
				if !called.IsError {
					t.Fatalf("%s was accepted", arguments)
				}
				requireToolError(t, called, errInvalidArgument)
			}
		}
		requireToolError(t, callTool(t, session, "list_attachments", json.RawMessage(`{"selectableOnly":true}`)), errInvalidArgument)
		if len(f.server.Commands()) != before {
			t.Fatal("a refused selectableOnly reached Bridge")
		}

		for _, selection := range append(selections, selections[0]+`,"attachmentName":".png"`) {
			omitted := callTool(t, session, "list_attachments", json.RawMessage("{"+selection+"}"))
			called := callTool(t, session, "list_attachments", json.RawMessage("{"+selection+`,"selectableOnly":false}`))
			if omitted.IsError || called.IsError || resultText(t, called) != resultText(t, omitted) || !strings.Contains(resultText(t, called), "chart.png") {
				t.Fatalf("%s with false = %s, omitted = %s", selection, resultText(t, called), resultText(t, omitted))
			}
		}
	})

	// attachmentType keeps only the files declared as that type in any ASCII
	// case, whatever their names, as the ordinary listing gives them and from
	// the same structure reads.
	t.Run("Type", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, partsBody([][2]string{
			{"image/png", `inline; filename="logo.png"`}, {"image/png", `attachment; filename="chart.pdf"`}, {"application/pdf", `attachment; filename="report.bin"`},
		}), selectedBody("Other", "Synthetic", "other.pdf"))
		snapshot := f.server.Snapshot()

		before := len(f.server.Commands())
		ordinary := listInventory(t, session, ids...)
		reads := fetchTranscript(f.server, before)
		whole := ordinary.Results[0].Listing.Attachments
		if len(whole) != 3 || whole[2].Filename != "report.bin" || whole[2].ContentType != "application/pdf" || whole[2].PartID == "" || len(ordinary.Results[1].Listing.Attachments) != 1 {
			t.Fatalf("ordinary listings = %+v", ordinary.Results)
		}

		before = len(f.server.Commands())
		result := requireInventory(t, resultText(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": ids, "attachmentType": "Application/PDF"})), ids...)
		requireWire(t, f.server, before, false)
		if got := fetchTranscript(f.server, before); !slices.Equal(got, reads) {
			t.Fatalf("batch sent %q, want the ordinary reads %q", got, reads)
		}
		if inventoryStatuses(result) != "ok ok" || result.Truncated {
			t.Fatalf("rows = %s, truncated %v", inventoryStatuses(result), result.Truncated)
		}

		before = len(f.server.Commands())
		for index, files := range [][]attachmentResult{whole[2:], {}} {
			var single listAttachmentsResult
			callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[index], "attachmentType": "Application/PDF"}, &single)
			if !single.Filtered || single.Truncated || !reflect.DeepEqual(single.Attachments, files) || !reflect.DeepEqual(&single, result.Results[index].Listing) {
				t.Fatalf("row %d alone = %+v, in a batch %+v, want %+v", index, single, result.Results[index].Listing, files)
			}
		}
		requireWire(t, f.server, before, false)
		if got := fetchTranscript(f.server, before); !slices.Equal(got, reads) {
			t.Fatalf("single calls sent %q, want the ordinary reads %q", got, reads)
		}
		if !reflect.DeepEqual(f.server.Snapshot(), snapshot) {
			t.Fatal("attachmentType changed mailbox state")
		}
	})

	// A file must match every filter given. attachmentType filters what the
	// same call without it returns: its error rows, cuts and order stay, and a
	// PDF it lost stays lost. The audit event says the result was cut.
	t.Run("TypeCut", func(t *testing.T) {
		t.Parallel()

		t.Run("Combined", func(t *testing.T) {
			t.Parallel()

			_, session, ids := findFixture(t, bridge.BoundsPatch{}, partsBody([][2]string{
				{"image/png", `inline; filename="logo.pdf"`}, {"image/png", `attachment; filename="photo.png"`},
				{"image/png", `attachment; filename="chart.pdf"`}, {"application/pdf", `attachment; filename="report.pdf"`},
			}), selectedBody("Other", "Synthetic", "other.pdf"))
			want := listInventory(t, session, ids...)
			want.Results[0].Listing.Attachments, want.Results[1].Listing.Attachments = want.Results[0].Listing.Attachments[2:3], []attachmentResult{}
			want.Results[0].Listing.Filtered, want.Results[1].Listing.Filtered = true, true

			text := resultText(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": ids, "attachmentType": "image/png", "attachmentName": ".pdf", "selectableOnly": true}))
			if got := requireInventory(t, text, ids...); got.Results[0].Listing.Attachments[0].Filename != "chart.pdf" || !reflect.DeepEqual(got, want) {
				t.Fatalf("combined filters = %s, want chart.pdf alone", text)
			}
		})

		t.Run("Lost", func(t *testing.T) {
			t.Parallel()

			// Each & takes six bytes in the result and one in the structure.
			file := func(contentType, disposition string) [2]string {
				return [2]string{contentType, disposition + `; filename="` + strings.Repeat("&", 200) + `.bin"`}
			}
			last := append(slices.Repeat([][2]string{file("image/png", "attachment")}, 99), file("application/pdf", "attachment"))
			mixed := slices.Repeat([][2]string{file("application/pdf", "inline"), file("application/pdf", "attachment"), file("image/png", "attachment"), file("image/png", "inline")}, 25)
			f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
				{Name: "INBOX", UIDValidity: 8701, Messages: []testkit.MessageSeed{{UID: 1, Body: partsBody(last)}, {UID: 2, Body: selectedBody("Huge", "Synthetic")}, {UID: 3, Body: partsBody(mixed)}}},
				{Name: "Folders", Attributes: []string{`\Noselect`}},
				{Name: "Folders/Old", UIDValidity: 8702, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Old", "Synthetic", "old.pdf")}}},
			}}, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)}, 0)
			var audit auditLog
			session := connectTestClient(t, Options{Mail: f.adapter, Audit: audit.Auditor()})
			found := threadSentIDs(t, func(name string, arguments map[string]any, target any) { callJSON(t, session, name, arguments, target) }, "INBOX", "Folders/Old")
			// A file name beyond the 128 KiB structure response budget.
			if err := f.server.SetMessageBody("INBOX", 2, selectedBody("Huge", "Synthetic", strings.Repeat("f", 140<<10))); err != nil {
				t.Fatal(err)
			}
			if err := f.server.ReplaceUIDValidity("Folders/Old", 9702); err != nil {
				t.Fatal(err)
			}
			ids := []string{found["INBOX"][1], found["Folders/Old"][1], found["INBOX"][3], found["INBOX"][2]}

			// pdfs is a cut listing as attachmentType must return it.
			pdfs := func(listing listAttachmentsResult) *listAttachmentsResult {
				if !listing.Truncation.Output {
					t.Fatalf("equivalent listing of %d files was not cut", len(listing.Attachments))
				}
				files := []attachmentResult{}
				for _, entry := range listing.Attachments {
					if entry.ContentType == "application/pdf" {
						files = append(files, entry)
					}
				}
				listing.Attachments, listing.Filtered = files, true
				return &listing
			}
			// typed adds attachmentType to arguments and requires a cut audited.
			typed := func(arguments map[string]any) string {
				arguments["attachmentType"] = "application/pdf"
				audit.Reset()
				text := resultText(t, callTool(t, session, "list_attachments", arguments))
				if got := audit.String(); got != `{"event":"tool_call","tool":"list_attachments","outcome":"ok","truncated":true}`+"\n" {
					t.Fatalf("cut listing audited %s", got)
				}
				return text
			}
			for _, filters := range []map[string]any{{}, {"attachmentName": ".bin"}, {"selectableOnly": true}, {"attachmentName": ".bin", "selectableOnly": true}} {
				batch, alone := maps.Clone(filters), maps.Clone(filters)
				batch["messageIds"], alone["messageId"] = ids, ids[0]
				want := requireInventory(t, resultText(t, callTool(t, session, "list_attachments", batch)), ids...)
				if inventoryStatuses(want) != "ok error:stale_id ok error:bounds_exceeded" {
					t.Fatalf("%v equivalent rows = %s", filters, inventoryStatuses(want))
				}
				want.Results[0].Listing, want.Results[2].Listing = pdfs(*want.Results[0].Listing), pdfs(*want.Results[2].Listing)
				text := typed(batch)
				if got := requireInventory(t, text, ids...); len(got.Results[0].Listing.Attachments) != 0 || len(got.Results[2].Listing.Attachments) == 0 || !reflect.DeepEqual(got, want) {
					t.Fatalf("%v batch = %.600s, want %+v", filters, text, want)
				}

				var whole, single listAttachmentsResult
				callJSON(t, session, "list_attachments", alone, &whole)
				if err := json.Unmarshal([]byte(typed(alone)), &single); err != nil {
					t.Fatal(err)
				}
				if len(single.Attachments) != 0 || !reflect.DeepEqual(&single, pdfs(whole)) {
					t.Fatalf("%v messageId alone kept %d files, truncation %+v", filters, len(single.Attachments), single.Truncation)
				}
			}
		})

		// The ordinary result is exactly the output limit, so the filtered key
		// alone cuts a result that keeps every file. The last file comes back
		// only if the same call without attachmentType holds it.
		t.Run("Limit", func(t *testing.T) {
			t.Parallel()

			const count = 80
			f, session, ids := findFixture(t, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(count)}, selectedBody("One", "Synthetic"))
			// fill gives the message files that take padding more bytes than
			// the shortest ones, the last of them of lastType.
			fill := func(lastType string, padding int) {
				files := make([][2]string, count)
				for index := range files {
					extra := padding / count
					if index < padding%count {
						extra++
					}
					files[index] = [2]string{"image/png", `attachment; filename="` + strings.Repeat("&", 160) + strings.Repeat("f", extra) + `"`}
				}
				files[count-1][0] = lastType
				if err := f.server.SetMessageBody("INBOX", 1, partsBody(files)); err != nil {
					t.Fatal(err)
				}
			}
			list := func(filters map[string]any) (string, listAttachmentsResult) {
				arguments := maps.Clone(filters)
				arguments["messageId"] = ids[0]
				text := resultText(t, callTool(t, session, "list_attachments", arguments))
				var listing listAttachmentsResult
				if err := json.Unmarshal([]byte(text), &listing); err != nil {
					t.Fatal(err)
				}
				return text, listing
			}
			for _, test := range []struct {
				lastType string
				filters  map[string]any
				cut      bool
				from, to int
			}{
				{"application/pdf", map[string]any{"attachmentType": "application/pdf"}, false, count - 1, count},
				{"application/pdf", map[string]any{"attachmentType": "application/pdf", "selectableOnly": true}, true, 0, 0},
				{"image/png", map[string]any{"attachmentType": "image/png"}, true, 0, count / 2},
				{"image/png", map[string]any{"attachmentType": "image/png", "selectableOnly": true}, true, 0, count / 2},
			} {
				fill(test.lastType, 0)
				shortest, _ := list(map[string]any{})
				fill(test.lastType, maxToolResultBytes-len(shortest))
				text, whole := list(map[string]any{})
				if len(text) != maxToolResultBytes || whole.Truncated || len(whole.Attachments) != count {
					t.Fatalf("ordinary listing is %d bytes with %d files, want all at the limit", len(text), len(whole.Attachments))
				}
				want := whole
				want.Attachments, want.Filtered, want.Truncation.Output, want.Truncated = whole.Attachments[test.from:test.to], true, test.cut, test.cut
				if _, got := list(test.filters); !reflect.DeepEqual(got, want) {
					t.Fatalf("%v with a last %s kept %d files, truncation %+v, want files %d to %d, cut %v", test.filters, test.lastType, len(got.Attachments), got.Truncation, test.from, test.to, test.cut)
				}
			}
		})
	})

	// Two components of 127 bytes are accepted. A malformed attachmentType, or
	// any beside draftFingerprints, is refused before any Bridge command, and
	// leaving it out changes nothing.
	t.Run("TypeInput", func(t *testing.T) {
		t.Parallel()

		longest := "a" + strings.Repeat("b", 126) + "/9!#$&^_.+-" + strings.Repeat("z", 117)
		f, session, ids := findFixture(t, bridge.BoundsPatch{}, inventoryFile("Longest", longest, "attachment", "longest.bin", "synthetic"), selectedBody("One", "Synthetic", "one.pdf"))
		schema, err := json.Marshal(listedTool(t, session, "list_attachments").InputSchema.(map[string]any)["properties"].(map[string]any)["attachmentType"])
		var property map[string]any
		if err != nil || len(longest) != maxAttachmentTypeBytes || json.Unmarshal(schema, &property) != nil ||
			!reflect.DeepEqual(property, map[string]any{"type": "string", "minLength": 3.0, "maxLength": 255.0, "x-maxBytes": 255.0, "pattern": attachmentTypeForm.String()}) {
			t.Fatalf("schema = %s, %v", schema, err)
		}

		selections := []string{`"messageId":"` + ids[0] + `"`, `"messageIds":["` + ids[0] + `","` + ids[1] + `"]`}
		before := len(f.server.Commands())
		for _, selection := range selections {
			options := []string{
				`"attachmentType":null`, `"attachmentType":1`, `"attachmentType":true`, `"attachmentType":["application/pdf"]`,
				`"AttachmentType":"application/pdf"`, `"attachmenttype":"application/pdf"`, `"attachmentType":"application/pdf","AttachmentType":"application/pdf"`,
				`"attachmentType":"application/pdf","draftFingerprints":true`, `"attachmentType":"application/pdf","draftFingerprints":false`,
			}
			for _, value := range []string{
				"", "/", "pdf", "application/", "/pdf", "application/pdf/a", strings.Repeat("a", 128) + "/b", "a/" + strings.Repeat("b", 128),
				" application/pdf", "application/pdf ", "application /pdf", "application/ pdf", `application/pdf\n`, `application/\tpdf`,
				"application/pdf;", "application/pdf; name=a", "application/pdf;name=a", "*/*", "*", "application/*", "application/p*f", "application/pd?",
				".a/b", "a/-b", "application/(pdf)", "application/pdé", `image/\u212a`,
			} {
				options = append(options, `"attachmentType":"`+value+`"`)
			}
			for _, option := range options {
				arguments := "{" + selection + "," + option + "}"
				called := callTool(t, session, "list_attachments", json.RawMessage(arguments))
				if !called.IsError {
					t.Fatalf("%s was accepted", arguments)
				}
				requireToolError(t, called, errInvalidArgument)
			}
		}
		requireToolError(t, callTool(t, session, "list_attachments", json.RawMessage(`{"attachmentType":"application/pdf"}`)), errInvalidArgument)
		if len(f.server.Commands()) != before {
			t.Fatal("a refused attachmentType reached Bridge")
		}

		ordinary := resultText(t, callTool(t, session, "list_attachments", json.RawMessage("{"+selections[1]+"}")))
		whole := requireInventory(t, ordinary, ids...)
		if strings.Contains(ordinary, `"filtered"`) || len(whole.Results[0].Listing.Attachments) != 1 || len(whole.Results[1].Listing.Attachments) != 1 {
			t.Fatalf("listing without attachmentType = %s", ordinary)
		}
		for _, selection := range selections {
			text := resultText(t, callTool(t, session, "list_attachments", json.RawMessage("{"+selection+`,"attachmentType":"`+strings.ToUpper(longest)+`"}`)))
			if !strings.Contains(text, "longest.bin") || strings.Contains(text, "one.pdf") || !strings.Contains(text, `"filtered":true`) {
				t.Fatalf("longest type = %s", text)
			}
		}
	})

	// A generic type is not a PDF, whatever the name, and neither is an entry
	// without a contentType. Every structure Croton projects has a type, so a
	// fake supplies that entry.
	t.Run("TypeMissing", func(t *testing.T) {
		t.Parallel()

		session := connectTestClient(t, Options{Mail: &fakeMail{structure: bridge.MessageAttachmentStructure{ID: "opaque-message", Mailbox: "INBOX", UIDValidity: 8801, UID: 1, Attachments: []bridge.AttachmentStructureEntry{
			{AttachmentMetadata: bridge.AttachmentMetadata{Filename: "untyped.pdf", Disposition: "attachment"}, PartID: "opaque-untyped"},
			{AttachmentMetadata: bridge.AttachmentMetadata{Filename: "generic.pdf", ContentType: "application/octet-stream", Disposition: "attachment"}, PartID: "opaque-generic"},
		}}}})
		var whole, single listAttachmentsResult
		callJSON(t, session, "list_attachments", map[string]any{"messageId": "opaque-message"}, &whole)
		if len(whole.Attachments) != 2 || whole.Attachments[0].ContentType != "" {
			t.Fatalf("ordinary listing = %+v", whole)
		}
		callJSON(t, session, "list_attachments", map[string]any{"messageId": "opaque-message", "attachmentType": "application/pdf"}, &single)
		whole.Attachments, whole.Filtered = []attachmentResult{}, true
		if !reflect.DeepEqual(single, whole) {
			t.Fatalf("application/pdf = %+v, want %+v", single, whole)
		}
	})

	// A login change or a revoked grant during the last read of a batch fails
	// the call without its rows, even the match that read found.
	t.Run("TypeRecheck", func(t *testing.T) {
		t.Parallel()

		// call lists two messages, the last holding the only match.
		call := func(t *testing.T, session *mcp.ClientSession, ids map[string]string) *mcp.CallToolResult {
			return callTool(t, session, "list_attachments", map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"]}, "attachmentType": "application/octet-stream"})
		}

		t.Run("Login", func(t *testing.T) {
			t.Parallel()

			var fetches atomic.Int32
			var f *threadSentFixture
			options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
			options.BeforeUIDFetch = func() {
				if fetches.Add(-1) == 0 {
					if err := f.login("other@croton.test"); err != nil {
						panic(err)
					}
					if _, err := f.adapter.ListFolders(context.Background()); err != nil {
						panic(err)
					}
				}
			}
			f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
			session := connectTestClient(t, Options{Mail: f.adapter})
			ids := selectedIDs(t, session)
			if text := resultText(t, call(t, session, ids)); !strings.Contains(text, "invoice.pdf") {
				t.Fatalf("batch under one login = %s", text)
			}

			before := len(f.server.Commands())
			fetches.Store(2)
			requireToolError(t, call(t, session, ids), errStaleID)
			if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work]" {
				t.Fatalf("examined %s, want both messages", got)
			}
		})

		t.Run("Grant", func(t *testing.T) {
			t.Parallel()

			var revoked atomic.Bool
			var fetches atomic.Int32
			options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
			options.BeforeUIDFetch = func() { revoked.Store(fetches.Add(-1) == 0) }
			server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = server.Close() })
			_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, func(token string) (owneroauth.BearerAccess, bool) {
				access, ok := authorizeGroupToken(token)
				return access, ok && !revoked.Load()
			})
			session := seenClient(t, endpoint, "reader.test", "2026-07-28")
			ids := selectedIDs(t, session)
			if text := resultText(t, call(t, session, ids)); !strings.Contains(text, "invoice.pdf") {
				t.Fatalf("batch under the grant = %s", text)
			}

			before := len(server.Commands())
			fetches.Store(2)
			requireToolError(t, call(t, session, ids), errAccessDenied)
			if got := fmt.Sprint(examined(server, before)); got != "[INBOX Folders/Work]" {
				t.Fatalf("examined %s, want both messages", got)
			}
		})
	})

	// Every malformed or mixed selection or attachmentName is refused before
	// any Bridge command. messageId alone still works beside a false
	// draftFingerprints, and a name of 255 bytes is accepted.
	t.Run("Arguments", func(t *testing.T) {
		t.Parallel()

		f, session, ids := findFixture(t, bridge.BoundsPatch{}, selectedBody("One", "Synthetic", "one.pdf"), selectedBody("Two", "Synthetic"))
		schema, err := json.Marshal(listedTool(t, session, "list_attachments").InputSchema)
		if want := `"messageIds":{"items":{"maxLength":1366,"minLength":1,"type":"string","x-maxBytes":1366},"maxItems":5,"minItems":2,"type":"array","uniqueItems":true}`; err != nil || !strings.Contains(string(schema), want) || !strings.Contains(string(schema), `"attachmentName":{"maxLength":255,"minLength":1,"type":"string","x-maxBytes":255}`) || strings.Contains(string(schema), `"required"`) {
			t.Fatalf("schema = %s, %v", schema, err)
		}

		pair := `"messageIds":["` + ids[0] + `","` + ids[1] + `"]`
		one := `"messageId":"` + ids[0] + `"`
		before := len(f.server.Commands())
		for _, arguments := range []string{
			`{}`, `{"messageIds":null}`, `{"messageIds":[]}`, `{"messageIds":["` + ids[0] + `"]}`, `{"messageIds":"` + ids[0] + `"}`,
			`{"messageIds":["a","b","c","d","e","f"]}`, `{"messageIds":["` + ids[0] + `","` + ids[0] + `"]}`,
			`{"messageIds":["` + ids[0] + `",""]}`, `{"messageIds":["` + ids[0] + `"," \t"]}`, `{"messageIds":["` + ids[0] + `",null]}`, `{"messageIds":["` + ids[0] + `",1]}`,
			`{"messageIds":["` + ids[0] + `","` + strings.Repeat("a", maxMessageIDArgumentBytes+1) + `"]}`,
			`{"messageId":"` + ids[0] + `",` + pair + `}`, `{"messageId":"",` + pair + `}`, `{"messageId":null,` + pair + `}`,
			`{"messageId":"` + ids[0] + `","messageIds":[]}`, `{"messageId":"` + ids[0] + `","messageIds":null}`,
			`{` + pair + `,"draftFingerprints":true}`, `{` + pair + `,"draftFingerprints":false}`, `{` + pair + `,"draftFingerprints":null}`,
			`{` + pair + `,"limit":1}`, strings.Replace(`{`+pair+`}`, "messageIds", "MessageIds", 1),
			`{"messageId":""}`, `{"messageId":null}`, `{"draftFingerprints":true}`, `{"attachmentName":".pdf"}`,
			`{` + pair + `,"attachmentName":"` + strings.Repeat("n", 256) + `"}`, `{` + one + `,"attachmentName":null}`, `{` + one + `,"attachmentName":""}`,
			`{` + one + `,"AttachmentName":".pdf"}`, `{` + one + `,"attachmentName":".pdf","draftFingerprints":true}`, `{` + one + `,"attachmentName":".pdf","draftFingerprints":false}`,
		} {
			called := callTool(t, session, "list_attachments", json.RawMessage(arguments))
			if !called.IsError {
				t.Fatalf("%s was accepted", arguments)
			}
			requireToolError(t, called, errInvalidArgument)
		}
		if len(f.server.Commands()) != before {
			t.Fatal("a refused selection reached Bridge")
		}

		var single listAttachmentsResult
		callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0], "draftFingerprints": false}, &single)
		if single.ID != ids[0] || len(single.Attachments) != 1 || single.Attachments[0].Filename != "one.pdf" {
			t.Fatalf("messageId alone = %+v", single)
		}
		callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0], "attachmentName": strings.Repeat("n", 255)}, &single)
		if !single.Filtered || len(single.Attachments) != 0 {
			t.Fatalf("255-byte name = %+v", single)
		}
	})

	// A session that reopens as another login after the first message fails
	// the call before any command runs under that login.
	t.Run("Login", func(t *testing.T) {
		t.Parallel()

		var armed atomic.Bool
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if armed.CompareAndSwap(true, false) {
				if err := f.login("other@croton.test"); err != nil {
					panic(err)
				}
				if _, err := f.server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)

		before := len(f.server.Commands())
		armed.Store(true)
		requireToolError(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"], ids["INBOX/4"]}}), errStaleID)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work]" {
			t.Fatalf("examined %s, want the first message, then the dropped EXAMINE", got)
		}
	})

	// Another Bridge connection that logs in as another login during the last
	// message's read, with no later session to refuse, fails the call without
	// its rows.
	t.Run("OtherLogin", func(t *testing.T) {
		t.Parallel()

		var fetches atomic.Int32
		var f *threadSentFixture
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() {
			if fetches.Add(-1) == 0 {
				if err := f.login("other@croton.test"); err != nil {
					panic(err)
				}
				if _, err := f.adapter.ListFolders(context.Background()); err != nil {
					panic(err)
				}
			}
		}
		f = newThreadSentFixture(t, options, bridge.BoundsPatch{ReadSessions: bridge.Int(2)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)

		before := len(f.server.Commands())
		fetches.Store(2)
		requireToolError(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"]}}), errStaleID)
		if got := fmt.Sprint(examined(f.server, before)); got != "[INBOX Folders/Work]" {
			t.Fatalf("examined %s, want both messages", got)
		}
	})

	// A grant revoked during the first message's read fails the call before
	// the second is examined, and one revoked during the last read, with no
	// later lease to recheck it, fails the call without its rows.
	t.Run("Grant", func(t *testing.T) {
		t.Parallel()

		var revoked atomic.Bool
		var fetches atomic.Int32
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		options.BeforeUIDFetch = func() { revoked.Store(fetches.Add(-1) == 0) }
		server, err := testkit.Start(testkit.Options{Mode: testkit.ImplicitTLS, Stateful: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = server.Close() })
		_, endpoint := serveReads(t, server, true, bridge.BoundsPatch{}, nil, 0, func(token string) (owneroauth.BearerAccess, bool) {
			access, ok := authorizeGroupToken(token)
			return access, ok && !revoked.Load()
		})
		session := seenClient(t, endpoint, "reader.test", "2026-07-28")
		ids := selectedIDs(t, session)

		for revokedDuring, want := range map[int32]string{1: "[INBOX]", 2: "[INBOX Folders/Work]"} {
			revoked.Store(false)
			fetches.Store(revokedDuring)
			before := len(server.Commands())
			requireToolError(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": []string{ids["INBOX/1"], ids["Folders/Work/1"]}}), errAccessDenied)
			if got := fmt.Sprint(examined(server, before)); got != want {
				t.Fatalf("revoked during fetch %d, examined %s, want %s", revokedDuring, got, want)
			}
		}
	})

	// The caller's cancellation, during a read or the last grant check, and a
	// Bridge failure that a replay does not cure each fail the whole call,
	// keeping no listing read before it.
	t.Run("Failure", func(t *testing.T) {
		t.Parallel()

		var armed, drop atomic.Bool
		var server *testkit.Server
		options := &testkit.StatefulOptions{Mailboxes: selectedMailboxes()}
		release, held := holdSlow(options, &server, &armed)
		slow := options.BeforeUIDFetch
		options.BeforeUIDFetch = func() {
			if drop.CompareAndSwap(true, false) {
				for range 2 {
					if _, err := server.InjectFault(testkit.MutationFault{Command: "EXAMINE"}); err != nil {
						panic(err)
					}
				}
			}
			slow()
		}
		f := newThreadSentFixture(t, options, bridge.BoundsPatch{}, 0)
		server = f.server
		t.Cleanup(release)
		session := connectTestClient(t, Options{Mail: f.adapter})
		ids := selectedIDs(t, session)

		drop.Store(true)
		requireToolError(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": []string{ids["INBOX/1"], ids["INBOX/4"]}}), errUnavailable)

		armed.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			<-held
			cancel()
		}()
		arguments := json.RawMessage(fmt.Sprintf(`{"messageIds":[%q,%q,%q]}`, ids["INBOX/1"], ids["Folders/Slow/1"], ids["INBOX/4"]))
		if result, code := runListAttachments(ctx, Options{Mail: f.adapter}, arguments); code != errCanceled || result != nil {
			t.Fatalf("a canceled call returned %v, %q", result, code)
		}

		// Each read's lease checks the grant, then the call checks it once
		// more.
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		checks := 0
		ctx = bridge.WithReadAdmission(ctx, func() bool {
			if checks++; checks == 3 {
				cancel()
			}
			return true
		})
		arguments = json.RawMessage(fmt.Sprintf(`{"messageIds":[%q,%q]}`, ids["INBOX/1"], ids["INBOX/4"]))
		if result, code := runListAttachments(ctx, Options{Mail: f.adapter}, arguments); code != errCanceled || result != nil || checks != 3 {
			t.Fatalf("a call canceled in its last grant check returned %v, %q after %d checks", result, code, checks)
		}
	})
}
