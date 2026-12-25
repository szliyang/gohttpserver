// Changelog: 20261217-1300 add mounts config: extra directories served under their own URL paths, shown as virtual dirs in the root listing
// Changelog: 20261217-1310 missing mount directories no longer stop startup; they are checked per request and shown as broken in the root listing

package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/gorilla/mux"
)

// mountRoute is a URL path (relative to the server prefix) and the handler serving it.
type mountRoute struct {
	Path    string
	Handler http.Handler
}

// normalizeMountName turns a configured mount key such as "docs", "/docs/" or
// "/docs" into "/docs". Mounts are single path segments, so nested paths and
// names that collide with the server's own "/-/..." routes are rejected.
func normalizeMountName(key string) (string, error) {
	name := strings.Trim(strings.TrimSpace(key), "/")
	if name == "" {
		return "", fmt.Errorf("mount path %q is empty", key)
	}
	if strings.ContainsAny(name, "/{}") {
		return "", fmt.Errorf("mount path %q must be a single path segment", key)
	}
	if name == "-" {
		return "", fmt.Errorf("mount path %q is reserved", key)
	}
	return "/" + name, nil
}

// buildMounts creates one static server per mount. Each mount gets the root
// server's settings, its own Root directory, and a Prefix of root prefix plus
// mount path, so links and breadcrumbs stay correct. The root server records
// the mounts so its directory listing can show them as virtual directories.
// A mount whose directory is missing is still created; it is checked on every
// request and listing, so it reports broken until the directory appears.
func buildMounts(root *HTTPStaticServer, mounts map[string]string, noIndex bool, wrap func(http.Handler) http.Handler) ([]mountRoute, error) {
	// Validate and sort first so duplicate detection and route order are deterministic.
	names := make(map[string]string, len(mounts)) // normalized path -> directory
	keys := make([]string, 0, len(mounts))
	for key := range mounts {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var routes []mountRoute
	root.virtualDirs = make(map[string]*HTTPStaticServer, len(mounts))
	for _, key := range keys {
		dir := expandHome(mounts[key]) // Changelog: 20261217-1330 mount directories also accept a leading ~
		name, err := normalizeMountName(key)
		if err != nil {
			return nil, err
		}
		if _, dup := names[name]; dup {
			return nil, fmt.Errorf("duplicate mount path %q", name)
		}
		names[name] = dir

		if err := checkMountDir(dir); err != nil {
			log.Printf("mount %s is broken for now: %v", name, err)
		}

		child := NewHTTPStaticServer(dir, noIndex)
		child.copySettingsFrom(root)
		child.Prefix = root.Prefix + name
		log.Printf("mount: %s -> %s", child.Prefix, child.Root)

		root.virtualDirs[strings.TrimPrefix(name, "/")] = child
		routes = append(routes, mountRoute{Path: name, Handler: wrap(offlineGuard(dir, child))})
	}
	return routes, nil
}

// checkMountDir reports why a mount directory cannot be served right now, or nil if it can.
func checkMountDir(dir string) error {
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	return nil
}

// offlineGuard answers 503 while the mount directory is unavailable, and
// otherwise passes the request to the mount's server.
func offlineGuard(dir string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := checkMountDir(dir); err != nil {
			// The reason may contain the server's own path, so it goes to the log only.
			log.Printf("mount offline: %v", err)
			http.Error(w, "mount is offline", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Changelog: 20261217-1650 registerMountRoutes serves each mount's /-/assets/ before its catch-all, fixing 404 on mount pages
// registerMountRoutes wires the mounts into the router. The page links its assets as
// <mount>/-/assets/..., so each mount gets an assets route before its catch-all.
// rootPrefix is the server prefix (may be empty), matching the root's own assets route.
func registerMountRoutes(router *mux.Router, rootPrefix string, routes []mountRoute) {
	for _, m := range routes {
		router.PathPrefix(m.Path + "/-/assets/").Handler(http.StripPrefix(rootPrefix+m.Path+"/-/", http.FileServer(Assets)))
		router.Handle(m.Path, m.Handler)
		router.PathPrefix(m.Path + "/").Handler(m.Handler)
	}
}

// copySettingsFrom copies the per-server options that a mount should inherit from its parent.
func (s *HTTPStaticServer) copySettingsFrom(src *HTTPStaticServer) {
	s.Upload = src.Upload
	s.Delete = src.Delete
	s.Title = src.Title
	s.Theme = src.Theme
	s.PlistProxy = src.PlistProxy
	s.GoogleTrackerID = src.GoogleTrackerID
	s.AuthType = src.AuthType
	s.DeepPathMaxDepth = src.DeepPathMaxDepth
	// Changelog: 20261218-1555 mounts inherit the global transform switch
	s.Transform = src.Transform
	// Changelog: 20261225-0923 mounts share the root's safe mode rules
	s.Policy = src.Policy
}
