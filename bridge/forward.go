package bridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"mime"
	"net/mail"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
	textunicode "golang.org/x/text/encoding/unicode"
)

// MaxForwardMIMEBytes bounds both the source literals and the serialized message.
const MaxForwardMIMEBytes = 256 << 10

// ForwardSource contains the complete inline source, the decoded attachment
// sections selected from it and the lifetime of the authenticated connection
// on which its identity and contents were verified.
type ForwardSource struct {
	Login, From, Date, Subject, Text string
	Attachments                      [][]byte
	// Converted reports that Text was rendered from an HTML body.
	Converted bool
	// HTML is the formatted body that Text was rendered from. Only
	// preserveHTML sets it.
	HTML string
	// PlainUnused reports that preserveHTML took the HTML of a message that
	// also has a plain version, which was not read.
	PlainUnused bool
	// Picture is the one picture that HTML shows. Only keepInline sets it.
	Picture          *ForwardPicture
	Omissions        ForwardOmissions
	ConnectionClosed <-chan struct{}
}

// ForwardPicture is a picture of the message, encoded again under a new
// Content-ID, which is given without its angle brackets.
type ForwardPicture struct {
	ContentID, MediaType string
	Content              []byte
}

// ForwardOmissions counts excluded entities without reading their content.
type ForwardOmissions struct {
	HTMLAlternatives int `json:"htmlAlternatives"`
	Files            int `json:"files"`
	AttachedMessages int `json:"attachedMessages"`
}

// ReadForwardSource selects and decodes exactly one complete plain section
// and then, in order, the attachment sections partIDs select from the same
// message, which no longer count as omitted files. Each part ID must name a
// distinct section of exactly that message, checked before any Bridge
// command. Their reads share one MaxDraftMIMEBytes section budget, a
// replay's included, with no limit of their own. Unselected
// sections are never fetched. The selection must come from the account still
// authenticated. A transport retry starts again at EXAMINE on the new
// authenticated session, so every section is read on one session. With
// selected parts, ConnectionClosed is the lifetime of the session the first
// attempt read on, so after a replay it is already closed and SubmitForward
// refuses the message.
//
// approved is nil or holds, at each selected part's index, the name and bare
// media type the caller approved for it, or no name for a part it did not.
// Each approved part is checked under the rules of ReadSelectedFiles: from
// the fresh BODYSTRUCTURE before any header is read, then by its own
// complete MIME header, charged to the section budget, before any selected
// section is read.
//
// With convertHTML, a message whose only body is HTML, alone or first in a
// top-level multipart/mixed before nothing but files, is read under the same
// checks and rendered as text. A plain section is still taken as it is.
// Without it, a message refused only for want of that conversion returns
// CodeHTMLOnly, from its BODYSTRUCTURE alone.
//
// With preserveHTML, only such an HTML body is taken, under the same checks,
// or the HTML of one multipart/alternative of exactly a plain and then an HTML
// part in the same place. The MIME headers of both parts are checked, but the
// plain section is never fetched. formattedHTML rebuilds the HTML, and Text is
// rendered from the rebuilt HTML. Only then does keepLinks matter: it keeps the
// links that formattedHTML allows, each with its full address in both.
//
// With keepInline, which needs preserveHTML, the HTML must instead come from a
// multipart/related of it and one PNG or JPEG, in the place of either HTML body
// above, where the multipart/mixed needs no file, and show that picture exactly
// once. Picture then holds the picture, read within the shared section budget,
// and no part ID may name it.
func (adapter *Adapter) ReadForwardSource(ctx context.Context, identifier string, textOnly, convertHTML, preserveHTML, keepLinks, keepInline bool, partIDs []string, approved []AttachmentMetadata) (ForwardSource, error) {
	id, err := adapter.decodeMessageID(identifier)
	if err != nil {
		return ForwardSource{}, err
	}
	sections, err := adapter.selectedSections(id, partIDs)
	if err != nil {
		return ForwardSource{}, err
	}
	if approved != nil && len(approved) != len(sections) {
		return ForwardSource{}, errorCode(CodeInvalidRequest)
	}

	bounds := adapter.config.Bounds
	budget := &sectionBudget{remaining: MaxDraftMIMEBytes}
	var source ForwardSource
	var first <-chan struct{}
	err = adapter.execute(ctx, "read_forward_source", func(ctx context.Context, worker *bridgeWorker) error {
		session := worker.session
		if first == nil {
			first = worker.connectionClosed
		}
		if err := id.checkUID(ctx, worker); err != nil {
			return err
		}

		structure, err := session.fetchUIDStructure(ctx, id.UID)
		if err != nil {
			return err
		}

		plan, leaves, err := selectForward(structure, bounds, textOnly, convertHTML, preserveHTML, keepInline, sections, approved)
		if !convertHTML && !preserveHTML && CodeOf(err) == CodeUnsupported {
			if _, _, convertErr := selectForward(structure, bounds, textOnly, true, false, false, sections, approved); convertErr == nil {
				return errorCode(CodeHTMLOnly)
			}
		}
		if err != nil {
			return err
		}

		section := plan.section
		// Reserve one octet in both read budgets to detect an underdeclared section.
		if uint64(section.size) >= uint64(min(bounds.MaxBodyBytes, MaxForwardMIMEBytes)) {
			return errPreflightBounds
		}

		probe := int(section.size) + 1
		headers, err := plan.readHeaders(ctx, session, id.UID, bounds.MaxHeaderBytes, MaxForwardMIMEBytes-probe)
		if err != nil {
			return err
		}

		raw, err := session.UIDFetchBody(ctx, id.UID, section.part, probe)
		if err != nil {
			return err
		}
		if len(raw) != int(section.size) {
			return errorCode(CodeIMAPProtocol)
		}
		body, err := decodeForwardText(raw, section)
		if err != nil {
			return err
		}
		// The preview shows the text, so it keeps only line ends and tabs. With
		// keepLinks, formattedHTML makes this check.
		if !(preserveHTML && keepLinks) && strings.ContainsFunc(body, forwardControl) {
			return errorCode(CodeUnsupported)
		}
		converted := section.source == TextSourceHTML
		var formatted string
		var draftID string
		if plan.picture != nil {
			draftID = rand.Text() + "@croton.invalid"
		}
		if converted {
			if preserveHTML {
				formatted, err = formattedHTML(ctx, body, keepLinks, plan.pictureID, draftID)
				body = formatted
			}
			if err == nil {
				body, err = forwardHTML(ctx, body, keepInline)
			}
			// The section is already read, so the session stays usable.
			if CodeOf(err) == CodeBoundsExceeded {
				return errPreflightBounds
			}
			if err != nil {
				return err
			}
			// A character reference can still name a control.
			if strings.ContainsFunc(body, forwardControl) {
				return errorCode(CodeUnsupported)
			}
		}

		// selectForward leaves both limits to here with preserveHTML.
		if plan.remaining < 0 || slices.ContainsFunc(leaves, func(leaf *attachmentLeaf) bool { return int64(leaf.size) > MaxDraftMIMEBytes }) {
			return errPreflightBounds
		}
		if err := approvedHeaders(ctx, session, id.UID, leaves, approved, bounds.MaxHeaderBytes, budget); err != nil {
			return err
		}
		var picture *ForwardPicture
		if plan.picture != nil {
			content, err := readPicture(ctx, session, id.UID, plan.picture, budget)
			if err != nil {
				return err
			}
			content, err = encodePicture(ctx, content, plan.picture.mediaType)
			if err != nil {
				return err
			}
			picture = &ForwardPicture{ContentID: draftID, MediaType: plan.picture.mediaType, Content: content}
		}
		var attachments [][]byte
		for _, leaf := range leaves {
			content, err := leaf.read(ctx, session, id.UID, budget, MaxDraftMIMEBytes)
			if err != nil {
				return err
			}
			attachments = append(attachments, content)
		}

		closed := worker.connectionClosed
		if len(sections) > 0 {
			closed = first
		}
		source = ForwardSource{Login: worker.login, ConnectionClosed: closed,
			From: headers.From, Date: headers.Date, Subject: headers.Subject, Text: body, Converted: converted, HTML: formatted, PlainUnused: plan.plain != nil, Picture: picture,
			Attachments: attachments, Omissions: plan.omissions}
		return nil
	})

	return source, err
}

