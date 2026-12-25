package main

// Changelog: 20261225-1028 regression test: direct URLs must not reveal entries hidden by accessTables

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDirectURLHonoursAccessTables(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		".ghs.yml":      "accessTables:\n- regex: ^secret\\.txt$\n  allow: false\n- regex: ^private$\n  allow: false\n",
		"public.txt":    "visible",
		"secret.txt":    "hidden",
		"private/b.txt": "inside hidden dir",
		"sub/.ghs.yml":  "accessTables:\n- regex: ^a\\.txt$\n  allow: false\n",
		"sub/a.txt":     "hidden by sub rules",
		"sub/keep.txt":  "visible in sub",
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	s := NewHTTPStaticServer(root, true)
	cases := []struct {
		path string
		want int
	}{
		{"/secret.txt", http.StatusNotFound},
		{"/private/b.txt", http.StatusNotFound}, // hidden by the rule on its parent directory name
		{"/private/", http.StatusNotFound},      // the hidden directory itself
		{"/sub/a.txt", http.StatusNotFound},
		{"/sub/a.txt?op=info", http.StatusNotFound},
		{"/sub/a.txt?op=edit", http.StatusNotFound},
		{"/public.txt", http.StatusOK},
		{"/sub/keep.txt", http.StatusOK},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("GET %s: status %d, want %d", c.path, rec.Code, c.want)
		}
	}
}
