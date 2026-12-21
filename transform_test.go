package main

// Changelog: 20261218-1555 tests for automatic rendering of markdown and code files (transform.go)

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"golang.org/x/text/encoding/simplifiedchinese"
	xunicode "golang.org/x/text/encoding/unicode"
)

// newTransformServer returns a server rooted at a temp dir, with the global
// transform settings reset so tests do not leak into each other.
func newTransformServer(t *testing.T) (*HTTPStaticServer, string) {
	t.Helper()
	root := t.TempDir()
	configureTransform(defaultTransformCacheSize, defaultTransformMaxSize)
	t.Cleanup(func() { configureTransform(defaultTransformCacheSize, defaultTransformMaxSize) })
	return NewHTTPStaticServer(root, true), root
}

func writeTransformFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// navigate builds a GET that looks like a browser opening the page directly.
func navigate(target string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	return req
}

const sampleTodos = "# 待办\n\n" +
	"- [x] 已完成\n- [ ] 待做\n\n" +
	"| 名称 | 状态 |\n|:--|--:|\n| 转译 | 进行中 |\n\n" +
	"![logo](img/logo.png)\n\n" +
	"[设计](./设计文档.md)\n\n" +
	"<script>alert(1)</script>\n\n" +
	"[bad](javascript:alert(1))\n"

func TestTransformMarkdownPageKeepsRelativeLinksAndImages(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "ies-docs/TODOS.md", sampleTodos)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/ies-docs/TODOS.md"))
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content type = %q, want text/html", ct)
	}
	if !strings.Contains(body, "<table") {
		t.Error("GFM table was not rendered")
	}
	if !strings.Contains(body, `type="checkbox"`) {
		t.Error("GFM task list was not rendered")
	}
	if !strings.Contains(body, `src="img/logo.png"`) {
		t.Error("relative image src must be kept as written")
	}
	// goldmark percent-encodes non-ASCII in link targets (./%E8%AE%BE...md).
	// The browser decodes that to the same file, so compare the decoded form.
	href := regexp.MustCompile(`href="(\./[^"]*)"`).FindStringSubmatch(body)
	if href == nil {
		t.Fatal("relative link to a markdown file was not rendered")
	}
	if decoded, err := url.PathUnescape(href[1]); err != nil || decoded != "./设计文档.md" {
		t.Errorf("relative link = %q, want ./设计文档.md", href[1])
	}
	if strings.Contains(body, "<script>alert") {
		t.Error("raw script tag must not reach the browser")
	}
	if strings.Contains(body, "javascript:") {
		t.Error("javascript: link must be removed")
	}
	if !strings.Contains(body, `href="?raw=1"`) {
		t.Error("page must link to the raw source")
	}
}

func TestTransformMarkdownTOCLinksMatchHeadings(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "guide/usage.md",
		"# 总览\n\n## 安装\n\n### 依赖\n\n##### 太深不进目录\n\n## Usage\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/guide/usage.md"))
	body := rec.Body.String()

	if !strings.Contains(body, `<nav id="toc"`) {
		t.Fatal("markdown page with headings must render the TOC")
	}
	links := regexp.MustCompile(`data-id="([^"]+)"`).FindAllStringSubmatch(body, -1)
	if len(links) != 4 {
		t.Fatalf("TOC has %d entries, want 4 (h1 to h4 only)", len(links))
	}
	for _, m := range links {
		if !strings.Contains(body, `id="`+m[1]+`"`) {
			t.Errorf("TOC entry %q has no matching heading id", m[1])
		}
	}
	if !strings.Contains(body, `class="toc-h3"`) {
		t.Error("TOC entries must carry their heading level")
	}
	if !strings.Contains(body, `id="toc-toggle"`) {
		t.Error("TOC must come with a toggle button")
	}
}

