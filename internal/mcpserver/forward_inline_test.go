//go:build linux || darwin

package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	inlineNotice     = "[Formatted from HTML. Styling, images, except one embedded picture, and link addresses were left out; hidden text may be shown.]"
	inlinePairNotice = "[Formatted from HTML. Styling, images, except one embedded picture, and link addresses were left out; hidden text may be shown. The separate plain-text version was not used.]"
	inlineLinkNotice = "[Formatted from HTML. Styling and images, except one embedded picture, were left out; hidden text may be shown. Full link addresses are shown: apps that can read Drafts can see them, and an address can open a private page. Other links keep only their caption.]"

	logoHTML      = `<p>Acme</p><img src="cid:logo@sender.test">`
	relatedHeader = "Content-Type: multipart/related; type=\"text/html\"; boundary=r\r\n"
	mixedHeader   = "Content-Type: multipart/mixed; boundary=mixed\r\n"
	pdfStructure  = `("application" "pdf" ("name" "a.pdf") NIL NIL "base64" 8 NIL ("attachment" ("filename" "a.pdf")) NIL NIL)`
	logoHeader    = "Content-Type: image/png\r\nContent-Transfer-Encoding: base64\r\nContent-ID: <logo@sender.test>\r\n"
)

// logoPicture is a small picture whose pixels all differ.
func logoPicture() *image.NRGBA {
	picture := image.NewNRGBA(image.Rect(0, 0, 12, 7))
	for index := range 12 * 7 {
		picture.SetNRGBA(index%12, index/12, color.NRGBA{R: uint8(index), G: uint8(3 * index), B: 90, A: uint8(255 - index%2*100)})
	}
	return picture
}

func encodedPNG(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	requireForwardSetup(t, png.Encode(&out, logoPicture()))
	return out.Bytes()
}

func encodedJPEG(t *testing.T) []byte {
	t.Helper()
	var out bytes.Buffer
	requireForwardSetup(t, jpeg.Encode(&out, logoPicture(), nil))
	return out.Bytes()
}

// resized declares another size in a picture's header and leaves its pixel
// data as it was, which no longer fits.
func resized(content []byte, width, height int) []byte {
	content = slices.Clone(content)
	if start := bytes.Index(content, []byte("\xff\xc0")); start >= 0 && content[0] == 0xff {
		binary.BigEndian.PutUint16(content[start+5:], uint16(height))
		binary.BigEndian.PutUint16(content[start+7:], uint16(width))
		return content
	}
	binary.BigEndian.PutUint32(content[16:], uint32(width))
	binary.BigEndian.PutUint32(content[20:], uint32(height))
	binary.BigEndian.PutUint32(content[29:], crc32.ChecksumIEEE(content[12:29]))
	return content
}

// pictureStructure is one base64 image with the BODYSTRUCTURE Content-ID and
// disposition given.
func pictureStructure(subtype, id, disposition string, size int) string {
	return fmt.Sprintf(`("image" %q NIL %s NIL "base64" %d NIL %s NIL NIL)`, subtype, id, size, disposition)
}

func relatedStructure(children ...string) string {
	return "(" + strings.Join(children, " ") + ` "related" ("type" "text/html" "boundary" "r") NIL NIL NIL)`
}

func htmlStructure(body string) string {
	return textStructure("html", "8bit", utf8Params, len(body))
}

// serveLogo replaces f's source with one related body of body and a PNG or
// JPEG holding content, and returns the Bridge transcript of reading it.
func serveLogo(f *forwardFixture, body, subtype string, content []byte) []string {
	encoded := wrappedBase64(content)
	f.set(relatedStructure(htmlStructure(body), pictureStructure(subtype, `"<logo@sender.test>"`, "NIL", len(encoded))), "1", body, "2")
	f.locked(func() { f.bodies = map[string]string{"2": encoded} })
	f.setMIME(map[string]string{"HEADER": relatedHeader, "1.MIME": richHTMLHeader, "2.MIME": strings.Replace(logoHeader, "png", subtype, 1)})
	f.takeLog()
	return slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", mimeRead("1"), mimeRead("2"),
		sectionPeek("1", len(body)), sectionPeek("2", len(encoded))})
}

// savedPicture is the one picture part of a saved draft.
type savedPicture struct {
	header  textproto.MIMEHeader
	id      string
	content []byte
}