// selectForward selects from structure the text section to forward and the
// attachment leaves at sections, and refuses an omission without textOnly.
// With preserveHTML, what is wrong with the layout or the HTML is reported
// before a limit: every part is visited, no leaf is sized, and a structure
// over the part limit leaves plan.remaining negative and no leaf selected.
// With keepInline, a layout without the one picture is refused.
func selectForward(structure bodyStructure, bounds Bounds, textOnly, convertHTML, preserveHTML, keepInline bool, sections []string, approved []AttachmentMetadata) (*forwardSelection, []*attachmentLeaf, error) {
	plan := &forwardSelection{remaining: bounds.MaxMimeParts, convertHTML: convertHTML || preserveHTML, preserveHTML: preserveHTML, keepInline: keepInline}
	limit := MaxDraftMIMEBytes
	if preserveHTML {
		plan.remaining, limit = math.MaxInt, math.MaxInt
	}
	err := plan.visit(structure, nil, "")
	if preserveHTML {
		if err != nil || plan.section == nil || plan.section.source != TextSourceHTML || keepInline != (plan.picture != nil) {
			return nil, nil, errorCode(CodeUnsupported)
		}
		if plan.remaining -= math.MaxInt - bounds.MaxMimeParts; plan.remaining < 0 {
			return plan, nil, nil
		}
	}
	if err != nil {
		return nil, nil, err
	}
	leaves, err := plan.selectFiles(structure, bounds, limit, sections, approved)
	if err != nil {
		return nil, nil, err
	}
	if plan.section == nil || (!textOnly && (plan.omissions.Files > 0 || plan.omissions.AttachedMessages > 0)) {
		return nil, nil, errorCode(CodeUnsupported)
	}
	return plan, leaves, nil
}

// selectedSections returns, in order, the sections partIDs select. Each part
// ID must name a distinct section of exactly the message id names, checked
// before any Bridge command.
func (adapter *Adapter) selectedSections(id messageIDPayload, partIDs []string) ([]string, error) {
	sections := make([]string, 0, len(partIDs))
	for _, partID := range partIDs {
		part, ok := adapter.openPayload([]byte(attachmentPartDomain), partID)
		switch {
		case !ok || part.Part == "" || part.Account != id.Account:
			return nil, errorCode(CodeStaleMessageID)
		case canonicalMailbox(part.Mailbox) != canonicalMailbox(id.Mailbox) || part.UIDValidity != id.UIDValidity ||
			part.UID != id.UID || slices.Contains(sections, part.Part):
			return nil, errorCode(CodeInvalidRequest)
		}
		sections = append(sections, part.Part)
	}
	return sections, nil
}