func TestHeadingSlugKeepsScriptsAndDedupes(t *testing.T) {
	src := "# 安装 指南\n\n## Usage Guide!\n\n## 安装 指南\n\n## 中文 & English\n\n## A\n\n## A\n\n## a 1\n\n## !!!\n"
	body, toc, err := renderMarkdown(src)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"安装-指南", "usage-guide", "安装-指南-1", "中文-english", "a", "a-1", "a-1-1", "section"}
	if len(toc) != len(want) {
		t.Fatalf("TOC has %d entries, want %d", len(toc), len(want))
	}
	for i, id := range want {
		if toc[i].ID != id {
			t.Errorf("heading %d id = %q, want %q", i, toc[i].ID, id)
		}
		if !strings.Contains(body, `id="`+id+`"`) {
			t.Errorf("body has no anchor id=%q", id)
		}
	}
}

func TestTransformNoTOCWithoutHeadings(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "plain.md", "just a paragraph\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/plain.md"))
	if strings.Contains(rec.Body.String(), `<nav id="toc"`) {
		t.Error("a page without headings must not render an empty TOC")
	}
}

func TestTransformParentLinkFollowsPath(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "ies-docs/TODOS.md", "# t\n")
	writeTransformFile(t, root, "guide/usage.md", "# u\n")
	writeTransformFile(t, root, "README.md", "# r\n")
	writeTransformFile(t, root, "app.js", "x = 1\n")

	cases := map[string]string{
		"/ies-docs/TODOS.md": `href="/ies-docs/"`,
		"/guide/usage.md":    `href="/guide/"`,
		"/README.md":         `href="/"`,
		"/app.js":            `href="/"`,
	}
	for target, want := range cases {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, navigate(target))
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s: back button must contain %s", target, want)
		}
	}

	// The code page has no TOC but still gets the back button.
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/app.js"))
	if strings.Contains(rec.Body.String(), `<nav id="toc"`) {
		t.Error("code pages must not render a TOC")
	}
}

func TestTransformCodePageHighlightsAndEscapes(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "app.js", "const tag = \"<b>hi</b>\";\nconsole.log(tag)\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/app.js"))
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(body, `class="chroma"`) {
		t.Error("code page must use the chroma highlighter")
	}
	if !strings.Contains(body, "&lt;b&gt;") {
		t.Error("code content must be HTML-escaped")
	}
	if strings.Contains(body, "<b>hi</b>") {
		t.Error("code content must not be emitted as markup")
	}
	// Changelog: 20261221-1640 code pages are centered in a 980px column
	if !strings.Contains(body, ".code-page { box-sizing: border-box; max-width: 980px; margin: 0 auto;") {
		t.Error("code page must be centered with max-width 980px")
	}
}

func TestTransformGBKMarkdown(t *testing.T) {
	server, root := newTransformServer(t)
	encoded, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("# 你好世界\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "gbk.md"), encoded, 0644); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/gbk.md"))
	if !strings.Contains(rec.Body.String(), "你好世界") {
		t.Error("GBK markdown must be decoded before rendering")
	}
}

func TestTransformOnlyForPageNavigation(t *testing.T) {
	server, root := newTransformServer(t)
	content := "console.log('raw')\n"
	writeTransformFile(t, root, "lib.js", content)

	// A <script src> request must get the raw bytes, not a page.
	scriptReq := httptest.NewRequest(http.MethodGet, "/lib.js", nil)
	scriptReq.Header.Set("Sec-Fetch-Dest", "script")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, scriptReq)
	if rec.Body.String() != content {
		t.Errorf("script request body = %q, want raw content", rec.Body.String())
	}

	// Without Sec-Fetch headers, Accept decides: text/html renders, */* stays raw.
	htmlReq := httptest.NewRequest(http.MethodGet, "/lib.js", nil)
	htmlReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, htmlReq)
	if !strings.Contains(rec.Body.String(), `class="chroma"`) {
		t.Error("text/html Accept must render the page")
	}

	anyReq := httptest.NewRequest(http.MethodGet, "/lib.js", nil)
	anyReq.Header.Set("Accept", "*/*")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, anyReq)
	if rec.Body.String() != content {
		t.Error("*/* Accept must get the raw bytes")
	}
}

func TestTransformRawAndDownloadStayRaw(t *testing.T) {
	server, root := newTransformServer(t)
	content := "# raw title\n"
	writeTransformFile(t, root, "note.md", content)

	for _, target := range []string{"/note.md?raw=1", "/note.md?download=true"} {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, navigate(target))
		if rec.Body.String() != content {
			t.Errorf("%s: body = %q, want raw content", target, rec.Body.String())
		}
	}
}

