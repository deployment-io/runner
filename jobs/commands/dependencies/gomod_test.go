package dependencies

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// The go.mod fixtures of QA's gate and cross-repo tests (jobs/commands).
const (
	qaKitGoMod       = "module github.com/deployment-io/kit\n\ngo 1.22\n"
	qaKitGoModCross  = "module github.com/deployment-io/kit\n\ngo 1.27\n"
	qaLibGoMod       = "module github.com/deployment-io/lib\n\ngo 1.27\n"
	qaAppServerGoMod = `module github.com/deployment-io/app-server

go 1.22

require (
	github.com/aws/aws-sdk-go-v2 v1.30.0
	github.com/deployment-io/kit v1.4.0 // pinned
)

require golang.org/x/sys v0.20.0 // indirect
`
	qaCrossAppGoMod = `module github.com/deployment-io/app-server

go 1.27

require github.com/deployment-io/kit v1.4.0

require github.com/deployment-io/lib v0.3.0 // indirect
`
)

// requiredKeys is every module path data requires.
func requiredKeys(data string) map[string]bool {
	keys := map[string]bool{}
	for path := range ParseGoMod([]byte(data)).Requires {
		keys[path] = true
	}
	return keys
}

func TestGoBuildVersion(t *testing.T) {
	for _, tc := range []struct {
		goMod string
		want  string
		ok    bool
	}{
		{"module a\n\ngo 1.27\n", "1.27", true},
		{"module a\n\ngo 1.27.1\n", "1.27.1", true},
		{"module a\n\ngo 1.26\ntoolchain go1.27.3\n", "1.27.3", true},
		{"module a\n\ngo 1.26 // the floor\ntoolchain go1.27\n", "1.27", true},
		{"module a\n\ngo 1.26\ntoolchain default\n", "1.26", true},
		{"module a\n\ngo 1.26\ntoolchain go1.27rc1\n", "1.26", true},
		{"module a\n\ngo 1.27rc1\n", "", false},
		{"module a\n\ngo 1.27-beta\n", "", false},
		{"module a\n\ngo 1\n", "", false},
		{"module a\n\ngo 1.27.1.2\n", "", false},
		{"module a\n\ngo v1.27\n", "", false},
		{"module a\n\ngo 1.27; rm -rf /\n", "", false},
		{"module a\n", "", false},
		{"module a\nreplace (\n\tgo 1.27\n)\n", "", false},
	} {
		got, ok := GoBuildVersion([]byte(tc.goMod))
		if got != tc.want || ok != tc.ok {
			t.Errorf("GoBuildVersion(%q) = %q %v, want %q %v", tc.goMod, got, ok, tc.want, tc.ok)
		}
	}
}

func TestReadGoModFile(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(regular, []byte(qaKitGoMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadBoundedRegularFile(regular, GoModMaxBytes); err != nil || string(data) != qaKitGoMod {
		t.Errorf("regular file = %q, %v", data, err)
	}
	if _, err := ReadBoundedRegularFile(filepath.Join(dir, "missing"), GoModMaxBytes); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: %v, want fs.ErrNotExist", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(regular, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large")
	if err := os.WriteFile(large, []byte(strings.Repeat("x", GoModMaxBytes+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, fifo, large, "/dev/zero", dir} {
		if _, err := ReadBoundedRegularFile(path, GoModMaxBytes); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v, want an error other than not-found", path, err)
		}
	}
}

// The module path may also be declared in a block.
func TestParseGoModModuleBlock(t *testing.T) {
	for _, data := range []string{
		"module (\n\tgithub.com/deployment-io/kit\n)\n",
		"module (\n\t\"github.com/deployment-io/kit\" // the kit\n)\n",
		"module ( github.com/deployment-io/kit )\n",
		"module(github.com/deployment-io/kit)\n",
		"module ( github.com/deployment-io/kit\n)\n",
	} {
		if module := ParseGoMod([]byte(data)).Module; module != "github.com/deployment-io/kit" {
			t.Errorf("ParseGoMod(%q) module = %q", data, module)
		}
	}
	data := "module (\n\tgithub.com/deployment-io/app-server\n)\nrequire github.com/deployment-io/kit v1.4.0\n"
	module, required := ParseGoMod([]byte(data)).Module, requiredKeys(data)
	if module != "github.com/deployment-io/app-server" || !reflect.DeepEqual(required, map[string]bool{"github.com/deployment-io/kit": true}) {
		t.Errorf("module %q, required %v", module, required)
	}
}

// A line inside another directive's block is never read as module or require.
func TestParseGoModSkipsOtherBlocks(t *testing.T) {
	data := "module github.com/deployment-io/kit\n\n" +
		"replace (\n\tmodule => ./module\n\trequire => ./require\n)\n" +
		"exclude ( example.com/old v1.0.0 )\n" +
		"require example.com/dep v1.0.0\n" +
		"retract (\n\tv1.0.0\n)\n" +
		"require (\n\tgithub.com/acme/kit v1.2.0 // indirect\n)\n"
	if module := ParseGoMod([]byte(data)).Module; module != "github.com/deployment-io/kit" {
		t.Errorf("module = %q", module)
	}
	if want := map[string]bool{"example.com/dep": true, "github.com/acme/kit": true}; !reflect.DeepEqual(requiredKeys(data), want) {
		t.Errorf("required = %v, want %v", requiredKeys(data), want)
	}
}

// ParseGoMod gives the required module paths QA's gate and cross-repo
// fixtures rely on.
func TestParseGoModKeysOfTheQAFixtures(t *testing.T) {
	for _, tc := range []struct {
		goMod string
		want  map[string]bool
	}{
		{qaKitGoMod, map[string]bool{}},
		{qaKitGoModCross, map[string]bool{}},
		{qaLibGoMod, map[string]bool{}},
		{qaAppServerGoMod, map[string]bool{"github.com/aws/aws-sdk-go-v2": true, "github.com/deployment-io/kit": true, "golang.org/x/sys": true}},
		{qaCrossAppGoMod, map[string]bool{"github.com/deployment-io/kit": true, "github.com/deployment-io/lib": true}},
	} {
		if got := requiredKeys(tc.goMod); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("ParseGoMod(%q) required = %v, want %v", tc.goMod, got, tc.want)
		}
	}
}
