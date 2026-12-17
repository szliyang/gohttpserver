// Changelog: 20261217-1450 unit tests for default config lookup, --conf precedence and last-wins flag values

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/alecthomas/kingpin"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultConfPath(t *testing.T) {
	wd := t.TempDir()
	home := t.TempDir()
	// macOS temp dirs are symlinks (/var -> /private/var); Getwd returns the resolved path.
	wd, _ = filepath.EvalSymlinks(wd)
	home, _ = filepath.EvalSymlinks(home)
	t.Setenv("HOME", home)
	orig, _ := os.Getwd()
	if err := os.Chdir(wd); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(orig)

	homeConf := filepath.Join(home, ".gohttpserver.yml")
	xdgConf := filepath.Join(home, ".config", "gohttpserver", "config.yml")
	cwdConf := filepath.Join(wd, ".gohttpserver.yml")

	if got := defaultConfPath(); got != "" {
		t.Fatalf("no config files: got %q, want empty", got)
	}

	writeFile(t, xdgConf, "port: 1\n")
	if got := defaultConfPath(); got != xdgConf {
		t.Fatalf("only xdg config: got %q, want %q", got, xdgConf)
	}

	writeFile(t, homeConf, "port: 2\n")
	if got := defaultConfPath(); got != homeConf {
		t.Fatalf("home config should beat xdg config: got %q, want %q", got, homeConf)
	}

	writeFile(t, cwdConf, "port: 3\n")
	if got := defaultConfPath(); got != cwdConf {
		t.Fatalf("cwd config should beat home config: got %q, want %q", got, cwdConf)
	}

	// a directory with the same name must not be picked up
	if err := os.Remove(cwdConf); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cwdConf, 0755); err != nil {
		t.Fatal(err)
	}
	if got := defaultConfPath(); got != homeConf {
		t.Fatalf("directory named like config should be skipped: got %q, want %q", got, homeConf)
	}
}

// parseFlags registers flags on the global kingpin app and exits on errors, so it can only
// run once per process. These tests run it in a child process of the test binary.
const parseHelperEnv = "GHS_PARSE_FLAGS_HELPER"

func TestParseFlagsHelper(t *testing.T) {
	if os.Getenv(parseHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("GHS_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{"gohttpserver"}, args...)
	if err := parseFlags(); err != nil {
		t.Fatal(err)
	}
	// Print on one line so the parent can read the result.
	os.Stdout.WriteString("RESULT port=" + strconv.Itoa(gcfg.Port) + " root=" + gcfg.Root + "\n")
	os.Exit(0)
}

func runParseFlags(t *testing.T, dir, home string, args ...string) (port int, root string) {
	t.Helper()
	argJSON, _ := json.Marshal(args)
	cmd := exec.Command(os.Args[0], "-test.run=^TestParseFlagsHelper$")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), parseHelperEnv+"=1", "GHS_ARGS="+string(argJSON), "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "RESULT ") {
			for _, kv := range strings.Fields(strings.TrimPrefix(line, "RESULT ")) {
				parts := strings.SplitN(kv, "=", 2)
				switch parts[0] {
				case "port":
					port, _ = strconv.Atoi(parts[1])
				case "root":
					root = parts[1]
				}
			}
			return port, root
		}
	}
	t.Fatalf("no RESULT line in helper output:\n%s", out)
	return
}

