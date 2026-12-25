package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"text/template"

	"github.com/alecthomas/kingpin"
	accesslog "github.com/codeskyblue/go-accesslog"
	"github.com/codeskyblue/gohttpserver/safemode"
	"github.com/go-yaml/yaml"
	"github.com/goji/httpauth"
	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
)

type Configure struct {
	Conf   *os.File `yaml:"-"`
	Addr   string   `yaml:"addr"`
	Port   int      `yaml:"port"`
	Root   string   `yaml:"root"`
	Prefix string   `yaml:"prefix"`
	// Changelog: 20261217-1300 add mounts config (URL path -> directory), see mounts.go
	Mounts          map[string]string `yaml:"mounts"`
	HTTPAuth        string            `yaml:"httpauth"`
	Cert            string            `yaml:"cert"`
	Key             string            `yaml:"key"`
	Theme           string            `yaml:"theme"`
	XHeaders        bool              `yaml:"xheaders"`
	Upload          bool              `yaml:"upload"`
	Delete          bool              `yaml:"delete"`
	PlistProxy      string            `yaml:"plistproxy"`
	Title           string            `yaml:"title"`
	Debug           bool              `yaml:"debug"`
	GoogleTrackerID string            `yaml:"google-tracker-id"`
	Auth            struct {
		Type   string   `yaml:"type"` // openid|http|github
		OpenID string   `yaml:"openid"`
		HTTP   []string `yaml:"http"`
		ID     string   `yaml:"id"`     // for oauth2
		Secret string   `yaml:"secret"` // for oauth2
	} `yaml:"auth"`
	DeepPathMaxDepth int  `yaml:"deep-path-max-depth"`
	NoIndex          bool `yaml:"no-index"`
	// Changelog: 20261218-1555 automatic rendering of markdown and code files (transform.go); on by default
	NoTransform        bool `yaml:"no-transform"`
	TransformCacheSize int  `yaml:"transform-cache-size"`
	TransformMaxSize   int  `yaml:"transform-max-size"`
	// Changelog: 20261225-0923 safe mode rules (safemode package); on by default, --no-safe-mode turns it off
	SafeMode   safemode.Config `yaml:"safeMode"`
	NoSafeMode bool            `yaml:"no-safe-mode"`
}

type httpLogger struct{}

func (l httpLogger) Log(record accesslog.LogRecord) {
	log.Printf("%s - %s %d %s", record.Ip, record.Method, record.Status, record.Uri)
}

var (
	defaultPlistProxy = "https://plistproxy.herokuapp.com/plist"
	defaultOpenID     = "https://login.netease.com/openid"
	gcfg              = Configure{}
	logger            = httpLogger{}

	VERSION   = "unknown"
	BUILDTIME = "unknown time"
	GITCOMMIT = "unknown git commit"
	SITE      = "https://github.com/codeskyblue/gohttpserver"
)

func versionMessage() string {
	t := template.Must(template.New("version").Parse(`GoHTTPServer
  Version:        {{.Version}}
  Go version:     {{.GoVersion}}
  OS/Arch:        {{.OSArch}}
  Git commit:     {{.GitCommit}}
  Built:          {{.Built}}
  Site:           {{.Site}}`))
	buf := bytes.NewBuffer(nil)
	t.Execute(buf, map[string]interface{}{
		"Version":   VERSION,
		"GoVersion": runtime.Version(),
		"OSArch":    runtime.GOOS + "/" + runtime.GOARCH,
		"GitCommit": GITCOMMIT,
		"Built":     BUILDTIME,
		"Site":      SITE,
	})
	return buf.String()
}

// Changelog: 20261216-1613 scalar flags accept repeats and the last occurrence wins (lastWins* value types)

// lastWinsInt, lastWinsString and lastWinsBool are kingpin values that report
// IsCumulative, so kingpin accepts a repeated flag and each occurrence overwrites
// the target. Later command-line arguments therefore override earlier ones.
type lastWinsInt struct{ p *int }

func (v lastWinsInt) Set(s string) error {
	n, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	*v.p = n
	return nil
}
func (v lastWinsInt) String() string     { return strconv.Itoa(*v.p) }
func (v lastWinsInt) IsCumulative() bool { return true }

// Changelog: 20261217-1527 --port records that it was given, so it can replace the port in an addr from the config
var portFlagSet bool

type explicitPortInt struct {
	lastWinsInt
	set *bool
}

func (v explicitPortInt) Set(s string) error {
	if err := v.lastWinsInt.Set(s); err != nil {
		return err
	}
	*v.set = true
	return nil
}