func TestTransformUnsupportedExtensionsStayRaw(t *testing.T) {
	server, root := newTransformServer(t)
	content := "<h1>plain page</h1>"
	writeTransformFile(t, root, "page.html", content)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/page.html"))
	if !strings.Contains(rec.Body.String(), content) {
		t.Error("html files must not be rendered again")
	}
}

func TestTransformKindFor(t *testing.T) {
	cases := map[string]transformKind{
		"README.md":   transformMarkdown,
		"a.MARKDOWN":  transformMarkdown,
		"main.go":     transformCode,
		"app.JS":      transformCode,
		"index.html":  transformNone,
		"photo.png":   transformNone,
		".ghs.yml":    transformNone,
		"deploy.yaml": transformCode,
		"data.csv":    transformCSV,
		"TABLE.TSV":   transformCSV,
		"run.bat":     transformCode,
		"setup.CMD":   transformCode,
		"deploy.ps1":  transformCode,
		"config.json": transformJSON,
		"DATA.JSON":   transformJSON,
	}
	for name, want := range cases {
		if got := transformKindFor(name); got != want {
			t.Errorf("transformKindFor(%q) = %v, want %v", name, got, want)
		}
	}
}

// Changelog: 20261221-1500 tests for csv and tsv preview: table, escaping, column colors, delimiter, encoding, row cap (transform.go renderCSV)
func TestCSVPageRendersTableWithColumnClasses(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "data.csv", "name,amount,note\n张三,12,<b>x</b>\nLi,3,ok\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/data.csv"))
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	for _, want := range []string{
		`<th class="k0">name</th>`,
		`<th class="k1">amount</th>`,
		`<th class="k2">note</th>`,
		`<td class="k0">张三</td>`,
		`<td class="k1">12</td>`,
		`&lt;b&gt;x&lt;/b&gt;`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s", want)
		}
	}
	if strings.Contains(body, "<b>x</b>") {
		t.Error("cell content must not be emitted as markup")
	}
}

func TestCSVColumnColorsCycleAndAreDefined(t *testing.T) {
	header := make([]string, 10)
	for i := range header {
		header[i] = fmt.Sprintf("c%d", i)
	}
	body, err := renderCSV("wide.csv", strings.Join(header, ",")+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `<th class="k0">c8</th>`) || !strings.Contains(body, `<th class="k1">c9</th>`) {
		t.Errorf("columns beyond the palette must cycle back to k0, k1: %s", body)
	}
	for i := 0; i < csvPaletteSize; i++ {
		if !strings.Contains(csvCSS, fmt.Sprintf(".k%d {", i)) {
			t.Errorf("csvCSS has no rule for k%d", i)
		}
	}
}

func TestCSVTSVUsesTabDelimiter(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "table.tsv", "a,x\tb\n1,2\t3\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/table.tsv"))
	body := rec.Body.String()

	if !strings.Contains(body, `<th class="k0">a,x</th>`) || !strings.Contains(body, `<th class="k1">b</th>`) {
		t.Errorf("tsv must split on tabs, body: %s", body)
	}
	if !strings.Contains(body, `<td class="k1">3</td>`) {
		t.Errorf("tsv data row not split on tabs, body: %s", body)
	}
}