func TestParseFlagsConfPrecedence(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	work := filepath.Join(base, "work")
	other := filepath.Join(base, "other")
	for _, d := range []string{home, work, other} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	cwdConf := filepath.Join(work, ".gohttpserver.yml")
	explicitConf := filepath.Join(other, "custom.yml")
	writeFile(t, cwdConf, "port: 18101\nroot: /cwd-root\n")
	writeFile(t, explicitConf, "port: 18102\nroot: /explicit-root\n")

	t.Run("default config in working dir is loaded without flags", func(t *testing.T) {
		port, root := runParseFlags(t, work, home)
		if port != 18101 || root != "/cwd-root" {
			t.Fatalf("got port=%d root=%s, want 18101 /cwd-root", port, root)
		}
	})

	t.Run("cli port overrides config port", func(t *testing.T) {
		port, root := runParseFlags(t, work, home, "--port", "18103")
		if port != 18103 || root != "/cwd-root" {
			t.Fatalf("got port=%d root=%s, want 18103 /cwd-root", port, root)
		}
	})

	t.Run("explicit --conf wins over default config", func(t *testing.T) {
		port, root := runParseFlags(t, work, home, "--conf", explicitConf)
		if port != 18102 || root != "/explicit-root" {
			t.Fatalf("got port=%d root=%s, want 18102 /explicit-root", port, root)
		}
	})

	t.Run("cli overrides explicit --conf", func(t *testing.T) {
		port, _ := runParseFlags(t, work, home, "--conf", explicitConf, "--port", "18104")
		if port != 18104 {
			t.Fatalf("got port=%d, want 18104", port)
		}
	})

	t.Run("no config anywhere uses built-in defaults", func(t *testing.T) {
		port, root := runParseFlags(t, other, home)
		if port != 8000 || root != "./" {
			t.Fatalf("got port=%d root=%s, want 8000 ./", port, root)
		}
	})
}

func newLastWinsApp(port *int, root *string, upload *bool) *kingpin.Application {
	app := kingpin.New("test", "")
	app.Flag("port", "").SetValue(lastWinsInt{port})
	app.Flag("root", "").SetValue(lastWinsString{root})
	app.Flag("upload", "").SetValue(lastWinsBool{upload})
	return app
}

func TestLastWinsFlagsRepeatedOccurrence(t *testing.T) {
	var port int
	var root string
	var upload bool
	app := newLastWinsApp(&port, &root, &upload)
	if _, err := app.Parse([]string{
		"--port", "1", "--root", "/a", "--upload",
		"--port", "2", "--root", "/b", "--no-upload",
	}); err != nil {
		t.Fatal(err)
	}
	if port != 2 || root != "/b" || upload {
		t.Fatalf("got port=%d root=%s upload=%v, want 2 /b false", port, root, upload)
	}
}

// Changelog: 20261217-1527 unit tests for listen address resolution with an explicit --port
func TestResolveListenAddr(t *testing.T) {
	cases := []struct {
		addr    string
		port    int
		portSet bool
		want    string
	}{
		{"", 8000, false, ":8000"},
		{"127.0.0.1:8000", 8000, false, "127.0.0.1:8000"},
		{"127.0.0.1:8000", 8091, true, "127.0.0.1:8091"},
		{":8000", 9000, true, ":9000"},
		{"[::1]:8000", 9000, true, "[::1]:9000"},
		{"127.0.0.1", 9000, true, "127.0.0.1:9000"},
		{"8000", 9000, false, ":8000"},
		{"8000", 9001, true, ":9001"},
		{"127.0.0.1", 8000, false, "127.0.0.1:8000"},
		{"::1", 8000, false, "[::1]:8000"},
		{"localhost", 8000, false, "localhost:8000"},
	}
	for _, c := range cases {
		if got := resolveListenAddr(c.addr, c.port, c.portSet); got != c.want {
			t.Errorf("resolveListenAddr(%q, %d, %v) = %q, want %q", c.addr, c.port, c.portSet, got, c.want)
		}
	}
}

func TestExplicitPortIntRecordsFlag(t *testing.T) {
	var port int
	var set bool
	v := explicitPortInt{lastWinsInt{&port}, &set}
	if err := v.Set("9000"); err != nil {
		t.Fatal(err)
	}
	if !set || port != 9000 {
		t.Fatalf("got set=%v port=%d, want true 9000", set, port)
	}
}

func TestLastWinsValueTypesRejectInvalidInput(t *testing.T) {
	var n int
	var b bool
	if err := (lastWinsInt{&n}).Set("abc"); err == nil {
		t.Fatal("lastWinsInt should reject non-number")
	}
	if err := (lastWinsBool{&b}).Set("maybe"); err == nil {
		t.Fatal("lastWinsBool should reject non-bool")
	}
	if !(lastWinsInt{&n}).IsCumulative() || !(lastWinsString{new(string)}).IsCumulative() || !(lastWinsBool{&b}).IsCumulative() {
		t.Fatal("lastWins types must report IsCumulative")
	}
}
