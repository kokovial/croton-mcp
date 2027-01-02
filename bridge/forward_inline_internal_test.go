package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"strings"
	"testing"
)

// TestRichInline covers which reference to a picture formattedHTML accepts and
// how encodePicture writes one again.
func TestRichInline(t *testing.T) {
	const pictureID, draftID = "logo+1@Sender.test", "new@croton.invalid"
	const img, kept = `<img src="cid:logo+1@Sender.test">`, `<img src="cid:` + draftID + `" alt="Image">`

	// The img keeps no attribute of its own, no link around it and no other
	// picture, and shows as [Image] in the text.
	t.Run("Keep", func(t *testing.T) {
		for _, tc := range []struct{ name, source, html, text string }{
			{"attributes", `<p><img alt="Acme" src="cid:logo+1@Sender.test" width="600" onerror="run()" srcset="https://image.test/x 2x">Acme</p>`, "<p>" + kept + "Acme</p>", "[Image]Acme"},
			{"spelling", `<p>Acme <IMG SRC=" CID:logo%2B1%40Sender.test "></p>`, "<p>Acme " + kept + "</p>", "Acme [Image]"},
			{"other pictures", `a<img src="https://image.test/x"><img src="cid:other@sender.test"><img src="data:image/png;base64,AAAA"><img><img src="cid:logo+1@Sender.test">`, "a" + kept, "a[Image]"},
			{"link", `<a href="https://link.test/x"><img src="cid:logo+1@Sender.test"></a> Shop`, kept + " Shop", "[Image] Shop"},
			{"comment", `a<!-- cid:logo+1@Sender.test --><img src="cid:logo+1@Sender.test">`, "a" + kept, "a[Image]"},
			{"alone", img, kept, "[Image]"},
			{"longer addresses", `<img src="https://image.test/assets/cid:logo+1@Sender.test.png" srcset="https://image.test/a,cid:logo+1@Sender.test 2x"><p style="background:url(https://image.test/cid:logo+1@Sender.test)">a</p>` + img, "<p>a</p>" + kept, "a\n[Image]"},
			{"no addresses", `<p title="cid:logo+1@Sender.test" data-src="cid:logo+1@Sender.test">cid:logo+1@Sender.test</p>` + img, "<p>cid:logo+1@Sender.test</p>" + kept, "cid:logo+1@Sender.test\n[Image]"},
			{"text in CSS", `<style>/* url(cid:logo+1@Sender.test) */ img[src="cid:logo+1@Sender.test"]:not([src='cid:logo+1@Sender.test']){width:9px} p{color:var(--a)} p:before{content:"cid:logo+1@Sender.test"; background:url("https://image.test/(cid:logo+1@Sender.test).png")}</style>a` + img, "a" + kept, "a[Image]"},
			{"saved copies", `a<img mce_src="cid:logo+1@Sender.test" originalsrc="cid:logo+1@Sender.test" src="cid:logo+1@Sender.test">`, "a" + kept, "a[Image]"},
			{"text in a frame", `<iframe srcdoc="<p title='cid:logo+1@Sender.test'>cid:logo+1@Sender.test</p>"></iframe>a` + img, "a" + kept, "a[Image]"},
			{"text in values", `<meta name="description" content="see cid:logo+1@Sender.test"><input value="see cid:logo+1@Sender.test">a` + img, "a" + kept, "a[Image]"},
			// Scanning to the end again for each bracket would take minutes.
			{"open brackets", "<style>" + strings.Repeat(`[""`, 80_000) + "</style>" + img, kept, "[Image]"},
		} {
			formatted, err := formattedHTML(t.Context(), tc.source, true, pictureID, draftID)
			if err != nil || formatted != tc.html {
				t.Errorf("%s: HTML = %q, %v, want %q", tc.name, formatted, err, tc.html)
				continue
			}
			if text, err := forwardHTML(t.Context(), formatted, true); err != nil || text != tc.text {
				t.Errorf("%s: text = %q, %v, want %q", tc.name, text, err, tc.text)
			}
		}
	})

	t.Run("Refuse", func(t *testing.T) {
		for name, source := range map[string]string{
			"no reference":     `a<img src="cid:logo@sender.test">`,
			"another case":     `a<img src="cid:LOGO+1@sender.test">`,
			"two images":       "a" + img + img,
			"split scheme":     "a" + img + `<img src="ci&#9;d:logo+1@Sender.test">`,
			"split address":    "a" + img + "<img src=\"\x01 cid:logo+1@\r\nSender.test#x\">",
			"without scripts":  "a" + img + "<noscript>" + img + "</noscript>",
			"candidate":        "a" + img + `<img srcset="https://image.test/x 1x,cid:logo+1@Sender.test 2x">`,
			"background":       `<p style="background:url(cid:logo+1@Sender.test)">a</p>` + img,
			"background alone": `<p background="cid:logo+1@Sender.test">a</p>`,
			"style sheet":      "<style>td{width:100%} p{background:url(cid:logo%2B1%40Sender.test)}</style>a" + img,
			"style escapes":    `<style>p{content:"it's"; background:url( 'ci\64 :logo\+1@Sender.test' )}</style>a` + img,
			"unquoted escapes": `<p style="background-image:url(ci\64 :logo\+1@Sender.test)">a</p>` + img,
			"escaped url":      `<p style="background:\75 r\6C(cid:logo+1@Sender.test)">a</p>` + img,
			"malformed url":    `<style>p{background:url(a b's)} td{background:url('cid:logo+1@Sender.test')}</style>a` + img,
			"quoted bracket":   `<style>[a="]"]p{background:url(cid:logo+1@Sender.test)}</style>a` + img,
			"escaped bracket":  `<style>[a="\]"]p{background:url(cid:logo+1@Sender.test)}</style>a` + img,
			"cut off string":   "<style>p{content:'a\n} td{background:url('cid:logo+1@Sender.test')}</style>a" + img,
			"image set":        `<style>p{background:image-set("cid:logo+1@Sender.test" 1x)}</style>a` + img,
			"import":           `<style>@import 'cid:logo+1@Sender.test';</style>a` + img,
			"custom property":  `<p style="--a:'cid:logo+1@Sender.test';background:image-set(var(--a) 1x)">a</p>` + img,
			"SVG fill":         `<svg><rect fill="url(cid:logo+1@Sender.test)"/></svg>a` + img,
			"ping":             `<a ping="https://link.test/x cid:logo+1@Sender.test">a</a>` + img,
			"archive":          `<object archive="https://link.test/x,cid:logo+1@Sender.test"></object>a` + img,
			"item":             `<p itemscope itemtype="cid:logo+1@Sender.test">a</p>` + img,
			"refresh":          `<meta http-equiv="refresh" content="0; URL='cid:logo+1@Sender.test'">a` + img,
			"frame":            `<iframe srcdoc="<iframe srcdoc='<img src=cid:logo+1@Sender.test>'></iframe>"></iframe>a` + img,
			"srcset brackets":  `<img srcset="https://image.test/a (,x),cid:logo+1@Sender.test 2x">a` + img,
			"after SVG title":  `<svg><title/></svg><table background="cid:logo+1@Sender.test"><tr><td>a</td></tr></table>` + img,
			"SVG style sheet":  `<svg><style>p{background:url(<![CDATA[cid:logo+1@Sender.test]]>)}</style></svg>a` + img,
			"link to it":       `<a href="cid:logo%2B1@Sender.test">a</a>` + img,
			"left out":         "a<object>" + img + "</object>",
			"longer address":   `a<img src="cid:logo+1@Sender.test.more">`,
		} {
			if formatted, err := formattedHTML(t.Context(), source, false, pictureID, draftID); CodeOf(err) != CodeUnsupported || formatted != "" {
				t.Errorf("%s: HTML = %q, %v, want %s", name, formatted, err, CodeUnsupported)
			}
		}
	})

	// A palette, transparency and a gray JPEG survive, an animation is refused,
	// and a decoder stops with its context.
	t.Run("Encode", func(t *testing.T) {
		paletted := image.NewPaletted(image.Rect(0, 0, 3, 2), color.Palette{color.NRGBA{}, color.NRGBA{R: 200, A: 128}})
		paletted.Pix[4] = 1
		var out bytes.Buffer
		if err := png.Encode(&out, paletted); err != nil {
			t.Fatal(err)
		}
		content, err := encodePicture(t.Context(), out.Bytes(), "image/png")
		if err != nil {
			t.Fatal(err)
		}
		again, err := png.Decode(bytes.NewReader(content))
		if err != nil || again.Bounds() != paletted.Rect {
			t.Fatalf("PNG = %v, %v", again, err)
		}
		for index := range paletted.Pix {
			if x, y := index%3, index/3; color.NRGBAModel.Convert(again.At(x, y)) != color.NRGBAModel.Convert(paletted.At(x, y)) {
				t.Errorf("pixel %d,%d = %v, want %v", x, y, again.At(x, y), paletted.At(x, y))
			}
		}

		// The acTL chunk, here of two frames, follows the 33 bytes that end IHDR.
		animation := []byte("\x00\x00\x00\x08acTL\x00\x00\x00\x02\x00\x00\x00\x00")
		animation = binary.BigEndian.AppendUint32(animation, crc32.ChecksumIEEE(animation[4:]))
		if content, err := encodePicture(t.Context(), slices.Insert(out.Bytes(), 33, animation...), "image/png"); CodeOf(err) != CodeUnsupported || content != nil {
			t.Errorf("animated PNG: %d bytes, %v, want %s", len(content), err, CodeUnsupported)
		}

		out.Reset()
		if err := jpeg.Encode(&out, image.NewGray(image.Rect(0, 0, 9, 5)), nil); err != nil {
			t.Fatal(err)
		}
		content, err = encodePicture(t.Context(), out.Bytes(), "image/jpeg")
		if err != nil {
			t.Fatal(err)
		}
		if config, err := jpeg.DecodeConfig(bytes.NewReader(content)); err != nil || config.Width != 9 || config.Height != 5 || config.ColorModel != color.GrayModel {
			t.Errorf("JPEG = %+v, %v, want 9 by 5 in gray", config, err)
		}
		if content, err := encodePicture(&endingContext{Context: t.Context(), err: context.Canceled}, out.Bytes(), "image/jpeg"); CodeOf(err) != CodeOperationCanceled || content != nil {
			t.Errorf("canceled: %d bytes, %v, want %s", len(content), err, CodeOperationCanceled)
		}
	})
}