// savedInline requires the draft to be, alone or first in a mixed body, an
// alternative of plain text and a related body of HTML and one picture. It
// returns the decoded parts.
func savedInline(t *testing.T, literal string) (string, string, savedPicture) {
	t.Helper()
	for line := range strings.SplitSeq(literal, "\r\n") {
		if len(line) > 76 {
			t.Fatalf("MIME line of %d characters exceeds 76", len(line))
		}
	}
	msg, err := mail.ReadMessage(strings.NewReader(literal))
	requireForwardSetup(t, err)
	type part struct {
		header textproto.MIMEHeader
		body   string
	}
	split := func(from part, want string, params int) []part {
		t.Helper()
		kind, declared, err := mime.ParseMediaType(from.header.Get("Content-Type"))
		if err != nil || kind != want || len(declared) != params || (params == 2 && declared["type"] != "text/html") {
			t.Fatalf("Content-Type = %q, want %s", from.header.Get("Content-Type"), want)
		}
		var parts []part
		for reader := multipart.NewReader(strings.NewReader(from.body), declared["boundary"]); ; {
			next, err := reader.NextRawPart()
			if err == io.EOF {
				return parts
			}
			requireForwardSetup(t, err)
			body, err := io.ReadAll(next)
			requireForwardSetup(t, err)
			parts = append(parts, part{next.Header, string(body)})
		}
	}
	text := func(from part, kind string) string {
		t.Helper()
		if len(from.header) != 2 || from.header.Get("Content-Type") != kind+"; charset=UTF-8" || from.header.Get("Content-Transfer-Encoding") != "quoted-printable" {
			t.Fatalf("part header = %v, want %s", from.header, kind)
		}
		decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(from.body)))
		requireForwardSetup(t, err)
		return string(decoded)
	}

	body, err := io.ReadAll(msg.Body)
	requireForwardSetup(t, err)
	top := part{textproto.MIMEHeader(msg.Header), string(body)}
	if strings.HasPrefix(top.header.Get("Content-Type"), "multipart/mixed") {
		top = split(top, "multipart/mixed", 1)[0]
	}
	versions := split(top, "multipart/alternative", 1)
	if len(versions) != 2 {
		t.Fatalf("%d versions, want plain and related", len(versions))
	}
	related := split(versions[1], "multipart/related", 2)
	if len(related) != 2 {
		t.Fatalf("%d related parts, want the HTML and one picture", len(related))
	}
	picture := savedPicture{header: related[1].header, id: related[1].header.Get("Content-Id")}
	if !regexp.MustCompile(`^<[A-Z2-7]{26}@croton\.invalid>$`).MatchString(picture.id) {
		t.Errorf("Content-ID = %q, want a new one", picture.id)
	}
	picture.content, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(related[1].body, "\r\n", ""))
	requireForwardSetup(t, err)
	return text(versions[0], "text/plain"), text(related[0], "text/html"), picture
}

// requirePicture requires the generated header fields alone, and the HTML to
// end in want, where %s stands for the one img, which names the picture.
func requirePicture(t *testing.T, picture savedPicture, kind, name, formatted, want string) {
	t.Helper()
	fields := textproto.MIMEHeader{"Content-Type": {kind}, "Content-Disposition": {`inline; filename="` + name + `"`},
		"Content-Id": {picture.id}, "Content-Transfer-Encoding": {"base64"}}
	if fmt.Sprint(picture.header) != fmt.Sprint(fields) {
		t.Errorf("picture header = %v, want %v", picture.header, fields)
	}
	img := `<img src="cid:` + strings.Trim(picture.id, "<>") + `" alt="Image">`
	if want = strings.Replace(want, "%s", img, 1); formatted != want {
		t.Errorf("HTML part = %q, want %q", formatted, want)
	}
}

