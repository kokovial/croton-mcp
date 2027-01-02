package bridge

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kokovial/croton-mcp/internal/testkit"
)

// endingContext ends with err once its error has been checked checks times.
type endingContext struct {
	context.Context
	checks int
	err    error
}

func (ctx *endingContext) Err() error {
	if ctx.checks == 0 {
		return ctx.err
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
			formatted, err := formattedHTML(t.Context(), tc.source, false, "", "")
			if err != nil || formatted != tc.html {
				t.Errorf("%s: HTML = %q, %v, want %q", tc.name, formatted, err, tc.html)
				continue
			}
			if text, err := forwardHTML(t.Context(), formatted, false); err != nil || text != tc.text {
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
			if formatted, err := formattedHTML(t.Context(), source, false, "", ""); CodeOf(err) != CodeBoundsExceeded || formatted != "" {
				t.Errorf("%s: %d bytes, %v, want %s", name, len(formatted), err, CodeBoundsExceeded)
			}
		}

		font := `<font face="Arial" size="2" color="#333333" style="margin:0">`
		source := strings.Repeat("<table><tr><td>"+font+"<b>", 12) + "<table>" +
			strings.Repeat("<tr><td>"+font+`Item</font><td><b>5</b>`, 2000) + "</table>"
		if formatted, err := formattedHTML(t.Context(), source, false, "", ""); err != nil || strings.Count(formatted, "<td>Item</td><td><b>5</b></td>") != 2000 {
			t.Errorf("ordinary mail: %d bytes, %v", len(formatted), err)
		}
	})

	t.Run("Canceled", func(t *testing.T) {
		ctx := &endingContext{Context: t.Context(), checks: 3, err: context.Canceled}
		if formatted, err := formattedHTML(ctx, "a<p>b<p>c<p>d<p>e", false, "", ""); CodeOf(err) != CodeOperationCanceled || formatted != "" {
			t.Errorf("HTML = %q, %v, want %s", formatted, err, CodeOperationCanceled)
		}
	})

	// Spaces, controls and characters without a glyph are no text, even where
	// the text converter adds a list marker, but any visible one is.
	t.Run("Visible", func(t *testing.T) {
		for _, source := range []string{"<p>&#8203;</p>", `<img src="x">&zwnj;&nbsp;&#847;&shy;&#65279;`, "<ul><li>&#8203;</ul>", "<pre>&#8205;</pre>", "&#12644;&#65039;&#10240;", "&#8203;<textarea>a</textarea>", `<svg><font data-note="face=x">a</font></svg>`} {
			if formatted, err := formattedHTML(t.Context(), source, false, "", ""); CodeOf(err) != CodeUnsupported || formatted != "" {
				t.Errorf("%q: HTML = %q, %v, want %s", source, formatted, err, CodeUnsupported)
			}
		}
		if formatted, err := formattedHTML(t.Context(), "<p>&#8203;€</p>", false, "", ""); err != nil || formatted != "<p>\u200b€</p>" {
			t.Errorf("visible text: HTML = %q, %v", formatted, err)
		}
	})

	// The size is that of the rebuilt HTML, which implied end tags and
	// misnested source can make far larger than the source.
	t.Run("Limit", func(t *testing.T) {
		fits := strings.Repeat("a", MaxForwardMIMEBytes)
		if formatted, err := formattedHTML(t.Context(), fits, false, "", ""); err != nil || formatted != fits {
			t.Errorf("HTML at the limit: %d bytes, %v", len(formatted), err)
		}
		for name, source := range map[string]string{
			"one byte over": fits + "a",
			"end tags":      strings.Repeat("<p>", MaxForwardMIMEBytes/7+1) + "a",
		} {
			if formatted, err := formattedHTML(t.Context(), source, false, "", ""); CodeOf(err) != CodeBoundsExceeded || formatted != "" {
				t.Errorf("%s: %d bytes, %v, want %s", name, len(formatted), err, CodeBoundsExceeded)
			}
		}
	})
}