// selectFiles returns, in order, the savable leaves at sections, each one
// the plan counted as a file, and stops counting them as omitted. Before any
// body read, it refuses a section that is not such a leaf or cannot be read
// within limit, or that the projection does not list as approved.
func (plan *forwardSelection) selectFiles(structure bodyStructure, bounds Bounds, limit int, sections []string, approved []AttachmentMetadata) ([]*attachmentLeaf, error) {
	if len(sections) == 0 {
		return nil, nil
	}
	projector, err := projectAttachments(structure, bounds)
	if err != nil {
		return nil, errorCode(CodeUnsupported)
	}
	leaves := make([]*attachmentLeaf, 0, len(sections))
	for _, section := range sections {
		if !slices.Contains(plan.files, section) {
			return nil, errorCode(CodeUnsupported)
		}
		leaf, err := projector.leaf(section, limit, limit)
		if err != nil {
			return nil, err
		}
		leaves = append(leaves, leaf)
		plan.omissions.Files--
	}
	return leaves, projector.approves(leaves, approved)
}

type inlineEntity struct {
	part      []int
	mediaType string
	rootID    string // Related container's start parameter or its child's Content-ID.
	// embedded marks the related body that keepInline takes and both its parts.
	// Their headers must also declare disposition, "" for none.
	embedded    bool
	disposition string
	encoding    string // The picture's transfer encoding, in lower case.
}

type forwardSelection struct {
	inline    []inlineEntity
	remaining int
	section   *textSection
	omissions ForwardOmissions
	// convertHTML accepts an HTML body as the section when none is plain.
	convertHTML bool
	// preserveHTML also accepts the HTML of a plain and HTML pair. pairHTML
	// is the path of that HTML, and plain the section it replaced.
	preserveHTML bool
	pairHTML     []int
	plain        *textSection
	// keepInline takes that HTML from a related body that also holds picture,
	// whose Content-ID is pictureID without its angle brackets.
	keepInline bool
	picture    *attachmentLeaf
	pictureID  string
	// files are the dotted sections of the entities counted as files.
	files []string
}

func (plan *forwardSelection) omitFile(path []int) {
	plan.omissions.Files++
	plan.files = append(plan.files, (&attachmentLeaf{part: path}).section())
}

func (plan *forwardSelection) visit(structure bodyStructure, path []int, parent string) error {
	const mixed, alternative = "multipart/mixed", "multipart/alternative"

	if plan.remaining <= 0 || len(path) > defaultMaxMIMEDepth {
		return errorCode(CodeBoundsExceeded)
	}
	plan.remaining--

	entity, err := structureEntity(structure)
	if err != nil {
		return errorCode(CodeUnsupported)
	}
	// An invalid RFC 2231 continuation may disappear during media-type
	// parsing. Its presence on the wire still marks a file.
	var params map[string]string
	switch part := structure.(type) {
	case *singlePartStructure:
		params = part.Params
	case *multiPartStructure:
		if part.Extended != nil {
			params = part.Extended.Params
		}
	}
	attached := entity.disposition == "attachment" || forwardFileParam(params, "name")
	if disp := structure.Disposition(); disp != nil {
		attached = attached || forwardFileParam(disp.Params, "filename")
	}
	if parent == "multipart/related" && attached {
		return errorCode(CodeUnsupported)
	}
	nested := entity.mediaType == "message/rfc822" || entity.mediaType == "message/global"
	// Gluon, behind Bridge, renders an embedded message with a multipart
	// body as multipart/rfc822 with the embedded entity's own parameters,
	// which never declare a boundary. A sender-declared multipart/rfc822
	// container keeps its boundary and is an ordinary multipart, but a
	// malformed one without a boundary has the same BODYSTRUCTURE.
	rendered := false
	if part, ok := structure.(*multiPartStructure); ok && part.Extended != nil && !forwardFileParam(params, "boundary") {
		rendered = entity.mediaType == "multipart/rfc822" || entity.mediaType == "multipart/global"
	}
	if (nested || rendered) && (attached || (parent == mixed && plan.section != nil)) {
		// Inline, only its original MIME header shows that it declares one
		// embedded message: BODYSTRUCTURE takes the first of conflicting
		// declarations. readHeaders checks that header and nothing beneath it.
		if !attached {
			_, subtype, _ := strings.Cut(entity.mediaType, "/")
			plan.inline = append(plan.inline, inlineEntity{part: path, mediaType: "message/" + subtype})
		}
		plan.omissions.AttachedMessages++
		return nil
	}
	// Beside a converted body, only what list_attachments lists is a file. An
	// inline resource with an absent, empty or unreadable file name is not.
	if plan.section != nil && plan.section.source == TextSourceHTML && entity.disposition != "attachment" &&
		entity.dispositionParameters["filename"] == "" && entity.parameters["name"] == "" {
		return errorCode(CodeUnsupported)
	}
	if attached {
		plan.omitFile(path)
		return nil
	}
	if entity.disposition != "" && entity.disposition != "inline" {
		return errorCode(CodeUnsupported)
	}

	// Only inline entities need original declaration checks. File and nested
	// message contents stay opaque, even with text-only consent.
	if entity.mediaType == mixed || entity.mediaType == alternative || strings.HasPrefix(entity.mediaType, "text/") {
		inline := inlineEntity{part: path, mediaType: entity.mediaType, disposition: entity.disposition}
		if parent == "multipart/related" {
			inline.rootID, inline.embedded = structure.(*singlePartStructure).ID, plan.keepInline
		}
		plan.inline = append(plan.inline, inline)
	}

	// An HTML body is the whole message or opens its multipart/mixed.
	opening := len(path) == 0 || (parent == mixed && slices.Equal(path, []int{1}))

	switch entity.mediaType {
	case "multipart/related":
		taken := opening || (plan.section != nil && slices.Equal(path, plan.pairHTML))
		if (plan.keepInline && !taken) || (!plan.keepInline && parent != alternative) ||
			!forwardParameter(params, entity.parameters, "type") || !forwardParameter(params, entity.parameters, "start") {
			return errorCode(CodeUnsupported)
		}
		if plan.keepInline {
			return plan.visitEmbedded(entity, path)
		}

		return plan.visitRelatedHTML(entity, path)
	case mixed, alternative:
		if plan.section != nil {
			return errorCode(CodeUnsupported)
		}
		if plan.preserveHTML && opening && entity.mediaType == alternative && len(entity.children) == 2 &&
			entity.children[0].MediaType() == "text/plain" &&
			(entity.children[1].MediaType() == "text/html" || (plan.keepInline && entity.children[1].MediaType() == "multipart/related")) {
			plan.pairHTML = append(slices.Clone(path), 2)
		}

		for index, child := range entity.children {
			if err := plan.visit(child, append(slices.Clone(path), index+1), entity.mediaType); err != nil {
				return err
			}
		}
		if plan.section == nil {
			return errorCode(CodeUnsupported)
		}
		// A converted body may be followed only by files, and by at least one
		// unless it holds the picture: a message with no other attachment can
		// still be a mixed body then.
		if entity.mediaType == mixed && plan.section.source == TextSourceHTML && ((len(plan.files) == 0 && plan.picture == nil) || plan.omissions.AttachedMessages > 0) {
			return errorCode(CodeUnsupported)
		}
	case "text/plain":
		if plan.section != nil || !forwardParameter(params, entity.parameters, "charset") ||
			!forwardParameter(params, entity.parameters, "format") {
			return errorCode(CodeUnsupported)
		}
		if format := entity.parameters["format"]; format != "" && !strings.EqualFold(format, "fixed") {
			return errorCode(CodeUnsupported)
		}
		plan.selectText(entity, structure.(*singlePartStructure), path, TextSourcePlain)
	case "text/html":
		paired := (plan.section != nil || plan.picture != nil) && slices.Equal(path, plan.pairHTML)
		if paired || (plan.convertHTML && opening) {
			if !forwardParameter(params, entity.parameters, "charset") {
				return errorCode(CodeUnsupported)
			}
			plan.plain = plan.section
			plan.selectText(entity, structure.(*singlePartStructure), path, TextSourceHTML)
			return nil
		}
		if parent != alternative && parent != "multipart/related" {
			return errorCode(CodeUnsupported)
		}
		plan.omissions.HTMLAlternatives++
	default:
		if parent != mixed || strings.HasPrefix(entity.mediaType, "multipart/") ||
			strings.HasPrefix(entity.mediaType, "text/") || strings.HasPrefix(entity.mediaType, "message/") {
			return errorCode(CodeUnsupported)
		}
		plan.omitFile(path)
	}

	return nil
}