// Changelog: 20261217-1527 resolveListenAddr: an empty addr listens on the port; an explicit --port replaces the port in addr and keeps its host
// Changelog: 20261217-1540 a bare host such as "127.0.0.1" or "::1" gets the port appended instead of becoming ":127.0.0.1"
func resolveListenAddr(addr string, port int, portSet bool) string {
	if addr == "" {
		return fmt.Sprintf(":%d", port)
	}
	var host, p string
	if h, hp, err := net.SplitHostPort(addr); err == nil {
		host, p = h, hp // host:port, e.g. "127.0.0.1:8000", ":8000", "[::1]:8000"
	} else if _, numErr := strconv.Atoi(addr); numErr == nil {
		host, p = "", addr // port only, e.g. "8000"
	} else {
		host, p = addr, strconv.Itoa(port) // bare host, e.g. "127.0.0.1" or "::1"
	}
	if portSet {
		p = strconv.Itoa(port)
	}
	return net.JoinHostPort(host, p)
}

type lastWinsString struct{ p *string }

func (v lastWinsString) Set(s string) error { *v.p = s; return nil }
func (v lastWinsString) String() string     { return *v.p }
func (v lastWinsString) IsCumulative() bool { return true }

type lastWinsBool struct{ p *bool }

func (v lastWinsBool) Set(s string) error {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	*v.p = b
	return nil
}
func (v lastWinsBool) String() string     { return strconv.FormatBool(*v.p) }
func (v lastWinsBool) IsBoolFlag() bool   { return true }
func (v lastWinsBool) IsCumulative() bool { return true }

func parseFlags() error {
	// initial default conf
	gcfg.Root = "./"
	gcfg.Port = 8000
	gcfg.Addr = ""
	gcfg.Theme = "black"
	gcfg.PlistProxy = defaultPlistProxy
	gcfg.Auth.OpenID = defaultOpenID
	// Changelog: 20261225-1038 Google Analytics is off by default; the old default was the upstream author's tracker ID
	gcfg.GoogleTrackerID = ""
	gcfg.Title = "Go HTTP File Server"
	gcfg.DeepPathMaxDepth = 5
	gcfg.NoIndex = false
	gcfg.TransformCacheSize = defaultTransformCacheSize // Changelog: 20261218-1555
	gcfg.TransformMaxSize = defaultTransformMaxSize     // Changelog: 20261218-1555
	gcfg.SafeMode = safemode.DefaultConfig()            // Changelog: 20261225-0923

	kingpin.HelpFlag.Short('h')
	kingpin.Version(versionMessage())
	kingpin.Flag("conf", "config file path, yaml format").FileVar(&gcfg.Conf)
	kingpin.Flag("root", "root directory, default ./").Short('r').SetValue(lastWinsString{&gcfg.Root})
	kingpin.Flag("prefix", "url prefix, eg /foo").SetValue(lastWinsString{&gcfg.Prefix})
	kingpin.Flag("port", "listen port, default 8000").SetValue(explicitPortInt{lastWinsInt{&gcfg.Port}, &portFlagSet})
	kingpin.Flag("addr", "listen address, eg 127.0.0.1:8000").Short('a').SetValue(lastWinsString{&gcfg.Addr})
	kingpin.Flag("cert", "tls cert.pem path").SetValue(lastWinsString{&gcfg.Cert})
	kingpin.Flag("key", "tls key.pem path").SetValue(lastWinsString{&gcfg.Key})
	kingpin.Flag("auth-type", "Auth type <http|openid>").SetValue(lastWinsString{&gcfg.Auth.Type})
	kingpin.Flag("auth-http", "HTTP basic auth (ex: user:pass)").StringsVar(&gcfg.Auth.HTTP)
	kingpin.Flag("auth-openid", "OpenID auth identity url").SetValue(lastWinsString{&gcfg.Auth.OpenID})
	kingpin.Flag("theme", "web theme, one of <black|green>").SetValue(lastWinsString{&gcfg.Theme})
	kingpin.Flag("upload", "enable upload support").SetValue(lastWinsBool{&gcfg.Upload})
	kingpin.Flag("delete", "enable delete support").SetValue(lastWinsBool{&gcfg.Delete})
	kingpin.Flag("xheaders", "used when behide nginx").SetValue(lastWinsBool{&gcfg.XHeaders})
	kingpin.Flag("debug", "enable debug mode").SetValue(lastWinsBool{&gcfg.Debug})
	kingpin.Flag("plistproxy", "plist proxy when server is not https").Short('p').SetValue(lastWinsString{&gcfg.PlistProxy})
	kingpin.Flag("title", "server title").SetValue(lastWinsString{&gcfg.Title})
	kingpin.Flag("google-tracker-id", "set to empty to disable it").SetValue(lastWinsString{&gcfg.GoogleTrackerID})
	kingpin.Flag("deep-path-max-depth", "set to -1 to not combine dirs").SetValue(lastWinsInt{&gcfg.DeepPathMaxDepth})
	kingpin.Flag("no-index", "disable indexing").SetValue(lastWinsBool{&gcfg.NoIndex})
	// Changelog: 20261218-1555 flags for automatic rendering of markdown and code files
	kingpin.Flag("no-transform", "disable rendering of markdown and code files in the browser").SetValue(lastWinsBool{&gcfg.NoTransform})
	kingpin.Flag("transform-cache-size", "number of rendered pages kept in memory, 0 disables the cache").SetValue(lastWinsInt{&gcfg.TransformCacheSize})
	kingpin.Flag("transform-max-size", "files larger than this many bytes are served raw").SetValue(lastWinsInt{&gcfg.TransformMaxSize})
	// Changelog: 20261225-0923 --no-safe-mode turns off the safe mode rules
	kingpin.Flag("no-safe-mode", "disable safe mode: no blocking, masking or sandboxing of files").SetValue(lastWinsBool{&gcfg.NoSafeMode})

	kingpin.Parse() // first parse conf

	var ymlData []byte
	var err error
	switch {
	case gcfg.Conf != nil:
		defer func() {
			kingpin.Parse() // command line priority high than conf
		}()
		ymlData, err = ioutil.ReadAll(gcfg.Conf)
	case defaultConfPath() != "":
		// Changelog: 20261217-1411 without --conf, auto-load .gohttpserver.yml from the working dir or home dir
		path := defaultConfPath()
		log.Printf("load default config: %s", path)
		defer func() {
			kingpin.Parse() // command line priority high than conf
		}()
		ymlData, err = ioutil.ReadFile(path)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return yaml.Unmarshal(ymlData, &gcfg)
}

// Changelog: 20261217-1411 defaultConfPath returns the first existing .gohttpserver.yml in the working dir, then in the home dir
// Changelog: 20261217-1420 defaultConfPath also checks ~/.config/gohttpserver/config.yml as the last candidate
func defaultConfPath() string {
	var candidates []string
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, defaultConfName))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, defaultConfName),
			filepath.Join(home, ".config", "gohttpserver", "config.yml"),
		)
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

