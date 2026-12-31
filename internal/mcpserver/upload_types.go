package mcpserver

import (
	"bytes"
	"encoding/binary"
	"path"
	"strings"
)

// maxHEICItems is the most items a HEIC may declare. A phone photo has one
// per 512-pixel tile and a few more.
const maxHEICItems = 2048

// uploadType returns the media type that filename's last suffix, in any ASCII
// case, and content agree on, or application/octet-stream. The type is only a
// label: it does not show that the file is valid or safe.
func uploadType(filename string, content []byte) string {
	suffix := strings.ToLower(path.Ext(filename))
	switch {
	case suffix == ".png" && verifiedPNG(content):
		return "image/png"
	case (suffix == ".jpg" || suffix == ".jpeg") && recognizedJPEG(content):
		return "image/jpeg"
	case suffix == ".pdf" && recognizedPDF(content):
		return "application/pdf"
	case suffix == ".heic" && recognizedHEIC(content):
		return "image/heic"
	}
	return "application/octet-stream"
}

// recognizedPDF reports whether content starts with a PDF version header and
// its last line is exactly %%EOF, with only PDF white space after it.
func recognizedPDF(content []byte) bool {
	const space = "\x00\t\n\f\r "
	version, found := bytes.CutPrefix(content, []byte("%PDF-"))
	end := bytes.TrimRight(content, space)
	return found && len(version) > 3 && version[0] >= '1' && version[0] <= '9' && version[1] == '.' && version[2] >= '0' && version[2] <= '9' &&
		strings.IndexByte(space, version[3]) >= 0 && string(end[bytes.LastIndexAny(end, "\r\n")+1:]) == "%%EOF"
}

// recognizedJPEG reports whether content starts with one JPEG image that runs
// marker by marker from SOI through one supported frame and at least one scan
// to EOI. Phones append more data, such as a second JPEG, so anything may
// follow EOI. No pixel is decoded.
func recognizedJPEG(content []byte) bool {
	rest, found := bytes.CutPrefix(content, []byte{0xFF, 0xD8})
	if !found {
		return false
	}
	var frame []byte
	scanned := false
	for {
		// A marker is 0xFF, any number of 0xFF fill bytes, then its code.
		code := 0
		for code < len(rest) && rest[code] == 0xFF {
			code++
		}
		if code == 0 || code == len(rest) {
			return false
		}
		rest = rest[code:]
		marker := rest[0]
		if marker == 0xD9 { // EOI
			return scanned
		}
		// Reserved and standalone markers have no place between segments.
		if marker < 0xC0 || marker >= 0xD0 && marker <= 0xD8 || len(rest) < 3 {
			return false
		}
		size := int(binary.BigEndian.Uint16(rest[1:]))
		if size < 2 || size > len(rest)-1 {
			return false
		}
		segment := rest[3 : 1+size]
		rest = rest[1+size:]
		switch marker {
		case 0xC0, 0xC1, 0xC2: // baseline, extended sequential and progressive SOF
			if frame != nil || !supportedFrame(segment) {
				return false
			}
			frame = segment
		case 0xC3, 0xC5, 0xC6, 0xC7, 0xC8, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF, 0xDE, 0xDF:
			// Lossless, hierarchical, arithmetic-coded and reserved frames.
			return false
		case 0xDA: // SOS
			if !supportedScan(segment, frame) {
				return false
			}
			size := scanSize(rest)
			if size == 0 {
				return false
			}
			rest, scanned = rest[size:], true
		}
	}
}

// supportedFrame reports whether a SOF segment declares positive dimensions
// and one to four components of 8-bit samples.
func supportedFrame(segment []byte) bool {
	return len(segment) >= 6 && segment[0] == 8 && binary.BigEndian.Uint16(segment[1:]) > 0 && binary.BigEndian.Uint16(segment[3:]) > 0 &&
		segment[5] >= 1 && segment[5] <= 4 && len(segment) == 6+3*int(segment[5])
}

// supportedScan reports whether a SOS segment selects at least one component,
// each declared by the SOF segment frame and none twice. A nil frame declares
// none.
func supportedScan(segment, frame []byte) bool {
	if len(segment) == 0 || segment[0] == 0 || len(segment) != 4+2*int(segment[0]) {
		return false
	}
	var selectable [256]bool
	for at := 6; at < len(frame); at += 3 {
		selectable[frame[at]] = true
	}
	for at := 1; at <= 2*int(segment[0]); at += 2 {
		if !selectable[segment[at]] {
			return false
		}
		selectable[segment[at]] = false
	}
	return true
}

// scanSize returns how many bytes of entropy-coded data, restart markers
// included, come before the next other marker or the end of data, or zero when
// they hold nothing but restart markers.
func scanSize(data []byte) int {
	size, coded := 0, false
	for {
		next := bytes.IndexByte(data[size:], 0xFF)
		if next < 0 {
			return len(data)
		}
		size += next
		coded = coded || next > 0
		// Fill bytes may come before a restart marker, but not a stuffed zero.
		code := size + 1
		for code < len(data) && data[code] == 0xFF {
			code++
		}
		if code == len(data) {
			return len(data)
		}
		stuffed := data[code] == 0 && code == size+1
		if !stuffed && (data[code] < 0xD0 || data[code] > 0xD7) {
			if !coded {
				return 0
			}
			return size
		}
		size, coded = code+1, coded || stuffed
	}
}

