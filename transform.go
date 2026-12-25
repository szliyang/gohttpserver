package main

// Changelog: 20261218-1555 automatic rendering: markdown and code files are returned as HTML when opened in a browser (see docs/20261218-1550 - done - 文件自动转译设计.md)
// Changelog: 20261221-1500 csv and tsv files render as a table, first 1000 rows, one text color per column (renderCSV)
// Changelog: 20261221-1519 json files are pretty-printed, and object keys get one color per nesting level (renderJSON); invalid json falls back to code highlighting

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/alecthomas/chroma/v2/styles"
	"github.com/go-yaml/yaml"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"golang.org/x/text/encoding/simplifiedchinese"
	xunicode "golang.org/x/text/encoding/unicode"
	xtransform "golang.org/x/text/transform"
)

// transformVersion is part of the cache key. Bump it when the rendered output changes.
// Changelog: 20261218-1625 bumped to 2: the code page padding changed, so browsers must not reuse the cached 304 pages
// Changelog: 20261221-1610 bumped to 3: UTF-16 decoding and csv tab sniffing change the output for the same file, so old ETags must not revalidate to 304
// Changelog: 20261221-1640 bumped to 4: code pages are centered, so cached 304 pages must not be reused
// Changelog: 20261221-1519 bumped to 5: json files are rendered as pretty-printed, level-colored keys instead of plain code
const transformVersion = "5"

const (
	defaultTransformCacheSize = 10
	defaultTransformMaxSize   = 2 << 20
)

// transformMaxSize and transformCache are package-level so every mount shares one budget.
var (
	transformMaxSize int64 = defaultTransformMaxSize
	transformCache         = newLRUCache(defaultTransformCacheSize)
)

type transformKind int

const (
	transformNone transformKind = iota
	transformMarkdown
	transformCode
	transformCSV
	transformJSON // Changelog: 20261221-1519 json files get their own kind so they can be pretty-printed
)

// transformExts lists the extensions that are rendered. html and svg are
// deliberately absent: they already render in the browser.
var transformExts = map[string]transformKind{
	"md":       transformMarkdown,
	"markdown": transformMarkdown,
	"js":       transformCode,
	"mjs":      transformCode,
	"cjs":      transformCode,
	"jsx":      transformCode,
	"ts":       transformCode,
	"tsx":      transformCode,
	"go":       transformCode,
	"py":       transformCode,
	"java":     transformCode,
	"c":        transformCode,
	"h":        transformCode,
	"cc":       transformCode,
	"cpp":      transformCode,
	"hpp":      transformCode,
	"rs":       transformCode,
	"rb":       transformCode,
	"php":      transformCode,
	"sh":       transformCode,
	"json":     transformJSON, // Changelog: 20261221-1519 was transformCode
	"css":      transformCode,
	"sql":      transformCode,
	"toml":     transformCode,
	"yaml":     transformCode,
	"yml":      transformCode,
	"bat":      transformCode, // Changelog: 20261221-1630 bat, cmd and ps1 scripts are shown as highlighted code instead of downloaded (.bat is typed as a program)
	"cmd":      transformCode,
	"ps1":      transformCode,
	"csv":      transformCSV,
	"tsv":      transformCSV,
}

// transformKindFor returns how a file name is rendered, or transformNone.
// The folder config file is never rendered: it is read through the config path.
func transformKindFor(name string) transformKind {
	if name == YAMLCONF {
		return transformNone
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	return transformExts[ext]
}

// markdownEngine uses GFM tables, task lists and heading ids. Raw HTML is not
// enabled, so goldmark drops it; markdownPolicy is the second layer.
var markdownEngine = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
)

var markdownPolicy = newMarkdownPolicy()

func newMarkdownPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowAttrs("class").Globally()
	p.AllowAttrs("id").OnElements("h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowElements("input")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")
	p.AllowAttrs("align").OnElements("th", "td")
	return p
}

// Changelog: 20261218-1555 the markdown and code page styles are the embedded github-markdown.css plus the chroma stylesheet
var markdownCSS = assetsContent("assets/css/github-markdown.css")