func TestCSVRaggedRowsAndQuotedFields(t *testing.T) {
	body, err := renderCSV("r.csv", "a,b,c\n1,\"x,y\"\n\"multi\nline\",2,3,4\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`<td class="k1">x,y</td>`,
		"<td class=\"k0\">multi\nline</td>",
		`<td class="k3">4</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
}

func TestCSVStripsUTF8BOMAndDecodesGBK(t *testing.T) {
	body, err := renderCSV("bom.csv", "\ufeffname,x\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `<th class="k0">name</th>`) {
		t.Errorf("BOM must not stay in the first header cell: %s", body)
	}

	server, root := newTransformServer(t)
	gbk, err := simplifiedchinese.GBK.NewEncoder().String("姓名,金额\n张三,1\n")
	if err != nil {
		t.Fatal(err)
	}
	writeTransformFile(t, root, "gbk.csv", gbk)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/gbk.csv"))
	if !strings.Contains(rec.Body.String(), `<th class="k0">姓名</th>`) {
		t.Errorf("GBK csv must be decoded: %s", rec.Body.String())
	}
}

// Changelog: 20261221-1600 tests for UTF-16 with BOM and tab sniffing in .csv files (transform.go decodeText, renderCSV)
func TestCSVUTF16TabFileRendersHeader(t *testing.T) {
	server, root := newTransformServer(t)
	utf16le, err := xunicode.UTF16(xunicode.LittleEndian, xunicode.UseBOM).NewEncoder().String("Fiscal Year\tQTY\r\nFY-27\t12\r\n")
	if err != nil {
		t.Fatal(err)
	}
	writeTransformFile(t, root, "Attach Base.csv", utf16le)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/Attach%20Base.csv"))
	body := rec.Body.String()
	for _, want := range []string{`<th class="k0">Fiscal Year</th>`, `<th class="k1">QTY</th>`, `<td class="k1">12</td>`} {
		if !strings.Contains(body, want) {
			t.Errorf("UTF-16 tab file missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, "\x00") {
		t.Error("decoded text must not keep NUL bytes")
	}
}

func TestCSVSniffsTabWhenFirstLineHasMoreTabs(t *testing.T) {
	body, err := renderCSV("tabs.csv", "a\tb\tc,d\n1\t2\t3\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `<th class="k2">c,d</th>`) {
		t.Errorf("first line with more tabs must split on tabs: %s", body)
	}
	body, err = renderCSV("commas.csv", "a,b\tc\n1,2\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "<th class=\"k0\">a</th>") || !strings.Contains(body, "<th class=\"k1\">b\tc</th>") {
		t.Errorf("comma file must keep comma split: %s", body)
	}
}

func TestCSVPreviewCapsRowsAndNotesIt(t *testing.T) {
	var b strings.Builder
	b.WriteString("id\n")
	for i := 0; i < csvPreviewRows+5; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	body, err := renderCSV("big.csv", b.String())
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(body, "<tr>"); got != csvPreviewRows {
		t.Errorf("rendered %d rows, want %d (header included)", got, csvPreviewRows)
	}
	if !strings.Contains(body, "仅显示前 1000 行") {
		t.Error("truncated preview must say so")
	}
}

func TestCSVRawAndEmptyFile(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "data.csv", "a,b\n1,2\n")
	writeTransformFile(t, root, "empty.csv", "")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/data.csv?raw=1"))
	if rec.Body.String() != "a,b\n1,2\n" {
		t.Errorf("raw csv must be the source bytes, got %q", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/empty.csv"))
	if !strings.Contains(rec.Body.String(), "文件没有内容") {
		t.Errorf("empty csv must show an empty note: %s", rec.Body.String())
	}
}

func TestTransformGlobalSwitchOff(t *testing.T) {
	server, root := newTransformServer(t)
	server.Transform = false
	content := "# off\n"
	writeTransformFile(t, root, "off.md", content)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/off.md"))
	if rec.Body.String() != content {
		t.Error("with transform off, the raw file must be served")
	}
}

func TestTransformFolderSwitchOverridesGlobal(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "docs/a.md", "# hello\n")
	writeTransformFile(t, root, "docs/.ghs.yml", "upload: true\ntransform: false\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/docs/a.md"))
	if rec.Body.String() != "# hello\n" {
		t.Fatal("folder transform: false must serve the raw file")
	}

	// Turning it on through the endpoint keeps the other keys in .ghs.yml.
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/docs/?op=transform&enable=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("enable: status = %d, body = %q", rec.Code, rec.Body.String())
	}
	cfg, err := os.ReadFile(filepath.Join(root, "docs", ".ghs.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), "upload: true") || !strings.Contains(string(cfg), "transform: true") {
		t.Errorf(".ghs.yml after enable = %q; want upload kept and transform true", cfg)
	}

	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/docs/a.md"))
	if !strings.Contains(rec.Body.String(), "<h1") {
		t.Error("folder transform: true must render the page")
	}
}

func TestTransformFolderSwitchNeedsUploadPermission(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "docs/a.md", "# hello\n")
	server.Upload = false

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/docs/?op=transform&enable=false", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(root, "docs", ".ghs.yml")); !os.IsNotExist(err) {
		t.Error("a forbidden request must not write .ghs.yml")
	}
}

func TestTransformFolderSwitchRejectsBadValue(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "docs/a.md", "# hello\n")
	server.Upload = true

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/docs/?op=transform&enable=maybe", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestTransformETagAndNotModified(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "a.md", "# one\n")

	first := httptest.NewRecorder()
	server.ServeHTTP(first, navigate("/a.md"))
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("transformed response must carry an ETag")
	}

	req := navigate("/a.md")
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec.Code)
	}

	// Editing the file changes the key, so the new content is rendered.
	writeTransformFile(t, root, "a.md", "# two\n")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/a.md"))
	if rec.Header().Get("ETag") == etag {
		t.Error("ETag must change when the file changes")
	}
	if !strings.Contains(rec.Body.String(), "two") {
		t.Error("edited file must render its new content")
	}
}

func TestTransformCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache := newLRUCache(2)
	cache.put("a", []byte("A"))
	cache.put("b", []byte("B"))
	cache.get("a") // a is now the most recently used
	cache.put("c", []byte("C"))

	if _, ok := cache.get("b"); ok {
		t.Error("b should have been evicted")
	}
	if _, ok := cache.get("a"); !ok {
		t.Error("a should still be cached")
	}

	cache.resize(0)
	if _, ok := cache.get("a"); ok {
		t.Error("resize to 0 must empty the cache")
	}
	cache.put("x", []byte("X"))
	if _, ok := cache.get("x"); ok {
		t.Error("a cache limit of 0 must store nothing")
	}
}

func TestTransformOversizedFileStaysRaw(t *testing.T) {
	server, root := newTransformServer(t)
	configureTransform(defaultTransformCacheSize, 8)
	content := "# this file is longer than eight bytes\n"
	writeTransformFile(t, root, "big.md", content)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/big.md"))
	if rec.Body.String() != content {
		t.Error("files over transform-max-size must be served raw")
	}
}

// Raw files must never be sniffed into HTML: nosniff everywhere, and text with
// no known type is served as text/plain. Known types (html) are kept.
func TestRawFilesAreNotSniffedIntoHTML(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "note.md", "<script>alert(1)</script>\n# x\n")
	writeTransformFile(t, root, "data.zzq", "<html><body>x</body></html>")
	writeTransformFile(t, root, "page.html", "<h1>page</h1>")
	if err := os.WriteFile(filepath.Join(root, "blob.zzq"), []byte{0x00, 0x01, 0x02, 0xff}, 0644); err != nil {
		t.Fatal(err)
	}

	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Accept", "*/*") // not a page navigation, so transform never applies
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	md := get("/note.md")
	if ct := md.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/html") {
		t.Errorf("note.md served as %q, must not be HTML", ct)
	}
	if md.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("raw markdown must carry nosniff")
	}

	if ct := get("/data.zzq").Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("unknown-type text served as %q, want text/plain", ct)
	}

	if ct := get("/blob.zzq").Header().Get("Content-Type"); strings.HasPrefix(ct, "text/") {
		t.Errorf("binary served as %q, must keep its binary type", ct)
	}

	page := get("/page.html")
	if ct := page.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("html file served as %q, want text/html kept", ct)
	}
	if page.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("html file must also carry nosniff")
	}
}

// A mount inherits the root's transform switch, and its own .ghs.yml can override it.
func TestMountInheritsTransformSwitch(t *testing.T) {
	configureTransform(defaultTransformCacheSize, defaultTransformMaxSize)
	t.Cleanup(func() { configureTransform(defaultTransformCacheSize, defaultTransformMaxSize) })
	docs := t.TempDir()
	writeTransformFile(t, docs, "TODOS.md", "# 待办\n")
	const content = "# 待办\n"

	serve := func(on bool) *httptest.ResponseRecorder {
		root := NewHTTPStaticServer(t.TempDir(), true)
		root.Transform = on
		routes, err := buildMounts(root, map[string]string{"/ies-docs": docs}, true, func(h http.Handler) http.Handler { return h })
		if err != nil {
			t.Fatal(err)
		}
		router := mux.NewRouter()
		registerMountRoutes(router, "", routes)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, navigate("/ies-docs/TODOS.md"))
		return rec
	}

	if body := serve(true).Body.String(); !strings.Contains(body, "<h1") {
		t.Errorf("root transform on: mount must render the page, got %q", body)
	}
	if body := serve(false).Body.String(); body != content {
		t.Errorf("root transform off: mount must serve the raw file, got %q", body)
	}

	// The mount's own .ghs.yml wins over the root switch.
	writeTransformFile(t, docs, ".ghs.yml", "transform: false\n")
	if body := serve(true).Body.String(); body != content {
		t.Errorf("mount .ghs.yml transform: false must serve the raw file, got %q", body)
	}
}

func TestWriteFolderTransformCreatesFile(t *testing.T) {
	dir := t.TempDir()
	if err := writeFolderTransform(dir, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := os.ReadFile(filepath.Join(dir, YAMLCONF))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(cfg)) != "transform: false" {
		t.Errorf("new .ghs.yml = %q, want transform: false", cfg)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temporary file left behind: %s", e.Name())
		}
	}
}

// Changelog: 20261221-1519 tests for json rendering: level colors, key order, number text, escaping, invalid fallback (transform.go renderJSON)
func TestJSONPageColorsKeysByLevel(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "report.json", `{"source":"a<b>&c","categories":{"battery":{"fy27_spend":61650522.0,"ok":true,"none":null}},"list":[]}`)

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/report.json"))
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(body, `class="json-page"`) {
		t.Error("valid json must use the json page")
	}
	for _, want := range []string{
		`<span class="jk0">&#34;source&#34;</span>`,
		`<span class="jk0">&#34;categories&#34;</span>`,
		`<span class="jk1">&#34;battery&#34;</span>`,
		`<span class="jk2">&#34;fy27_spend&#34;</span>`,
		`61650522.0`,
		`<span class="jv-s">&#34;a&lt;b&gt;&amp;c&#34;</span>`,
		`<span class="jk0">&#34;list&#34;</span>: []`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s", want)
		}
	}
	if strings.Contains(body, "\\u0026") {
		t.Error("ampersand must not be escaped as \\u0026 in the display")
	}
	// keys keep file order: source must come before categories
	if strings.Index(body, "source") > strings.Index(body, "categories") {
		t.Error("object keys must keep file order")
	}
}

