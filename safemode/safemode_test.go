package safemode

import (
	"bytes"
	"strings"
	"testing"
)

// Changelog: 20261225-0923 unit tests for name blocking, private keys, redaction and verdicts

// The fixtures below are fake. They are built from parts so that a secret
// scanner on the source does not flag them as real credentials.
func fakePEMHeader(kind string) string {
	return "-----BEGIN " + kind + " PRIVATE KEY-----"
}

func fakeDSN() string {
	return "postgres://" + "bob:" + "s3cret" + "@db.local/app"
}

func TestNilAndDisabledPolicyDoNothing(t *testing.T) {
	var nilPolicy *Policy
	if nilPolicy.On() || nilPolicy.NameBlocked("a.key") || nilPolicy.IsConfigCandidate("config.yml") {
		t.Fatal("nil policy must be off")
	}
	cfg := DefaultConfig()
	cfg.Enabled = false
	p := New(cfg)
	src := []byte("password: abc\n")
	if p.NameBlocked("a.key") {
		t.Fatal("disabled policy must not block names")
	}
	if v := p.Inspect("config.yml", src, true); v.Blocked || v.Redacted {
		t.Fatalf("disabled policy returned %+v", v)
	}
}

func TestNameBlockedMatchesGlobsCaseInsensitively(t *testing.T) {
	p := New(DefaultConfig())
	for _, name := range []string{"server.key", "SERVER.KEY", "cert.p12", ".git-credentials", ".ghs.yml"} {
		if !p.NameBlocked(name) {
			t.Errorf("%s should be blocked by name", name)
		}
	}
	for _, name := range []string{"server.crt", "public.pem", "key.txt", "notes.md"} {
		if p.NameBlocked(name) {
			t.Errorf("%s should not be blocked by name", name)
		}
	}
}

func TestConfigCandidateByKeyword(t *testing.T) {
	p := New(DefaultConfig())
	for _, name := range []string{"config", "app.conf", "appsettings.json", ".env", "db-password.txt"} {
		if !p.IsConfigCandidate(name) {
			t.Errorf("%s should be a config candidate", name)
		}
	}
	if p.IsConfigCandidate("readme.md") {
		t.Error("readme.md should not be a config candidate")
	}
}

func TestClassifyUsesContentNotExtension(t *testing.T) {
	cases := []struct {
		head []byte
		want Kind
	}{
		{[]byte("plain text\n"), KindText},
		{[]byte("<!doctype html><html></html>"), KindText},
		{[]byte("\x89PNG\r\n\x1a\n\x00\x00"), KindImage},
		{[]byte("%PDF-1.4 \x00\x01\x02"), KindBinary},
	}
	for _, c := range cases {
		if got := Classify(c.head); got != c.want {
			t.Errorf("Classify(%q) = %v, want %v", c.head, got, c.want)
		}
	}
}

func TestPrivateKeyBlocksTextFileOfAnyName(t *testing.T) {
	p := New(DefaultConfig())
	keys := []string{
		fakePEMHeader("RSA") + "\nMIIB\n",
		fakePEMHeader("OPENSSH") + "\nb3Blbn\n",
		fakePEMHeader("EC") + "\n",
		"-----BEGIN " + "PGP PRIVATE KEY BLOCK-----\n",
		fakePEMHeader("ENCRYPTED") + "\n",
	}
	for _, k := range keys {
		if v := p.Inspect("id_rsa", []byte(k), true); !v.Blocked || v.Reason != "private-key" {
			t.Errorf("private key %q: verdict %+v", k[:20], v)
		}
	}
	public := []byte("-----BEGIN PUBLIC KEY-----\nMFkw\n-----BEGIN CERTIFICATE-----\n")
	if v := p.Inspect("cert.pem", public, true); v.Blocked {
		t.Errorf("public key or certificate must not be blocked: %+v", v)
	}
}

func TestPrivateKeyRuleCanBeTurnedOff(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Block.PrivateKeyBlocks = false
	p := New(cfg)
	if v := p.Inspect("notes.txt", []byte(fakePEMHeader("RSA")+"\n"), true); v.Blocked {
		t.Fatalf("private key rule off, got %+v", v)
	}
}

