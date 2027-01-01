package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/wevial/croton-mcp/bridge"
	"github.com/wevial/croton-mcp/internal/owneroauth"
	"github.com/wevial/croton-mcp/internal/testkit"
)

// inventoryFile is a message with a text part, then one base64 part of
// contentType with the disposition and file name, holding content.
func inventoryFile(subject, contentType, disposition, file, content string) string {
	return "From: Sender <sender@example.test>\r\nTo: Owner <owner@croton.test>\r\nSubject: " + subject + "\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n" +
		"Content-Type: multipart/mixed; boundary=inventory\r\n\r\n--inventory\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSynthetic body\r\n" +
		"--inventory\r\nContent-Type: " + contentType + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + disposition + "; filename=\"" + file + "\"\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte(content)) + "\r\n--inventory--\r\n"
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

		part := func(contentType, disposition string) string {
			return "--names\r\nContent-Type: " + contentType + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + disposition + "\r\n\r\nU3ludGhldGlj\r\n"
		}
		_, session, ids := findFixture(t, bridge.BoundsPatch{}, "From: Sender <sender@example.test>\r\nSubject: Names\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n"+
			"Content-Type: multipart/mixed; boundary=names\r\n\r\n"+part("image/png", `inline; filename="Chart.png"`)+part("application/pdf", "attachment")+
			part("application/pdf", `attachment; filename="b.pdf"`)+part("application/pdf", `attachment; filename="a.Pdf"`)+"--names--\r\n")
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

		part := func(contentType, disposition, file string) string {
			return "--files\r\nContent-Type: " + contentType + "\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: " + disposition + "; filename=\"" + file + "\"\r\n\r\nU3ludGhldGlj\r\n"
		}
		f, session, ids := findFixture(t, bridge.BoundsPatch{}, "From: Sender <sender@example.test>\r\nSubject: Files\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\n"+
			"Content-Type: multipart/mixed; boundary=files\r\n\r\n"+part("image/png", "inline", "logo.png")+part("image/png", "attachment", "chart.png")+part("application/pdf", "attachment", "report.pdf")+"--files--\r\n",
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
	// when that leaves an empty list with room to spare.
	t.Run("SelectableCut", func(t *testing.T) {
		t.Parallel()

		// Inline images first, so a cut list loses its selectable files first.
		// Each & takes six bytes in the result and one in the structure.
		files := func(inline int) string {
			body := "From: Sender <sender@example.test>\r\nSubject: Many\r\nDate: Thu, 01 Jan 2026 00:00:00 +0000\r\nContent-Type: multipart/mixed; boundary=many\r\n\r\n"
			for index := range 100 {
				disposition := "attachment"
				if index < inline {
					disposition = "inline"
				}
				body += fmt.Sprintf("--many\r\nContent-Type: image/png\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: %s; filename=\"%03d-%s.png\"\r\n\r\nU3ludGhldGlj\r\n", disposition, index, strings.Repeat("&", 200))
			}
			return body + "--many--\r\n"
		}
		f := newThreadSentFixture(t, &testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{
			{Name: "INBOX", UIDValidity: 8601, Messages: []testkit.MessageSeed{{UID: 1, Body: files(60)}, {UID: 2, Body: selectedBody("Huge", "Synthetic")}, {UID: 3, Body: files(5)}}},
			{Name: "Folders", Attributes: []string{`\Noselect`}},
			{Name: "Folders/Old", UIDValidity: 8602, Messages: []testkit.MessageSeed{{UID: 1, Body: selectedBody("Old", "Synthetic", "old.pdf")}}},
		}}, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(100)}, 0)
		session := connectTestClient(t, Options{Mail: f.adapter})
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
		want := listInventory(t, session, ids...)
		if inventoryStatuses(want) != "ok error:stale_id ok error:bounds_exceeded" || len(want.Results[2].Listing.Attachments) <= 5 {
			t.Fatalf("equivalent rows = %s, want selectable files in the last", inventoryStatuses(want))
		}
		want.Results[0].Listing, want.Results[2].Listing = selectable(*want.Results[0].Listing, 60), selectable(*want.Results[2].Listing, 5)
		text := resultText(t, callTool(t, session, "list_attachments", map[string]any{"messageIds": ids, "selectableOnly": true}))
		if got := requireInventory(t, text, ids...); len(got.Results[0].Listing.Attachments) != 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("batch = %.600s, want %+v", text, want)
		}

		var whole, single listAttachmentsResult
		callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0]}, &whole)
		callJSON(t, session, "list_attachments", map[string]any{"messageId": ids[0], "selectableOnly": true}, &single)
		if len(single.Attachments) != 0 || !reflect.DeepEqual(&single, selectable(whole, 60)) {
			t.Fatalf("messageId alone kept %d files, truncation %+v", len(single.Attachments), single.Truncation)
		}
	})

	// An ordinary result of exactly the output limit is returned whole, and one
	// byte more is cut. selectableOnly filters either, keeping every selectable
	// file and truncation reason, as dropping the inline image in each message
	// makes room for filtered. With every file selectable, the filtered keys
	// alone can pass the limit, which cuts the first longest listing once more.
	t.Run("SelectableLimit", func(t *testing.T) {
		t.Parallel()

		const count = 80
		f, session, ids := findFixture(t, bridge.BoundsPatch{MaxMimeParts: bridge.Int(120), MaxAttachmentCount: bridge.Int(count)},
			selectedBody("One", "Synthetic"), selectedBody("Two", "Synthetic"), selectedBody("Three", "Synthetic"))
		retained := regexp.MustCompile(`"partId":"[^"]+"|"truncation":\{[^}]*\}`)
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
			// returns the call's text.
			list := func(disposition string, padding int, selectableOnly bool) string {
				files := count * test.messages
				for message := range test.messages {
					names := make([]string, count)
					for index := range names {
						extra := padding / files
						if message*count+index < padding%files {
							extra++
						}
						names[index] = test.base + strings.Repeat("f", extra)
						if len(names[index]) > 255 {
							t.Fatalf("%s needs a %d-byte file name", test.name, len(names[index]))
						}
					}
					body := strings.Replace(selectedBody("Full", "Synthetic", names...), "Content-Disposition: attachment", "Content-Disposition: "+disposition, 1)
					if err := f.server.SetMessageBody("INBOX", uint32(message+1), body); err != nil {
						t.Fatal(err)
					}
				}
				arguments := maps.Clone(test.arguments)
				if selectableOnly {
					arguments["selectableOnly"] = true
				}
				return resultText(t, callTool(t, session, "list_attachments", arguments))
			}

			base := len(list("inline", 0, false))
			for _, size := range []int{maxToolResultBytes, maxToolResultBytes + 1} {
				ordinary, selectable := list("inline", size-base, false), list("inline", size-base, true)
				if whole := size == maxToolResultBytes; whole != (len(ordinary) == size) || whole == strings.Contains(ordinary, `"output":true`) || !whole && len(ordinary) > maxToolResultBytes {
					t.Fatalf("%s of %d bytes returned %d: %.300s", test.name, size, len(ordinary), ordinary)
				}
				want, got := retained.FindAllString(ordinary, -1), retained.FindAllString(selectable, -1)
				if !slices.Equal(got, want) || len(selectable) > maxToolResultBytes || strings.Contains(selectable, `"inline"`) || strings.Count(selectable, `"filtered":true`) != test.messages {
					t.Fatalf("%s of %d bytes with selectableOnly kept %d part IDs and reasons in %d bytes, want %d", test.name, size, len(got), len(selectable), len(want))
				}
			}

			// decode returns a messageId listing as an inventory's only row.
			decode := func(text string) attachmentInventoryResult {
				var listing listAttachmentsResult
				var result attachmentInventoryResult
				target := any(&result)
				if test.messages == 1 {
					target = &listing
				}
				if err := json.Unmarshal([]byte(text), target); err != nil {
					t.Fatal(err)
				}
				if test.messages == 1 {
					result = attachmentInventoryResult{Results: []attachmentInventoryRow{{Listing: &listing}}, Truncated: listing.Truncated}
				}
				return result
			}
			base = len(list("attachment", 0, false))
			fits := maxToolResultBytes - test.messages*len(`"filtered":true,`)
			for _, size := range []int{fits, fits + 1, maxToolResultBytes} {
				ordinary, selectable := list("attachment", size-base, false), list("attachment", size-base, true)
				if len(ordinary) != size || strings.Contains(ordinary, `"output":true`) {
					t.Fatalf("%s of %d bytes returned %d: %.300s", test.name, size, len(ordinary), ordinary)
				}
				want, got := decode(ordinary), decode(selectable)
				for _, row := range want.Results {
					row.Listing.Filtered = true
				}
				if size > fits {
					cut := want.Results[0].Listing
					cut.Attachments, cut.Truncation.Output, cut.Truncated, want.Truncated = cut.Attachments[:count/2], true, true, true
				}
				if len(selectable) > maxToolResultBytes || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s of %d bytes, all selectable, returned %d: %.300s", test.name, size, len(selectable), selectable)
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