// TestRichLinks covers which anchors linkAddress lets formattedHTML keep.
func TestRichLinks(t *testing.T) {
	// Each kept link shows its exact address as its only attribute and after
	// its caption, in both versions.
	t.Run("Keep", func(t *testing.T) {
		longest := "https://link.test/" + strings.Repeat("a", 2048-len("https://link.test/"))
		for _, tc := range []struct{ name, source, html, text string }{
			{"host alone", `<a href="https://link.test">Shop</a>.`, `<a href="https://link.test">Shop</a> [https://link.test].`, "Shop [https://link.test]."},
			{"root", `<a href="https://news.link.test./a">Shop</a>`, `<a href="https://news.link.test./a">Shop</a> [https://news.link.test./a]`, "Shop [https://news.link.test./a]"},
			{"case", `<A HREF="HTTPS://Link.TEST/A">Shop</A>`, `<a href="HTTPS://Link.TEST/A">Shop</a> [HTTPS://Link.TEST/A]`, "Shop [HTTPS://Link.TEST/A]"},
			{"markup in the path", `<a href='https://link.test/"&gt;&lt;b&gt;&amp;amp;@:'>Shop</a>`,
				`<a href="https://link.test/&#34;&gt;&lt;b&gt;&amp;amp;@:">Shop</a> [` + "\u2066https://link.test/&#34;&gt;&lt;b&gt;&amp;amp;@:\u2069]", "Shop [\u2066https://link.test/\"><b>&amp;@:\u2069]"},
			{"escapes", `<a href="https://link.test/%20%c3%A9%3F%2e">Shop</a>`, `<a href="https://link.test/%20%c3%A9%3F%2e">Shop</a> [https://link.test/%20%c3%A9%3F%2e]`, "Shop [https://link.test/%20%c3%A9%3F%2e]"},
			{"escaped text", `<a href="https://link.test/%E2%82%85%C2%A0%E9">Shop</a>`, `<a href="https://link.test/%E2%82%85%C2%A0%E9">Shop</a> [https://link.test/%E2%82%85%C2%A0%E9]`, "Shop [https://link.test/%E2%82%85%C2%A0%E9]"},
			{"right to left", `<a href="https://link.test/a/">חנות</a>`, "<a href=\"https://link.test/a/\">חנות</a> [\u2066https://link.test/a/\u2069]", "חנות [\u2066https://link.test/a/\u2069]"},
			{"right to left bracket", `<a href="https://link.test/a]b">חנות</a>`, "<a href=\"https://link.test/a]b\">חנות</a> [\u2066https://link.test/a]b\u2069]", "חנות [\u2066https://link.test/a]b\u2069]"},
			{"longest", `<a href="` + longest + `">Shop</a>`, `<a href="` + longest + `">Shop</a> [` + longest + `]`, "Shop [" + longest + "]"},
			{"caption", "<a href=https://link.test/a style=color:red><!--[if mso]><v:rect><![endif]-->\n<strong>Shop <em>n<b>o</b>w</em></strong><i>!</i> </a>",
				"<a href=\"https://link.test/a\">\n<strong>Shop <em>n<b>o</b>w</em></strong><i>!</i> </a> [https://link.test/a]", "Shop now! [https://link.test/a]"},
			{"preformatted", "<pre><a href=https://link.test/a>a\n b</a></pre>", "<pre>\n<a href=\"https://link.test/a\">a\n b</a> [https://link.test/a]</pre>", "a\n b [https://link.test/a]"},
			{"in a refused link", `<a href="https://link.test/a"><table><tr><td><a href="https://link.test/b">Shop</a></table></a>`,
				`<table><tbody><tr><td><a href="https://link.test/b">Shop</a> [https://link.test/b]</td></tr></tbody></table>`, "Shop [https://link.test/b]"},
		} {
			formatted, err := formattedHTML(t.Context(), tc.source, true, "", "")
			if err != nil || formatted != tc.html {
				t.Errorf("%s: HTML = %q, %v, want %q", tc.name, formatted, err, tc.html)
				continue
			}
			if text, err := forwardHTML(t.Context(), formatted, false); err != nil || text != tc.text {
				t.Errorf("%s: text = %q, %v, want %q", tc.name, text, err, tc.text)
			}
		}
	})

	t.Run("Address", func(t *testing.T) {
		for _, address := range []string{
			"", "https://", "https:link.test/a", "https:/link.test/a", "https:///link.test/a", " https://link.test/a", "https://link.test/a ", "https://link.test/a b",
			"https://localhost/a", "https://localhost./a", "https://link.test../a", "https://192.0.2.1./a", "https://.test/a", "https://-link.test/a", "https://li_nk.test/a", "https://192.0.2.1/a", "https://[2001:db8::1]/a", "https://192.0.2.0x1/a",
			"https://l%69nk.test/a", "https://@link.test/a", "https://link.test:/a", "https://link.test/a?", "https://link.test/a#", "https://link.test?a", "https://link.test#a",
			`https://link.test/a\b`, `https://link.test\a`, "https://link.test/é", "https://link。test/a", "https://link.test/a\x7f", "https://link.test/a\u202e",
			"https://link.test/%", "https://link.test/%2", "https://link.test/%zz", "https://link.test/%+1", "https://link.test/%2f", "https://link.test/%5C", "https://link.test/%25", "https://link.test/%00", "https://link.test/%7F", "https://link.test/%C2%85a", "https://link.test/%c2%9f", "https://link.test/%85",
			"https://link.test/" + strings.Repeat("a", 2049-len("https://link.test/")),
		} {
			if plainHTTPS(address) {
				t.Errorf("%q would be kept", address)
			}
		}
	})

	// The parser keeps only the first of two href attributes.
	t.Run("Two addresses", func(t *testing.T) {
		const address = "https://link.test/a"
		for _, attributes := range []string{
			`href="` + address + `" href="https://other.test/"`,
			`href="` + address + `"href='` + address + `'`,
			"id=1 HREF=" + address + " title='a>b' hReF",
			"title='" + strings.Repeat(">", 9000) + "' href=" + address + "\n/\thref =\"\"/",
		} {
			if formatted, err := formattedHTML(t.Context(), "<a "+attributes+">Shop</a>", true, "", ""); err != nil || formatted != "Shop" {
				t.Errorf("%.80q: HTML = %q, %v", attributes, formatted, err)
			}
		}
		for _, attributes := range []string{
			`href="` + address + `" title="a href=b" data-href=c xhref`,
			`title=' href="b" ' href=` + address,
		} {
			source := "<a href=x href=y>1</a><a " + attributes + ">Shop</a><a href=x href=y>2</a>"
			want := `1<a href="` + address + `">Shop</a> [` + address + `]2`
			if formatted, err := formattedHTML(t.Context(), source, true, "", ""); err != nil || formatted != want {
				t.Errorf("%q: HTML = %q, %v, want %q", attributes, formatted, err, want)
			}
		}
	})

	// A link stays nowhere if a block, a table cell or another anchor closes its
	// anchor first, even where the parser leaves only anchors with text.
	t.Run("Split", func(t *testing.T) {
		const link = `<a href="https://link.test/a">`
		for _, tc := range []struct{ source, html string }{
			{"<p>" + link + "Order <div>details</div></a></p>", "<p>Order </p><div>details</div><p></p>"},
			{"<p>" + link + "Order <div></div></a></p>", "<p>Order </p><div></div><p></p>"},
			{"<p>" + link + "Order<hr></a></p>", "<p>Order</p><p></p>"},
			// An end tag that closes no paragraph inserts an empty one.
			{"<p>" + link + "Order</p></p></a>", "<p>Order</p><p></p>"},
			{"<p>" + link + "Order</p> <!-- > --></P ></a>", "<p>Order</p> <p></p>"},
			{"<div>" + link + "Order</div></p></a>", "<div>Order</div><p></p>"},
			{"<p>" + link + "Order</p></body></p></a>", "<p>Order</p><p></p>"},
			{"<!DOCTYPE html><div><p></p><table><td>" + link + "Order</td></p></a></table></div>", "<div><p></p><p></p><table><tbody><tr><td>Order</td></tr></tbody></table></div>"},
			{"<p><table><td>" + link + "Order</td></p></a></table>", "<p><p></p><table><tbody><tr><td>Order</td></tr></tbody></table></p>"},
			{"<!DOCTYPE html><p>" + link + "Order<table><tr><td>details</table></a>", "<p>Order</p><table><tbody><tr><td>details</td></tr></tbody></table>"},
			{"<table>" + link + "Order<td>details</td></a></table>", "Order<table><tbody><tr><td>details</td></tr></tbody></table>"},
			{"<div>" + link + "<b>Order</b><div>details</a></div></div>", "<div><b>Order</b><div>details</div></div>"},
			{"<p>" + link + "Order</p> and <p>details</a></p>", "<p>Order</p> and <p>details</p>"},
			{"<nobr>" + link + "Order<nobr>details</a>", "Orderdetails"},
			{"<table><td>" + link + "Order</td><td>details</a></table>", "<table><tbody><tr><td>Order</td><td>details</td></tr></tbody></table>"},
			{"<table><td>" + link + "Order</table>details</a>", "<table><tbody><tr><td>Order</td></tr></tbody></table>details"},
			{"<table><td>" + link + "Order</td></tr><!-- > --><tr><td><b>de</b>tails</td></tr></table></A >", "<table><tbody><tr><td>Order</td></tr><tr><td><b>de</b>tails</td></tr></tbody></table>"},
			{"<table><td>" + link + "Order</td><td><a name=x></a></td></table></a>", "<table><tbody><tr><td>Order</td><td></td></tr></tbody></table>"},
			{"<table><td>" + link + "Order</td><td><a name=x>details</td></table></a>", "<table><tbody><tr><td>Order</td><td>details</td></tr></tbody></table>"},
			{link + "Order<a name=x></a> details</a>", "Order details"},
			{"<table><td>" + link + "Order</td><td>" + link + "now</a></table>", "<table><tbody><tr><td>Order</td><td>" + link + "now</a> [https://link.test/a]</td></tr></tbody></table>"},
			{"<table><td>" + link + "Order</td><td>details</table>", "<table><tbody><tr><td>Order</td><td>details</td></tr></tbody></table>"},
			{link + "<b>Order" + link + "now</a>", "<b>Order</b><b>" + link + "now</a> [https://link.test/a]</b>"},
			{"<p>" + link + "Order</p></div>", "<p>Order</p>"},
			// These links end with their own caption, however they are nested.
			{"<p>" + link + "Order</p></A>", "<p>" + link + "Order</a> [https://link.test/a]</p>"},
			{"<p>" + link + "Order</p></a >", "<p>" + link + "Order</a> [https://link.test/a]</p>"},
			{"<p>" + link + "Order</p>\n<!-- > --></a\n title='>'>", "<p>" + link + "Order</a> [https://link.test/a]</p>\n"},
			{"<table><td>" + link + "Order</td></a/></table>", "<table><tbody><tr><td>" + link + "Order</a> [https://link.test/a]</td></tr></tbody></table>"},
			{"<font>" + link + "Order</font></a>", link + "Order</a> [https://link.test/a]"},
			{"<p><font>" + link + "Order</font> </p></a>", "<p>" + link + "Order</a> [https://link.test/a] </p>"},
		} {
			if formatted, err := formattedHTML(t.Context(), tc.source, true, "", ""); err != nil || formatted != tc.html {
				t.Errorf("%q: HTML = %q, %v, want %q", tc.source, formatted, err, tc.html)
			}
		}
	})

	// A control is accepted only in an href, which it costs its link.
	t.Run("Controls", func(t *testing.T) {
		for _, control := range []string{"\x00", "\x1b", "\r", "\x7f", "\u0085"} {
			for _, attributes := range []string{
				`title=a href="https://link.test/a` + control + `b"`,
				`href="https://link.test/a" title='>'href = '` + control + `' / HREF="x` + control + `y"href`,
			} {
				if formatted, err := formattedHTML(t.Context(), "<p><a "+attributes+">Shop</a></p>", true, "", ""); err != nil || formatted != "<p>Shop</p>" {
					t.Errorf("%q: HTML = %q, %v", attributes, formatted, err)
				}
			}
			for _, source := range []string{
				`<a href="https://link.test/` + control + `">Shop` + control + "</a>",
				`<a title="` + control + `" href="https://link.test/">Shop</a>`,
				`<a href=x href=y data-href="` + control + `">Shop</a>`,
				`<p title="` + control + `">Shop</p>`,
				"<!--<a href=" + control + ">-->Shop",
			} {
				if formatted, err := formattedHTML(t.Context(), source, true, "", ""); CodeOf(err) != CodeUnsupported {
					t.Errorf("%q: HTML = %q, %v, want unsupported", source, formatted, err)
				}
			}
		}
	})

	// No text before an address can turn it around. Without keepLinks, text
	// stays as it is.
	t.Run("Direction", func(t *testing.T) {
		const controls = "\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069"
		source := "Your " + controls + `<a href="https://link.test/a">bank.test&#x202e;` + controls + "</a>"
		for keepLinks, want := range map[bool]string{
			false: "Your " + controls + "bank.test\u202e" + controls,
			true:  `Your <a href="https://link.test/a">bank.test</a> [https://link.test/a]`,
		} {
			if formatted, err := formattedHTML(t.Context(), source, keepLinks, "", ""); err != nil || formatted != want {
				t.Errorf("keepLinks %t: HTML = %q, %v, want %q", keepLinks, formatted, err, want)
			}
		}
	})

	// A repeated href that the parser drops does not count as its work, here
	// 62 for each of the last tags.
	t.Run("Work", func(t *testing.T) {
		source := "<a href=x href=y>Shop"
		for size := range 30 {
			source += fmt.Sprintf("<font size=%d>", size)
		}
		source += strings.Repeat("</x>", maxParseWork/62-50)
		for _, keepLinks := range []bool{false, true} {
			if formatted, err := formattedHTML(t.Context(), source, keepLinks, "", ""); err != nil || formatted != "Shop" {
				t.Errorf("keepLinks %t: HTML = %q, %v", keepLinks, formatted, err)
			}
		}

		// The search for a link's anchor among the open elements counts too, but
		// not at the link's own end tag.
		divs, tags := strings.Repeat("<div>", 480), strings.Repeat("</x>", 50_000)
		for _, source := range []string{
			divs + `<table><tr><td><a href="https://link.test/a">Shop</td>` + tags,
			`<a href="https://link.test/a">` + strings.Repeat("<b>", 480) + "Shop" + tags,
		} {
			if _, err := formattedHTML(t.Context(), source, false, "", ""); err != nil {
				t.Errorf("%.40q without keepLinks: %v", source, err)
			}
			if formatted, err := formattedHTML(t.Context(), source, true, "", ""); CodeOf(err) != CodeBoundsExceeded {
				t.Errorf("%.40q: %d bytes, %v, want bounds_exceeded", source, len(formatted), err)
			}
		}
		// Each search here goes through 485 open elements, and the one after the
		// last tag counts as well. The anchor itself adds 2.
		last := (maxParseWork - 2) / 485
		for tags, code := range map[int]string{last - 1: "", last: CodeBoundsExceeded} {
			source := divs + `<table><tr><td><a href="https://link.test/a">Shop</td>` + strings.Repeat("</x>", tags)
			if formatted, err := formattedHTML(t.Context(), source, true, "", ""); CodeOf(err) != code {
				t.Errorf("%d end tags: %d bytes, %v, want code %q", tags, len(formatted), err, code)
			}
		}
		links := strings.Repeat(`<a href="https://link.test/a">Shop</a>`, 3000)
		if formatted, err := formattedHTML(t.Context(), divs+links, true, "", ""); err != nil || strings.Count(formatted, "<a ") != 3000 {
			t.Errorf("nested links: %d bytes, %v", len(formatted), err)
		}
	})

	// A caption with no visible text, or with any other element, is all that
	// stays of its link.
	t.Run("Caption", func(t *testing.T) {
		for _, tc := range []struct{ caption, html string }{
			{"", ""},
			{" &#8203;&nbsp;", " \u200b "},
			{`<img src="x" alt="Shop">`, ""},
			{`<img src="x">Shop`, "Shop"},
			{"<span>Shop</span>", "Shop"},
			{"<b><u>Shop</u></b>", "<b>Shop</b>"},
			{"Shop<br>now", "Shop<br>now"},
			{"<p>Shop</p>", "<p>Shop</p>"},
			{"<table><tr><td>Shop</table>", "<table><tbody><tr><td>Shop</td></tr></tbody></table>"},
			{"Shop<svg><text>a</text></svg>", "Shop"},
			{"Shop<style>a{}</style>", "Shop"},
		} {
			formatted, err := formattedHTML(t.Context(), `1<a href="https://link.test/a">`+tc.caption+"</a>", true, "", "")
			if err != nil || formatted != "1"+tc.html {
				t.Errorf("%q: HTML = %q, %v, want %q", tc.caption, formatted, err, "1"+tc.html)
			}
		}
	})
}

