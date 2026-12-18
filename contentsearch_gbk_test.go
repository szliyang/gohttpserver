// Changelog: 20261218-1000 tests for content search on GBK files: detection, decoding, and matching Chinese terms

package main

import (
	"net/url"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func gbkBytes(t *testing.T, s string) string {
	t.Helper()
	out, err := simplifiedchinese.GBK.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestContentSearchGBKAndUTF8(t *testing.T) {
	dir := makeMountTree(t, map[string]string{
		"gbk.txt":   gbkBytes(t, "中文需求 needle\n第二行 needle"),
		"utf8.txt":  "中文 needle\n",
		"latin.txt": "plain ascii needle\n",
		"gbk.md":    gbkBytes(t, "# 标题\n只有中文没有关键字\n"),
	})
	s := NewHTTPStaticServer(dir, true)

	// A Chinese term written in UTF-8 in the query matches inside the GBK file.
	hits, _ := searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"中文"}})
	if got := hitPaths(hits); got != "gbk.md,gbk.txt,utf8.txt" {
		t.Errorf("Chinese term: got %s", got)
	}
	for _, h := range hits {
		if h.Path == "gbk.txt" {
			if h.Matches != 1 || !strings.Contains(h.Snippets[0].T, "中文需求 needle") {
				t.Errorf("GBK snippet should be decoded to UTF-8: %+v", h)
			}
		}
	}

	// ASCII terms work across GBK and UTF-8 files alike.
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"needle"}})
	if got := hitPaths(hits); got != "gbk.txt,latin.txt,utf8.txt" {
		t.Errorf("ASCII term: got %s", got)
	}
	for _, h := range hits {
		if h.Path == "gbk.txt" && h.Matches != 2 {
			t.Errorf("GBK file should report 2 matching lines, got %d", h.Matches)
		}
	}

	// The "*" type checks the header; GBK text has no NUL byte, so it is still searched.
	hits, _ = searchLines(t, s, "/", url.Values{"json": {"true"}, "mode": {"content"}, "search": {"标题"}, "ext": {"*"}})
	if got := hitPaths(hits); got != "gbk.md" {
		t.Errorf("any type with GBK: got %s", got)
	}
}
