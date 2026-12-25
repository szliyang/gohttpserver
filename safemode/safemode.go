// Package safemode decides how a file may be shown or downloaded in safe mode.
//
// The package is pure: it takes file names and bytes and returns verdicts. It
// knows nothing about routes, mounts or permissions, so the HTTP layer only
// calls it at a few points.
//
// Changelog: 20261225-0923 new package: name blocking, private key blocking, config redaction, active content check
package safemode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path"
	"regexp"
	"strings"
)

// DefaultMaxScanSize is how many bytes are read to decide a file. Larger files
// are only checked in their first bytes, see Inspect.
const DefaultMaxScanSize = 50 * 1024

// formatVersion changes only when the rules change shape. The config fingerprint
// is appended, so any config change also changes Version.
const formatVersion = "1"

// Config is the safeMode block of the server config.
type Config struct {
	Enabled       bool         `yaml:"enabled"`
	MaxScanSize   int64        `yaml:"maxScanSize"`
	Block         BlockConfig  `yaml:"block"`
	Redact        RedactConfig `yaml:"redact"`
	ActiveContent string       `yaml:"activeContent"` // sandbox | attachment
}

// BlockConfig lists the files that are never served.
type BlockConfig struct {
	Names            []string `yaml:"names"` // glob patterns on the file name, case-insensitive
	PrivateKeyBlocks bool     `yaml:"privateKeyBlocks"`
}

// RedactConfig controls the values hidden inside config-like text files.
type RedactConfig struct {
	ConfigNameKeywords []string `yaml:"configNameKeywords"` // file name contains one of these: config candidate
	Keys               []string `yaml:"keys"`               // key names whose values are masked
	URLCredentials     bool     `yaml:"urlCredentials"`     // mask the password in scheme://user:pass@host
}

// DefaultConfig returns the built-in rules. Safe mode is on by default.
func DefaultConfig() Config {
	return Config{
		Enabled:     true,
		MaxScanSize: DefaultMaxScanSize,
		Block: BlockConfig{
			Names:            []string{"*.key", "*.p12", "*.pfx", "*.jks", "*.keystore", ".git-credentials", ".ghs.yml"},
			PrivateKeyBlocks: true,
		},
		Redact: RedactConfig{
			ConfigNameKeywords: []string{"config", "conf", "setting", "secret", "cred", "password", "passwd", ".env"},
			Keys:               []string{"password", "passwd", "pwd", "secret", "token", "api_key", "apikey", "access_key", "private_key"},
			URLCredentials:     true,
		},
		ActiveContent: "sandbox",
	}
}

// Kind is the display class of a file, decided from its content.
type Kind int

const (
	KindText Kind = iota
	KindImage
	KindBinary
)

// Verdict is the outcome of Inspect.
type Verdict struct {
	Blocked  bool   // the file must not be served; Reason says why
	Reason   string // "name", "private-key" or "large-config"
	Redacted bool   // serve Content instead of the file
	Content  []byte // the masked content, when Redacted
}

// Policy holds the compiled rules. A nil *Policy is safe to use and means safe mode is off.
type Policy struct {
	cfg        Config
	version    string
	blockNames []string
	keywords   []string
	keyRe      *regexp.Regexp
	urlRe      *regexp.Regexp
	privateRe  *regexp.Regexp
}

const maskValue = "******"

var (
	privateKeyRe = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY`)
	// The value is the part after "key:" or "key=", up to a quote or line end.
	// Group 1 is the key with its separator, group 2 the optional opening quote, group 3 the value.
	// Keyword separators like "_" also match "-", so api-key and api_key both hit.
	urlCredentialRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^\s:/@]+:)([^\s@/]+)(@)`)
)

// New compiles cfg. Empty lists and zero values are kept as given, so callers
// should start from DefaultConfig and override fields.
func New(cfg Config) *Policy {
	if cfg.MaxScanSize <= 0 {
		cfg.MaxScanSize = DefaultMaxScanSize
	}
	if cfg.ActiveContent != "attachment" {
		cfg.ActiveContent = "sandbox"
	}
	p := &Policy{cfg: cfg}
	for _, n := range cfg.Block.Names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			p.blockNames = append(p.blockNames, n)
		}
	}
	for _, k := range cfg.Redact.ConfigNameKeywords {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" {
			p.keywords = append(p.keywords, k)
		}
	}
	p.keyRe = keyPattern(cfg.Redact.Keys)
	p.urlRe = urlCredentialRe
	p.privateRe = privateKeyRe

	raw, _ := json.Marshal(cfg)
	sum := sha256.Sum256(raw)
	p.version = formatVersion + "-" + hex.EncodeToString(sum[:4])
	return p
}