const defaultConfName = ".gohttpserver.yml"

// Changelog: 20261217-1330 expandHome replaces a leading "~" or "~/" with the user's home directory
func expandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, path[1:])
}

func fixPrefix(prefix string) string {
	prefix = regexp.MustCompile(`/*$`).ReplaceAllString(prefix, "")
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	if prefix == "/" {
		prefix = ""
	}
	return prefix
}

func cors(next http.Handler) http.Handler {
	// access control and CORS middleware
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "*")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == "OPTIONS" {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func multiBasicAuth(auths []string) func(http.Handler) http.Handler {
	userPassMap := make(map[string]string)
	for _, auth := range auths {
		userpass := strings.SplitN(auth, ":", 2)
		if len(userpass) == 2 {
			userPassMap[userpass[0]] = userpass[1]
		}
	}
	return httpauth.BasicAuth(httpauth.AuthOptions{
		Realm: "Restricted",
		AuthFunc: func(user, pass string, request *http.Request) bool {
			password, ok := userPassMap[user]
			if !ok {
				return false
			}
			givenPass := sha256.Sum256([]byte(pass))
			requiredPass := sha256.Sum256([]byte(password))
			return subtle.ConstantTimeCompare(givenPass[:], requiredPass[:]) == 1
		},
	})
}

func main() {
	if err := parseFlags(); err != nil {
		log.Fatal(err)
	}
	if gcfg.Debug {
		data, _ := yaml.Marshal(gcfg)
		fmt.Printf("--- config ---\n%s\n", string(data))
	}
	log.SetFlags(log.Lshortfile | log.LstdFlags)

	// make sure prefix matches: ^/.*[^/]$
	gcfg.Prefix = fixPrefix(gcfg.Prefix)
	if gcfg.Prefix != "" {
		log.Printf("url prefix: %s", gcfg.Prefix)
	}

	// Changelog: 20261217-1330 expand a leading ~ in root (Go does not do it; the shell only does when unquoted)
	gcfg.Root = expandHome(gcfg.Root)
	ss := NewHTTPStaticServer(gcfg.Root, gcfg.NoIndex)
	ss.Prefix = gcfg.Prefix
	ss.Theme = gcfg.Theme
	ss.Title = gcfg.Title
	ss.GoogleTrackerID = gcfg.GoogleTrackerID
	ss.Upload = gcfg.Upload
	ss.Delete = gcfg.Delete
	ss.AuthType = gcfg.Auth.Type
	ss.DeepPathMaxDepth = gcfg.DeepPathMaxDepth
	// Changelog: 20261218-1555 apply the transform switch and the cache and size limits
	ss.Transform = !gcfg.NoTransform
	configureTransform(gcfg.TransformCacheSize, gcfg.TransformMaxSize)
	// Changelog: 20261225-0923 safe mode is set on the root before mounts are built, so mounts inherit it
	safeCfg := gcfg.SafeMode
	if gcfg.NoSafeMode {
		safeCfg.Enabled = false
	}
	ss.Policy = safemode.New(safeCfg)

	if gcfg.PlistProxy != "" {
		u, err := url.Parse(gcfg.PlistProxy)
		if err != nil {
			log.Fatal(err)
		}
		u.Scheme = "https"
		ss.PlistProxy = u.String()
	}
	if ss.PlistProxy != "" {
		log.Printf("plistproxy: %s", strconv.Quote(ss.PlistProxy))
	}

	// Changelog: 20261217-1300 middleware is a function so mounts get the same logging, auth, CORS and proxy headers
	wrapMiddleware := func(h http.Handler) http.Handler {
		h = accesslog.NewLoggingHandler(h, logger)

		// HTTP Basic Authentication
		if gcfg.Auth.Type == "http" {
			h = multiBasicAuth(gcfg.Auth.HTTP)(h)
		}

		// CORS
		h = cors(h)

		if gcfg.XHeaders {
			h = handlers.ProxyHeaders(h)
		}
		return h
	}

	// Handlers that must be registered once, not per server
	switch gcfg.Auth.Type {
	case "openid":
		handleOpenID(gcfg.Auth.OpenID, false) // FIXME(ssx): set secure default to false
		// case "github":
		// 	handleOAuth2ID(gcfg.Auth.Type, gcfg.Auth.ID, gcfg.Auth.Secret) // FIXME(ssx): set secure default to false
	case "oauth2-proxy":
		handleOauth2()
	}

	hdlr := wrapMiddleware(ss)

	mounts, mountErr := buildMounts(ss, gcfg.Mounts, gcfg.NoIndex, wrapMiddleware)
	if mountErr != nil {
		log.Fatal(mountErr)
	}

	mainRouter := mux.NewRouter()
	router := mainRouter
	if gcfg.Prefix != "" {
		router = mainRouter.PathPrefix(gcfg.Prefix).Subrouter()
		mainRouter.Handle(gcfg.Prefix, hdlr)
		mainRouter.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, gcfg.Prefix, http.StatusTemporaryRedirect)
		})
	}

	router.PathPrefix("/-/assets/").Handler(http.StripPrefix(gcfg.Prefix+"/-/", http.FileServer(Assets)))
	router.HandleFunc("/-/sysinfo", func(w http.ResponseWriter, r *http.Request) {
		data, _ := json.Marshal(map[string]interface{}{
			"version": VERSION,
		})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
		w.Write(data)
	})
	// Changelog: 20261225-1045 browsers request /favicon.ico from the origin root when no icon link is given; serve the embedded icon there
	mainRouter.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		f, err := Assets.Open("assets/favicon.ico")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		io.Copy(w, f)
	})
	// Changelog: 20261225-1038 without an external login the page still asks /-/user; answer null instead of 404
	if gcfg.Auth.Type != "openid" && gcfg.Auth.Type != "oauth2-proxy" {
		router.HandleFunc("/-/user", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte("null"))
		})
	}
	// Changelog: 20261217-1300 register mounts before the root catch-all so they take precedence
	// Changelog: 20261217-1650 mounts also get their /-/assets/ route via registerMountRoutes
	registerMountRoutes(router, gcfg.Prefix, mounts)
	router.PathPrefix("/").Handler(hdlr)

	gcfg.Addr = resolveListenAddr(gcfg.Addr, gcfg.Port, portFlagSet)
	_, port, _ := net.SplitHostPort(gcfg.Addr)
	log.Printf("listening on %s, local address http://%s:%s\n", strconv.Quote(gcfg.Addr), getLocalIP(), port)

	srv := &http.Server{
		Handler: mainRouter,
		Addr:    gcfg.Addr,
	}

	var err error
	if gcfg.Key != "" && gcfg.Cert != "" {
		err = srv.ListenAndServeTLS(gcfg.Cert, gcfg.Key)
	} else {
		err = srv.ListenAndServe()
	}
	log.Fatal(err)
}
