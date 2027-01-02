package bridge

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"
)

// TestRichInline covers which reference to a picture formattedHTML accepts and
// how encodePicture writes one again.
func TestRichInline(t *testing.T) {
	const pictureID, draftID = "logo+1@Sender.test", "new@croton.invalid"
	const kept = `<img src="cid:` + draftID + `" alt="Image">`

	// The img keeps no attribute of its own, no link around it and no other
	// picture, and shows as [Image] in the text.
	t.Run("Keep", func(t *testing.T) {
		for _, tc := range []struct{ name, source, html, text string }{
			{"attributes", `<p><img alt="Acme" src="cid:logo+1@Sender.test" width="600" onerror="run()" srcset="https://image.test/x 2x">Acme</p>`, "<p>" + kept + "Acme</p>", "[Image]Acme"},
			{"spelling", `<p>Acme <IMG SRC=" CID:logo%2B1%40Sender.test "></p>`, "<p>Acme " + kept + "</p>", "Acme [Image]"},
			{"other pictures", `a<img src="https://image.test/x"><img src="cid:other@sender.test"><img src="data:image/png;base64,AAAA"><img><img src="cid:logo+1@Sender.test">`, "a" + kept, "a[Image]"},
			{"link", `<a href="https://link.test/x"><img src="cid:logo+1@Sender.test"></a> Shop`, kept + " Shop", "[Image] Shop"},
			{"comment", `a<!-- cid:logo+1@Sender.test --><img src="cid:logo+1@Sender.test">`, "a" + kept, "a[Image]"},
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
		const img = `<img src="cid:logo+1@Sender.test">`
		for name, source := range map[string]string{
			"no reference":     `a<img src="cid:logo@sender.test">`,
			"another case":     `a<img src="cid:LOGO+1@sender.test">`,
			"two images":       "a" + img + img,
			"background":       `<p style="background:url(cid:logo+1@Sender.test)">a</p>` + img,
			"background alone": `<p background="cid:logo+1@Sender.test">a</p>`,
			"style sheet":      "<style>td{width:100%} p{background:url(cid:logo%2B1%40sender.test)}</style>a" + img,
			"link to it":       `<a href="cid:logo%2B1@sender.test">a</a>` + img,
			"left out":         "a<object>" + img + "</object>",
			"longer address":   `a<img src="cid:logo+1@Sender.test.more">`,
			"no text":          img,
		} {
			if formatted, err := formattedHTML(t.Context(), source, false, pictureID, draftID); CodeOf(err) != CodeUnsupported || formatted != "" {
				t.Errorf("%s: HTML = %q, %v, want %s", name, formatted, err, CodeUnsupported)
			}
		}
	})

	// A palette, transparency and a gray JPEG survive, and a decoder stops
	// with its context.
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
