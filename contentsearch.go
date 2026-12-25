// Changelog: 20261218-0910 content search: streams matching lines from text files in the current view, virtual mounts included at root
// Changelog: 20261218-1000 content search decodes GBK text files to UTF-8 so Chinese terms match
// Changelog: 20261225-0923 content search follows safe mode: blocked files are skipped, config lines are masked before matching

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/codeskyblue/gohttpserver/safemode"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// contentSearchTypes are the extensions selected by default. contentSearchAnyType
// means every regular file, decided by a header check instead of the extension.
var contentSearchTypes = []string{"txt", "md", "html", "py", "js", "go", "css", "ts"}

const (
	contentSearchAnyType       = "*"
	contentSearchHeaderSize    = 4096
	contentSearchMaxFileSize   = 2 << 20 // larger files are skipped
	contentSearchMaxLineSize   = 1 << 20 // a longer line makes the file unreadable for search, so it is skipped
	contentSearchMaxEntries    = 200000  // directory entries visited per request
	contentSearchMaxFiles      = 200     // matched files per request
	contentSearchMaxMatches    = 1000    // matched lines per request
	contentSearchMaxSnippets   = 20      // lines returned per file
	contentSearchSnippetBytes  = 240
	contentSearchProgressEvery = 300 * time.Millisecond
)

type contentQuery struct {
	include []string // lowercase terms; every one must appear somewhere in the file
	exclude []string // lowercase terms; any one rejects the file
}

// parseContentQuery follows the filename search syntax: spaces separate terms, a leading "-" excludes.
func parseContentQuery(text string) contentQuery {
	var q contentQuery
	for _, term := range strings.Fields(strings.ToLower(text)) {
		if strings.HasPrefix(term, "-") {
			if len(term) > 1 {
				q.exclude = append(q.exclude, term[1:])
			}
			continue
		}
		q.include = append(q.include, term)
	}
	return q
}

// parseContentTypes reads the ext form values. ok is false when values were given but none is valid.
func parseContentTypes(values []string) (exts map[string]bool, anyType bool, ok bool) {
	if len(values) == 0 {
		values = contentSearchTypes
	}
	exts = make(map[string]bool)
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.ToLower(strings.TrimSpace(part))
			if part == contentSearchAnyType {
				anyType = true
				continue
			}
			for _, t := range contentSearchTypes {
				if part == t {
					exts[t] = true
				}
			}
		}
	}
	return exts, anyType, anyType || len(exts) > 0
}

// contentRoot is one directory to walk. Mounts are walked with their own server
// so their access rules and URL prefix apply.
type contentRoot struct {
	srv   *HTTPStaticServer
	dir   string
	label string // prefix shown in results, e.g. "ies-docs/" for a mount
}

// contentRoots returns the view itself, plus every online mount when the view is the root.
// skip holds the top-level names hidden by mounts; they are skipped in the root walk.
func (s *HTTPStaticServer) contentRoots(realPath string) (roots []contentRoot, skip map[string]bool) {
	roots = []contentRoot{{srv: s, dir: realPath}}
	if filepath.Clean(realPath) != filepath.Clean(s.Root) {
		return roots, nil
	}
	names := make([]string, 0, len(s.virtualDirs))
	for name := range s.virtualDirs {
		names = append(names, name)
	}
	sort.Strings(names)
	skip = make(map[string]bool, len(names))
	for _, name := range names {
		skip[name] = true
		mount := s.virtualDirs[name]
		if checkMountDir(mount.Root) != nil {
			continue // offline mounts are listed as broken, not searched
		}
		roots = append(roots, contentRoot{srv: mount, dir: mount.Root, label: name + "/"})
	}
	return roots, skip
}

type contentJob struct {
	real  string
	path  string // shown in results, relative to the current view
	href  string // URL path of the file
	sniff bool   // check the header for NUL bytes before reading
	// Changelog: 20261225-0923 policy and mask let safe mode check the file and mask config lines before matching
	policy *safemode.Policy
	mask   bool // config-like file: each line is masked before matching and in snippets
}

// contentWalker collects candidate files. It only reads directory entries and file info, not contents.
type contentWalker struct {
	ctx     context.Context
	exts    map[string]bool
	anyType bool
	entries int
	jobs    []contentJob
	limited bool
	reason  string
}

