package main

// Changelog: 20261225-0923 integration tests: safe mode on listing, serving, editing, archives, search and headers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeskyblue/gohttpserver/safemode"
)

// The fixtures below are fake. They are built from parts so that a secret
// scanner on the source does not flag them as real credentials.
func fakeSafeKey() string {
	return "-----BEGIN " + "RSA" + " PRIVATE KEY-----\nMIIBOgIBAAJBAK\n-----END RSA PRIVATE KEY-----\n"
}

func newSafeModeServer(t *testing.T, enabled bool) (*HTTPStaticServer, string) {
	t.Helper()
	root := t.TempDir()
	writeSafeFixture(t, root, "id.key", fakeSafeKey())
	writeSafeFixture(t, root, "notes.txt", "hello world\n")
	writeSafeFixture(t, root, "app.conf", "db:\n  password: hunter2\n  host: localhost\n")
	writeSafeFixture(t, root, "leaked.txt", fakeSafeKey())
	writeSafeFixture(t, root, "page.html", "<h1>hi</h1><script>document.title='x'</script>")
	writeSafeFixture(t, root, "data.bin", "\x00\x01\x02binary")
	s := NewHTTPStaticServer(root, true)
	cfg := safemode.DefaultConfig()
	cfg.Enabled = enabled
	s.Policy = safemode.New(cfg)
	return s, root
}

func writeSafeFixture(t *testing.T, root, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func doSafeGet(t *testing.T, s *HTTPStaticServer, target string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestSafeModeBlocksKeyFileAndPrivateKeyText(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	for _, target := range []string{"/id.key", "/leaked.txt"} {
		rec := doSafeGet(t, s, target, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "MIIBOgIBAAJBAK") {
			t.Errorf("%s leaked the key body", target)
		}
	}
}

func TestSafeModeMasksConfigOnViewAndDownload(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	for _, target := range []string{"/app.conf?raw=1", "/app.conf?raw=1&download=true"} {
		rec := doSafeGet(t, s, target, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", target, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "hunter2") {
			t.Errorf("%s: password not masked: %q", target, body)
		}
		if !strings.Contains(body, "password: ******") || !strings.Contains(body, "host: localhost") {
			t.Errorf("%s: unexpected body %q", target, body)
		}
	}
	rec := doSafeGet(t, s, "/app.conf?raw=1&download=true", nil)
	if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("download must set attachment, got %q", rec.Header().Get("Content-Disposition"))
	}
}

func TestSafeModeMaskedResponseSupportsETag(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	first := doSafeGet(t, s, "/app.conf?raw=1", nil)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("masked response needs an ETag")
	}
	second := doSafeGet(t, s, "/app.conf?raw=1", map[string]string{"If-None-Match": etag})
	if second.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status %d, want 304", second.Code)
	}
}

