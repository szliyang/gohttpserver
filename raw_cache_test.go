package main

// Changelog: 20261225-0957 regression test: raw responses carry no-cache and a versioned ETag, and revalidate to 200 when the ETag differs

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRawResponseRevalidatesWithVersionedETag(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "notes.txt"), []byte("hello\n"), 0o644)
	s := NewHTTPStaticServer(root, true)

	first := doSafeGet(t, s, "/notes.txt?raw=1", nil)
	etag := first.Header().Get("ETag")
	if !strings.Contains(first.Header().Get("Cache-Control"), "no-cache") {
		t.Fatalf("Cache-Control = %q, want no-cache", first.Header().Get("Cache-Control"))
	}
	if !strings.HasPrefix(etag, `"r`+rawResponseVersion+`-`) {
		t.Fatalf("ETag = %q, want a version-prefixed tag", etag)
	}
	if rec := doSafeGet(t, s, "/notes.txt?raw=1", map[string]string{"If-None-Match": etag}); rec.Code != http.StatusNotModified {
		t.Fatalf("matching ETag status %d, want 304", rec.Code)
	}
	// A tag from an older version must not match, so the browser gets a full 200 with the current headers.
	old := `"r1-` + strings.SplitN(etag, "-", 2)[1]
	if rec := doSafeGet(t, s, "/notes.txt?raw=1", map[string]string{"If-None-Match": old}); rec.Code != http.StatusOK {
		t.Fatalf("old version tag status %d, want 200", rec.Code)
	}
}
