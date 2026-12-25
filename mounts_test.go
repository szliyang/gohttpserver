// Changelog: 20261217-1300 unit tests for mounts: name normalization, virtual root listing, mount routing and size cache

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gorilla/mux"
)

func TestNormalizeMountName(t *testing.T) {
	cases := map[string]string{
		"docs":   "/docs",
		"/docs":  "/docs",
		"/docs/": "/docs",
		" /a ":   "/a",
	}
	for in, want := range cases {
		got, err := normalizeMountName(in)
		if err != nil || got != want {
			t.Errorf("normalizeMountName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/", "/a/b", "/-", "/{x}"} {
		if _, err := normalizeMountName(bad); err == nil {
			t.Errorf("normalizeMountName(%q) should fail", bad)
		}
	}
}

func makeMountTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBuildMountsRejectsBadConfig(t *testing.T) {
	root := NewHTTPStaticServer(t.TempDir(), true)
	noWrap := func(h http.Handler) http.Handler { return h }
	file := makeMountTree(t, map[string]string{"f.txt": "x"})

	// Missing or non-directory paths no longer stop startup; they are reported as broken at runtime.
	if _, err := buildMounts(root, map[string]string{"/x": filepath.Join(file, "f.txt")}, true, noWrap); err != nil {
		t.Errorf("a file path should not stop startup: %v", err)
	}
	if _, err := buildMounts(root, map[string]string{"/x": "/does/not/exist/hopefully"}, true, noWrap); err != nil {
		t.Errorf("a missing directory should not stop startup: %v", err)
	}
	if _, err := buildMounts(root, map[string]string{"/x": file, "x/": file}, true, noWrap); err == nil {
		t.Error("duplicate mount paths should fail")
	}
}

func TestMountsVirtualRootListingAndRouting(t *testing.T) {
	rootDir := makeMountTree(t, map[string]string{"local.txt": "root", "docs/own.txt": "shadowed"})
	docsDir := makeMountTree(t, map[string]string{"guide.md": "# guide"})
	mediaDir := makeMountTree(t, map[string]string{"clip.mp4": "data"})

	root := NewHTTPStaticServer(rootDir, true)
	root.Prefix = "/base"
	routes, err := buildMounts(root, map[string]string{
		"/docs":  docsDir,
		"/media": mediaDir,
	}, true, func(h http.Handler) http.Handler { return h })
	if err != nil {
		t.Fatal(err)
	}

	// Mirror main.go: mounts are routed under the prefix before the root catch-all.
	mainRouter := mux.NewRouter()
	router := mainRouter.PathPrefix(root.Prefix).Subrouter()
	registerMountRoutes(router, root.Prefix, routes)
	router.PathPrefix("/").Handler(root)

	// Changelog: 20261217-1650 regression: mount pages link /<mount>/-/assets/..., which must not 404
	for _, path := range []string{"/base/docs/-/assets/favicon.png", "/base/docs/-/assets/js/index.js"} {
		rec := httptest.NewRecorder()
		mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("mount asset %s: code=%d", path, rec.Code)
		}
	}

	// Root listing: the real file plus both mounts, with the real "docs" dir hidden by the mount.
	rec := httptest.NewRecorder()
	mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/base/?json=true", nil))
	var body struct {
		Files []HTTPFileInfo `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body.String(), err)
	}
	seen := map[string]string{}
	for _, f := range body.Files {
		seen[f.Name] = f.Type
	}
	if seen["local.txt"] != "file" || seen["docs"] != "dir" || seen["media"] != "dir" {
		t.Errorf("unexpected root listing: %v", seen)
	}
	if len(body.Files) != 3 {
		t.Errorf("want 3 entries (real docs dir should be hidden), got %d: %v", len(body.Files), seen)
	}

	// Mount content is served from its own directory under the mount path.
	rec = httptest.NewRecorder()
	mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/base/docs/guide.md", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "# guide" {
		t.Errorf("mount file: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// Mount listing lists the mount's own directory, not the root's.
	rec = httptest.NewRecorder()
	mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/base/docs/?json=true", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Files) != 1 || body.Files[0].Name != "guide.md" {
		t.Errorf("mount listing: %+v", body.Files)
	}

	// Real root files still come from the root directory.
	rec = httptest.NewRecorder()
	mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/base/local.txt", nil))
	if rec.Body.String() != "root" {
		t.Errorf("root file: %q", rec.Body.String())
	}
}

func TestOfflineMountIsBrokenThenRecovers(t *testing.T) {
	rootDir := makeMountTree(t, map[string]string{"local.txt": "root"})
	// The mount directory does not exist yet.
	mountDir := filepath.Join(t.TempDir(), "later")

	root := NewHTTPStaticServer(rootDir, true)
	root.Prefix = ""
	routes, err := buildMounts(root, map[string]string{"/late": mountDir}, true, func(h http.Handler) http.Handler { return h })
	if err != nil {
		t.Fatal(err)
	}
	mainRouter := mux.NewRouter()
	for _, m := range routes {
		mainRouter.Handle(m.Path, m.Handler)
		mainRouter.PathPrefix(m.Path + "/").Handler(m.Handler)
	}
	mainRouter.PathPrefix("/").Handler(root)

	listing := func() map[string]HTTPFileInfo {
		rec := httptest.NewRecorder()
		mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/?json=true", nil))
		var body struct {
			Files []HTTPFileInfo `json:"files"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("bad json %q: %v", rec.Body.String(), err)
		}
		out := map[string]HTTPFileInfo{}
		for _, f := range body.Files {
			out[f.Name] = f
		}
		return out
	}
	request := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	if f, ok := listing()["late"]; !ok || !f.Broken || f.Type != "dir" {
		t.Errorf("offline mount should be listed as a broken dir, got %+v", f)
	}
	if rec := request("/late/x.txt"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("offline mount request: code=%d, want 503", rec.Code)
	}

	// The directory appears later: the mount comes online without a restart.
	if err := os.MkdirAll(mountDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mountDir, "x.txt"), []byte("now here"), 0644); err != nil {
		t.Fatal(err)
	}
	if f, ok := listing()["late"]; !ok || f.Broken {
		t.Errorf("mount should be online now, got %+v", f)
	}
	if rec := request("/late/x.txt"); rec.Code != http.StatusOK || rec.Body.String() != "now here" {
		t.Errorf("online mount request: code=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestHistoryDirSizeIsScopedPerRoot(t *testing.T) {
	a := makeMountTree(t, map[string]string{"sub/a.txt": "12345"})
	b := makeMountTree(t, map[string]string{"sub/b.txt": "1"})
	sa := NewHTTPStaticServer(a, true)
	sb := NewHTTPStaticServer(b, true)
	sa.makeIndex()
	sb.makeIndex()

	if got := sa.historyDirSize("sub"); got != 5 {
		t.Errorf("a/sub size = %d, want 5", got)
	}
	if got := sb.historyDirSize("sub"); got != 1 {
		t.Errorf("b/sub size = %d, want 1 (cache must not be shared across roots)", got)
	}
}

// Changelog: 20261217-1330 tests for expandHome (leading ~ in root and mount dirs)
func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	cases := map[string]string{
		"~":         home,
		"~/temp":    filepath.Join(home, "temp"),
		"~/temp/":   filepath.Join(home, "temp"),
		"/abs/path": "/abs/path",
		"rel/~/x":   "rel/~/x",
		"~user/x":   "~user/x",
	}
	for in, want := range cases {
		if got := expandHome(in); got != want {
			t.Errorf("expandHome(%q) = %q, want %q", in, got, want)
		}
	}
}