func TestHTMLParseLimit(t *testing.T) {
	heavy := func(blocks int) string {
		var source strings.Builder
		source.WriteString(`<p><a href="https://sender.test/">Pay</a></p><p>`)
		for i := range 200 {
			fmt.Fprintf(&source, `<font size="%d">`, i)
		}
		return source.String() + "</p>" + strings.Repeat("<p>", blocks)
	}

	// A second parse lists the links of a cut section.
	t.Run("CutLinks", func(t *testing.T) {
		blocks := sort.Search(1<<12, func(blocks int) bool {
			_, truncated, _, _, err := htmlText(t.Context(), heavy(blocks), 1<<20, false)
			if err != nil {
				t.Fatal(err)
			}
			return truncated
		}) - 1
		text, truncated, links, status, err := htmlText(t.Context(), heavy(blocks), 1<<20, true)
		if err != nil || text != "Pay" || truncated || len(links) != 0 || status != LinkStatusPartial {
			t.Errorf("%d blocks: text = %q, truncated %t, links %v %s, %v", blocks, text, truncated, links, status, err)
		}
	})

	t.Run("Cancel", func(t *testing.T) {
		server, adapter := startReadPool(t, BoundsPatch{MaxBodyBytes: Int(1 << 20)}, testkit.StatefulOptions{Mailboxes: []testkit.MailboxSeed{{Name: "INBOX", Messages: []testkit.MessageSeed{
			{Body: "Subject: Heavy\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + strings.Repeat("<p>", 250_000) + heavy(15_000)},
		}}}})
		// A read releases the gate after its last fetch and before parsing.
		released := func() {}
		adapter.AuditGate(func(GateTiming) { released() })
		page, err := adapter.SearchMailPage(t.Context(), SearchQuery{Mailbox: "INBOX"})
		if err != nil || len(page.Messages) != 1 {
			t.Fatalf("search = %+v, %v, want one message", page, err)
		}

		canceled, cancel := context.WithCancel(t.Context())
		defer cancel()
		budgeted := WithReadBudget(t.Context(), time.Now(), time.Minute, 2*time.Second, func() bool { return true })
		budget := budgeted.Value(readBudgetKey{}).(*readBudget)
		for _, tc := range []struct {
			code string
			ctx  context.Context
			end  func()
		}{
			{CodeOperationCanceled, canceled, func() {
				go func() {
					stacks := make([]byte, 1<<20)
					for t.Context().Err() == nil && !bytes.Contains(stacks[:runtime.Stack(stacks, true)], []byte("bridge.parseHTML(")) {
						runtime.Gosched()
					}
					cancel()
				}()
			}},
			{CodeCommandTimedOut, budgeted, func() { time.Sleep(time.Until(budget.execution) - 20*time.Millisecond) }},
		} {
			before := len(server.Commands())
			released = tc.end
			if message, err := adapter.GetMessage(tc.ctx, page.Messages[0].ID); CodeOf(err) != tc.code || message.Headers.Subject != "" {
				t.Errorf("message = %+v, %v, want %s", message.Headers, err, tc.code)
			}
			if !slices.ContainsFunc(server.Commands()[before:], func(command testkit.Command) bool {
				return strings.Contains(command.Raw, "BODY.PEEK[1]")
			}) {
				t.Errorf("%s: the read ended before its body was fetched", tc.code)
			}
		}

		for code, end := range map[string]error{CodeOperationCanceled: context.Canceled, CodeCommandTimedOut: context.DeadlineExceeded} {
			// The first parse reads twice and then the end.
			ctx := &endingContext{Context: t.Context(), checks: 3, err: end}
			if text, _, _, _, err := htmlText(ctx, "<p>a</p>", 100, true); CodeOf(err) != code || text != "" {
				t.Errorf("second parse: text = %q, %v, want %s", text, err, code)
			}

			ctx = &endingContext{Context: t.Context(), checks: 100, err: end}
			if text, err := forwardHTML(ctx, heavy(15_000), false); CodeOf(err) != code || text != "" {
				t.Errorf("conversion: %d bytes, %v, want %s", len(text), err, code)
			}
		}
	})
}