func (plan *forwardSelection) selectText(entity projectedEntity, part *singlePartStructure, path []int, source TextSource) {
	if len(path) == 0 {
		path = []int{1}
	}
	plan.section = &textSection{part: path, source: source, encoding: part.Encoding, charset: entity.parameters["charset"], size: part.Size}
}

// The related root defaults to the first child. A start parameter identifies
// it by Content-ID instead. Only its HTML declaration needs a header PEEK.
func (plan *forwardSelection) visitRelatedHTML(entity projectedEntity, path []int) error {
	if len(entity.children) > plan.remaining {
		return errorCode(CodeBoundsExceeded)
	}
	if !strings.EqualFold(entity.parameters["type"], "text/html") {
		return errorCode(CodeUnsupported)
	}

	start := entity.parameters["start"]
	root := -1
	for i, child := range entity.children {
		part, ok := child.(*singlePartStructure)
		if !ok {
			return errorCode(CodeUnsupported)
		}
		kind := part.MediaType()
		if (start == "" && i == 0) || (start != "" && start == part.ID) {
			if kind != "text/html" || root >= 0 {
				return errorCode(CodeUnsupported)
			}
			root = i
		} else if kind == "message/rfc822" || kind == "message/global" {
			plan.omissions.AttachedMessages++
		} else {
			plan.omitFile(append(slices.Clone(path), i+1))
		}
	}
	if root < 0 {
		return errorCode(CodeUnsupported)
	}

	plan.inline = append(plan.inline, inlineEntity{part: path, mediaType: entity.mediaType, rootID: start})
	plan.remaining -= len(entity.children) - 1

	return plan.visit(entity.children[root], append(slices.Clone(path), root+1), entity.mediaType)
}

