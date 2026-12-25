package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/ioutil"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"regexp"

	"github.com/codeskyblue/gohttpserver/safemode"
	"github.com/go-yaml/yaml"
	"github.com/gorilla/mux"
	"github.com/shogo82148/androidbinary/apk"
)

const YAMLCONF = ".ghs.yml"

// Vue 1.0 compiles every template expression with new Function, so the
// dashboard needs 'unsafe-eval'; without it Vue silently swaps in noop getters
// and the whole listing (v-if/v-for and all bindings) stops rendering. The
// remaining directives still stop uploaded pages from loading remote scripts
// or framing us, which is what this policy defends against.
// Changelog: 20261225-1038 font-src allows data: so the inline octicons font in github-markdown.css loads
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; media-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'self'; object-src 'none'; frame-ancestors 'none'"

// maxEditableFileSize caps the online editor. The page loads the whole file in
// a textarea and posts it back, so a bigger file would be slow and likely OOM
// the browser tab instead of being useful.
const maxEditableFileSize = 2 << 20

type ApkInfo struct {
	PackageName  string `json:"packageName"`
	MainActivity string `json:"mainActivity"`
	Version      struct {
		Code int    `json:"code"`
		Name string `json:"name"`
	} `json:"version"`
}

type IndexFileItem struct {
	Path string
	Info os.FileInfo
}

type Directory struct {
	size  map[string]int64
	mutex *sync.RWMutex
}

type HTTPStaticServer struct {
	Root             string
	Prefix           string
	Upload           bool
	Delete           bool
	Title            string
	Theme            string
	PlistProxy       string
	GoogleTrackerID  string
	AuthType         string
	DeepPathMaxDepth int
	NoIndex          bool
	// Changelog: 20261218-1555 Transform is the default for folders without their own transform key in .ghs.yml
	Transform bool
	// Changelog: 20261225-0923 Policy is the safe mode rules shared with mounts; nil means safe mode is off
	Policy *safemode.Policy

	indexes []IndexFileItem
	// virtualDirs maps mount names (no leading slash) to the mount's server; set on the root server only.
	virtualDirs map[string]*HTTPStaticServer
	m           *mux.Router
	bufPool     sync.Pool // use sync.Pool caching buf to reduce gc ratio
}

func NewHTTPStaticServer(root string, noIndex bool) *HTTPStaticServer {
	// if root == "" {
	// 	root = "./"
	// }
	// root = filepath.ToSlash(root)
	root = filepath.ToSlash(filepath.Clean(root))
	if !strings.HasSuffix(root, "/") {
		root = root + "/"
	}
	log.Printf("root path: %s\n", root)
	m := mux.NewRouter()
	s := &HTTPStaticServer{
		Root:  root,
		Theme: "black",
		m:     m,
		bufPool: sync.Pool{
			New: func() interface{} { return make([]byte, 32*1024) },
		},
		NoIndex:   noIndex,
		Transform: true,
	}

	if !noIndex {
		go func() {
			time.Sleep(1 * time.Second)
			for {
				startTime := time.Now()
				log.Println("Started making search index")
				s.makeIndex()
				log.Printf("Completed search index in %v", time.Since(startTime))
				//time.Sleep(time.Second * 1)
				time.Sleep(time.Minute * 10)
			}
		}()
	}

	// routers for Apple *.ipa
	m.HandleFunc("/-/ipa/plist/{path:.*}", s.hPlist)
	m.HandleFunc("/-/ipa/link/{path:.*}", s.hIpaLink)
	m.HandleFunc("/-/video-player/{path:.*}", s.hVideoPlayer)

	m.HandleFunc("/{path:.*}", s.hIndex).Methods("GET", "HEAD")
	m.HandleFunc("/{path:.*}", s.hUploadOrMkdir).Methods("POST")
	m.HandleFunc("/{path:.*}", s.hDelete).Methods("DELETE")
	return s
}

func (s *HTTPStaticServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Defense-in-depth for uploaded content and README previews.
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	s.m.ServeHTTP(w, r)
}

// Return real path with Seperator(/)
func (s *HTTPStaticServer) getRealPath(r *http.Request) string {
	path := mux.Vars(r)["path"]
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	path = filepath.Clean(path) // prevent .. for safe issues
	relativePath, err := filepath.Rel(s.Prefix, path)
	if err != nil {
		relativePath = path
	}
	realPath := filepath.Join(s.Root, relativePath)
	return filepath.ToSlash(realPath)
}