// Changelog: 20261218-1620 TOC sidebar, toolbar with the back-to-parent icon, and dark mode for the rendered pages
const transformBaseCSS = `
body { margin: 0; background: #fff; color: #1f2328; }
.markdown-page { box-sizing: border-box; max-width: 980px; margin: 0 auto; padding: 32px 16px; }
.markdown-body h1, .markdown-body h2, .markdown-body h3, .markdown-body h4 { scroll-margin-top: 24px; }
/* Changelog: 20261221-1640 code pages are centered with the same 980px width as markdown pages */
.code-page { box-sizing: border-box; max-width: 980px; margin: 0 auto; padding: 56px 16px 16px; } /* top padding keeps the toolbar (top 14px, 30px tall) off the code */
.code-page pre { overflow: auto; font-size: 13px; line-height: 1.5; }

body.has-toc { margin-left: 260px; }
body.has-toc.toc-collapsed { margin-left: 0; }
.toc { position: fixed; top: 0; left: 0; bottom: 0; width: 260px; overflow-y: auto; box-sizing: border-box; padding: 24px 14px 40px 18px; border-right: 1px solid #d0d7de; background: #fff; font-size: 13px; z-index: 9998; }
body.toc-collapsed .toc { display: none; }
.toc-title { font-weight: 600; font-size: 12px; text-transform: uppercase; letter-spacing: .05em; color: #656d76; margin: 0 0 12px 8px; }
.toc ul { list-style: none; margin: 0; padding: 0; }
.toc a { display: block; padding: 5px 8px; border-radius: 6px; color: inherit; text-decoration: none; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; opacity: .8; }
.toc a:hover { background: rgba(175,184,193,.2); opacity: 1; }
.toc a.active { background: rgba(9,105,218,.1); color: #0969da; font-weight: 600; opacity: 1; }
.toc .toc-h1 a { padding-left: 8px; font-weight: 600; }
.toc .toc-h2 a { padding-left: 18px; }
.toc .toc-h3 a { padding-left: 30px; font-size: 12.5px; }
.toc .toc-h4 a { padding-left: 42px; font-size: 12px; }

.toolbar { position: fixed; top: 14px; right: 18px; z-index: 9999; display: flex; align-items: center; gap: 8px; }
.btn { display: inline-flex; align-items: center; justify-content: center; height: 28px; padding: 0 12px; font: 12px/1 -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; border: 1px solid #d0d7de; border-radius: 6px; background: #f6f8fa; color: inherit; text-decoration: none; cursor: pointer; opacity: .85; }
.btn:hover { opacity: 1; }
.btn-icon { width: 28px; padding: 0; }
.btn-icon svg { width: 15px; height: 15px; fill: none; stroke: currentColor; stroke-width: 1.8; stroke-linecap: round; stroke-linejoin: round; }

@media (max-width: 1180px) {
  body.has-toc { margin-left: 0; }
  .toc { transform: translateX(-100%); transition: transform .2s ease; box-shadow: 4px 0 16px rgba(0,0,0,.15); }
  body.toc-open .toc { transform: none; }
}
@media (prefers-color-scheme: dark) {
  body { background: #0d1117; color: #e6edf3; }
  .markdown-body { color: #e6edf3; }
  .toc { background: #0d1117; border-color: #30363d; }
  .toc-title { color: #8b949e; }
  .toc a:hover { background: rgba(110,118,129,.2); }
  .toc a.active { background: rgba(88,166,255,.15); color: #58a6ff; }
  .btn { background: #161b22; border-color: #30363d; color: #e6edf3; }
}
`