// visitEmbedded takes, for keepInline, a related body of exactly one HTML part
// and then one picture, which HTML can tell apart by their Content-IDs. A file
// name does not make the picture a file.
func (plan *forwardSelection) visitEmbedded(entity projectedEntity, path []int) error {
	if len(entity.children) != 2 {
		return errorCode(CodeUnsupported)
	}
	root, rootOK := entity.children[0].(*singlePartStructure)
	picture, pictureOK := entity.children[1].(*singlePartStructure)
	kind, start := entity.parameters["type"], entity.parameters["start"]
	if !rootOK || !pictureOK || root.MediaType() != "text/html" ||
		(kind != "" && !strings.EqualFold(kind, "text/html")) || (start != "" && start != root.ID) {
		return errorCode(CodeUnsupported)
	}
	child, err := structureEntity(picture)
	// PNG and JPEG data is never valid 7bit or 8bit.
	encoding := strings.ToLower(picture.Encoding)
	id, opened := strings.CutPrefix(picture.ID, "<")
	id, closed := strings.CutSuffix(id, ">")
	if err != nil || (child.mediaType != "image/png" && child.mediaType != "image/jpeg") ||
		(child.disposition != "" && child.disposition != "inline") ||
		(encoding != "base64" && encoding != "quoted-printable" && encoding != "binary") ||
		!opened || !closed || id == "" || strings.EqualFold(plainID(picture.ID), plainID(root.ID)) ||
		strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r >= 127 || r == '<' || r == '>' }) {
		return errorCode(CodeUnsupported)
	}

	rootPath, picturePath := append(slices.Clone(path), 1), append(slices.Clone(path), 2)
	plan.pairHTML, plan.pictureID = rootPath, id
	plan.picture = &attachmentLeaf{part: picturePath, encoding: encoding, size: picture.Size, mediaType: child.mediaType}
	plan.inline = append(plan.inline, inlineEntity{part: path, mediaType: entity.mediaType, rootID: start, embedded: true, disposition: entity.disposition})
	if err := plan.visit(root, rootPath, entity.mediaType); err != nil {
		return err
	}
	plan.remaining--
	plan.inline = append(plan.inline, inlineEntity{part: picturePath, mediaType: child.mediaType, rootID: picture.ID,
		embedded: true, disposition: child.disposition, encoding: encoding})
	return nil
}

// BODYSTRUCTURE can normalize conflicting parameters or omit a malformed
// disposition. Check the original declarations before fetching any body bytes.
func (plan *forwardSelection) readHeaders(ctx context.Context, session bridgeSession, uid uint32, headerLimit, remaining int) (CanonicalHeaders, error) {
	var root CanonicalHeaders
	for _, entity := range plan.inline {
		limit := min(headerLimit, remaining)
		raw, err := session.fetchMIMEHeader(ctx, uid, entity.part, limit, nil)
		if err != nil {
			return CanonicalHeaders{}, err
		}
		remaining -= len(raw)

		if headerTerminatorEnd(raw) != len(raw) {
			return CanonicalHeaders{}, errorCode(CodeIMAPProtocol)
		}
		if _, truncated := boundedHeaderCount(raw, defaultMaxHeaderCount); truncated {
			return CanonicalHeaders{}, errorCode(CodeBoundsExceeded)
		}
		section := plan.section
		if plan.plain != nil && entity.mediaType == "text/plain" {
			section = plan.plain
		}
		message, err := mail.ReadMessage(bytes.NewReader(raw))
		if err != nil || !entity.validHeader(message.Header, section) {
			return CanonicalHeaders{}, errorCode(CodeUnsupported)
		}

		if len(entity.part) == 0 {
			record, err := selectedHeaderRecord(MessageMetadata{}, raw, limit)
			if err != nil {
				return CanonicalHeaders{}, err
			}
			if record.Truncation.HeaderCount || record.Truncation.Headers {
				return CanonicalHeaders{}, errorCode(CodeBoundsExceeded)
			}

			root = record.Headers
			if len(message.Header["From"]) != 1 || root.From == "" || record.Metadata.DateSource != DateSourceHeader ||
				!validForwardHeader(message.Header.Get("From"), root.From) ||
				!validForwardHeader(message.Header.Get("Date"), root.Date) ||
				!validForwardHeader(message.Header.Get("Subject"), root.Subject) {
				return CanonicalHeaders{}, errorCode(CodeUnsupported)
			}
		}
	}

	return root, nil
}

var forwardWordPrefix = regexp.MustCompile(`=\?([^?[:space:]]+)\?[^?[:space:]]*\?`)

// validForwardHeader is validDecodedHeader for a value the preview shows, so
// the projection keeps no control but tab.
func validForwardHeader(value, projected string) bool {
	return !strings.ContainsFunc(projected, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) &&
		validDecodedHeader(value, projected)
}

// The projection repairs invalid UTF-8. Account for literal U+FFFD in both
// raw text and encoded words before accepting that character.
func validDecodedHeader(value, projected string) bool {
	if !utf8.ValidString(value) {
		return false
	}

	decoder := mime.WordDecoder{CharsetReader: charset.NewReaderLabel}
	replacements := strings.Count(value, "\uFFFD")
	for {
		prefix := forwardWordPrefix.FindStringSubmatchIndex(value)
		if prefix == nil {
			break
		}
		payload, rest, ok := strings.Cut(value[prefix[1]:], "?=")
		if !ok {
			break // An unterminated prefix is literal header text.
		}
		if payload == "" || strings.ContainsFunc(payload, unicode.IsSpace) {
			return false
		}
		word := value[prefix[0] : len(value)-len(rest)]
		decoded, err := decoder.Decode(word)
		if err != nil || !utf8.ValidString(decoded) {
			return false
		}
		label := value[prefix[2]:prefix[3]]
		if !strings.EqualFold(label, "utf-8") && strings.ContainsRune(decoded, utf8.RuneError) {
			// Recover the original octets to distinguish a literal U+FFFD
			// from a charset decoder's substitution.
			octets, err := decoder.Decode("=?utf-8" + word[len("=?")+len(label):])
			if err != nil {
				return false
			}
			strict, err := decodeForwardCharset([]byte(octets), label)
			if err != nil || string(strict) != decoded {
				return false
			}
		}
		replacements += strings.Count(decoded, "\uFFFD")
		value = rest
	}

	return replacements == strings.Count(projected, "\uFFFD")
}