// Changelog: 20261225-1118 regression: name search inside a mount finds files in that directory, excludes sibling directories, and applies the 50 cap after the directory filter
func TestMountNameSearchUsesMountDirectory(t *testing.T) {
	files := map[string]string{"learn/lensblock.md": "# lens", "learn/attachbase.md": "x", "other/lens2.md": "y"}
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("a/cap-%02d.txt", i)] = "x" // sorts before b/, so the cap would cut b/ off if it ran first
	}
	files["b/cap-target.txt"] = "x"
	docsDir := makeMountTree(t, files)
	rootDir := makeMountTree(t, map[string]string{"top.txt": "x"})

	root := NewHTTPStaticServer(rootDir, true)
	root.Prefix = "/base"
	routes, err := buildMounts(root, map[string]string{"/gsm": docsDir}, true, func(h http.Handler) http.Handler { return h })
	if err != nil {
		t.Fatal(err)
	}
	root.virtualDirs["gsm"].makeIndex()

	mainRouter := mux.NewRouter()
	router := mainRouter.PathPrefix(root.Prefix).Subrouter()
	registerMountRoutes(router, root.Prefix, routes)
	router.PathPrefix("/").Handler(root)

	names := func(url string) []string {
		rec := httptest.NewRecorder()
		mainRouter.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var body struct {
			Files []HTTPFileInfo `json:"files"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: bad json %q: %v", url, rec.Body.String(), err)
		}
		var out []string
		for _, f := range body.Files {
			out = append(out, f.Name)
		}
		return out
	}

	got := names("/base/gsm/learn/?json=true&search=lens")
	if len(got) != 1 || got[0] != "lensblock.md" {
		t.Errorf("mount dir name search: got %v, want [lensblock.md]", got)
	}

	got = names("/base/gsm/b/?json=true&search=cap")
	if len(got) != 1 || got[0] != "cap-target.txt" {
		t.Errorf("cap must not drop matches in a later directory: got %v", got)
	}
}