// pathAccessible reports whether every directory on realPath, and the final
// name, is allowed by the accessTables of the directory that contains it.
// Changelog: 20261225-1028 direct URLs obey accessTables the same way listings do
func (s *HTTPStaticServer) pathAccessible(realPath string) bool {
	rel, err := filepath.Rel(s.Root, realPath)
	if err != nil || rel == "." {
		return true
	}
	dir := s.Root
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		if name == "" || name == "." {
			continue
		}
		ac := s.readAccessConf(dir)
		if !ac.canAccess(name) {
			return false
		}
		dir = filepath.Join(dir, name)
	}
	return true
}

func (s *HTTPStaticServer) hIndex(w http.ResponseWriter, r *http.Request) {
	path := mux.Vars(r)["path"]
	realPath := s.getRealPath(r)
	// Changelog: 20261225-1028 entries hidden by accessTables answer 404 here, as they are absent from listings
	if !s.pathAccessible(realPath) {
		http.NotFound(w, r)
		return
	}
	// Changelog: 20261218-0910 mode=content routes to the streaming content search (contentsearch.go)
	if r.FormValue("json") == "true" && r.FormValue("mode") == "content" {
		s.hContentSearch(w, r)
		return
	}
	if r.FormValue("json") == "true" {
		s.hJSONList(w, r)
		return
	}

	if r.FormValue("op") == "info" {
		s.hInfo(w, r)
		return
	}

	if r.FormValue("op") == "archive" {
		s.hZip(w, r)
		return
	}

	if r.FormValue("op") == "edit" {
		s.hEdit(w, r)
		return
	}

	log.Println("GET", path, realPath)
	if r.FormValue("raw") == "false" || isDir(realPath) {
		if r.Method == "HEAD" {
			return
		}
		renderHTML(w, "assets/index.html", s)
	} else {
		if filepath.Base(path) == YAMLCONF {
			auth := s.readAccessConf(realPath)
			if !auth.Delete {
				http.Error(w, "Security warning, not allowed to read", http.StatusForbidden)
				return
			}
		}
		// Changelog: 20261225-0923 safe mode runs before rendering: blocked files get 404, masked files are served masked (safemode_server.go)
		masked, handled := s.applySafeMode(w, r, realPath)
		if handled {
			return
		}
		// Changelog: 20261218-1555 markdown and code files are rendered for page navigations (transform.go)
		if s.serveTransformed(w, r, realPath, masked) {
			return
		}
		if r.FormValue("download") == "true" {
			w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(filepath.Base(path)))
		}
		if masked != nil {
			serveMaskedContent(w, r, realPath, masked)
			return
		}
		// Changelog: 20261218-1622 raw files get nosniff, and text without a known type is served as text/plain (transform.go)
		serveRawFile(w, r, realPath)
	}
}

type editBreadcrumb struct {
	Name string
	Path string
	Link bool
}

type editPageData struct {
	Title      string
	Theme      string
	Prefix     string
	FileName   string
	Breadcrumb []editBreadcrumb
}