func (entity inlineEntity) validHeader(header mail.Header, section *textSection) bool {
	for key, fields := range header {
		name := strings.TrimSpace(key)
		switch strings.ToLower(name) {
		case "content-type", "content-disposition", "content-transfer-encoding":
			if name != key || len(fields) != 1 || fields[0] == "" {
				return false
			}
		case "content-id":
			if entity.embedded && name != key {
				return false
			}
		}
	}

	// inlineMediaType still returns the type of a part with a file name, which
	// only the picture may have.
	picture := strings.HasPrefix(entity.mediaType, "image/")
	disposition := header.Get("Content-Disposition")
	if disposition != "" {
		kind, _, ok := inlineMediaType(disposition, "filename")
		if (!ok && !picture) || kind != "inline" {
			return false
		}
		disposition = kind
	}
	if entity.embedded && disposition != entity.disposition {
		return false
	}

	kind, params, ok := inlineMediaType(cmp.Or(header.Get("Content-Type"), "text/plain"), "name")
	if (!ok && !picture) || kind != entity.mediaType {
		return false
	}
	if kind == "multipart/related" && ((!strings.EqualFold(params["type"], "text/html") && (params["type"] != "" || !entity.embedded)) ||
		params["start"] != entity.rootID) {
		return false
	}
	if kind != "multipart/related" && (entity.embedded || entity.rootID != "") &&
		(len(header["Content-Id"]) > 1 || header.Get("Content-ID") != entity.rootID) {
		return false
	}
	transfer := cmp.Or(header.Get("Content-Transfer-Encoding"), "7bit")
	if strings.HasPrefix(kind, "multipart/") {
		return strings.EqualFold(transfer, "7bit") || strings.EqualFold(transfer, "8bit") || strings.EqualFold(transfer, "binary")
	}
	if picture {
		return strings.EqualFold(transfer, entity.encoding)
	}
	// HTML beside a selected plain section is never read.
	if kind != "text/plain" && (kind != "text/html" || section.source != TextSourceHTML) {
		return true
	}

	return (kind == "text/html" || strings.EqualFold(cmp.Or(params["format"], "fixed"), "fixed")) &&
		strings.EqualFold(cmp.Or(params["charset"], "us-ascii"), cmp.Or(section.charset, "us-ascii")) &&
		strings.EqualFold(transfer, cmp.Or(section.encoding, "7bit"))
}

var quotedParameterValue = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

func inlineMediaType(value, fileParam string) (string, map[string]string, bool) {
	kind, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "", nil, false
	}

	// Inspect the original parameter names, including RFC 2231 suffixes.
	// Quoted values can themselves contain semicolons and equals signs.
	_, declarations, _ := strings.Cut(quotedParameterValue.ReplaceAllString(value, `""`), ";")
	names := make(map[string]string)
	for declaration := range strings.SplitSeq(declarations, ";") {
		key, _, ok := strings.Cut(declaration, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if _, duplicate := names[key]; duplicate {
			return "", nil, false
		}
		names[key] = ""
	}

	if strings.HasPrefix(kind, "multipart/") && (params["boundary"] == "" || !forwardParameter(names, params, "boundary")) {
		return "", nil, false
	}
	if kind == "multipart/related" && (!forwardParameter(names, params, "type") || !forwardParameter(names, params, "start")) {
		return "", nil, false
	}

	return kind, params, !forwardFileParam(names, fileParam) &&
		forwardParameter(names, params, "charset") && forwardParameter(names, params, "format")
}

// ParseMediaType can drop an invalid extended value, override a regular
// value or partially recover a continuation. Require a single declaration
// for parameters that determine the section or its interpretation.
func forwardParameter(raw, parsed map[string]string, name string) bool {
	declared := false
	for key := range raw {
		base, suffix, _ := strings.Cut(key, "*")
		if !strings.EqualFold(base, name) {
			continue
		}
		if declared || suffix != "" || parsed[name] == "" {
			return false
		}
		declared = true
	}

	return true
}

func forwardFileParam(params map[string]string, name string) bool {
	for key := range params {
		base, _, _ := strings.Cut(key, "*")
		if strings.EqualFold(base, name) {
			return true
		}
	}
	return false
}

// plainID returns the ID in a Content-ID field without the comments, spaces,
// quotes and angle brackets that are not part of it.
func plainID(field string) string {
	var id strings.Builder
	comments, quoted := 0, false
	for i := 0; i < len(field); i++ {
		octet := field[i]
		switch {
		case octet == '\\' && (quoted || comments > 0) && i+1 < len(field):
			i++
			if comments == 0 {
				id.WriteByte(field[i])
			}
		case octet == '"' && comments == 0:
			quoted = !quoted
		case quoted:
			id.WriteByte(octet)
		case octet == '(':
			comments++
		case octet == ')' && comments > 0:
			comments--
		case comments == 0 && octet > ' ' && octet != '<' && octet != '>':
			id.WriteByte(octet)
		}
	}
	return id.String()
}

// Limits on a picture, both checked before any of its pixels are decoded.
const (
	maxPictureBytes  = 2 << 20
	maxPicturePixels = 4_000_000
)

// readPicture reads the picture's exact section, charged to budget, and decodes
// it from its transfer encoding to at most maxPictureBytes.
func readPicture(ctx context.Context, session bridgeSession, uid uint32, leaf *attachmentLeaf, budget *sectionBudget) ([]byte, error) {
	if leaf.encoding == "base64" {
		return leaf.read(ctx, session, uid, budget, maxPictureBytes)
	}
	content, err := session.fetchExactBody(ctx, uid, leaf.part, int(leaf.size), budget)
	if err != nil {
		return nil, err
	}
	if len(content) != int(leaf.size) {
		return nil, errorCode(CodeIMAPProtocol)
	}
	if leaf.encoding == "quoted-printable" {
		if content, err = decodeForwardQP(content); err != nil {
			return nil, err
		}
	}
	if len(content) > maxPictureBytes {
		return nil, errPreflightBounds
	}
	return content, nil
}