func TestRedactYAMLJSONEnvAndINI(t *testing.T) {
	p := New(DefaultConfig())
	cases := map[string]struct{ in, want string }{
		"yaml":        {"db:\n  password: hunter2\n  host: localhost\n", "db:\n  password: ******\n  host: localhost\n"},
		"json":        {`{"password": "hunter2", "user": "bob"}`, `{"password": "******", "user": "bob"}`},
		"env":         {"DB_PASSWORD=hunter2\nPORT=8080\n", "DB_PASSWORD=******\nPORT=8080\n"},
		"ini":         {"[db]\npassword = hunter2\n", "[db]\npassword = ******\n"},
		"yaml-quoted": {"api_token: 'abc123'\n", "api_token: '******'\n"},
		"dash":        {"api-key: xyz\n", "api-key: ******\n"},
	}
	for name, c := range cases {
		v := p.Inspect("app.conf", []byte(c.in), true)
		if !v.Redacted {
			t.Errorf("%s: not redacted", name)
			continue
		}
		if string(v.Content) != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, v.Content, c.want)
		}
	}
}

func TestRedactMasksURLCredentials(t *testing.T) {
	p := New(DefaultConfig())
	v := p.Inspect("settings.ini", []byte("dsn = postgres://bob:s3cret@db.local/app\n"), true)
	if !v.Redacted || string(v.Content) != "dsn = postgres://bob:******@db.local/app\n" {
		t.Fatalf("url credentials: %+v %q", v, v.Content)
	}
}

func TestNonConfigFileIsNotRedacted(t *testing.T) {
	p := New(DefaultConfig())
	v := p.Inspect("notes.md", []byte("password: hunter2\n"), true)
	if v.Blocked || v.Redacted {
		t.Fatalf("notes.md must pass through, got %+v", v)
	}
}

func TestBinaryFileIsNotRedacted(t *testing.T) {
	p := New(DefaultConfig())
	src := append([]byte("\x00\x01password: hunter2"), bytes.Repeat([]byte{0}, 64)...)
	if v := p.Inspect("config.bin", src, true); v.Blocked || v.Redacted {
		t.Fatalf("binary content must pass through, got %+v", v)
	}
}

func TestLargeConfigWithSecretInHeadIsBlocked(t *testing.T) {
	p := New(DefaultConfig())
	head := []byte("password: hunter2\n")
	if v := p.Inspect("app.conf", head, false); !v.Blocked || v.Reason != "large-config" {
		t.Fatalf("large config with secret: %+v", v)
	}
	if v := p.Inspect("app.conf", []byte("port: 8080\n"), false); v.Blocked || v.Redacted {
		t.Fatalf("large config without secret: %+v", v)
	}
}

func TestLargeNonConfigOnlyChecksPrivateKey(t *testing.T) {
	p := New(DefaultConfig())
	if v := p.Inspect("log.txt", []byte("password: x\n"), false); v.Blocked {
		t.Fatalf("large non-config file must not be blocked for a key-value: %+v", v)
	}
	if v := p.Inspect("log.txt", []byte(fakePEMHeader("RSA")), false); !v.Blocked {
		t.Fatal("private key in the head of a large file must be blocked")
	}
}

func TestRedactIsLineLocal(t *testing.T) {
	p := New(DefaultConfig())
	line := []byte("password: hunter2")
	out, n := p.Redact(line)
	if n != 1 || string(out) != "password: ******" {
		t.Fatalf("single line redact: %q %d", out, n)
	}
}

func TestVersionChangesWithConfig(t *testing.T) {
	a := New(DefaultConfig())
	cfg := DefaultConfig()
	cfg.Redact.Keys = append(cfg.Redact.Keys, "session")
	b := New(cfg)
	if a.Version() == "" || a.Version() == b.Version() {
		t.Fatalf("versions should differ: %q %q", a.Version(), b.Version())
	}
	if !strings.HasPrefix(a.Version(), formatVersion+"-") {
		t.Fatalf("unexpected version format %q", a.Version())
	}
}

func TestActiveContentDetection(t *testing.T) {
	for _, name := range []string{"page.html", "PAGE.HTM", "icon.svg"} {
		if !IsActiveContent(name) {
			t.Errorf("%s should be active content", name)
		}
	}
	if IsActiveContent("notes.md") {
		t.Error("notes.md is not active content")
	}
}