// keyPattern builds the key=value matcher for the given key names.
func keyPattern(keys []string) *regexp.Regexp {
	var alts []string
	for _, k := range keys {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		q := regexp.QuoteMeta(k)
		alts = append(alts, strings.ReplaceAll(q, "_", "[_-]?"))
	}
	if len(alts) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?i)(["']?[\w.\-]*(?:` + strings.Join(alts, "|") + `)[\w.\-]*["']?[ \t]*[:=][ \t]*)(["']?)([^"'\r\n]*)`)
}

// On reports whether safe mode is active.
func (p *Policy) On() bool {
	return p != nil && p.cfg.Enabled
}

// Version identifies the rules in force. It changes when any setting changes,
// so cached or ETag-ed responses built under other rules are not reused.
func (p *Policy) Version() string {
	if p == nil {
		return ""
	}
	return p.version
}

// MaxScanSize is how many bytes a caller should read to decide a file.
func (p *Policy) MaxScanSize() int64 {
	if p == nil {
		return DefaultMaxScanSize
	}
	return p.cfg.MaxScanSize
}

// ActiveContent is "sandbox" or "attachment".
func (p *Policy) ActiveContent() string {
	if p == nil {
		return "sandbox"
	}
	return p.cfg.ActiveContent
}

// NameBlocked reports whether a file with this name must never be served.
// It is decided by name alone, so directory listings can call it without reading files.
func (p *Policy) NameBlocked(name string) bool {
	if !p.On() {
		return false
	}
	lower := strings.ToLower(name)
	for _, pat := range p.blockNames {
		if ok, _ := path.Match(pat, lower); ok {
			return true
		}
	}
	return false
}

// IsConfigCandidate reports whether a file name looks like a config file. Such
// files get key=value masking. This is a heuristic: a false match only masks
// the matching lines.
func (p *Policy) IsConfigCandidate(name string) bool {
	if !p.On() {
		return false
	}
	lower := strings.ToLower(name)
	for _, k := range p.keywords {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// Classify decides the display kind from the first bytes of a file.
func Classify(head []byte) Kind {
	ct := http.DetectContentType(head)
	switch {
	case strings.HasPrefix(ct, "image/"):
		return KindImage
	case strings.HasPrefix(ct, "text/"):
		return KindText
	default:
		return KindBinary
	}
}

// IsActiveContent reports whether the browser runs the file's content, so it
// needs the sandbox or attachment treatment.
func IsActiveContent(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm", ".xhtml", ".svg":
		return true
	}
	return false
}

// Inspect decides what to do with a file. name is the base name. src holds the
// first bytes of the file, at most MaxScanSize; complete says src is the whole file.
//
// For a file larger than MaxScanSize only the first bytes are checked. A private
// key there is blocked. A config-like file with secrets there is blocked too,
// since masking only part of it would leave the rest unpredictable.
func (p *Policy) Inspect(name string, src []byte, complete bool) Verdict {
	if !p.On() {
		return Verdict{}
	}
	if p.NameBlocked(name) {
		return Verdict{Blocked: true, Reason: "name"}
	}
	if Classify(src) != KindText {
		return Verdict{}
	}
	if p.cfg.Block.PrivateKeyBlocks && p.privateRe.Match(src) {
		return Verdict{Blocked: true, Reason: "private-key"}
	}
	if !p.IsConfigCandidate(name) {
		return Verdict{}
	}
	if !complete {
		if _, n := p.Redact(src); n > 0 {
			return Verdict{Blocked: true, Reason: "large-config"}
		}
		return Verdict{}
	}
	out, n := p.Redact(src)
	if n == 0 {
		return Verdict{}
	}
	return Verdict{Redacted: true, Content: out}
}

// Redact masks secret values in src and returns the result with the number of
// values masked. Matching is line-local, so a caller may also apply it to single lines.
func (p *Policy) Redact(src []byte) ([]byte, int) {
	if !p.On() {
		return src, 0
	}
	out, total := src, 0
	if p.keyRe != nil {
		var n int
		out, n = replaceValues(p.keyRe, out, 3)
		total += n
	}
	if p.cfg.Redact.URLCredentials {
		var n int
		out, n = replaceValues(p.urlRe, out, 2)
		total += n
	}
	return out, total
}

// replaceValues masks the given capture group of every match whose group is non-empty.
func replaceValues(re *regexp.Regexp, src []byte, group int) ([]byte, int) {
	var out []byte
	last, n := 0, 0
	for _, m := range re.FindAllSubmatchIndex(src, -1) {
		start, end := m[2*group], m[2*group+1]
		if start < 0 || end <= start || strings.TrimSpace(string(src[start:end])) == "" {
			continue
		}
		out = append(out, src[last:start]...)
		out = append(out, maskValue...)
		last = end
		n++
	}
	if n == 0 {
		return src, 0
	}
	return append(out, src[last:]...), n
}