func TestJSONInvalidFallsBackToCodeHighlight(t *testing.T) {
	server, root := newTransformServer(t)
	writeTransformFile(t, root, "broken.json", "{\"a\": 1,\n")

	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, navigate("/broken.json"))
	body := rec.Body.String()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(body, `class="code-page"`) || !strings.Contains(body, `class="chroma"`) {
		t.Error("invalid json must fall back to code highlighting")
	}
}

func TestJSONTrailingDataIsInvalid(t *testing.T) {
	if _, err := renderJSON(`{"a":1} {"b":2}`); err == nil {
		t.Error("two top-level values must not render as json")
	}
	body, err := renderJSON("\ufeff[1, \"x\", {}]")
	if err != nil {
		t.Fatalf("valid json with BOM: %v", err)
	}
	if !strings.Contains(body, `<span class="jv-s">&#34;x&#34;</span>`) || !strings.Contains(body, "{}") {
		t.Errorf("unexpected body %q", body)
	}
}

func TestJSONKeyClassCyclesAfterSixLevels(t *testing.T) {
	src := strings.Repeat(`{"k":`, 8) + "1" + strings.Repeat("}", 8)
	body, err := renderJSON(src)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `<span class="jk0">&#34;k&#34;</span>`) || !strings.Contains(body, `<span class="jk5">&#34;k&#34;</span>`) {
		t.Error("levels 1 to 6 must use jk0 to jk5")
	}
	if !strings.Contains(body, `<span class="jk0">&#34;k&#34;</span>: {`) {
		t.Error("level 7 must reuse jk0")
	}
}
