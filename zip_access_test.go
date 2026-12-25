package main

// Changelog: 20261225-0938 regression test: archives must not include entries hidden by accessTables

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestZipHonoursAccessTables(t *testing.T) {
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
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?op=archive", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("archive status %d", rec.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		got[f.Name] = string(data)
	}

	for _, name := range []string{"secret.txt", "private/b.txt", "sub/a.txt"} {
		if _, ok := got[name]; ok {
			t.Errorf("archive contains %s, which accessTables hide", name)
		}
	}
	for _, name := range []string{"public.txt", "sub/keep.txt"} {
		if _, ok := got[name]; !ok {
			t.Errorf("archive is missing %s, which should be visible", name)
		}
	}
	if _, ok := got[".ghs.yml"]; ok {
		t.Error("archive must not contain .ghs.yml")
	}

	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	t.Logf("archive entries: %v", names)
}
