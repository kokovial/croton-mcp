package bridge

import (
	"strings"
	"testing"
)

func TestRichReceipt(t *testing.T) {
	// Each source is rebuilt from the fixed elements, and the text converter
	// reads the rebuilt HTML as the same words in the same rows.
	t.Run("Rebuild", func(t *testing.T) {
		for _, tc := range []struct{ name, source, html, text string }{
			{"spans", `<table><tr><td colspan="2" rowspan=20>a<th colspan=" 2">b<td colspan=1 rowspan=21>c<td COLSPAN=020>d<td colspan="2" colspan="9">e</table>`,
				`<table><tbody><tr><td colspan="2" rowspan="20">a</td><th>b</th><td>c</td><td colspan="20">d</td><td colspan="2">e</td></tr></tbody></table>`, "a\tb\tc\td\te"},
			{"nested tables", `<table><tr><td><table><tr><td>Item<td>1</table><td>x</table>`,
				`<table><tbody><tr><td><table><tbody><tr><td>Item</td><td>1</td></tr></tbody></table></td><td>x</td></tr></tbody></table>`, "Item\t1\tx"},
			{"caption", `<table><tr><td>Item<td>5<caption>Order <table><tr><td>1</table></caption></table>`,
				`Order <table><tbody><tr><td>1</td></tr></tbody></table><table><tbody><tr><td>Item</td><td>5</td></tr></tbody></table>`, "Order\n1\nItem\t5"},
			{"preformatted line ends", "<pre>\n\n  a\n b</pre><pre><b>c</b></pre>", "<pre>\n\n  a\n b</pre><pre>\n<b>c</b></pre>", "\n  a\n b\nc"},
			{"escaped text", `<p title="t">&lt;b&gt; &amp;amp; "x"</p>`, `<p>&lt;b&gt; &amp;amp; &#34;x&#34;</p>`, `<b> &amp; "x"`},
			{"space controls", "<p>a&#13;b&#12;c&nbsp;d</p>", "<p>a b c d</p>", "a b c d"},
			{"misnested", "<b>a<p>b</b>c</p>", "<b>a</b><p><b>b</b>c</p>", "a\nbc"},
			{"removed elements", `<center><a href="https://link.test">Pay</a><hr><font color=red>now</font></center><!-- no --><title>T</title>`, "PaynowT", "PaynowT"},
			{"kept elements", "<h1>1</h1><h6>6</h6><ol><li>o</ol><div><strong>s</strong><em>e</em><i>i</i><br>t</div>",
				"<h1>1</h1><h6>6</h6><ol><li>o</li></ol><div><strong>s</strong><em>e</em><i>i</i><br>t</div>", "1\n6\n- o\nsei\nt"},
			{"left out", `a<iframe>1</iframe><noembed>2</noembed><noframes>3</noframes><textarea>4</textarea><select><option>5</select><object>6</object><svg><text>7</text></svg><math><mi>8</mi></math><template>9</template><noscript>0</noscript>b`, "ab", "ab"},
		} {
			formatted, err := formattedHTML(tc.source)
			if err != nil || formatted != tc.html {
				t.Errorf("%s: HTML = %q, %v, want %q", tc.name, formatted, err, tc.html)
				continue
			}
			if text, err := forwardHTML(formatted); err != nil || text != tc.text {
				t.Errorf("%s: text = %q, %v, want %q", tc.name, text, err, tc.text)
			}
		}
	})

	// Spaces, controls and characters without a glyph are no text, even where
	// the text converter adds a list marker, but any visible one is.
	t.Run("Visible", func(t *testing.T) {
		for _, source := range []string{"<p>&#8203;</p>", `<img src="x">&zwnj;&nbsp;&#847;&shy;&#65279;`, "<ul><li>&#8203;</ul>", "<pre>&#8205;</pre>", "&#12644;&#65039;&#10240;", "&#8203;<textarea>a</textarea>"} {
			if formatted, err := formattedHTML(source); CodeOf(err) != CodeUnsupported || formatted != "" {
				t.Errorf("%q: HTML = %q, %v, want %s", source, formatted, err, CodeUnsupported)
			}
		}
		if formatted, err := formattedHTML("<p>&#8203;€</p>"); err != nil || formatted != "<p>\u200b€</p>" {
			t.Errorf("visible text: HTML = %q, %v", formatted, err)
		}
	})

	// The size is that of the rebuilt HTML, which implied end tags and
	// misnested source can make far larger than the source.
	t.Run("Limit", func(t *testing.T) {
		fits := strings.Repeat("a", MaxForwardMIMEBytes)
		if formatted, err := formattedHTML(fits); err != nil || formatted != fits {
			t.Errorf("HTML at the limit: %d bytes, %v", len(formatted), err)
		}
		for name, source := range map[string]string{
			"one byte over": fits + "a",
			"end tags":      strings.Repeat("<p>", MaxForwardMIMEBytes/7+1) + "a",
		} {
			if formatted, err := formattedHTML(source); CodeOf(err) != CodeBoundsExceeded || formatted != "" {
				t.Errorf("%s: %d bytes, %v, want %s", name, len(formatted), err, CodeBoundsExceeded)
			}
		}
	})
}