// tocScript highlights the heading in view, collapses the TOC and closes it
// on narrow screens after a click. It has no user data, so it is fixed text.
const tocScript = `
(function () {
  var body = document.body;
  var toc = document.getElementById('toc');
  var btn = document.getElementById('toc-toggle');
  var wide = window.matchMedia('(min-width: 1181px)');
  function shown() {
    return wide.matches ? !body.classList.contains('toc-collapsed') : body.classList.contains('toc-open');
  }
  function label() { btn.textContent = shown() ? '收起目录' : '显示目录'; }
  btn.addEventListener('click', function () {
    body.classList.toggle(wide.matches ? 'toc-collapsed' : 'toc-open');
    label();
  });
  wide.addEventListener('change', label);
  var items = [];
  Array.prototype.forEach.call(toc.querySelectorAll('a'), function (a) {
    var el = document.getElementById(a.getAttribute('data-id'));
    if (el) items.push({ link: a, el: el });
    a.addEventListener('click', function () {
      if (!wide.matches) { body.classList.remove('toc-open'); label(); }
    });
  });
  function update() {
    var cur = null;
    for (var i = 0; i < items.length; i++) {
      if (items[i].el.getBoundingClientRect().top <= 80) { cur = items[i]; } else { break; }
    }
    items.forEach(function (it) { it.link.classList.toggle('active', it === cur); });
  }
  window.addEventListener('scroll', update, { passive: true });
  update();
  label();
})();
`

