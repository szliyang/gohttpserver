// Changelog: 20261218-0910 unit tests for content search: query and type parsing, text detection, mounts at root, streaming output

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gorilla/mux"
)

func TestParseContentQuery(t *testing.T) {
	q := parseContentQuery("  Hello  world -BAD - ")
	if strings.Join(q.include, ",") != "hello,world" {
		t.Errorf("include = %v", q.include)
	}
	if strings.Join(q.exclude, ",") != "bad" {
		t.Errorf("exclude = %v (a lone '-' must be ignored)", q.exclude)
	}
}

func TestParseContentTypes(t *testing.T) {
	exts, anyType, ok := parseContentTypes(nil)
	if !ok || anyType || !exts["md"] || !exts["ts"] || exts["png"] {
		t.Errorf("default types = %v any=%v ok=%v", exts, anyType, ok)
	}
	if _, anyType, ok := parseContentTypes([]string{"*"}); !ok || !anyType {
		t.Error("* should select any type")
	}
	if _, _, ok := parseContentTypes([]string{"exe"}); ok {
		t.Error("an unknown type alone should be rejected")
	}
	if exts, _, ok := parseContentTypes([]string{"go,py"}); !ok || !exts["go"] || !exts["py"] || len(exts) != 2 {
		t.Errorf("comma separated types = %v", exts)
	}
}

func TestSnippetAroundKeepsUTF8(t *testing.T) {
	line := strings.Repeat("中文字符", 200) + " needle " + strings.Repeat("文", 300)
	idx := strings.Index(line, "needle")
	s := snippetAround(line, idx)
	if !utf8.ValidString(s) {
		t.Fatalf("snippet is not valid UTF-8: %q", s)
	}
	if !strings.Contains(s, "needle") {
		t.Errorf("snippet lost the match: %q", s)
	}
	if len(s) > contentSearchSnippetBytes+12 { // room for the two ellipses
		t.Errorf("snippet too long: %d bytes", len(s))
	}
}

// searchLines runs one content search request and returns the file hits and the final "done" line.
func searchLines(t *testing.T, h http.Handler, path string, params url.Values) ([]contentFileHit, map[string]interface{}) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+params.Encode(), nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q", rec.Code, rec.Body.String())
	}
	var hits []contentFileHit
	var done map[string]interface{}
	sc := bufio.NewScanner(bytes.NewReader(rec.Body.Bytes()))
	for sc.Scan() {
		var line map[string]interface{}
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("bad NDJSON line %q: %v", sc.Text(), err)
		}
		switch line["type"] {
		case "file":
			var hit contentFileHit
			if err := json.Unmarshal(sc.Bytes(), &hit); err != nil {
				t.Fatal(err)
			}
			hits = append(hits, hit)
		case "done":
			done = line
		}
	}
	if done == nil {
		t.Fatalf("no done line in %q", rec.Body.String())
	}
	return hits, done
}

func hitPaths(hits []contentFileHit) string {
	names := make([]string, 0, len(hits))
	for _, h := range hits {
		names = append(names, h.Path)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func TestContentSearchTypesAndTerms(t *testing.T) {
	dir := makeMountTree(t, map[string]string{
		"a.txt":         "hello world\nfoo bar",
		"b.md":          "nothing here",
		"c.bin":         "hello\x00binary",
		"sub/d.py":      "def hello():\n    pass",
		"sub/e.log":     "hello from a log",
		".secret/f.txt": "hello hidden",
	})
	s := NewHTTPStaticServer(dir, true)

	// Default types: txt/md/... only. c.bin and e.log are not in the list, and .secret is hidden.
	hits, _ := searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"hello"}})
	if got := hitPaths(hits); got != "a.txt,sub/d.py" {
		t.Errorf("default types: got %s", got)
	}

	// "*" checks the header, so e.log is searched; c.bin has a NUL byte and is still skipped.
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"hello"}, "ext": {"*"}})
	if got := hitPaths(hits); got != "a.txt,sub/d.py,sub/e.log" {
		t.Errorf("any type: got %s", got)
	}

	// Space means AND across the file, "-" excludes.
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"hello foo"}})
	if got := hitPaths(hits); got != "a.txt" {
		t.Errorf("AND: got %s", got)
	}
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"hello -world"}})
	if got := hitPaths(hits); got != "sub/d.py" {
		t.Errorf("exclude: got %s", got)
	}

	// Line numbers and href are reported.
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"foo"}})
	if len(hits) != 1 || hits[0].Snippets[0].N != 2 || hits[0].Href != "/a.txt" {
		t.Errorf("snippet/href: %+v", hits)
	}
}

func TestContentSearchIncludesMountsAtRoot(t *testing.T) {
	rootDir := makeMountTree(t, map[string]string{"local.txt": "shared word", "docs/own.txt": "shared word"})
	docsDir := makeMountTree(t, map[string]string{"guide.md": "shared word", "deep/x.txt": "shared word"})

	root := NewHTTPStaticServer(rootDir, true)
	root.Prefix = "/base"
	routes, err := buildMounts(root, map[string]string{"/docs": docsDir}, true, func(h http.Handler) http.Handler { return h })
	if err != nil {
		t.Fatal(err)
	}
	mainRouter := mux.NewRouter()
	router := mainRouter.PathPrefix(root.Prefix).Subrouter()
	registerMountRoutes(router, root.Prefix, routes)
	router.PathPrefix("/").Handler(root)

	params := url.Values{"json": {"true"}, "mode": {"content"}, "search": {"shared"}}

	// Root view: local file plus the mount, but the real "docs" dir is hidden by the mount.
	hits, _ := searchLines(t, mainRouter, "/base/", params)
	if got := hitPaths(hits); got != "docs/deep/x.txt,docs/guide.md,local.txt" {
		t.Errorf("root view: got %s", got)
	}
	for _, h := range hits {
		if strings.HasPrefix(h.Path, "docs/") && !strings.HasPrefix(h.Href, "/base/docs/") {
			t.Errorf("mount href should use the mount prefix: %+v", h)
		}
	}

	// Inside the mount: only the mount's own files, with paths relative to the view.
	hits, _ = searchLines(t, mainRouter, "/base/docs/", params)
	if got := hitPaths(hits); got != "deep/x.txt,guide.md" {
		t.Errorf("mount view: got %s", got)
	}
}

func TestContentSearchStopsOnTooManyMatches(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < contentSearchMaxFiles+10; i++ {
		files[fmt.Sprintf("many/f%03d.txt", i)] = "needle"
	}
	dir := makeMountTree(t, files)
	s := NewHTTPStaticServer(dir, true)
	hits, done := searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"needle"}})
	if len(hits) > contentSearchMaxFiles {
		t.Errorf("returned %d files, limit is %d", len(hits), contentSearchMaxFiles)
	}
	if done["truncated"] != true {
		t.Errorf("done should be truncated: %v", done)
	}
}

func TestContentSearchRejectsBadRequests(t *testing.T) {
	dir := makeMountTree(t, map[string]string{"a.txt": "x"})
	s := NewHTTPStaticServer(dir, true)
	for _, params := range []url.Values{
		{"json": {"true"}, "mode": {"content"}, "search": {"  "}},
		{"json": {"true"}, "mode": {"content"}, "search": {"x"}, "ext": {"exe"}},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?"+params.Encode(), nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%v: code=%d, want 400", params, rec.Code)
		}
	}
}