// encodePicture decodes content, which must be of mediaType, and encodes its
// pixels again in the same format, so nothing else of it remains. An animated
// PNG is refused, since the decoder would take its still picture alone.
func encodePicture(ctx context.Context, content []byte, mediaType string) ([]byte, error) {
	config, decode, encode := png.DecodeConfig, png.Decode, png.Encode
	if mediaType == "image/jpeg" {
		config, decode = jpeg.DecodeConfig, jpeg.Decode
		encode = func(out io.Writer, picture image.Image) error {
			return jpeg.Encode(out, picture, &jpeg.Options{Quality: 90})
		}
	}

	size, err := config(bytes.NewReader(content))
	if err != nil || size.Width <= 0 || size.Height <= 0 {
		return nil, errorCode(CodeUnsupported)
	}
	if int64(size.Width)*int64(size.Height) > maxPicturePixels {
		return nil, errPreflightBounds
	}
	if mediaType == "image/png" && animatedPNG(content) {
		return nil, errorCode(CodeUnsupported)
	}
	picture, err := decode(&pictureReader{ctx: ctx, content: bytes.NewReader(content)})
	if ctx.Err() != nil {
		return nil, mapIMAPError(ctx, ctx.Err())
	}
	var out bytes.Buffer
	if err != nil || encode(&out, picture) != nil {
		return nil, errorCode(CodeUnsupported)
	}
	return out.Bytes(), nil
}

// animatedPNG reports whether content, which has a valid PNG header, holds the
// acTL chunk that declares an animation.
func animatedPNG(content []byte) bool {
	// Each chunk is its data's size, its type, the data and a checksum.
	for rest := content[8:]; len(rest) >= 12; {
		size, kind := binary.BigEndian.Uint32(rest), string(rest[4:8])
		if kind == "acTL" {
			return true
		}
		if kind == "IEND" || uint64(size) > uint64(len(rest)-12) {
			return false
		}
		rest = rest[12+int(size):]
	}
	return false
}

// pictureReader stops a decoder when ctx ends: each of the many scans that a
// small JPEG can hold goes through the whole picture again.
type pictureReader struct {
	ctx     context.Context
	content io.Reader
}

func (reader *pictureReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.content.Read(buffer)
}

func decodeForwardText(raw []byte, part *textSection) (string, error) {
	var err error
	switch strings.ToLower(part.encoding) {
	case "", "7bit":
		if hasNonASCII(raw) {
			return "", errorCode(CodeUnsupported)
		}
		fallthrough
	case "8bit":
		for line := range bytes.SplitSeq(raw, []byte("\r\n")) {
			if len(line) > 998 || bytes.ContainsAny(line, "\x00\r\n") {
				return "", errorCode(CodeUnsupported)
			}
		}
	case "binary":
	case "base64":
		for line := range bytes.SplitSeq(raw, []byte("\r\n")) {
			if len(line) > 76 || bytes.ContainsAny(line, "\r\n") {
				return "", errorCode(CodeUnsupported)
			}
		}
		raw, err = base64.StdEncoding.Strict().DecodeString(string(raw))
	case "quoted-printable":
		raw, err = decodeForwardQP(raw)
	default:
		return "", errorCode(CodeUnsupported)
	}
	if err != nil {
		return "", errorCode(CodeUnsupported)
	}

	switch strings.ToLower(part.charset) {
	case "", "us-ascii":
		if hasNonASCII(raw) {
			return "", errorCode(CodeUnsupported)
		}
	case "utf-8":
	default:
		raw, err = decodeForwardCharset(raw, part.charset)
		if err != nil {
			return "", err
		}
	}

	body := strings.ReplaceAll(string(raw), "\r\n", "\n")
	if !utf8.ValidString(body) {
		return "", errorCode(CodeUnsupported)
	}
	return body, nil
}

// In HZ ASCII mode a tilde starts an escape. Each GB run contains pairs
// of graphic bytes between an opening ~{ and its closing ~} (RFC 1843).
var forwardHZ = regexp.MustCompile(`^(?:[\x00-\x7d\x7f]|~[~\n]|~\{(?:[!-\x77][!-~])+~\})*$`)

func decodeForwardCharset(raw []byte, charset string) ([]byte, error) {
	enc, err := ianaindex.MIME.Encoding(charset)
	if err != nil || enc == nil {
		return nil, errorCode(CodeUnsupported)
	}
	switch enc {
	case japanese.ISO2022JP:
		return decodeForwardISO2022JP(raw)
	case simplifiedchinese.HZGB2312:
		if !forwardHZ.Match(raw) {
			return nil, errorCode(CodeUnsupported)
		}
	case textunicode.UTF8:
		return raw, nil // The caller checks UTF-8, including charset aliases.
	}

	decoded, err := enc.NewDecoder().Bytes(raw)
	if err != nil {
		return nil, errorCode(CodeUnsupported)
	}

	// x/text substitutes U+FFFD for malformed code units. Only UTF and
	// GB18030 in the IANA decoder table can encode that character literally.
	replacements := bytes.Count(decoded, []byte("�"))
	switch enc {
	case textunicode.UTF16(textunicode.BigEndian, textunicode.UseBOM),
		textunicode.UTF16(textunicode.BigEndian, textunicode.IgnoreBOM),
		textunicode.UTF16(textunicode.LittleEndian, textunicode.IgnoreBOM):
		if replacements == 0 {
			return decoded, nil
		}

		var order binary.ByteOrder = binary.BigEndian
		if enc == textunicode.UTF16(textunicode.LittleEndian, textunicode.IgnoreBOM) ||
			(enc == textunicode.UTF16(textunicode.BigEndian, textunicode.UseBOM) && bytes.HasPrefix(raw, []byte{0xff, 0xfe})) {
			order = binary.LittleEndian
		}
		for len(raw) >= 2 {
			if order.Uint16(raw) == utf8.RuneError {
				replacements--
			}
			raw = raw[2:]
		}
	case simplifiedchinese.GB18030:
		for len(raw) > 0 {
			if raw[0] <= 0x80 {
				raw = raw[1:]
				continue
			}
			if raw[0] == 0xff || len(raw) < 2 {
				return nil, errorCode(CodeUnsupported)
			}

			switch {
			case raw[1] >= 0x40 && raw[1] != 0x7f && raw[1] != 0xff:
				raw = raw[2:]
			case len(raw) >= 4 && raw[1] >= '0' && raw[1] <= '9' &&
				raw[2] >= 0x81 && raw[2] <= 0xfe && raw[3] >= '0' && raw[3] <= '9':
				if string(raw[:4]) == "\x84\x31\xa4\x37" {
					replacements--
				}
				raw = raw[4:]
			default:
				return nil, errorCode(CodeUnsupported)
			}
		}
	}
	if replacements != 0 {
		return nil, errorCode(CodeUnsupported)
	}
	return decoded, nil
}

