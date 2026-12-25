package main

// Changelog: 20261225-0923 safe mode HTTP glue: file checks, masked responses, active and binary content headers, zip filter

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/codeskyblue/gohttpserver/safemode"
)

// This file is the only place where safe mode meets the HTTP handlers. The
// rules live in package safemode; the handlers call the helpers below at a few
// fixed points.

// safeHead reads what safe mode needs to decide a regular file: the whole file
// when it fits in MaxScanSize, otherwise only its first MaxScanSize bytes.
func safeHead(realPath string, size int64, limit int64) (src []byte, complete bool, err error) {
	f, err := os.Open(realPath)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	complete = size <= limit
	n := limit
	if size < n {
		n = size
	}
	src = make([]byte, n)
	read, err := io.ReadFull(f, src)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, false, err
	}
	return src[:read], complete, nil
}

// safeCheck decides a file. ok is false when safe mode is off or the path is
// not a regular file, in which case the caller keeps its normal behaviour.
func (s *HTTPStaticServer) safeCheck(realPath string) (v safemode.Verdict, src []byte, ok bool, err error) {
	if !s.Policy.On() {
		return v, nil, false, nil
	}
	fi, err := os.Stat(realPath)
	if err != nil || !fi.Mode().IsRegular() {
		return v, nil, false, err
	}
	name := filepath.Base(realPath)
	if s.Policy.NameBlocked(name) {
		return safemode.Verdict{Blocked: true, Reason: "name"}, nil, true, nil
	}
	src, complete, err := safeHead(realPath, fi.Size(), s.Policy.MaxScanSize())
	if err != nil {
		return v, nil, false, err
	}
	return s.Policy.Inspect(name, src, complete), src, true, nil
}

// safeBlocked reports whether a file must be hidden from the caller. Errors count as not blocked, so the normal path reports them.
func (s *HTTPStaticServer) safeBlocked(realPath string) bool {
	v, _, ok, err := s.safeCheck(realPath)
	return err == nil && ok && v.Blocked
}

// applySafeMode runs the safe mode checks for a file request. A blocked file
// gets a 404 and handled is true. Otherwise the active-content and binary
// headers are set, and masked holds the bytes to serve instead of the file
// (nil means serve the file as stored).
func (s *HTTPStaticServer) applySafeMode(w http.ResponseWriter, r *http.Request, realPath string) (masked []byte, handled bool) {
	v, src, ok, err := s.safeCheck(realPath)
	if err != nil || !ok {
		return nil, false
	}
	if v.Blocked {
		log.Printf("safe mode blocks %s (%s)", realPath, v.Reason)
		http.NotFound(w, r)
		return nil, true
	}

	name := filepath.Base(realPath)
	if safemode.IsActiveContent(name) {
		if s.Policy.ActiveContent() == "attachment" {
			w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(name))
		} else {
			// Same-origin scripts in uploaded pages would otherwise run with this site's cookies and storage.
			w.Header().Set("Content-Security-Policy", contentSecurityPolicy+"; sandbox allow-scripts")
		}
	} else if safemode.Classify(src) == safemode.KindBinary && r.FormValue("download") != "true" && !inlineBinaryType(name) {
		// Other binary files are download-only. Media and PDF stay viewable.
		w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(name))
	}

	if v.Redacted {
		log.Printf("safe mode masks values in %s", realPath)
		return v.Content, false
	}
	return nil, false
}

// inlineBinaryType reports whether a binary file keeps its inline display: video, audio and PDF.
func inlineBinaryType(name string) bool {
	ct := mime.TypeByExtension(filepath.Ext(name))
	return strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") || ct == "application/pdf"
}

// serveMaskedContent answers with bytes that differ from the file on disk.
// Range is ignored, since its offsets refer to the stored file.
func serveMaskedContent(w http.ResponseWriter, r *http.Request, realPath string, body []byte) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Masked content is text, so a type browsers would download (e.g. .crt) is replaced by text/plain.
	ctype := mime.TypeByExtension(filepath.Ext(realPath))
	if !browserShowable(ctype) {
		ctype = "text/plain; charset=utf-8"
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodHead {
		return
	}
	w.Write(body)
}

// safeZipFilter is the zip hook: blocked files are left out, and masked files are written masked.
func (s *HTTPStaticServer) safeZipFilter() zipFilter {
	if !s.Policy.On() {
		return nil
	}
	return func(abspath string) ([]byte, bool) {
		v, _, ok, err := s.safeCheck(abspath)
		if err != nil || !ok {
			return nil, false
		}
		if v.Blocked {
			return nil, true
		}
		return v.Content, false
	}
}

// safeSearchAllowed reports whether a content search may read the file. It applies the same rules as serving.
func safeSearchAllowed(job contentJob) bool {
	fi, err := os.Stat(job.real)
	if err != nil {
		return false
	}
	src, complete, err := safeHead(job.real, fi.Size(), job.policy.MaxScanSize())
	if err != nil {
		return false
	}
	return !job.policy.Inspect(filepath.Base(job.real), src, complete).Blocked
}
