package main

// Changelog: 20261225-0952 regression test: text files with browser-download MIME types (.crt) display inline

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codeskyblue/gohttpserver/safemode"
)

func TestTextCertificateServedAsText(t *testing.T) {
	for _, safe := range []bool{true, false} {
		root := t.TempDir()
		os.WriteFile(filepath.Join(root, "server.crt"), []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"), 0o644)
		s := NewHTTPStaticServer(root, true)
		cfg := safemode.DefaultConfig()
		cfg.Enabled = safe
		s.Policy = safemode.New(cfg)

		rec := doSafeGet(t, s, "/server.crt?raw=1", nil)
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("safe=%v: Content-Type %q, want text/plain so it displays", safe, ct)
		}
		if strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
			t.Errorf("safe=%v: text certificate must not download", safe)
		}
	}
}

func TestBrowserShowableTypes(t *testing.T) {
	for _, ct := range []string{"text/html; charset=utf-8", "image/png", "application/json", "application/xml"} {
		if !browserShowable(ct) {
			t.Errorf("%s should be showable", ct)
		}
	}
	for _, ct := range []string{"", "application/x-x509-ca-cert", "application/octet-stream", "application/zip"} {
		if browserShowable(ct) {
			t.Errorf("%q should not be showable", ct)
		}
	}
}