var jisRoman = strings.NewReplacer("\\", "¥", "~", "‾")

// RFC 1468 designations select the character set for each run. Validate the
// original byte ranges and final ASCII state before accepting the decoded text.
func decodeForwardISO2022JP(raw []byte) ([]byte, error) {
	if hasNonASCII(raw) {
		return nil, errorCode(CodeUnsupported)
	}

	decoder := japanese.ISO2022JP.NewDecoder()
	var out []byte
	for len(raw) > 0 {
		mode := "(B"
		encoded := raw
		if raw[0] == 0x1b {
			if len(raw) < 3 {
				return nil, errorCode(CodeUnsupported)
			}
			mode, raw = string(raw[1:3]), raw[3:]
		}

		run, _, _ := bytes.Cut(raw, []byte{0x1b})
		raw = raw[len(run):]
		switch mode {
		case "(B":
			out = append(out, run...)
		case "(J":
			out = append(out, jisRoman.Replace(string(run))...)
		case "$@", "$B":
			if len(run) == 0 || len(run)%2 != 0 || bytes.ContainsFunc(run, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
				return nil, errorCode(CodeUnsupported)
			}

			decoded, err := decoder.Bytes(encoded[:3+len(run)])
			if err != nil || bytes.ContainsRune(decoded, utf8.RuneError) {
				return nil, errorCode(CodeUnsupported)
			}
			out = append(out, decoded...)
		default:
			return nil, errorCode(CodeUnsupported)
		}
		if len(raw) == 0 && mode != "(B" {
			return nil, errorCode(CodeUnsupported)
		}
	}

	return out, nil
}

func hasNonASCII(raw []byte) bool {
	return bytes.ContainsFunc(raw, func(r rune) bool { return r >= utf8.RuneSelf })
}

// The standard reader repairs malformed escapes and strips
// unencoded trailing whitespace, both of which would produce a lossy preview.
func decodeForwardQP(raw []byte) ([]byte, error) {
	for line := range bytes.SplitSeq(raw, []byte("\r\n")) {
		if len(line) > 76 {
			return nil, errorCode(CodeUnsupported)
		}
	}

	out := raw[:0]
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		switch b {
		case '=':
			if len(raw)-i < 3 {
				return nil, errorCode(CodeUnsupported)
			}
			if raw[i+1] != '\r' || raw[i+2] != '\n' {
				if bytes.ContainsAny(raw[i+1:i+3], "abcdef") {
					return nil, errorCode(CodeUnsupported)
				}
				var err error
				out, err = hex.AppendDecode(out, raw[i+1:i+3])
				if err != nil {
					return nil, errorCode(CodeUnsupported)
				}
			}
			i += 2
			continue
		case '\t', ' ':
			if i+1 == len(raw) || raw[i+1] == '\r' || raw[i+1] == '\n' {
				return nil, errorCode(CodeUnsupported)
			}
		case '\r':
			if i+1 == len(raw) || raw[i+1] != '\n' {
				return nil, errorCode(CodeUnsupported)
			}
		case '\n':
			if i == 0 || raw[i-1] != '\r' {
				return nil, errorCode(CodeUnsupported)
			}
		default:
			if b < '!' || b > '~' {
				return nil, errorCode(CodeUnsupported)
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// MaxForwardAddressBytes bounds a single SMTP envelope mailbox.
const MaxForwardAddressBytes = 254

var mailboxDomainLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidForwardMailbox reports whether a single bare ASCII mailbox is safe for the SMTP envelope.
func ValidForwardMailbox(value string) bool {
	if value == "" || len(value) > MaxForwardAddressBytes || strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r >= 127 }) {
		return false
	}
	address, err := mail.ParseAddress(value)
	if err != nil || address.Name != "" || address.Address != value {
		return false
	}
	local, domain, ok := strings.Cut(value, "@")
	if !ok || len(local) > 64 {
		return false
	}

	if strings.HasPrefix(domain, "[") {
		literal := domain[1 : len(domain)-1]
		ip, ipv6 := strings.CutPrefix(literal, "IPv6:")
		addr, err := netip.ParseAddr(ip)
		return err == nil && addr.Zone() == "" && addr.Is6() == ipv6
	}
	for label := range strings.SplitSeq(domain, ".") {
		if !mailboxDomainLabel.MatchString(label) {
			return false
		}
	}

	return true
}