// editBreadcrumbs builds the breadcrumb for the editor from the request path.
// Segments stay percent-escaped so a file name with spaces or delimiters cannot
// break the links.
func editBreadcrumbs(requestPath, prefix string) []editBreadcrumb {
	relativePath := strings.TrimPrefix(requestPath, prefix)
	parts := strings.Split(strings.Trim(relativePath, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		return nil
	}
	crumbs := make([]editBreadcrumb, 0, len(parts))
	for i, part := range parts {
		escaped := make([]string, 0, i+1)
		for _, segment := range parts[:i+1] {
			escaped = append(escaped, url.PathEscape(segment))
		}
		crumbs = append(crumbs, editBreadcrumb{
			Name: part,
			Path: prefix + "/" + strings.Join(escaped, "/"),
			// The last crumb is the file being edited and has no useful target.
			Link: i < len(parts)-1,
		})
	}
	return crumbs
}

func (s *HTTPStaticServer) hEdit(w http.ResponseWriter, r *http.Request) {
	realPath := s.getRealPath(r)

	fi, err := os.Stat(realPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !fi.Mode().IsRegular() {
		http.Error(w, "Only regular files can be edited", http.StatusBadRequest)
		return
	}
	// Changelog: 20261225-0923 safe mode: blocked files are hidden; masked files cannot be edited, since saving would write the masked values back
	if v, _, ok, err := s.safeCheck(realPath); err == nil && ok {
		if v.Blocked {
			http.NotFound(w, r)
			return
		}
		if v.Redacted {
			http.Error(w, "Edit forbidden: safe mode masks secrets in this file", http.StatusForbidden)
			return
		}
	}
	if fi.Size() > maxEditableFileSize {
		http.Error(w, "File is too large to edit (limit 2 MB)", http.StatusRequestEntityTooLarge)
		return
	}

	auth := s.readAccessConf(realPath)
	// Editing reuses the upload permission: saving posts to the regular upload
	// endpoint, so a second switch could only ever disagree with it.
	if !auth.canUpload(r) {
		http.Error(w, "Edit forbidden", http.StatusForbidden)
		return
	}
	// .ghs.yml can only be read with delete permission, so requiring it here
	// keeps the editor from opening a file whose content it may not load.
	if filepath.Base(realPath) == YAMLCONF && !auth.canDelete(r) {
		http.Error(w, "Edit forbidden", http.StatusForbidden)
		return
	}

	renderHTML(w, "assets/edit.html", editPageData{
		Title:      s.Title,
		Theme:      s.Theme,
		Prefix:     s.Prefix,
		FileName:   filepath.Base(realPath),
		Breadcrumb: editBreadcrumbs(r.URL.Path, s.Prefix),
	})
}

func (s *HTTPStaticServer) hDelete(w http.ResponseWriter, req *http.Request) {
	path := mux.Vars(req)["path"]
	realPath := s.getRealPath(req)
	// path = filepath.Clean(path) // for safe reason, prevent path contain ..
	auth := s.readAccessConf(realPath)
	if !auth.canDelete(req) {
		http.Error(w, "Delete forbidden", http.StatusForbidden)
		return
	}

	// TODO: path safe check
	err := os.RemoveAll(realPath)
	if err != nil {
		pathErr, ok := err.(*os.PathError)
		if ok {
			http.Error(w, pathErr.Op+" "+path+": "+pathErr.Err.Error(), 500)
		} else {
			http.Error(w, err.Error(), 500)
		}
		return
	}
	w.Write([]byte("Success"))
}

// maxUploadFieldSize bounds a non-file multipart field. Filenames and tokens
// are small; without a limit a single field could grow the heap instead of the
// file body, which is the bug this handler avoids (issue #200).
const maxUploadFieldSize = 4096

func (s *HTTPStaticServer) hUploadOrMkdir(w http.ResponseWriter, req *http.Request) {
	// Changelog: 20261218-1555 POST ?op=transform&enable=... switches automatic rendering for this folder (transform.go)
	if req.URL.Query().Get("op") == "transform" {
		s.hSetTransform(w, req)
		return
	}
	dirpath := s.getRealPath(req)

	auth := s.readAccessConf(dirpath)
	// The upload token may be a form field that follows the file part, so the
	// final decision is made after the body has been streamed. Only the query
	// string and the session count here: req.FormValue would run
	// ParseMultipartForm and keep up to 32MB of every upload in memory, which
	// is what made repeated 100MB uploads grow the heap.
	allowed := auth.canUpload(req)

	// Read the parts one by one and stream the file straight to disk instead
	// of letting ParseMultipartForm buffer them.
	reader, err := req.MultipartReader()
	if err != nil {
		// Not a multipart upload: only mkdir is possible, as before, and the
		// token can still be a regular urlencoded form value.
		if !allowed {
			allowed = auth.canUploadWithToken(req, req.PostFormValue("token"))
		}
		if !allowed {
			http.Error(w, "Upload forbidden", http.StatusForbidden)
			return
		}
		if err := os.MkdirAll(dirpath, os.ModePerm); err != nil {
			log.Println("Create directory:", err)
			http.Error(w, "Directory create "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeMkdirResponse(w, dirpath)
		return
	}

	dirExisted := true
	if _, err := os.Stat(dirpath); os.IsNotExist(err) {
		dirExisted = false
		if err := os.MkdirAll(dirpath, os.ModePerm); err != nil {
			log.Println("Create directory:", err)
			http.Error(w, "Directory create "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	var (
		tmpFile      *os.File
		tmpPath      string
		partFilename string
		filename     string
		token        string
		unzip        bool
		parseErr     error
		copyErr      error
	)
	renamed := false
	defer func() {
		if tmpFile != nil {
			tmpFile.Close()
		}
		// A failed or rejected upload must not leave .upload-*.tmp behind.
		if tmpPath != "" && !renamed {
			os.Remove(tmpPath)
		}
	}()

	buf := s.bufPool.Get().([]byte)
	defer s.bufPool.Put(buf)

	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			parseErr = err
			break
		}

		if part.FormName() == "file" && part.FileName() != "" {
			if tmpFile != nil { // FormFile only ever used the first file part
				continue
			}
			partFilename = part.FileName()
			// Write to a temporary file in the destination directory first and
			// rename it at the end, so concurrent downloads never see a
			// partially written file (see #245).
			tmpFile, err = os.CreateTemp(dirpath, ".upload-*.tmp")
			if err != nil {
				log.Println("Create temp file:", err)
				http.Error(w, "File create "+err.Error(), http.StatusInternalServerError)
				return
			}
			tmpPath = tmpFile.Name()
			// os.CreateTemp uses 0600, keep uploads readable like os.Create did.
			if err = tmpFile.Chmod(0644); err != nil {
				log.Println("Chmod temp file:", err)
			}
			_, copyErr = io.CopyBuffer(tmpFile, part, buf)
			if copyErr == nil {
				copyErr = tmpFile.Sync()
			}
			if closeErr := tmpFile.Close(); copyErr == nil && closeErr != nil {
				copyErr = closeErr
			}
			tmpFile = nil // closed
			continue
		}

		switch part.FormName() {
		case "filename":
			if filename == "" { // like FormValue, the first value wins
				filename = readUploadField(part)
			}
		case "token":
			if token == "" {
				token = readUploadField(part)
			}
		case "unzip":
			unzip = readUploadField(part) == "true"
		}
	}

	if !allowed && token != "" {
		allowed = auth.canUploadWithToken(req, token)
	}
	if !allowed {
		// Untrusted tokens are only known after the body has been read, so an
		// unauthorized upload may already have created a directory and a
		// temporary file. Remove them again.
		if tmpPath != "" {
			os.Remove(tmpPath)
			tmpPath = ""
		}
		if !dirExisted {
			os.Remove(dirpath) // only succeeds while the directory is empty
		}
		http.Error(w, "Upload forbidden", http.StatusForbidden)
		return
	}

	if parseErr != nil {
		log.Println("Parse form file:", parseErr)
		http.Error(w, parseErr.Error(), http.StatusInternalServerError)
		return
	}
	if copyErr != nil {
		log.Println("Handle upload file:", copyErr)
		http.Error(w, copyErr.Error(), http.StatusInternalServerError)
		return
	}

	if tmpPath == "" { // only mkdir
		writeMkdirResponse(w, dirpath)
		return
	}

	if filename == "" {
		filename = partFilename
	}
	if err := checkFilename(filename); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	dstPath := filepath.Join(dirpath, filename)
	if err := os.Rename(tmpPath, dstPath); err != nil {
		log.Println("Handle upload file:", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	renamed = true

	w.Header().Set("Content-Type", "application/json;charset=utf-8")

	if unzip {
		err := unzipFile(dstPath, dirpath)
		os.Remove(dstPath)
		message := "success"
		if err != nil {
			message = err.Error()
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":     err == nil,
			"description": message,
		})
		return
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":     true,
		"destination": dstPath,
	})
}

// readUploadField reads a small non-file multipart field.
func readUploadField(part *multipart.Part) string {
	data, err := io.ReadAll(io.LimitReader(part, maxUploadFieldSize))
	if err != nil {
		return ""
	}
	return string(data)
}

func writeMkdirResponse(w http.ResponseWriter, dirpath string) {
	w.Header().Set("Content-Type", "application/json;charset=utf-8")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"success":     true,
		"destination": dirpath,
	})
}

type FileJSONInfo struct {
	Name    string      `json:"name"`
	Type    string      `json:"type"`
	Size    int64       `json:"size"`
	Path    string      `json:"path"`
	ModTime int64       `json:"mtime"`
	Extra   interface{} `json:"extra,omitempty"`
}

// path should be absolute
func parseApkInfo(path string) (ai *ApkInfo) {
	defer func() {
		if err := recover(); err != nil {
			log.Println("parse-apk-info panic:", err)
		}
	}()
	apkf, err := apk.OpenFile(path)
	if err != nil {
		return
	}
	ai = &ApkInfo{}
	ai.MainActivity, _ = apkf.MainActivity()
	ai.PackageName = apkf.PackageName()
	ai.Version.Code = apkf.Manifest().VersionCode
	ai.Version.Name = apkf.Manifest().VersionName
	return
}

func (s *HTTPStaticServer) hInfo(w http.ResponseWriter, r *http.Request) {
	path := mux.Vars(r)["path"]
	relPath := s.getRealPath(r)
	// Changelog: 20261225-0923 safe mode hides blocked files from info too
	if s.safeBlocked(relPath) {
		http.NotFound(w, r)
		return
	}

	fi, err := os.Stat(relPath)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	fji := &FileJSONInfo{
		Name:    fi.Name(),
		Size:    fi.Size(),
		Path:    path,
		ModTime: fi.ModTime().UnixNano() / 1e6,
	}
	ext := filepath.Ext(path)
	switch ext {
	case ".md":
		fji.Type = "markdown"
	case ".apk":
		fji.Type = "apk"
		fji.Extra = parseApkInfo(relPath)
	case "":
		fji.Type = "dir"
	default:
		fji.Type = "text"
	}
	data, _ := json.Marshal(fji)
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// Changelog: 20261225-0938 archives apply the same accessTables rules as the listing
func (s *HTTPStaticServer) hZip(w http.ResponseWriter, r *http.Request) {
	// Changelog: 20261225-0938 archives apply accessTables and the safe mode rules
	CompressToZip(w, s.getRealPath(r), s.zipAccessFilter(), s.safeZipFilter())
}

// zipAccessFilter applies accessTables to archive entries the way the listing does:
// an entry is included only when its parent directory's rules allow its name.
// The rules are read once per directory.
func (s *HTTPStaticServer) zipAccessFilter() func(path string, info os.FileInfo) bool {
	confs := make(map[string]AccessConf)
	return func(path string, info os.FileInfo) bool {
		dir := filepath.Dir(path)
		ac, ok := confs[dir]
		if !ok {
			ac = s.readAccessConf(dir)
			confs[dir] = ac
		}
		return ac.canAccess(info.Name())
	}
}

func (s *HTTPStaticServer) hUnzip(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	zipPath, path := vars["zip_path"], vars["path"]
	ctype := mime.TypeByExtension(filepath.Ext(path))
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	err := ExtractFromZip(filepath.Join(s.Root, zipPath), path, w)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
}

func combineURL(r *http.Request, path string) *url.URL {
	// r.URL.Scheme is empty for incoming server requests, so the scheme must be
	// derived from the TLS state of the connection instead.
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return &url.URL{
		Scheme: scheme,
		Host:   r.Host,
		Path:   path,
	}
}

func (s *HTTPStaticServer) hPlist(w http.ResponseWriter, r *http.Request) {
	path := mux.Vars(r)["path"]
	// rename *.plist to *.ipa
	if filepath.Ext(path) == ".plist" {
		path = path[0:len(path)-6] + ".ipa"
	}

	relPath := s.getRealPath(r)
	plinfo, err := parseIPA(relPath)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	baseURL := &url.URL{
		Scheme: scheme,
		Host:   r.Host,
	}
	data, err := generateDownloadPlist(baseURL, path, plinfo)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/xml")
	w.Write(data)
}

func (s *HTTPStaticServer) hIpaLink(w http.ResponseWriter, r *http.Request) {
	path := mux.Vars(r)["path"]
	var plistUrl string

	if r.TLS != nil {
		plistUrl = combineURL(r, "/-/ipa/plist/"+path).String()
	} else if s.PlistProxy != "" {
		// Generate the plist in-process. Building it via an HTTP request to
		// ourselves would derive the request target from the caller-controlled
		// Host header (SSRF, CWE-918).
		plinfo, err := parseIPA(s.getRealPath(r))
		if err != nil {
			log.Println("Generate plist:", err)
			http.Error(w, "plist generation failed", http.StatusInternalServerError)
			return
		}
		data, err := generateDownloadPlist(combineURL(r, path), path, plinfo)
		if err != nil {
			log.Println("Generate plist:", err)
			http.Error(w, "plist generation failed", http.StatusInternalServerError)
			return
		}
		plistUrl, err = s.genPlistLink(data)
		if err != nil {
			log.Println("Generate plist link:", err)
			http.Error(w, "plist generation failed", http.StatusInternalServerError)
			return
		}
	} else {
		http.Error(w, "500: Server should be https:// or provide valid plistproxy", 500)
		return
	}

	w.Header().Set("Content-Type", "text/html")
	log.Println("PlistURL:", plistUrl)
	renderHTML(w, "assets/ipa-install.html", map[string]string{
		"Name":      filepath.Base(path),
		"PlistLink": plistUrl,
	})
}

func (s *HTTPStaticServer) genPlistLink(data []byte) (plistUrl string, err error) {
	// Maybe need a proxy, a little slowly now.
	pp := s.PlistProxy
	if pp == "" {
		pp = defaultPlistProxy
	}
	retData, err := http.Post(pp, "text/xml", bytes.NewBuffer(data))
	if err != nil {
		return
	}
	defer retData.Body.Close()

	jsonData, _ := ioutil.ReadAll(retData.Body)
	var ret map[string]string
	if err = json.Unmarshal(jsonData, &ret); err != nil {
		return
	}
	plistUrl = pp + "/" + ret["key"]
	return
}

func (s *HTTPStaticServer) hFileOrDirectory(w http.ResponseWriter, r *http.Request) {
	serveRawFile(w, r, s.getRealPath(r))
}

type HTTPFileInfo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mtime"`
	// Changelog: 20261217-1310 broken marks a mount whose directory is currently unavailable
	Broken bool `json:"broken,omitempty"`
	// Changelog: 20261225-0923 protected marks a file blocked by safe mode: listed, but it cannot be opened
	Protected bool `json:"protected,omitempty"`
}

// totalIndexedSize sums the sizes of all files in the search index.
func (s *HTTPStaticServer) totalIndexedSize() int64 {
	var size int64
	for _, fitem := range s.indexes {
		size += fitem.Info.Size()
	}
	return size
}

type AccessTable struct {
	Regex string `yaml:"regex"`
	Allow bool   `yaml:"allow"`
}

type UserControl struct {
	Email string
	// Access bool
	Upload bool
	Delete bool
	Token  string
}

type AccessConf struct {
	Upload bool `yaml:"upload" json:"upload"`
	Delete bool `yaml:"delete" json:"delete"`
	// Changelog: 20261218-1555 transform turns automatic rendering of markdown and code files on or off for this folder and its children
	Transform    bool          `yaml:"transform" json:"transform"`
	Users        []UserControl `yaml:"users" json:"users"`
	AccessTables []AccessTable `yaml:"accessTables"`
}

var reCache = make(map[string]*regexp.Regexp)

func (c *AccessConf) canAccess(fileName string) bool {
	for _, table := range c.AccessTables {
		pattern, ok := reCache[table.Regex]
		if !ok {
			pattern, _ = regexp.Compile(table.Regex)
			reCache[table.Regex] = pattern
		}
		// skip wrong format regex
		if pattern == nil {
			continue
		}
		if pattern.MatchString(fileName) {
			return table.Allow
		}
	}
	return true
}

func (c *AccessConf) canDelete(r *http.Request) bool {
	session, err := store.Get(r, defaultSessionName)
	if err != nil {
		return c.Delete
	}
	val := session.Values["user"]
	if val == nil {
		return c.Delete
	}
	userInfo := val.(*UserInfo)
	for _, rule := range c.Users {
		if rule.Email == userInfo.Email {
			return rule.Delete
		}
	}
	return c.Delete
}

func (c *AccessConf) canUploadByToken(token string) bool {
	for _, rule := range c.Users {
		if rule.Token == token {
			return rule.Upload
		}
	}
	return c.Upload
}

// canUploadWithToken reports whether the request is allowed to upload. The
// token is taken from the query string or from formToken, which the multipart
// upload handler fills in from the body: calling r.FormValue there would
// buffer the whole upload in memory again (issue #200).
func (c *AccessConf) canUploadWithToken(r *http.Request, formToken string) bool {
	token := r.URL.Query().Get("token")
	if token == "" {
		token = formToken
	}
	if token != "" {
		return c.canUploadByToken(token)
	}
	session, err := store.Get(r, defaultSessionName)
	if err != nil {
		return c.Upload
	}
	val := session.Values["user"]
	if val == nil {
		return c.Upload
	}
	userInfo := val.(*UserInfo)

	for _, rule := range c.Users {
		if rule.Email == userInfo.Email {
			return rule.Upload
		}
	}
	return c.Upload
}

func (c *AccessConf) canUpload(r *http.Request) bool {
	return c.canUploadWithToken(r, "")
}

func (s *HTTPStaticServer) hJSONList(w http.ResponseWriter, r *http.Request) {
	requestPath := mux.Vars(r)["path"]
	realPath := s.getRealPath(r)
	search := r.FormValue("search")
	auth := s.readAccessConf(realPath)
	auth.Upload = auth.canUpload(r)
	auth.Delete = auth.canDelete(r)
	maxDepth := s.DeepPathMaxDepth

	// path string -> info os.FileInfo
	fileInfoMap := make(map[string]os.FileInfo, 0)

	if search != "" {
		// Changelog: 20261225-1118 name search filters index paths by the real directory relative to Root, since requestPath keeps the mount prefix (mounts found nothing); the 50 cap applies after the directory filter
		dirPrefix := ""
		if rel, err := filepath.Rel(s.Root, realPath); err == nil && rel != "." {
			dirPrefix = filepath.ToSlash(rel) + "/"
		}
		count := 0
		for _, item := range s.findIndex(search) {
			if !strings.HasPrefix(item.Path, dirPrefix) {
				continue
			}
			if count == 50 { // max 50
				break
			}
			count++
			fileInfoMap[filepath.Join(requestPath, strings.TrimPrefix(item.Path, dirPrefix))] = item.Info
		}
	} else {
		infos, err := ioutil.ReadDir(realPath)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		for _, info := range infos {
			fileInfoMap[filepath.Join(requestPath, info.Name())] = info
		}
	}

	// Changelog: 20261217-1300 root listing shows mounts as virtual dirs; a real entry with the same name is hidden
	atRoot := search == "" && filepath.Clean(realPath) == filepath.Clean(s.Root)

	// turn file list -> json
	lrs := make([]HTTPFileInfo, 0)
	for path, info := range fileInfoMap {
		if !auth.canAccess(info.Name()) {
			continue
		}
		if _, shadowed := s.virtualDirs[info.Name()]; atRoot && shadowed {
			continue
		}
		lr := HTTPFileInfo{
			Name:    info.Name(),
			Path:    path,
			ModTime: info.ModTime().UnixNano() / 1e6,
			// Changelog: 20261225-0923 blocked names stay in the listing, marked protected, so they are not confusing
			Protected: !info.IsDir() && s.Policy.NameBlocked(info.Name()),
		}
		if search != "" {
			name, err := filepath.Rel(requestPath, path)
			if err != nil {
				log.Println(requestPath, path, err)
			}
			lr.Name = filepath.ToSlash(name) // fix for windows
		}
		if info.IsDir() {
			name := deepPath(realPath, info.Name(), maxDepth)
			lr.Name = name
			lr.Path = filepath.Join(filepath.Dir(path), name)
			lr.Type = "dir"
			lr.Size = s.historyDirSize(lr.Path)
		} else {
			lr.Type = "file"
			lr.Size = info.Size() // formatSize(info)
		}
		lrs = append(lrs, lr)
	}

	if atRoot {
		for name, mount := range s.virtualDirs {
			// Changelog: 20261217-1310 offline mounts are listed with broken=true instead of being dropped
			entry := HTTPFileInfo{Name: name, Path: name, Type: "dir"}
			if err := checkMountDir(mount.Root); err != nil {
				entry.Broken = true
			} else {
				if fi, err := os.Stat(mount.Root); err == nil {
					entry.ModTime = fi.ModTime().UnixNano() / 1e6
				}
				// Not cached: a mount may come online later, and a size cached while it was offline would stay 0.
				entry.Size = mount.totalIndexedSize()
			}
			lrs = append(lrs, entry)
		}
	}

	data, _ := json.Marshal(map[string]interface{}{
		"files": lrs,
		"auth":  auth,
	})
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

var dirInfoSize = Directory{size: make(map[string]int64), mutex: &sync.RWMutex{}}

func (s *HTTPStaticServer) makeIndex() error {
	var indexes = make([]IndexFileItem, 0)
	var err = filepath.Walk(s.Root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			log.Printf("WARN: Visit path: %s error: %v", strconv.Quote(path), err)
			return filepath.SkipDir
			// return err
		}
		if info.IsDir() {
			return nil
		}

		path, _ = filepath.Rel(s.Root, path)
		path = filepath.ToSlash(path)
		indexes = append(indexes, IndexFileItem{path, info})
		return nil
	})
	s.indexes = indexes
	return err
}

func (s *HTTPStaticServer) historyDirSize(dir string) int64 {
	// Changelog: 20261217-1300 cache key includes Root so mounts with equal relative paths do not share sizes
	key := s.Root + dir
	dirInfoSize.mutex.RLock()
	size, ok := dirInfoSize.size[key]
	dirInfoSize.mutex.RUnlock()

	if ok {
		return size
	}

	for _, fitem := range s.indexes {
		if filepath.HasPrefix(fitem.Path, dir) {
			size += fitem.Info.Size()
		}
	}

	dirInfoSize.mutex.Lock()
	dirInfoSize.size[key] = size
	dirInfoSize.mutex.Unlock()

	return size
}

func (s *HTTPStaticServer) findIndex(text string) []IndexFileItem {
	ret := make([]IndexFileItem, 0)
	for _, item := range s.indexes {
		ok := true
		// search algorithm, space for AND
		for _, keyword := range strings.Fields(text) {
			needContains := true
			if strings.HasPrefix(keyword, "-") {
				needContains = false
				keyword = keyword[1:]
			}
			if keyword == "" {
				continue
			}
			ok = (needContains == strings.Contains(strings.ToLower(item.Path), strings.ToLower(keyword)))
			if !ok {
				break
			}
		}
		if ok {
			ret = append(ret, item)
		}
	}
	return ret
}

func (s *HTTPStaticServer) defaultAccessConf() AccessConf {
	return AccessConf{
		Upload:    s.Upload,
		Delete:    s.Delete,
		Transform: s.Transform,
	}
}

func (s *HTTPStaticServer) readAccessConf(realPath string) (ac AccessConf) {
	relativePath, err := filepath.Rel(s.Root, realPath)
	if err != nil || relativePath == "." || relativePath == "" { // actually relativePath is always "." if root == realPath
		ac = s.defaultAccessConf()
		realPath = s.Root
	} else {
		parentPath := filepath.Dir(realPath)
		ac = s.readAccessConf(parentPath)
	}
	if isFile(realPath) {
		realPath = filepath.Dir(realPath)
	}
	cfgFile := filepath.Join(realPath, YAMLCONF)
	data, err := ioutil.ReadFile(cfgFile)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		log.Printf("Err read .ghs.yml: %v", err)
	}
	err = yaml.Unmarshal(data, &ac)
	if err != nil {
		log.Printf("Err format .ghs.yml: %v", err)
	}
	return
}

func deepPath(basedir, name string, maxDepth int) string {
	// loop max 5, incase of for loop not finished
	for depth := 0; depth <= maxDepth; depth += 1 {
		finfos, err := ioutil.ReadDir(filepath.Join(basedir, name))
		if err != nil || len(finfos) != 1 {
			break
		}
		if finfos[0].IsDir() {
			name = filepath.ToSlash(filepath.Join(name, finfos[0].Name()))
		} else {
			break
		}
	}
	return name
}

func assetsContent(name string) string {
	fd, err := Assets.Open(name)
	if err != nil {
		panic(err)
	}
	data, err := ioutil.ReadAll(fd)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// TODO: I need to read more abouthtml/template
var (
	funcMap template.FuncMap
)

func init() {
	funcMap = template.FuncMap{
		"title": strings.Title,
		// Changelog: 20261217-1545 urlhash opens the file under the embed root "assets/", so the URL gets its ?t= cache-busting suffix
		// Changelog: 20261217-1550 ?t= is a content hash: embedded files have a zero mtime, so the mtime never changed between builds
		"urlhash": func(path string) string {
			httpFile, err := Assets.Open("assets/" + path)
			if err != nil {
				return path + "#no-such-file"
			}
			defer httpFile.Close()
			data, err := io.ReadAll(httpFile)
			if err != nil {
				return path + "#read-error"
			}
			sum := sha256.Sum256(data)
			return fmt.Sprintf("%s?t=%x", path, sum[:6])
		},
	}
}

var (
	_tmpls = make(map[string]*template.Template)
)

func renderHTML(w http.ResponseWriter, name string, v interface{}) {
	if t, ok := _tmpls[name]; ok {
		t.Execute(w, v)
		return
	}
	t := template.Must(template.New(name).Funcs(funcMap).Delims("[[", "]]").Parse(assetsContent(name)))
	_tmpls[name] = t
	t.Execute(w, v)
}

func checkFilename(name string) error {
	if strings.ContainsAny(name, "\\/:*<>|") {
		return errors.New("Name should not contains \\/:*<>|")
	}
	return nil
}

func (s *HTTPStaticServer) hVideoPlayer(w http.ResponseWriter, r *http.Request) {
	path := mux.Vars(r)["path"]
	realPath := s.getRealPath(r)
	extension := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))

	if _, err := os.Stat(realPath); os.IsNotExist(err) {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}

	fileName := filepath.Base(path)

	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	videoURL := fmt.Sprintf("%s://%s/%s", scheme, r.Host, path)

	renderHTML(w, "assets/video-player.html", map[string]interface{}{
		"FileName":  fileName,
		"VideoURL":  videoURL,
		"Extension": extension,
	})
}
