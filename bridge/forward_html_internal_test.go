package bridge

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// endingContext is canceled once its error has been checked checks times.
type endingContext struct {
	context.Context
	checks int
}

func (ctx *endingContext) Err() error {
	if ctx.checks == 0 {
		return context.Canceled
	}
	ctx.checks--
	return nil
}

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
			{"markup as text", `<textarea><b title="</textarea>a<xmp><b class="x">&amp;</xmp><!-- <b x> -->b`, `a&lt;b class=&#34;x&#34;&gt;&amp;amp;b`, `a<b class="x">&amp;b`},
			{"foreign elements", `<a href="#"><svg><style/><title/><a href="#"><text>1</a><![CDATA[<p>2]]></svg>a</a><font color=red><svg><text>3</font>b`, "ab", "ab"},
			{"after unclosed svg", "<svg><path><p>1</p><style><!-- .a{} </style><p>2</p><svg><path><font face=x>3", "<p>1</p><p>2</p>3", "1\n2\n3"},
			{"svg font", `1<svg><font id="f" style="color:red"/><style/></svg><p>2</p>`, "1<p>2</p>", "1\n2"},
			{"script in svg", "1<svg><foreignObject><div><script>if(i<n)a()</script></div></foreignObject></svg><p>2</p>", "1<p>2</p>", "1\n2"},
			{"page attributes", `<!DOCTYPE html><html lang="en"><head><title>T</title></head><body class="x"><p>1`, "<p>1</p>", "1"},
			{"open four times", "<p><b a=1><b a=2><b a=3><b a=4>1</p><p>2", "<p><b><b><b><b>1</b></b></b></b></p><p><b><b><b><b>2</b></b></b></b></p>", "1\n2"},
			{"open formatting", "<p><b class=x><u>a</p><p>b</u></b>c</p>", "<p><b>a</b></p><p><b>b</b>c</p>", "a\nbc"},
			{"left out", `a<iframe>1</iframe><noembed>2</noembed><noframes>3</noframes><textarea>4</textarea><select><option>5</select><object>6</object><svg><text>7</text></svg><math><mi>8</mi></math><template>9</template><noscript>0</noscript>b`, "ab", "ab"},
		} {
			formatted, err := formattedHTML(t.Context(), tc.source)
			if err != nil || formatted != tc.html {
				t.Errorf("%s: HTML = %q, %v, want %q", tc.name, formatted, err, tc.html)
				continue
			}
			if text, err := forwardHTML(formatted); err != nil || text != tc.text {
				t.Errorf("%s: text = %q, %v, want %q", tc.name, text, err, tc.text)
			}
		}
	})

	// The parser copies formatting elements left open into every later block,
	// and goes through the attributes of html and body at each such tag. The
	// blocks are in an omitted object, so the limit on the rebuilt HTML never
	// refuses them. Ordinary nested mail is far below the limit, as a table
	// cell starts afresh.
	t.Run("Work", func(t *testing.T) {
		var attributes strings.Builder
		for i := range 400 {
			fmt.Fprintf(&attributes, " a%d", i)
		}
		open := "<p>" + strings.Repeat("<b><big><code><em><font><i><s><small><strike><strong><tt><u>", 3) + "</p>"
		for name, source := range map[string]string{
			"open elements":   "a<object>" + open + strings.Repeat("<p>x", 20_000),
			"attributes":      "a<object><p><b" + attributes.String() + "></p>" + strings.Repeat("<p>x", 2000),
			"body attributes": "<body" + attributes.String() + ">" + strings.Repeat("<body b>", 2000) + "a",
			"html attributes": "<html" + attributes.String() + ">" + strings.Repeat("<html b>", 2000) + "a",
		} {
			if formatted, err := formattedHTML(t.Context(), source); CodeOf(err) != CodeBoundsExceeded || formatted != "" {
				t.Errorf("%s: %d bytes, %v, want %s", name, len(formatted), err, CodeBoundsExceeded)
			}
		}

		font := `<font face="Arial" size="2" color="#333333" style="margin:0">`
		source := strings.Repeat("<table><tr><td>"+font+"<b>", 12) + "<table>" +
			strings.Repeat("<tr><td>"+font+`Item</font><td><b>5</b>`, 2000) + "</table>"
		if formatted, err := formattedHTML(t.Context(), source); err != nil || strings.Count(formatted, "<td>Item</td><td><b>5</b></td>") != 2000 {
			t.Errorf("ordinary mail: %d bytes, %v", len(formatted), err)
		}
	})

	t.Run("Canceled", func(t *testing.T) {
		ctx := &endingContext{Context: t.Context(), checks: 3}
		if formatted, err := formattedHTML(ctx, "a<p>b<p>c<p>d<p>e"); CodeOf(err) != CodeOperationCanceled || formatted != "" {
			t.Errorf("HTML = %q, %v, want %s", formatted, err, CodeOperationCanceled)
		}
	})

	// Spaces, controls and characters without a glyph are no text, even where
	// the text converter adds a list marker, but any visible one is.
	t.Run("Visible", func(t *testing.T) {
		for _, source := range []string{"<p>&#8203;</p>", `<img src="x">&zwnj;&nbsp;&#847;&shy;&#65279;`, "<ul><li>&#8203;</ul>", "<pre>&#8205;</pre>", "&#12644;&#65039;&#10240;", "&#8203;<textarea>a</textarea>", `<svg><font data-note="face=x">a</font></svg>`} {
			if formatted, err := formattedHTML(t.Context(), source); CodeOf(err) != CodeUnsupported || formatted != "" {
				t.Errorf("%q: HTML = %q, %v, want %s", source, formatted, err, CodeUnsupported)
			}
		}
		if formatted, err := formattedHTML(t.Context(), "<p>&#8203;€</p>"); err != nil || formatted != "<p>\u200b€</p>" {
			t.Errorf("visible text: HTML = %q, %v", formatted, err)
		}
	})

	// The size is that of the rebuilt HTML, which implied end tags and
	// misnested source can make far larger than the source.
	t.Run("Limit", func(t *testing.T) {
		fits := strings.Repeat("a", MaxForwardMIMEBytes)
		if formatted, err := formattedHTML(t.Context(), fits); err != nil || formatted != fits {
			t.Errorf("HTML at the limit: %d bytes, %v", len(formatted), err)
		}
		for name, source := range map[string]string{
			"one byte over": fits + "a",
			"end tags":      strings.Repeat("<p>", MaxForwardMIMEBytes/7+1) + "a",
		} {
			if formatted, err := formattedHTML(t.Context(), source); CodeOf(err) != CodeBoundsExceeded || formatted != "" {
				t.Errorf("%s: %d bytes, %v, want %s", name, len(formatted), err, CodeBoundsExceeded)
			}
		}
	})
}