// TestRichInline saves drafts that keep the one picture already inside the
// message. How the HTML may refer to it is tested in the bridge package.
func TestRichInline(t *testing.T) {
	keep := map[string]any{"keepInline": true}
	crlf := func(text string) string { return strings.ReplaceAll(text, "\n", "\r\n") }
	quoteHTML := func(notice string) string {
		return normalHTML(crlf(notice + "\n" + forwardQuote("")))
	}

	// A newsletter keeps its table and its logo, pixel for pixel, and nothing
	// of its remote image.
	t.Run("Logo", func(t *testing.T) {
		var lookups atomic.Int32
		resolver := net.DefaultResolver
		net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
			lookups.Add(1)
			return nil, errors.New("no lookup expected")
		}}
		t.Cleanup(func() { net.DefaultResolver = resolver })

		const body = `<img src="https://image.test/open.png" alt="Remote"><table width="600"><tr><td><img class="logo" src="cid:logo@sender.test" alt="Acme" width="120"></td><td>News</td></tr></table>`
		encoded := wrappedBase64(encodedPNG(t))
		f := draftFixture(t)
		peer := newSMTPPeer(t, "", "")
		store := NewForwardPreviews(f.store.adapter)
		store.Submission = peer.config
		session := connectTestClient(t, Options{Mail: f.store.adapter, Forward: store, Writes: true})
		related := strings.Replace(relatedStructure(htmlStructure(body), pictureStructure("png", `"<logo@sender.test>"`, `("inline" ("filename" "acme.png"))`, len(encoded))),
			`"boundary"`, `"start" "<page@sender.test>" "boundary"`, 1)
		related = strings.Replace(related, utf8Params+" NIL", utf8Params+` "<page@sender.test>"`, 1)
		f.set(multiStructure("alternative", plainStructure("No plain"), related), "2.1", body, "2.2")
		f.locked(func() { f.bodies = map[string]string{"2.2": encoded} })
		f.setMIME(map[string]string{"HEADER": "Content-Type: multipart/alternative; boundary=pair\r\n", "1.MIME": plainMIME,
			"2.MIME":   strings.Replace(relatedHeader, "boundary", "start=\"<page@sender.test>\"; boundary", 1),
			"2.1.MIME": richHTMLHeader + "Content-ID: <page@sender.test>\r\n",
			"2.2.MIME": logoHeader + "Content-Disposition: inline; filename=acme.png\r\n"})
		f.takeLog()

		result := saveFormatted(t, f, session, map[string]any{"keepInline": true, "to": forwardTo})
		requireForwardOutcome(t, result, "accepted", 0, 0)
		if encoded, err := json.Marshal(result); err != nil || strings.Contains(string(encoded), "logo") || strings.Contains(string(encoded), "acme") {
			t.Errorf("result = %s, %v, want nothing of the picture", encoded, err)
		}
		literal, _ := f.requirePartsAppend(t, slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", mimeRead("1"), mimeRead("2"), mimeRead("2.1"), mimeRead("2.2"),
			sectionPeek("2.1", len(body)), sectionPeek("2.2", len(encoded))}))

		plain, formatted, picture := savedInline(t, literal)
		if want := crlf(inlinePairNotice + "\n" + forwardQuote("[Image]\tNews")); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		requirePicture(t, picture, "image/png", "image-1.png", formatted, quoteHTML(inlinePairNotice)+"<table><tbody><tr><td>%s</td><td>News</td></tr></tbody></table>")
		for _, trap := range []string{"logo@sender.test", "page@sender.test", "acme", "image.test"} {
			if strings.Contains(literal, trap) || strings.Contains(plain, trap) || strings.Contains(formatted, trap) {
				t.Errorf("the draft holds %q", trap)
			}
		}
		saved, err := png.Decode(bytes.NewReader(picture.content))
		requireForwardSetup(t, err)
		want := logoPicture()
		if saved.Bounds() != want.Rect {
			t.Fatalf("saved picture is %v, want %v", saved.Bounds(), want.Rect)
		}
		for index := range 12 * 7 {
			if x, y := index%12, index/12; color.NRGBAModel.Convert(saved.At(x, y)) != want.At(x, y) {
				t.Fatalf("pixel %d,%d = %v, want %v", x, y, saved.At(x, y), want.At(x, y))
			}
		}
		requireNoSMTP(t, peer, "saving a draft with a picture")
		if lookups.Load() != 0 {
			t.Error("saving a draft with a picture looked up a host")
		}
	})

	// The logo is no file, with or without a name, so the PDF is the only one
	// to select. The draft is the same mixed body as without a picture.
	t.Run("Files", func(t *testing.T) {
		f, session := richFixture(t)
		pdf := []byte("%PDF-1.7 synthetic receipt\n%%EOF\n")
		const secret = "synthetic camera"
		content := encodedJPEG(t)
		content = slices.Concat(content[:2], []byte("\xff\xe1\x00\x18Exif\x00\x00"+secret), content[2:])
		encoded, file := wrappedBase64(content), wrappedBase64(pdf)
		structure := multiStructure("mixed",
			relatedStructure(htmlStructure(logoHTML), pictureStructure("jpeg", `"<logo@sender.test>"`, `("inline" ("filename" "acme.jpg"))`, len(encoded))),
			fmt.Sprintf(`("application" "pdf" NIL NIL NIL "base64" %d NIL ("attachment" ("filename" "receipt.pdf")) NIL NIL)`, len(file)))
		// An inline picture has no part ID, so list it as an attachment first.
		f.set(strings.Replace(structure, `("inline"`, `("attachment"`, 1), "1.1", logoHTML, "1.2", "2")
		f.locked(func() { f.bodies = map[string]string{"1.2": encoded, "2": file} })
		f.setMIME(map[string]string{"HEADER": mixedHeader, "1.MIME": relatedHeader, "1.1.MIME": richHTMLHeader,
			"1.2.MIME": strings.Replace(logoHeader, "png", "jpeg; name=acme.jpg", 1) + "Content-Disposition: inline; filename=acme.jpg\r\n", "2.MIME": fileFields("application/pdf", "filename=receipt.pdf")})
		ids := f.partIDs(t)
		if len(ids) != 2 {
			t.Fatalf("%d listed parts, want the picture and the PDF", len(ids))
		}
		f.locked(func() { f.structure = structure })
		f.takeLog()

		requireForwardOutcome(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "partIds": ids[1:]}), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, slices.Concat(structureRead, []string{"UID FETCH 1 (UID BODY.PEEK[HEADER])", mimeRead("1"), mimeRead("1.1"), mimeRead("1.2"),
			sectionPeek("1.1", len(logoHTML)), sectionPeek("1.2", len(encoded)), sectionPeek("2", len(file))}))
		plain, formatted, picture := savedInline(t, literal)
		if want := crlf(inlineNotice + "\n" + forwardQuote("Acme\n[Image]")); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		requirePicture(t, picture, "image/jpeg", "image-1.jpg", formatted, quoteHTML(inlineNotice)+"<p>Acme</p>%s")
		saved, err := jpeg.Decode(bytes.NewReader(picture.content))
		if err != nil || saved.Bounds() != logoPicture().Rect {
			t.Errorf("saved picture = %v, want the original's width and height", err)
		}
		if bytes.Contains(picture.content, []byte("Exif")) || bytes.Contains(picture.content, []byte(secret)) || strings.Contains(literal, "acme") {
			t.Error("the saved picture keeps its metadata or file name")
		}
		if files := savedFiles(t, literal); len(files) != 1 || files[0].name != "attachment-1.bin" || !bytes.Equal(files[0].content, pdf) {
			t.Errorf("saved files = %+v, want the source's PDF alone", files)
		}

		// The picture cannot be selected, and the PDF still needs consent.
		requireToolError(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "partIds": ids}), errUnsupported)
		f.requireNoAppend(t, structureRead)
		requireToolError(t, saveFormatted(t, f, session, keep), errUnsupported)
		f.requireNoAppend(t, structureRead)
		requireForwardOutcome(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "omitUnselected": true}), "accepted", 1, 0)
	})

	// The plain and HTML pair can open a mixed body too, and a mixed body can
	// hold nothing else. A related body need not declare its type.
	t.Run("Layouts", func(t *testing.T) {
		f, session := richFixture(t)
		encoded := wrappedBase64(encodedPNG(t))
		related := strings.Replace(relatedStructure(htmlStructure(logoHTML), pictureStructure("png", `"<logo@sender.test>"`, "NIL", len(encoded))), `"type" "text/html" `, "", 1)
		relatedMIME := strings.Replace(relatedHeader, " type=\"text/html\";", "", 1)
		for _, tc := range []struct {
			name, structure, htmlPart, picturePart, notice string
			files                                          int
			fields                                         map[string]string
		}{
			{"related alone in mixed", multiStructure("mixed", related), "1.1", "1.2", inlineNotice, 0, map[string]string{"HEADER": mixedHeader, "1.MIME": relatedMIME}},
			{"pair before a file", multiStructure("mixed", multiStructure("alternative", plainStructure("Hello"), related), pdfStructure), "1.2.1", "1.2.2", inlinePairNotice, 1,
				map[string]string{"HEADER": mixedHeader, "1.MIME": "Content-Type: multipart/alternative; boundary=pair\r\n", "1.1.MIME": plainMIME, "1.2.MIME": relatedMIME}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.set(tc.structure, tc.htmlPart, logoHTML, tc.picturePart)
				f.locked(func() { f.bodies = map[string]string{tc.picturePart: encoded} })
				tc.fields[tc.htmlPart+".MIME"], tc.fields[tc.picturePart+".MIME"] = richHTMLHeader, logoHeader
				f.setMIME(tc.fields)
				f.takeLog()
				requireForwardOutcome(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "omitUnselected": true}), "accepted", tc.files, 0)
				_, appended := f.takeLog()
				if len(appended) != 1 {
					t.Fatalf("%d complete APPENDs, want one", len(appended))
				}
				_, formatted, picture := savedInline(t, appended[0])
				requirePicture(t, picture, "image/png", "image-1.png", formatted, quoteHTML(tc.notice)+"<p>Acme</p>%s")
			})
		}
	})

	// A picture need not be base64. The decoded size has the same limit.
	t.Run("Encodings", func(t *testing.T) {
		f, session := richFixture(t)
		quoted := func(content []byte) string {
			var out strings.Builder
			writer := quotedprintable.NewWriter(&out)
			writer.Binary = true
			_, err := writer.Write(content)
			requireForwardSetup(t, err)
			requireForwardSetup(t, writer.Close())
			return out.String()
		}
		content := encodedPNG(t)
		over := append(slices.Clip(content), make([]byte, 2097153-len(content))...)
		for _, tc := range []struct{ name, encoding, body, want string }{
			{"quoted-printable", "quoted-printable", quoted(content), ""},
			{"binary", "binary", string(content), ""},
			{"quoted-printable over", "quoted-printable", quoted(over), errBoundsExceeded},
			{"binary over", "binary", string(over), errBoundsExceeded},
			{"broken quoted-printable", "quoted-printable", quoted(content) + "=0", errUnsupported},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reads := serveLogo(f, logoHTML, "png", nil)
				f.locked(func() {
					f.structure = strings.Replace(f.structure, `"base64" 0`, fmt.Sprintf("%q %d", tc.encoding, len(tc.body)), 1)
					f.bodies["2"] = tc.body
					f.mimeFields["2.MIME"] = strings.Replace(logoHeader, "base64", tc.encoding, 1)
				})
				reads[len(reads)-1] = sectionPeek("2", len(tc.body))
				result := saveFormatted(t, f, session, keep)
				if tc.want != "" {
					requireToolError(t, result, tc.want)
					f.requireNoAppend(t, reads)
					return
				}
				requireForwardOutcome(t, result, "accepted", 0, 0)
				literal, _ := f.requirePartsAppend(t, reads)
				_, formatted, picture := savedInline(t, literal)
				requirePicture(t, picture, "image/png", "image-1.png", formatted, quoteHTML(inlineNotice)+"<p>Acme</p>%s")
			})
		}
	})

	// Every refusal leaves no draft at all, and comes as early as its reads.
	t.Run("Refuse", func(t *testing.T) {
		f, session := richFixture(t)
		content, photo := encodedPNG(t), encodedJPEG(t)
		encoded := wrappedBase64(content)
		page, logo := htmlStructure(logoHTML), pictureStructure("png", `"<logo@sender.test>"`, "NIL", len(encoded))
		identified := strings.Replace(page, utf8Params+" NIL", utf8Params+` "<logo@sender.test>"`, 1)
		pair := multiStructure("alternative", plainStructure("Hello"), relatedStructure(page, logo))
		for _, tc := range []struct{ name, structure string }{
			{"no Content-ID", relatedStructure(page, strings.Replace(logo, `"<logo@sender.test>"`, "NIL", 1))},
			{"empty Content-ID", relatedStructure(page, strings.Replace(logo, "<logo@sender.test>", "<>", 1))},
			{"shared Content-ID", relatedStructure(identified, logo)},
			{"shared Content-ID after a comment", relatedStructure(strings.Replace(identified, "<logo", "(a \\\\) <b>) <logo", 1), logo)},
			{"shared Content-ID in quotes", relatedStructure(strings.Replace(identified, "<logo", `<\"logo\"`, 1), logo)},
			{"second picture", relatedStructure(page, logo, logo)},
			{"picture first", relatedStructure(logo, page)},
			{"picture alone", relatedStructure(logo)},
			{"HTML alone in related", relatedStructure(page)},
			{"attached picture", relatedStructure(page, strings.Replace(logo, "NIL NIL NIL)", `("attachment" NIL) NIL NIL)`, 1))},
			{"GIF", relatedStructure(page, strings.Replace(logo, `"png"`, `"gif"`, 1))},
			{"transfer encoding", relatedStructure(page, strings.Replace(logo, `"base64"`, `"8bit"`, 1))},
			{"start at the picture", strings.Replace(relatedStructure(page, logo), `"boundary"`, `"start" "<logo@sender.test>" "boundary"`, 1)},
			{"no picture", page},
			{"no picture in the pair", multiStructure("alternative", plainStructure("Hello"), page)},
			{"picture beside the HTML", multiStructure("mixed", page, logo)},
			{"related after a file", multiStructure("mixed", pdfStructure, relatedStructure(page, logo))},
			{"related alone in the alternative", multiStructure("alternative", relatedStructure(page, logo))},
			{"text after the pair", multiStructure("mixed", pair, plainStructure("Hello"))},
			{"pair in related", relatedStructure(multiStructure("alternative", plainStructure("Hello"), page), logo)},
			{"plain message", plainStructure("Hello")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				serveLogo(f, logoHTML, "png", content)
				f.locked(func() { f.structure = tc.structure })
				requireToolError(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "omitUnselected": true}), errUnsupported)
				f.requireNoAppend(t, structureRead)
			})
		}

		// Each part's own MIME header must agree with its BODYSTRUCTURE. No
		// body is read then.
		for _, tc := range []struct{ name, section, old, new string }{
			{"related type", "HEADER", "text/html", "text/plain"},
			{"related start", "HEADER", "boundary", `start="<logo@sender.test>"; boundary`},
			{"HTML Content-ID", "1.MIME", "Content-Type", "Content-ID: <logo@sender.test>\r\nContent-Type"},
			{"picture type", "2.MIME", "image/png", "image/jpeg"},
			{"picture Content-ID", "2.MIME", "logo@", "other@"},
			{"no picture Content-ID", "2.MIME", "Content-ID: <logo@sender.test>\r\n", ""},
			{"two picture Content-IDs", "2.MIME", "Content-ID", "Content-ID: <logo@sender.test>\r\nContent-ID"},
			{"picture disposition", "2.MIME", "Content-ID", "Content-Disposition: attachment; filename=a.png\r\nContent-ID"},
			{"HTML disposition", "1.MIME", "Content-Type", "Content-Disposition: inline\r\nContent-Type"},
			{"picture inline disposition", "2.MIME", "Content-ID", "Content-Disposition: inline\r\nContent-ID"},
			{"picture transfer encoding", "2.MIME", "base64", "quoted-printable"},
		} {
			t.Run(tc.name+" header", func(t *testing.T) {
				reads := serveLogo(f, logoHTML, "png", content)
				f.locked(func() { f.mimeFields[tc.section] = strings.Replace(f.mimeFields[tc.section], tc.old, tc.new, 1) })
				requireToolError(t, saveFormatted(t, f, session, keep), errUnsupported)
				f.requireNoAppend(t, reads[:slices.Index(reads, "UID FETCH 1 (UID BODY.PEEK["+tc.section+"])")+1])
			})
		}

		// The same holds for a disposition that only BODYSTRUCTURE has.
		for _, tc := range []struct{ name, structure string }{
			{"1", relatedStructure(strings.Replace(page, "NIL NIL NIL NIL)", `NIL ("inline" NIL) NIL NIL)`, 1), logo)},
			{"2", relatedStructure(page, strings.Replace(logo, "NIL NIL NIL)", `("inline" NIL) NIL NIL)`, 1))},
		} {
			t.Run("disposition missing in header "+tc.name, func(t *testing.T) {
				reads := serveLogo(f, logoHTML, "png", content)
				f.locked(func() { f.structure = tc.structure })
				requireToolError(t, saveFormatted(t, f, session, keep), errUnsupported)
				f.requireNoAppend(t, reads[:slices.Index(reads, mimeRead(tc.name))+1])
			})
		}

		for _, tc := range []struct {
			name, body, subtype string
			content             []byte
			unread              int
		}{
			{"no matching reference", `<p>Acme</p><img src="cid:other@sender.test">`, "png", content, 1},
			{"two references", logoHTML + `<img src="cid:logo@sender.test">`, "png", content, 1},
			{"JPEG bytes as PNG", logoHTML, "png", photo, 0},
			{"PNG bytes as JPEG", logoHTML, "jpeg", content, 0},
			{"no picture bytes", logoHTML, "png", []byte("synthetic"), 0},
			{"truncated PNG", logoHTML, "png", content[:len(content)-20], 0},
			{"truncated JPEG", logoHTML, "jpeg", photo[:len(photo)-20], 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reads := serveLogo(f, tc.body, tc.subtype, tc.content)
				requireToolError(t, saveFormatted(t, f, session, keep), errUnsupported)
				f.requireNoAppend(t, reads[:len(reads)-tc.unread])
			})
		}
	})

	// Each picture has broken pixel data, which is reported only when both
	// sizes are within their limits. So an oversized one was never decoded.
	t.Run("Bounds", func(t *testing.T) {
		f, session := richFixture(t)
		broken, scan := resized(encodedPNG(t), 12, 8), encodedJPEG(t)
		scan = scan[:len(scan)-20]
		for _, tc := range []struct {
			name, subtype string
			content       []byte
			want          string
		}{
			{"largest file", "png", append(slices.Clip(broken), make([]byte, 2097152-len(broken))...), errUnsupported},
			{"file over", "png", append(slices.Clip(broken), make([]byte, 2097153-len(broken))...), errBoundsExceeded},
			{"most PNG pixels", "png", resized(broken, 4000, 1000), errUnsupported},
			{"PNG pixels over", "png", resized(broken, 4000, 1001), errBoundsExceeded},
			{"most JPEG pixels", "jpeg", resized(scan, 2000, 2000), errUnsupported},
			{"JPEG pixels over", "jpeg", resized(scan, 2000, 2001), errBoundsExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reads := serveLogo(f, logoHTML, tc.subtype, tc.content)
				requireToolError(t, saveFormatted(t, f, session, keep), tc.want)
				f.requireNoAppend(t, reads)
			})
		}
	})

	// keepInline needs preserveHtml beside it in the same call, and without
	// it a related message is refused as before.
	t.Run("Input", func(t *testing.T) {
		f, session := richFixture(t)
		reads := serveLogo(f, logoHTML, "png", encodedPNG(t))
		for _, args := range []map[string]any{
			{"keepInline": true},
			{"keepInline": true, "preserveHtml": false},
			{"keepInline": true, "convertHtml": true},
			{"keepInline": nil, "preserveHtml": true},
			{"keepInline": "true", "preserveHtml": true},
			{"keepInline": 1, "preserveHtml": true},
			{"KeepInline": true, "preserveHtml": true},
			{"keepinline": true, "preserveHtml": true},
		} {
			args["messageId"] = f.id
			requireToolError(t, callTool(t, session, createForwardDraftTool, args), errInvalidArgument)
		}
		f.requireNoBridge(t, "an invalid keepInline")

		for _, extra := range []map[string]any{nil, {"keepInline": false}, {"keepLinks": true}} {
			requireToolError(t, saveFormatted(t, f, session, extra), errUnsupported)
			f.requireNoAppend(t, structureRead)
		}
		requireForwardOutcome(t, saveFormatted(t, f, session, keep), "accepted", 0, 0)
		f.requirePartsAppend(t, reads)
	})

	t.Run("Links", func(t *testing.T) {
		f, session := richFixture(t)
		const body = `<p><a href="https://link.test/shop">Shop</a></p><img src="cid:logo@sender.test">`
		reads := serveLogo(f, body, "png", encodedPNG(t))
		requireForwardOutcome(t, saveFormatted(t, f, session, map[string]any{"keepInline": true, "keepLinks": true}), "accepted", 0, 0)
		literal, _ := f.requirePartsAppend(t, reads)
		plain, formatted, picture := savedInline(t, literal)
		if want := crlf(inlineLinkNotice + "\n" + forwardQuote("Shop [https://link.test/shop]\n[Image]")); plain != want {
			t.Errorf("plain part = %q, want %q", plain, want)
		}
		requirePicture(t, picture, "image/png", "image-1.png", formatted,
			quoteHTML(inlineLinkNotice)+`<p><a href="https://link.test/shop">Shop</a> [https://link.test/shop]</p>%s`)
	})
}
