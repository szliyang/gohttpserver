package main

// Changelog: 20261225-1001 regression test: a cache entry without an ETag (If-Modified-Since only) gets a full 200 with the current headers

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestRawResponseIgnoresIfModifiedSinceWithoutETag(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "server.crt"), []byte("-----BEGIN CERTIFICATE-----\n"), 0o644)
	s := NewHTTPStaticServer(root, true)
	first := doSafeGet(t, s, "/server.crt?raw=1", nil)
	lm := first.Header().Get("Last-Modified")
	if lm == "" {
		t.Fatal("expected Last-Modified")
	}
	rec := doSafeGet(t, s, "/server.crt?raw=1", map[string]string{"If-Modified-Since": lm})
	if rec.Code != http.StatusOK {
		t.Fatalf("If-Modified-Since only: status %d, want 200 so the stale cache entry is replaced", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type %q, want text/plain", ct)
	}
}