func TestSafeModeListingKeepsBlockedNamesMarked(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	rec := doSafeGet(t, s, "/?json=true", nil)
	var out struct {
		Files []HTTPFileInfo `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	protected := map[string]bool{}
	for _, f := range out.Files {
		protected[f.Name] = f.Protected
	}
	if !protected["id.key"] {
		t.Error("id.key must be listed and marked protected")
	}
	if protected["notes.txt"] || protected["app.conf"] {
		t.Error("ordinary files must not be marked protected")
	}
	if len(out.Files) != 6 {
		t.Errorf("listing has %d entries, want 6: blocked names must not be hidden", len(out.Files))
	}
}

func TestSafeModeEditRefusesMaskedAndBlockedFiles(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	if rec := doSafeGet(t, s, "/app.conf?op=edit", nil); rec.Code != http.StatusForbidden {
		t.Errorf("edit of masked file: status %d, want 403", rec.Code)
	}
	if rec := doSafeGet(t, s, "/id.key?op=edit", nil); rec.Code != http.StatusNotFound {
		t.Errorf("edit of blocked file: status %d, want 404", rec.Code)
	}
}

func TestSafeModeInfoHidesBlockedFiles(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	if rec := doSafeGet(t, s, "/id.key?op=info", nil); rec.Code != http.StatusNotFound {
		t.Errorf("info of blocked file: status %d, want 404", rec.Code)
	}
}

func TestSafeModeSandboxesActiveContent(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	rec := doSafeGet(t, s, "/page.html?raw=1", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox allow-scripts") {
		t.Errorf("html must get the sandbox CSP, got %q", csp)
	}
}

func TestSafeModeAttachesOtherBinaryFiles(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	rec := doSafeGet(t, s, "/data.bin?raw=1", nil)
	if !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("unknown binary must download, got %q", rec.Header().Get("Content-Disposition"))
	}
}

func TestSafeModeOffKeepsOldBehaviour(t *testing.T) {
	s, _ := newSafeModeServer(t, false)
	if rec := doSafeGet(t, s, "/id.key", nil); rec.Code != http.StatusOK {
		t.Errorf("safe mode off: key status %d, want 200", rec.Code)
	}
	rec := doSafeGet(t, s, "/app.conf?raw=1", nil)
	if !strings.Contains(rec.Body.String(), "hunter2") {
		t.Error("safe mode off must serve the file as stored")
	}
	rec = doSafeGet(t, s, "/?json=true", nil)
	if strings.Contains(rec.Body.String(), `"protected"`) {
		t.Error("safe mode off must not mark any file protected")
	}
}

func TestSafeModeZipLeavesOutBlockedAndMasksConfig(t *testing.T) {
	s, _ := newSafeModeServer(t, true)
	rec := doSafeGet(t, s, "/?op=archive", nil)
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		seen[filepath.Base(f.Name)] = string(data)
	}
	if _, ok := seen["id.key"]; ok {
		t.Error("archive must not contain blocked files")
	}
	if _, ok := seen["leaked.txt"]; ok {
		t.Error("archive must not contain files with a private key")
	}
	if conf, ok := seen["app.conf"]; !ok || strings.Contains(conf, "hunter2") {
		t.Errorf("archive config must be masked, got %q (present=%v)", conf, ok)
	}
	if seen["notes.txt"] != "hello world\n" {
		t.Error("ordinary files must be archived unchanged")
	}
}

func TestSafeModeSearchSkipsBlockedAndMasksValues(t *testing.T) {
	s, root := newSafeModeServer(t, true)
	q := parseContentQuery("password")
	job := contentJob{real: filepath.Join(root, "app.conf"), path: "app.conf", href: "/app.conf", policy: s.Policy, mask: true}
	hit, ok := searchContentFile(context.Background(), job, q)
	if !ok {
		t.Fatal("a search for the key name should still match the config file")
	}
	for _, snip := range hit.Snippets {
		if strings.Contains(snip.T, "hunter2") {
			t.Errorf("snippet leaks the value: %q", snip.T)
		}
	}

	// Searching for the hidden value itself must not find the file.
	secret := parseContentQuery("hunter2")
	if _, ok := searchContentFile(context.Background(), job, secret); ok {
		t.Error("searching for the masked value must not match")
	}

	blocked := contentJob{real: filepath.Join(root, "id.key"), path: "id.key", href: "/id.key", policy: s.Policy}
	if _, ok := searchContentFile(context.Background(), blocked, parseContentQuery("MIIBOgIBAAJBAK")); ok {
		t.Error("blocked file must not be searched")
	}
}

func TestSafeModeRootWalkSkipsBlockedNames(t *testing.T) {
	s, root := newSafeModeServer(t, true)
	w := &contentWalker{ctx: context.Background(), exts: map[string]bool{"key": true, "txt": true, "conf": true}}
	w.walk(s, root, "", nil)
	for _, j := range w.jobs {
		if filepath.Base(j.real) == "id.key" {
			t.Fatal("walker must not queue blocked files")
		}
	}
	found := false
	for _, j := range w.jobs {
		if filepath.Base(j.real) == "app.conf" {
			found = j.mask
		}
	}
	if !found {
		t.Error("config candidate must be queued with masking on")
	}
}

func TestSafeHeadStopsAtLimit(t *testing.T) {
	// safeHead reads at most the limit, even for big files.
	root := t.TempDir()
	big := filepath.Join(root, "big.log")
	if err := os.WriteFile(big, bytes.Repeat([]byte("a"), 200*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	src, complete, err := safeHead(big, 200*1024, 50*1024)
	if err != nil {
		t.Fatal(err)
	}
	if complete || len(src) != 50*1024 {
		t.Fatalf("head: complete=%v len=%d", complete, len(src))
	}
}
