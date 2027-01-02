package bridge

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/net/html"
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
			{"markup as text", `<textarea><b title="</textarea>a<xmp><b>&amp;</xmp><!-- <b x> -->b`, `a&lt;b&gt;&amp;amp;b`, `a<b>&amp;b`},
			{"foreign elements", `<a href="#"><svg><style/><title/><a href="#"><text>1</a><![CDATA[<p>2]]></svg>a</a><font color=red><svg><text>3</font>b`, "ab", "ab"},
			{"after unclosed svg", "<svg><path><p>1</p><style><!-- .a{} </style><p>2</p><svg><path><font face=x>3", "<p>1</p><p>2</p>3", "1\n2\n3"},
			{"svg font", `1<svg><font id="f" style="color:red"/><style/></svg><p>2</p>`, "1<p>2</p>", "1\n2"},
			{"script in svg", "1<svg><foreignObject><div><script>if(i<n)a()</script></div></foreignObject></svg><p>2</p>", "1<p>2</p>", "1\n2"},
			{"page attributes", `<!DOCTYPE html><html lang="en"><head><title>T</title></head><body class="x"><p>1`, "<p>1</p>", "1"},
			{"open four times", "<p><b a=1><b a=2><b a=3><b a=4>1</p><p>2", "<p><b><b><b><b>1</b></b></b></b></p><p><b><b><b>2</b></b></b></p>", "1\n2"},
			{"open formatting", "<p><b class=x><u>a</p><p>b</u></b>c</p>", "<p><b>a</b></p><p><b>b</b>c</p>", "a\nbc"},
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

	// The parser copies formatting elements left open into every later block
	// and merges the attributes of repeated html and body tags. Few stay open
	// and with no attributes of the source, so the work stays in proportion.
	t.Run("Bounded", func(t *testing.T) {
		const blocks = 1000
		kinds := strings.Fields("a b big BODY code em Font html i nobr s small strike strong tt u")
		var open strings.Builder
		for i := range 400 {
			fmt.Fprintf(&open, "<%s%ccolor=%d a%d>", kinds[i%len(kinds)], " \t\r\n\f/"[i/len(kinds)%6], i, i)
		}
		attack := "<p>" + open.String() + "</p>" + strings.Repeat("<p>x", blocks)
		for name, source := range map[string]string{
			"open elements":    attack,
			"in foreign style": "<svg><style>" + attack,
			"after stale svg":  "<svg><p><style><!--</style>" + attack,
			"in an attribute":  `<textarea><p title="</textarea>` + attack + `">`,
		} {
			document, err := html.Parse(strings.NewReader(boundedHTML(source)))
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			nodes := 0
			for node := range document.Descendants() {
				nodes++
				if node.Data != "link" && len(node.Attr) > 1 {
					t.Fatalf("%s: a %s element keeps %d attributes", name, node.Data, len(node.Attr))
				}
			}
			// A paragraph, its text and three of each kind that may stay open.
			if limit := blocks*(2+3*len(kinds)) + 1000; nodes > limit {
				t.Errorf("%s: %d nodes, want at most %d", name, nodes, limit)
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