var transformPage = template.Must(template.New("transform").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>{{.CSS}}</style>
</head>
<body{{if .HasTOC}} class="has-toc"{{end}}>
{{if .HasTOC}}<nav id="toc" class="toc" aria-label="目录"><div class="toc-title">目录</div><ul>{{range .TOC}}
<li class="toc-h{{.Level}}"><a href="#{{.ID}}" data-id="{{.ID}}" title="{{.Text}}">{{.Text}}</a></li>{{end}}
</ul></nav>{{end}}
<div class="toolbar">
{{if .ParentURL}}<a class="btn btn-icon" href="{{.ParentURL}}" title="返回上一级" aria-label="返回上一级目录"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="m10 9 5-5 5 5"/><path d="M4 20h7a4 4 0 0 0 4-4V4"/></svg></a>{{end}}
{{if .HasTOC}}<button id="toc-toggle" class="btn" type="button">收起目录</button>{{end}}
<a class="btn" href="?raw=1">查看源码</a>
</div>
<main class="{{.Class}}">{{.Body}}</main>
{{if .HasTOC}}<script>{{.Script}}</script>{{end}}
</body>
</html>
`))

// decodeText returns UTF-8 text. A UTF-16 byte order mark (what Excel writes
// for "Unicode text") is decoded as UTF-16. Other files that are not valid
// UTF-8 are read as GBK, the same fallback the content search uses.
// Changelog: 20261221-1600 UTF-16 files with a byte order mark are decoded (Excel "Unicode text" exports)
func decodeText(src []byte) string {
	if len(src) >= 2 && ((src[0] == 0xFF && src[1] == 0xFE) || (src[0] == 0xFE && src[1] == 0xFF)) {
		dec := xunicode.UTF16(xunicode.BigEndian, xunicode.UseBOM).NewDecoder()
		if out, _, err := xtransform.Bytes(dec, src); err == nil {
			return string(out)
		}
	}
	if utf8.Valid(src) {
		return string(src)
	}
	out, _, err := xtransform.Bytes(simplifiedchinese.GBK.NewDecoder(), src)
	if err != nil {
		return string(src)
	}
	return string(out)
}

// tocItem is one heading in the table of contents.
type tocItem struct {
	Level int
	ID    string
	Text  string
}

// tocMaxLevel lists h1 to h4, like the reference viewer.
const tocMaxLevel = 4

// renderMarkdown returns the sanitized HTML body and the headings for the TOC.
// It parses once, collects the headings from the AST, then renders the same tree.
func renderMarkdown(src string) (string, []tocItem, error) {
	source := []byte(src)
	doc := markdownEngine.Parser().Parse(text.NewReader(source))

	// Every heading gets a slug id, so the TOC links and the anchors in the body agree.
	used := make(map[string]bool)
	var toc []tocItem
	ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		h, ok := n.(*ast.Heading)
		if !ok {
			return ast.WalkContinue, nil
		}
		title := string(h.Text(source))
		id := uniqueSlug(headingSlug(title), used)
		h.SetAttributeString("id", []byte(id))
		if h.Level <= tocMaxLevel {
			toc = append(toc, tocItem{Level: h.Level, ID: id, Text: title})
		}
		return ast.WalkContinue, nil
	})

	var buf bytes.Buffer
	if err := markdownEngine.Renderer().Render(&buf, source, doc); err != nil {
		return "", nil, err
	}
	return string(markdownPolicy.SanitizeBytes(buf.Bytes())), toc, nil
}

// headingSlug turns heading text into an anchor. Letters and digits from any
// script are kept (lowercased), every run of other characters becomes one '-',
// so "安装 指南" gives "安装-指南" and "Usage Guide!" gives "usage-guide".
func headingSlug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	slug := strings.TrimSuffix(b.String(), "-")
	if slug == "" {
		return "section"
	}
	return slug
}

// uniqueSlug returns base, or base-1, base-2, ... when it is already used.
// The loop checks the result, not just base, so "a", "a", "a-1" gives a, a-1, a-1-1.
func uniqueSlug(base string, used map[string]bool) string {
	id := base
	for i := 1; used[id]; i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	used[id] = true
	return id
}

// parentURL returns the listing URL of the folder that holds requestPath, for the back button.
func parentURL(requestPath string) string {
	dir := path.Dir(requestPath)
	if !strings.HasSuffix(dir, "/") {
		dir += "/"
	}
	return (&url.URL{Path: dir}).EscapedPath()
}

// renderCode highlights src with chroma. The lexer is picked by file name,
// then by content, then falls back to plain text.
func renderCode(name, src string) (body, css string, err error) {
	lexer := lexers.Match(name)
	if lexer == nil {
		lexer = lexers.Analyse(src)
	}
	if lexer == nil {
		lexer = lexers.Fallback
	}
	lexer = chroma.Coalesce(lexer)
	iterator, err := lexer.Tokenise(nil, src)
	if err != nil {
		return "", "", err
	}
	style := styles.Get("github")
	if style == nil {
		style = styles.Fallback
	}
	formatter := chromahtml.New(
		chromahtml.WithClasses(true),
		chromahtml.WithLineNumbers(true),
		chromahtml.WithLinkableLineNumbers(true, "L"),
	)
	var out, sheet bytes.Buffer
	if err := formatter.Format(&out, style, iterator); err != nil {
		return "", "", err
	}
	if err := formatter.WriteCSS(&sheet, style); err != nil {
		return "", "", err
	}
	return out.String(), sheet.String(), nil
}

// csvPreviewRows caps the table. The rest of the file stays one click away ("查看源码").
const csvPreviewRows = 1000

// csvPaletteSize is the number of column colors in csvCSS. Column i uses class k(i % csvPaletteSize).
const csvPaletteSize = 8

// csvCSS colors each column by its class. Light values are for white pages,
// dark values for the dark page; both keep text readable on their background.
const csvCSS = `
.csv-page { box-sizing: border-box; padding: 56px 16px 16px; } /* top padding keeps the toolbar off the table */
.csv-wrap { overflow-x: auto; border: 1px solid #d0d7de; border-radius: 6px; }
.csv-table { border-collapse: collapse; width: max-content; min-width: 100%; font-size: 13px; line-height: 1.5; }
.csv-table th, .csv-table td { padding: 6px 10px; border-bottom: 1px solid #d8dee4; border-right: 1px solid #eaeef2; text-align: left; vertical-align: top; white-space: pre-wrap; overflow-wrap: anywhere; max-width: 480px; }
.csv-table th { background: #f6f8fa; font-weight: 600; }
.csv-note { margin: 12px 0 0; font-size: 12px; color: #656d76; }
.k0 { color: #0969da; } .k1 { color: #1a7f37; } .k2 { color: #9a6700; } .k3 { color: #cf222e; }
.k4 { color: #8250df; } .k5 { color: #bf3989; } .k6 { color: #0a7c86; } .k7 { color: #953800; }
@media (prefers-color-scheme: dark) {
  .csv-wrap { border-color: #30363d; }
  .csv-table th, .csv-table td { border-color: #30363d; }
  .csv-table th { background: #161b22; }
  .csv-note { color: #8b949e; }
  .k0 { color: #58a6ff; } .k1 { color: #56d364; } .k2 { color: #e3b341; } .k3 { color: #ff7b72; }
  .k4 { color: #d2a8ff; } .k5 { color: #f778ba; } .k6 { color: #39c5cf; } .k7 { color: #ffa657; }
}
`

// renderCSV returns the table body for a csv (comma) or tsv (tab) file.
// The first row is the header. Rows may have different lengths, and quotes
// may be loose. Cells are escaped here because the body is written as HTML.
func renderCSV(name, src string) (string, error) {
	comma := ','
	if strings.EqualFold(filepath.Ext(name), ".tsv") {
		comma = '\t'
	}
	src = strings.TrimPrefix(src, "\ufeff")
	// Changelog: 20261221-1600 a .csv whose first line has more tabs than commas is split on tabs
	if comma == ',' {
		first, _, _ := strings.Cut(src, "\n")
		if strings.Count(first, "\t") > strings.Count(first, ",") {
			comma = '\t'
		}
	}
	r := csv.NewReader(strings.NewReader(src))
	r.Comma = comma
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	var rows [][]string
	truncated := false
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		if len(rows) == csvPreviewRows {
			truncated = true
			break
		}
		rows = append(rows, rec)
	}
	if len(rows) == 0 {
		return `<p class="csv-note">文件没有内容</p>`, nil
	}

	var b strings.Builder
	b.WriteString(`<div class="csv-wrap"><table class="csv-table"><thead><tr>`)
	for i, cell := range rows[0] {
		fmt.Fprintf(&b, `<th class="%s">%s</th>`, csvColumnClass(i), html.EscapeString(cell))
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, rec := range rows[1:] {
		b.WriteString(`<tr>`)
		for i, cell := range rec {
			fmt.Fprintf(&b, `<td class="%s">%s</td>`, csvColumnClass(i), html.EscapeString(cell))
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	if truncated {
		fmt.Fprintf(&b, `<p class="csv-note">仅显示前 %d 行，完整内容请点击「查看源码」</p>`, csvPreviewRows)
	}
	return b.String(), nil
}

// csvColumnClass returns the color class for column i (0-based).
func csvColumnClass(i int) string {
	return fmt.Sprintf("k%d", i%csvPaletteSize)
}

// jsonKeyLevels is the number of key colors. Keys deeper than this reuse the colors in order.
const jsonKeyLevels = 6

// jsonCSS colors keys by nesting level (jk0 is the outermost object's keys) and
// strings by value type. Numbers, booleans and null keep the page text color.
// Changelog: 20261221-1519 json key colors by level and string values in green (renderJSON)
const jsonCSS = `
.json-page { box-sizing: border-box; max-width: 980px; margin: 0 auto; padding: 56px 16px 16px; }
.json-pre { margin: 0; font: 13px/1.5 ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; white-space: pre; overflow: auto; tab-size: 2; }
.jv-s { color: #116329; }
.jk0 { color: #0969da; } .jk1 { color: #8250df; } .jk2 { color: #bf3989; }
.jk3 { color: #9a6700; } .jk4 { color: #0a7c86; } .jk5 { color: #cf222e; }
@media (prefers-color-scheme: dark) {
  .jv-s { color: #7ee787; }
  .jk0 { color: #58a6ff; } .jk1 { color: #d2a8ff; } .jk2 { color: #f778ba; }
  .jk3 { color: #e3b341; } .jk4 { color: #39c5cf; } .jk5 { color: #ff7b72; }
}
`

// renderJSON returns the pretty-printed body for a json file, with keys wrapped
// in jk<level> spans and string values in jv-s spans. Object keys are kept in
// file order. Numbers are written as they appear in the file. It returns an
// error for invalid json, so the caller can fall back to code highlighting.
// Changelog: 20261221-1519 renderJSON: streaming tokens keep key order and number text; level = number of enclosing objects
func renderJSON(src string) (string, error) {
	src = strings.TrimPrefix(src, "\ufeff")
	dec := json.NewDecoder(strings.NewReader(src))
	dec.UseNumber()
	var b strings.Builder
	if err := writeJSONValue(&b, dec, 0, 0); err != nil {
		return "", err
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", fmt.Errorf("unexpected data after the json value")
	}
	return `<pre class="json-pre">` + b.String() + `</pre>`, nil
}

// writeJSONValue writes one value. indent is the current indentation depth and
// depth is the number of objects that enclose this value.
func writeJSONValue(b *strings.Builder, dec *json.Decoder, indent, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return writeJSONObject(b, dec, indent, depth)
		case '[':
			return writeJSONArray(b, dec, indent, depth)
		}
		return fmt.Errorf("unexpected %v", t)
	case string:
		b.WriteString(`<span class="jv-s">` + html.EscapeString(jsonQuote(t)) + `</span>`)
	case json.Number:
		b.WriteString(html.EscapeString(t.String()))
	case bool:
		b.WriteString(strconv.FormatBool(t))
	case nil:
		b.WriteString("null")
	}
	return nil
}

// writeJSONObject writes an object. Its keys are one level deeper than depth.
func writeJSONObject(b *strings.Builder, dec *json.Decoder, indent, depth int) error {
	b.WriteString("{")
	first := true
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := tok.(string)
		if !ok {
			return fmt.Errorf("object key is not a string")
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		b.WriteString("\n" + strings.Repeat("  ", indent+1))
		fmt.Fprintf(b, `<span class="jk%d">%s</span>: `, (depth)%jsonKeyLevels, html.EscapeString(jsonQuote(key)))
		if err := writeJSONValue(b, dec, indent+1, depth+1); err != nil {
			return err
		}
	}
	if err := expectJSONDelim(dec, '}'); err != nil {
		return err
	}
	if first {
		b.WriteString("}")
		return nil
	}
	b.WriteString("\n" + strings.Repeat("  ", indent) + "}")
	return nil
}

// writeJSONArray writes an array. Its items share the depth of the array, so
// keys inside an object item are one level deeper than the array's own key.
func writeJSONArray(b *strings.Builder, dec *json.Decoder, indent, depth int) error {
	b.WriteString("[")
	first := true
	for dec.More() {
		if !first {
			b.WriteString(",")
		}
		first = false
		b.WriteString("\n" + strings.Repeat("  ", indent+1))
		if err := writeJSONValue(b, dec, indent+1, depth); err != nil {
			return err
		}
	}
	if err := expectJSONDelim(dec, ']'); err != nil {
		return err
	}
	if first {
		b.WriteString("]")
		return nil
	}
	b.WriteString("\n" + strings.Repeat("  ", indent) + "]")
	return nil
}

// expectJSONDelim consumes the closing bracket of a container.
func expectJSONDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("expected %v, got %v", want, tok)
	}
	return nil
}

// jsonQuote returns s as a json string literal. Unlike json.Marshal it keeps
// <, > and & readable; the caller still HTML-escapes the result.
func jsonQuote(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(s)
	return strings.TrimSuffix(buf.String(), "\n")
}

type transformPageData struct {
	Title     string
	Class     string
	HasTOC    bool
	TOC       []tocItem
	ParentURL string
	Body      template.HTML
	CSS       template.CSS
	Script    template.JS
}

// renderTransform reads the file (bounded by transformMaxSize) and builds the full HTML page.
// Changelog: 20261225-0923 renderTransform renders masked bytes when safe mode supplies them
func renderTransform(realPath string, kind transformKind, parent string, masked []byte) ([]byte, error) {
	src := masked
	if src == nil {
		f, err := os.Open(realPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		src, err = io.ReadAll(io.LimitReader(f, transformMaxSize+1))
		if err != nil {
			return nil, err
		}
	}
	if int64(len(src)) > transformMaxSize {
		return nil, fmt.Errorf("file is larger than %d bytes", transformMaxSize)
	}

	name := filepath.Base(realPath)
	content := decodeText(src)
	data := transformPageData{Title: name, ParentURL: parent, Script: template.JS(tocScript)}
	switch kind {
	case transformMarkdown:
		body, toc, err := renderMarkdown(content)
		if err != nil {
			return nil, err
		}
		data.Class = "markdown-page markdown-body"
		data.Body = template.HTML(body)
		data.TOC = toc
		data.HasTOC = len(toc) > 0
		data.CSS = template.CSS(markdownCSS + transformBaseCSS)
	case transformJSON:
		// Changelog: 20261221-1519 valid json is pretty-printed with level-colored keys; invalid json falls through to code highlighting
		if body, err := renderJSON(content); err == nil {
			data.Class = "json-page"
			data.Body = template.HTML(body)
			data.CSS = template.CSS(jsonCSS + transformBaseCSS)
			break
		}
		fallthrough
	case transformCode:
		body, sheet, err := renderCode(name, content)
		if err != nil {
			return nil, err
		}
		data.Class = "code-page"
		data.Body = template.HTML(body)
		data.CSS = template.CSS(sheet + transformBaseCSS)
	case transformCSV:
		body, err := renderCSV(name, content)
		if err != nil {
			return nil, err
		}
		data.Class = "csv-page"
		data.Body = template.HTML(body)
		data.CSS = template.CSS(csvCSS + transformBaseCSS)
	default:
		return nil, fmt.Errorf("no transformer for %s", name)
	}

	var buf bytes.Buffer
	if err := transformPage.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Changelog: 20261218-1622 raw file responses: nosniff, and text without a known type is served as text/plain
// serveRawFile serves a file as stored. Every raw file gets nosniff. A text file
// whose type would come from content sniffing (no extension type, e.g. .md) is
// served as text/plain, so a markdown file that starts with '<' cannot run as
// HTML. Files with a browser-showable type (html, svg, images, ...) keep it.
// Changelog: 20261225-0952 a text file whose extension maps to a type browsers download (e.g. .crt) is served as text/plain
// Changelog: 20261225-0957 raw responses revalidate on every request, and the ETag carries rawResponseVersion, so a server change to the headers is never hidden behind a 304
func serveRawFile(w http.ResponseWriter, r *http.Request, realPath string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if isTextFile(realPath) && !browserShowable(mime.TypeByExtension(filepath.Ext(realPath))) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	if fi, err := os.Stat(realPath); err == nil {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", fmt.Sprintf(`"r%s-%x-%x"`, rawResponseVersion, fi.ModTime().UnixNano(), fi.Size()))
		// Changelog: 20261225-1001 without If-None-Match the ETag is not checked, so If-Modified-Since is dropped: a cache entry from before the ETag gets a full 200 with current headers
		if r.Header.Get("If-None-Match") == "" {
			r.Header.Del("If-Modified-Since")
		}
	}
	http.ServeFile(w, r, realPath)
}

// rawResponseVersion changes whenever the headers of raw responses change, so
// browsers that cached an older response revalidate and receive the new one.
const rawResponseVersion = "2"

// browserShowable reports whether a browser displays a file of this type inline.
// Empty means the type is unknown, so it is not showable by extension alone.
func browserShowable(ct string) bool {
	for _, prefix := range []string{"text/", "image/", "application/json", "application/javascript", "application/xml"} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}

// isTextFile sniffs the first 512 bytes the same way net/http does, and reports
// whether the content is text. Binary content keeps the sniffed octet-stream type.
func isTextFile(realPath string) bool {
	f, err := os.Open(realPath)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 512)
	n, _ := io.ReadFull(f, buf)
	return strings.HasPrefix(http.DetectContentType(buf[:n]), "text/")
}

// wantsDocument reports whether the request is a page navigation. Script,
// stylesheet and image requests for the same file must get the raw bytes,
// otherwise <script src="app.js"> would load HTML.
func wantsDocument(r *http.Request) bool {
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "document"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// transformCacheKey includes the parent URL, which is written into the page.
func transformCacheKey(realPath string, fi os.FileInfo, kind transformKind, parent string) string {
	return fmt.Sprintf("v%s|%d|%s|%s|%d|%d", transformVersion, kind, realPath, parent, fi.ModTime().UnixNano(), fi.Size())
}

func transformETag(key string) string {
	sum := sha256.Sum256([]byte(key))
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// serveTransformed answers a page navigation to a markdown or code file with
// the rendered HTML. It returns false, and writes nothing, when the raw file
// should be served instead.
// Changelog: 20261225-0923 masked, when set, is the safe mode content to render instead of the file
func (s *HTTPStaticServer) serveTransformed(w http.ResponseWriter, r *http.Request, realPath string, masked []byte) bool {
	kind := transformKindFor(filepath.Base(realPath))
	if kind == transformNone || !wantsDocument(r) {
		return false
	}
	if raw := r.FormValue("raw"); raw == "1" || raw == "true" {
		return false
	}
	if r.FormValue("download") == "true" {
		return false
	}
	if !s.readAccessConf(realPath).Transform {
		return false
	}
	fi, err := os.Stat(realPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > transformMaxSize {
		return false
	}

	parent := parentURL(r.URL.Path)
	key := transformCacheKey(realPath, fi, kind, parent)
	if masked != nil {
		// Changelog: 20261225-0923 masked pages are keyed by their content, so they never share a cache entry with the raw file
		sum := sha256.Sum256(masked)
		key += "|masked|" + hex.EncodeToString(sum[:8])
	}
	body, ok := transformCache.get(key)
	if !ok {
		body, err = renderTransform(realPath, kind, parent, masked)
		if err != nil {
			log.Printf("transform %s: %v; serving the raw file", realPath, err)
			return false
		}
		transformCache.put(key, body)
	}

	etag := transformETag(key)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.Write(body)
	return true
}

// hSetTransform turns automatic rendering on or off for one folder, by writing
// the transform key into that folder's .ghs.yml. Changing it needs the same
// permission as uploading, because it writes a file.
func (s *HTTPStaticServer) hSetTransform(w http.ResponseWriter, r *http.Request) {
	realPath := s.getRealPath(r)
	if !isDir(realPath) {
		http.Error(w, "not a directory", http.StatusBadRequest)
		return
	}
	auth := s.readAccessConf(realPath)
	if !auth.canUpload(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var enable bool
	switch r.URL.Query().Get("enable") {
	case "true":
		enable = true
	case "false":
		enable = false
	default:
		http.Error(w, "enable must be true or false", http.StatusBadRequest)
		return
	}
	if err := writeFolderTransform(realPath, enable); err != nil {
		log.Printf("write %s transform: %v", realPath, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write([]byte("Success"))
}

// writeFolderTransform sets the transform key in dir/.ghs.yml and keeps every
// other key. The file is replaced atomically. Comments in the old file are lost.
func writeFolderTransform(dir string, enable bool) error {
	cfgPath := filepath.Join(dir, YAMLCONF)
	doc := yaml.MapSlice{}
	data, err := os.ReadFile(cfgPath)
	switch {
	case err == nil:
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return fmt.Errorf("existing %s is invalid: %v", YAMLCONF, err)
		}
	case !os.IsNotExist(err):
		return err
	}

	found := false
	for i := range doc {
		if doc[i].Key == "transform" {
			doc[i].Value = enable
			found = true
		}
	}
	if !found {
		doc = append(doc, yaml.MapItem{Key: "transform", Value: enable})
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".ghs-*.yml.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), cfgPath)
}

// configureTransform applies the global settings from the command line or config file.
func configureTransform(cacheSize, maxSize int) {
	transformMaxSize = int64(maxSize)
	transformCache.resize(cacheSize)
}

// lruCache keeps rendered pages in memory. A limit of 0 or less disables it.
type lruCache struct {
	mu    sync.Mutex
	limit int
	ll    *list.List
	items map[string]*list.Element
}

type lruEntry struct {
	key  string
	body []byte
}

func newLRUCache(limit int) *lruCache {
	return &lruCache{limit: limit, ll: list.New(), items: make(map[string]*list.Element)}
}

func (c *lruCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*lruEntry).body, true
}

func (c *lruCache) put(key string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limit <= 0 {
		return
	}
	if el, ok := c.items[key]; ok {
		el.Value.(*lruEntry).body = body
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&lruEntry{key: key, body: body})
	c.evictLocked()
}

func (c *lruCache) resize(limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = limit
	c.evictLocked()
}

func (c *lruCache) evictLocked() {
	for c.ll.Len() > c.limit {
		back := c.ll.Back()
		c.ll.Remove(back)
		delete(c.items, back.Value.(*lruEntry).key)
	}
}