func (w *contentWalker) walk(srv *HTTPStaticServer, dir, display string, skip map[string]bool) {
	if w.limited || w.ctx.Err() != nil {
		return
	}
	ac := srv.readAccessConf(dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if w.limited || w.ctx.Err() != nil {
			return
		}
		name := e.Name()
		// Hidden entries (such as .git) are never searched; symlinks are skipped, matching the filename index.
		if strings.HasPrefix(name, ".") || skip[name] || !ac.canAccess(name) {
			continue
		}
		w.entries++
		if w.entries > contentSearchMaxEntries {
			w.limited = true
			w.reason = "too many files"
			return
		}
		full := filepath.Join(dir, name)
		if e.IsDir() {
			w.walk(srv, full, display+name+"/", nil)
			continue
		}
		if !e.Type().IsRegular() {
			continue
		}
		// Changelog: 20261225-0923 blocked names are never searched
		if srv.Policy.NameBlocked(name) {
			continue
		}
		ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
		if !w.anyType && !w.exts[ext] {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 || info.Size() > contentSearchMaxFileSize {
			continue
		}
		rel, err := filepath.Rel(srv.Root, full)
		if err != nil {
			continue
		}
		w.jobs = append(w.jobs, contentJob{
			real:   full,
			path:   display + name,
			href:   srv.Prefix + "/" + escapeURLPath(filepath.ToSlash(rel)),
			sniff:  w.anyType,
			policy: srv.Policy,
			mask:   srv.Policy.IsConfigCandidate(name),
		})
	}
}

func escapeURLPath(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// openTextReader returns a reader that yields UTF-8 text for the file. The first bytes decide the
// encoding: valid UTF-8 is read as-is, GBK is decoded on the fly, and anything else is searched as raw bytes.
// When sniff is set, a NUL byte in the header rejects the file as binary. The file is rewound first.
func openTextReader(f *os.File, sniff bool) (io.Reader, bool) {
	buf := make([]byte, contentSearchHeaderSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, false
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	head := buf[:n]
	if sniff && bytes.IndexByte(head, 0) >= 0 {
		return nil, false
	}
	if looksUTF8(head) {
		return f, true
	}
	if looksGBK(head, n == contentSearchHeaderSize) {
		return transform.NewReader(f, simplifiedchinese.GBK.NewDecoder()), true
	}
	return f, true
}

// looksUTF8 accepts a header cut in the middle of a multi-byte character at its end.
func looksUTF8(head []byte) bool {
	end := len(head)
	for i := 1; i <= utf8.UTFMax && i <= len(head); i++ {
		b := head[len(head)-i]
		if utf8.RuneStart(b) {
			if !utf8.FullRune(head[len(head)-i:]) {
				end = len(head) - i
			}
			break
		}
	}
	return utf8.Valid(head[:end])
}

// looksGBK reports whether the header decodes as GBK. cut means the header was truncated,
// so a lead byte at its end is not an error.
func looksGBK(head []byte, cut bool) bool {
	if cut && len(head) > 0 && head[len(head)-1] >= 0x81 {
		head = head[:len(head)-1]
	}
	_, err := simplifiedchinese.GBK.NewDecoder().Bytes(head)
	return err == nil
}

// snippetAround returns a window of about contentSearchSnippetBytes around idx, cut on UTF-8 boundaries.
func snippetAround(line string, idx int) string {
	if len(line) <= contentSearchSnippetBytes {
		return line
	}
	if idx < 0 {
		idx = 0
	}
	if idx > len(line) {
		idx = len(line)
	}
	start := idx - contentSearchSnippetBytes/3
	if start < 0 {
		start = 0
	}
	end := start + contentSearchSnippetBytes
	if end > len(line) {
		end = len(line)
		start = end - contentSearchSnippetBytes
		if start < 0 {
			start = 0
		}
	}
	for start > 0 && start < end && !utf8.RuneStart(line[start]) {
		start++
	}
	for end < len(line) && end > start && !utf8.RuneStart(line[end]) {
		end--
	}
	s := line[start:end]
	if start > 0 {
		s = "…" + s
	}
	if end < len(line) {
		s += "…"
	}
	return s
}

type contentSnippet struct {
	N int    `json:"n"`
	T string `json:"t"`
}

type contentFileHit struct {
	Type     string           `json:"type"`
	Path     string           `json:"path"`
	Href     string           `json:"href"`
	Matches  int              `json:"matches"`
	Snippets []contentSnippet `json:"snippets"`
}

// searchContentFile returns ok only when every include term appears in the file and no exclude term does.
func searchContentFile(ctx context.Context, job contentJob, q contentQuery) (contentFileHit, bool) {
	f, err := os.Open(job.real)
	if err != nil {
		return contentFileHit{}, false
	}
	defer f.Close()

	// Changelog: 20261225-0923 safe mode: a file that serving would block is not searched either
	if job.policy.On() && !safeSearchAllowed(job) {
		return contentFileHit{}, false
	}

	r, ok := openTextReader(f, job.sniff)
	if !ok {
		return contentFileHit{}, false
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), contentSearchMaxLineSize)
	seen := make([]bool, len(q.include))
	var hit contentFileHit
	lineNo := 0
	for sc.Scan() {
		lineNo++
		if lineNo%1024 == 0 && ctx.Err() != nil {
			return contentFileHit{}, false
		}
		line := sc.Text()
		// Changelog: 20261225-0923 masked before matching, so a hidden value cannot be found by searching for it
		if job.mask {
			masked, _ := job.policy.Redact([]byte(line))
			line = string(masked)
		}
		lower := strings.ToLower(line)
		for _, t := range q.exclude {
			if strings.Contains(lower, t) {
				return contentFileHit{}, false
			}
		}
		idx := -1
		for i, t := range q.include {
			if p := strings.Index(lower, t); p >= 0 {
				seen[i] = true
				if idx < 0 || p < idx {
					idx = p
				}
			}
		}
		if idx < 0 {
			continue
		}
		hit.Matches++
		if len(hit.Snippets) < contentSearchMaxSnippets {
			hit.Snippets = append(hit.Snippets, contentSnippet{N: lineNo, T: snippetAround(line, idx)})
		}
	}
	if sc.Err() != nil {
		return contentFileHit{}, false
	}
	for _, ok := range seen {
		if !ok {
			return contentFileHit{}, false
		}
	}
	if hit.Matches == 0 {
		return contentFileHit{}, false
	}
	hit.Type = "file"
	hit.Path = job.path
	hit.Href = job.href
	return hit, true
}

// hContentSearch streams NDJSON: one "start" line, "file" lines as matches are found,
// "progress" lines while working, and a final "done" line. Requests are cancelled with the client connection.
func (s *HTTPStaticServer) hContentSearch(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	query := parseContentQuery(r.FormValue("search"))
	if len(query.include) == 0 {
		http.Error(w, "keyword required", http.StatusBadRequest)
		return
	}
	exts, anyType, ok := parseContentTypes(r.Form["ext"])
	if !ok {
		http.Error(w, "no file type selected", http.StatusBadRequest)
		return
	}
	realPath := s.getRealPath(r)
	if !isDir(realPath) {
		http.Error(w, "not a directory", http.StatusNotFound)
		return
	}

	roots, skip := s.contentRoots(realPath)
	walker := &contentWalker{ctx: r.Context(), exts: exts, anyType: anyType}
	for i, root := range roots {
		var rootSkip map[string]bool
		if i == 0 {
			rootSkip = skip
		}
		walker.walk(root.srv, root.dir, root.label, rootSkip)
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	send := func(v interface{}) {
		enc.Encode(v) // a write error means the client left; the context cancels the search
		if flusher != nil {
			flusher.Flush()
		}
	}
	send(map[string]interface{}{"type": "start", "total": len(walker.jobs)})

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	jobCh := make(chan contentJob)
	hitCh := make(chan contentFileHit)
	var processed int64

	go func() {
		defer close(jobCh)
		for _, j := range walker.jobs {
			select {
			case jobCh <- j:
			case <-ctx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobCh {
				if ctx.Err() == nil {
					if hit, ok := searchContentFile(ctx, j, query); ok {
						hitCh <- hit
					}
				}
				atomic.AddInt64(&processed, 1)
			}
		}()
	}
	go func() {
		wg.Wait()
		close(hitCh)
	}()

	// Only this goroutine writes to w. After the limits are hit it keeps draining hitCh
	// so the workers can exit.
	ticker := time.NewTicker(contentSearchProgressEvery)
	defer ticker.Stop()
	truncated := walker.limited
	reason := walker.reason
	files, matches := 0, 0
	stop := func(why string) {
		if !truncated {
			truncated = true
			reason = why
		}
		cancel()
	}
	for hitCh != nil {
		select {
		case hit, open := <-hitCh:
			if !open {
				hitCh = nil
				continue
			}
			if truncated {
				continue
			}
			files++
			matches += hit.Matches
			send(hit)
			if files >= contentSearchMaxFiles {
				stop("too many files matched")
			} else if matches >= contentSearchMaxMatches {
				stop("too many matches")
			}
		case <-ticker.C:
			send(map[string]interface{}{"type": "progress", "done": atomic.LoadInt64(&processed)})
		}
	}
	send(map[string]interface{}{
		"type":      "done",
		"done":      atomic.LoadInt64(&processed),
		"files":     files,
		"matches":   matches,
		"truncated": truncated,
		"reason":    reason,
	})
}