// recognizedHEIC reports whether content is a file of whole ISO BMFF boxes
// under the heic or heix brand whose one primary item is an HEVC image, or a grid
// whose tiles all are. It reads only metadata: it never checks an item's own
// data or location.
func recognizedHEIC(content []byte) bool {
	var brands, meta []byte
	if !eachBox(content, func(kind, body []byte) bool {
		switch string(kind) {
		case "ftyp":
			return once(&brands, body)
		case "meta":
			return once(&meta, body)
		}
		return true
	}) || !heicBrand(brands) || string(content[4:8]) != "ftyp" || len(meta) < 4 || meta[0] != 0 {
		return false
	}

	var primary, items, references []byte
	if !eachBox(meta[4:], func(kind, body []byte) bool {
		switch string(kind) {
		case "pitm":
			return once(&primary, body)
		case "iinf":
			return once(&items, body)
		case "iref":
			return once(&references, body)
		case "iprp":
			return eachBox(body, wholeProperties)
		}
		return true
	}) || len(primary) < 4 || primary[0] > 1 {
		return false
	}
	id, rest, ok := itemID(primary[4:], primary[0] == 1)
	types := itemTypes(items)
	if !ok || len(rest) != 0 || types == nil {
		return false
	}
	tiles, ok := gridTiles(references, id)
	switch {
	case !ok:
		return false
	case types[id] == "hvc1":
		return true
	case types[id] != "grid" || len(tiles) == 0:
		return false
	}
	for len(tiles) > 0 {
		var tile uint32
		tile, tiles, _ = itemID(tiles, references[0] == 1)
		if types[tile] != "hvc1" {
			return false
		}
	}
	return true
}

// eachBox calls visit with the type and body of each ISO BMFF box of data, in
// order, and reports whether whole boxes fill data exactly and visit accepted
// every one. It refuses a box of size zero, which runs to the end of the file
// and so cannot show a truncated one.
func eachBox(data []byte, visit func(kind, body []byte) bool) bool {
	for len(data) > 0 {
		if len(data) < 8 {
			return false
		}
		header, size := uint64(8), uint64(binary.BigEndian.Uint32(data))
		if size == 1 {
			if len(data) < 16 {
				return false
			}
			header, size = 16, binary.BigEndian.Uint64(data[8:])
		}
		if string(data[4:8]) == "uuid" {
			header += 16 // the user type
		}
		if size < header || size > uint64(len(data)) || !visit(data[4:8], data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return true
}

// wholeProperties reports whether a box of an iprp body, when it is the ipco
// that holds the item properties, is itself filled exactly by whole boxes.
func wholeProperties(kind, body []byte) bool {
	return string(kind) != "ipco" || eachBox(body, func(_, _ []byte) bool { return true })
}

// once sets slot to body, and reports false when an earlier box already did.
func once(slot *[]byte, body []byte) bool {
	if *slot != nil {
		return false
	}
	*slot = body
	return true
}

// heicBrand reports whether an ftyp body names heic or heix as its major or a
// compatible brand.
func heicBrand(body []byte) bool {
	if len(body) < 8 || len(body)%4 != 0 {
		return false
	}
	if brand := string(body[:4]); brand == "heic" || brand == "heix" {
		return true
	}
	for brands := body[8:]; len(brands) > 0; brands = brands[4:] {
		if brand := string(brands[:4]); brand == "heic" || brand == "heix" {
			return true
		}
	}
	return false
}

// itemID reads the item ID, of four bytes when wide and otherwise two, at the
// start of data and returns what follows it.
func itemID(data []byte, wide bool) (uint32, []byte, bool) {
	switch {
	case wide && len(data) >= 4:
		return binary.BigEndian.Uint32(data), data[4:], true
	case !wide && len(data) >= 2:
		return uint32(binary.BigEndian.Uint16(data)), data[2:], true
	}
	return 0, nil, false
}

// itemTypes returns the type of each item an iinf body lists, or nil unless it
// lists exactly the number it declares, at most maxHEICItems, each once.
func itemTypes(body []byte) map[uint32]string {
	if len(body) < 4 || body[0] > 1 {
		return nil
	}
	// The count is spelled as an item ID is, wide in version 1.
	count, entries, ok := itemID(body[4:], body[0] == 1)
	if !ok || count > maxHEICItems {
		return nil
	}
	types := make(map[uint32]string, count)
	if !eachBox(entries, func(kind, entry []byte) bool {
		// Only versions 2 and 3 give the item a type.
		if string(kind) != "infe" || len(entry) < 4 || entry[0] != 2 && entry[0] != 3 || len(types) == int(count) {
			return false
		}
		id, rest, ok := itemID(entry[4:], entry[0] == 3)
		// A two-byte protection index comes before the type, and a
		// null-terminated name after it.
		if !ok || len(rest) < 6 || bytes.IndexByte(rest[6:], 0) < 0 {
			return false
		}
		if _, listed := types[id]; listed {
			return false
		}
		types[id] = string(rest[2:6])
		return true
	}) || len(types) != int(count) {
		return nil
	}
	return types
}

// gridTiles returns the item IDs, still encoded, of the one dimg reference
// from item in an iref body, or none. It reports false when any reference is
// not whole or item has several. A nil body holds no reference.
func gridTiles(body []byte, item uint32) ([]byte, bool) {
	if body == nil {
		return nil, true
	}
	if len(body) < 4 || body[0] > 1 {
		return nil, false
	}
	wide, width := body[0] == 1, 2
	if wide {
		width = 4
	}
	var tiles []byte
	ok := eachBox(body[4:], func(kind, reference []byte) bool {
		from, rest, ok := itemID(reference, wide)
		if !ok || len(rest) < 2 || len(rest)-2 != width*int(binary.BigEndian.Uint16(rest)) {
			return false
		}
		return string(kind) != "dimg" || from != item || once(&tiles, rest[2:])
	})
	return tiles, ok
}
