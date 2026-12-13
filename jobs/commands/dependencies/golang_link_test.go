package dependencies

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// goLinkEnv is Link's environment.
var goLinkEnv = []string{"GOWORK=off", "GOPROXY=off", "GOSUMDB=off", "GOFLAGS=-mod=mod", "GOTOOLCHAIN=local", "GOMODCACHE=/cache/gomod", "GOCACHE=/tmp/go-build", "GOTMPDIR=/tmp"}

func TestGoLink(t *testing.T) {
	repo := fixtureRepo(t, map[string]string{"go.mod": appGoMod})
	for _, tc := range []struct {
		name  string
		links []Link
		edits [][]string
	}{
		{
			name:  "two links",
			links: []Link{{Name: "github.com/acme/kit", Dir: ".deployment-io/replace/0"}, {Name: "github.com/acme/lib", Dir: ".deployment-io/replace/1"}},
			edits: [][]string{
				{"go", "mod", "edit", "-replace=github.com/acme/kit=./.deployment-io/replace/0"},
				{"go", "mod", "edit", "-replace=github.com/acme/lib=./.deployment-io/replace/1"},
			},
		},
		{
			name:  "two links with the same Dir",
			links: []Link{{Name: "github.com/acme/kit", Dir: ".deployment-io/replace/0"}, {Name: "github.com/acme/kit/v2", Dir: ".deployment-io/replace/0"}},
			edits: [][]string{
				{"go", "mod", "edit", "-replace=github.com/acme/kit=./.deployment-io/replace/0"},
				{"go", "mod", "edit", "-replace=github.com/acme/kit/v2=./.deployment-io/replace/0"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := goEcosystem{}.Link(repo, tc.links)
			if err != nil {
				t.Fatal(err)
			}
			want := Commands{
				Image: "golang:1.27",
				Commands: append(tc.edits,
					[]string{"go", "list", "-e", "-deps", "-test", "-f", `{{""}}`, "./..."},
					[]string{"go", "mod", "vendor"},
				),
				Env:     goLinkEnv,
				Summary: "go list, go mod vendor",
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Link = %#v\nwant %#v", got, want)
			}
		})
	}
	t.Run("a Go version that isn't plain", func(t *testing.T) {
		repo := fixtureRepo(t, map[string]string{"go.mod": strings.Replace(appGoMod, "go 1.27", "go 1.27rc1", 1)})
		_, err := goEcosystem{}.Link(repo, []Link{{Name: "github.com/acme/kit", Dir: ".deployment-io/replace/0"}})
		if want := "couldn't tell which Go version github.com/acme/app-server builds with from its go.mod"; err == nil || err.Error() != want {
			t.Errorf("error = %v, want %s", err, want)
		}
	})
}

func TestGoLinkNeeds(t *testing.T) {
	const (
		vendorNeed  = "it vendors its dependencies (vendor/modules.txt at the repository root)"
		versionNeed = "its go.mod's Go version is a plain version number"
	)
	vendored := func(goMod string) map[string]string {
		return map[string]string{"go.mod": goMod, "vendor/modules.txt": "# github.com/acme/kit v1.4.0\n"}
	}
	symlink := func(target, link string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			if err := os.Symlink(filepath.Join(dir, target), filepath.Join(dir, filepath.FromSlash(link))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{name: "vendored, plain version", files: vendored(appGoMod), want: ""},
		{name: "not vendored", files: map[string]string{"go.mod": appGoMod}, want: vendorNeed},
		{name: "modules.txt a symlink", files: map[string]string{"go.mod": appGoMod, "vendor/elsewhere.txt": "x\n"}, setup: symlink("vendor/elsewhere.txt", "vendor/modules.txt"), want: vendorNeed},
		{name: "a Go version that isn't plain", files: vendored(strings.Replace(appGoMod, "go 1.27", "go 1.27rc1", 1)), want: versionNeed},
		{name: "no go.mod", files: map[string]string{"vendor/modules.txt": "x\n"}, want: versionNeed},
		{name: "go.mod a symlink", files: map[string]string{"vendor/modules.txt": "x\n", "elsewhere.mod": appGoMod}, setup: symlink("elsewhere.mod", "go.mod"), want: versionNeed},
		{name: "go.mod too large", files: vendored(appGoMod + strings.Repeat("\n", GoModMaxBytes)), want: versionNeed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fixtureRepo(t, tc.files)
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			if got := (goEcosystem{}).LinkNeeds(dir); got != tc.want {
				t.Errorf("LinkNeeds = %q, want %q", got, tc.want)
			}
		})
	}
}

// --- Link's commands, run with the go command ---------------------------------

// goTestModule is one version of a module in the test proxy: files is its
// content, go.mod included.
type goTestModule struct {
	path, version string
	files         map[string]string
}

// goTestProxy writes modules as a GOPROXY=file:// directory and returns it.
func goTestProxy(t *testing.T, modules []goTestModule) string {
	t.Helper()
	root := t.TempDir()
	for _, m := range modules {
		dir := filepath.Join(root, filepath.FromSlash(m.path), "@v")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		write := func(name string, data []byte) {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write(m.version+".info", []byte(fmt.Sprintf(`{"Version":%q,"Time":"2026-01-01T00:00:00Z"}`, m.version)))
		write(m.version+".mod", []byte(m.files["go.mod"]))
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for name, content := range m.files {
			w, err := zw.Create(m.path + "@" + m.version + "/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		write(m.version+".zip", buf.Bytes())
	}
	return root
}

func writeTestFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runGo runs commands in dir with env (plus PATH and a HOME of its own) in
// order, stopping at the first that fails; output is all of theirs.
func runGo(t *testing.T, goCmd, dir string, env []string, commands [][]string) (string, error) {
	t.Helper()
	env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	var out bytes.Buffer
	for _, c := range commands {
		cmd := exec.Command(goCmd, c[1:]...)
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return out.String(), fmt.Errorf("%s: %w", strings.Join(c, " "), err)
		}
	}
	return out.String(), nil
}

// withEnv is env with every name=value of overrides in place of name's value.
func withEnv(env []string, overrides ...string) []string {
	out := append([]string{}, env...)
	for _, o := range overrides {
		name := o[:strings.IndexByte(o, '=')+1]
		for i, e := range out {
			if strings.HasPrefix(e, name) {
				out[i] = o
			}
		}
	}
	return out
}

// setTreeMode makes every directory under root dirMode and every file
// fileMode.
func setTreeMode(root string, dirMode, fileMode fs.FileMode) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return os.Chmod(p, dirMode)
		}
		return os.Chmod(p, fileMode)
	})
}

const (
	goLinkTestDepV1 = "package dep\n\nfunc Name() string { return \"dep\" }\n"
	// goLinkTestDepTest imports a module that exists nowhere: go mod tidy,
	// which loads the tests of dependencies, would need it.
	goLinkTestDepTest = "package dep\n\nimport (\n\t\"testing\"\n\n\t\"ex.test/testonly\"\n)\n\nfunc TestName(t *testing.T) { testonly.Check(t) }\n"
	goLinkTestApp     = "module ex.test/app\n\ngo 1.21\n\nrequire ex.test/lib v1.0.0\n\nrequire ex.test/dep v1.0.0 // indirect\n"
)

// goLinkTestProxy is every published module: dep v1.0.0 and v1.1.0 (which
// adds New), lib v1.0.0 and v1.0.1, and extra v1.0.0.
func goLinkTestProxy(t *testing.T) string {
	dep := func(version, code string) goTestModule {
		return goTestModule{"ex.test/dep", version, map[string]string{"go.mod": "module ex.test/dep\n\ngo 1.21\n", "dep.go": code, "dep_test.go": goLinkTestDepTest}}
	}
	lib := func(version string) goTestModule {
		return goTestModule{"ex.test/lib", version, map[string]string{
			"go.mod": "module ex.test/lib\n\ngo 1.21\n\nrequire ex.test/dep v1.0.0\n",
			"lib.go": "package lib\n\nimport \"ex.test/dep\"\n\n// Published " + version + ".\nfunc Hello() string { return dep.Name() }\n",
		}}
	}
	return goTestProxy(t, []goTestModule{
		dep("v1.0.0", goLinkTestDepV1),
		dep("v1.1.0", goLinkTestDepV1+"\nfunc New() string { return \"new\" }\n"),
		lib("v1.0.0"),
		lib("v1.0.1"),
		{"ex.test/extra", "v1.0.0", map[string]string{"go.mod": "module ex.test/extra\n\ngo 1.21\n", "extra.go": "package extra\n\nfunc Extra() string { return \"extra\" }\n"}},
	})
}

// The library's copy in each case: its go.mod and lib.go.
var (
	goLinkTestLibSame = map[string]string{
		"go.mod": "module ex.test/lib\n\ngo 1.21\n\nrequire ex.test/dep v1.0.0\n",
		"lib.go": "package lib\n\nimport \"ex.test/dep\"\n\n// The Task's copy.\nfunc Hello() string { return dep.Name() }\n",
	}
	goLinkTestLibNewerDep = map[string]string{
		"go.mod": "module ex.test/lib\n\ngo 1.21\n\nrequire ex.test/dep v1.1.0\n",
		"lib.go": "package lib\n\nimport \"ex.test/dep\"\n\n// The Task's copy.\nfunc Hello() string { return dep.Name() + dep.New() }\n",
	}
	goLinkTestLibExtra = map[string]string{
		"go.mod": "module ex.test/lib\n\ngo 1.21\n\nrequire (\n\tex.test/dep v1.0.0\n\tex.test/extra v1.0.0\n)\n",
		"lib.go": "package lib\n\nimport (\n\t\"ex.test/dep\"\n\t\"ex.test/extra\"\n)\n\n// The Task's copy.\nfunc Hello() string { return dep.Name() + extra.Extra() }\n",
	}
)

// goLinkTestAwkward are packages go list can't load but go mod vendor allows:
// two package names in one directory, and a syntax error.
var goLinkTestAwkward = map[string]string{
	"twonames/a.go": "package a\n",
	"twonames/b.go": "package b\n",
	"broken/x.go":   "package broken\n\nfunc {\n",
}

type goLinkCase struct {
	name string
	// appGoMod is the backend's go.mod; "" is goLinkTestApp.
	appGoMod string
	lib      map[string]string
	awkward  bool
	// afterDownload is written into the library's copy once the cache is filled.
	afterDownload map[string]string
	// wantFailure names what the failing command's output names; "" when it builds.
	wantFailure string
}

var goLinkCases = []goLinkCase{
	{name: "the same versions", lib: goLinkTestLibSame, awkward: true},
	{name: "the library requires a newer dep", lib: goLinkTestLibNewerDep, awkward: true},
	{name: "the library uses a module the backend doesn't require", lib: goLinkTestLibExtra},
	{name: "the backend replaces the library with another version", appGoMod: goLinkTestApp + "\nreplace ex.test/lib v1.0.0 => ex.test/lib v1.0.1\n", lib: goLinkTestLibNewerDep},
	{
		name: "the library uses a module that isn't in the cache", lib: goLinkTestLibSame,
		afterDownload: map[string]string{
			"go.mod": "module ex.test/lib\n\ngo 1.21\n\nrequire (\n\tex.test/dep v1.0.0\n\tex.test/missing v1.0.0\n)\n",
			"lib.go": "package lib\n\nimport (\n\t\"ex.test/dep\"\n\t\"ex.test/missing\"\n)\n\nfunc Hello() string { return dep.Name() + missing.Name() }\n",
		},
		wantFailure: "ex.test/missing",
	},
}

// Link's commands, run with the go command offline over a read-only cache as
// in QA's container, make the backend build against the library's copy with
// -mod=vendor, as its image does.
func TestGoLinkCommandsBuild(t *testing.T) {
	for _, tc := range goLinkCases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runGoLinkCase(t, tc, nil)
			if tc.wantFailure != "" {
				if err == nil || !strings.Contains(out, tc.wantFailure) {
					t.Errorf("error %v, output:\n%s\nwant a failure naming %s", err, out, tc.wantFailure)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

// runGoLinkCase prepares tc's backend, library copy and cache, runs Link's
// commands (through edit when non-nil) and, when they succeed, builds the
// backend with -mod=vendor without the library's copy. out is the output.
func runGoLinkCase(t *testing.T, tc goLinkCase, edit func([][]string) [][]string) (string, error) {
	t.Helper()
	goCmd, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	proxy := goLinkTestProxy(t)
	cache, buildCache, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	setup := []string{"GOPROXY=file://" + filepath.ToSlash(proxy), "GOSUMDB=off", "GOWORK=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=mod -modcacherw", "GOMODCACHE=" + cache, "GOCACHE=" + buildCache, "GOTMPDIR=" + tmp}

	app := t.TempDir()
	appGoMod := tc.appGoMod
	if appGoMod == "" {
		appGoMod = goLinkTestApp
	}
	writeTestFiles(t, app, map[string]string{
		"go.mod":       appGoMod,
		"main.go":      "package main\n\nimport (\n\t\"fmt\"\n\n\t\"ex.test/lib\"\n)\n\nfunc main() { fmt.Println(lib.Hello()) }\n",
		"main_test.go": "package main\n\nimport \"testing\"\n\nfunc TestApp(t *testing.T) {}\n",
	})
	if out, err := runGo(t, goCmd, app, setup, [][]string{{"go", "list", "-deps", "-test", "./..."}, {"go", "mod", "vendor"}}); err != nil {
		t.Fatalf("preparing the backend: %v\n%s", err, out)
	}
	if tc.awkward {
		writeTestFiles(t, app, goLinkTestAwkward)
	}
	const linkDir = ".deployment-io/replace/0"
	lib := filepath.Join(app, filepath.FromSlash(linkDir))
	writeTestFiles(t, lib, tc.lib)
	if out, err := runGo(t, goCmd, lib, setup, [][]string{{"go", "mod", "download"}}); err != nil {
		t.Fatalf("filling the cache: %v\n%s", err, out)
	}
	writeTestFiles(t, lib, tc.afterDownload)
	if err := setTreeMode(cache, 0o555, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = setTreeMode(cache, 0o755, 0o644) })

	link, err := goEcosystem{}.Link(app, []Link{{Name: "ex.test/lib", Dir: linkDir}})
	if err != nil {
		t.Fatal(err)
	}
	if link.Image != "golang:1.21" {
		t.Errorf("image = %s", link.Image)
	}
	commands := link.Commands
	if edit != nil {
		commands = edit(commands)
	}
	env := withEnv(link.Env, "GOMODCACHE="+cache, "GOCACHE="+buildCache, "GOTMPDIR="+tmp)
	out, err := runGo(t, goCmd, app, env, commands)
	if err != nil {
		return out, err
	}
	// The build uses the library's copy, from vendor/.
	if got, want := readTestFile(t, filepath.Join(app, "vendor", "ex.test", "lib", "lib.go")), readTestFile(t, filepath.Join(lib, "lib.go")); got != want {
		t.Errorf("vendor/ex.test/lib/lib.go = %q, want the copy's %q", got, want)
	}
	if err := os.RemoveAll(filepath.Join(app, ".deployment-io")); err != nil {
		t.Fatal(err)
	}
	build := withEnv(env, "GOFLAGS=-mod=vendor")
	more, err := runGo(t, goCmd, app, build, [][]string{{"go", "build", "-o", filepath.Join(tmp, "app"), "."}})
	return out + more, err
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Fill runs Link's commands online, private modules from the mirrors, into the
// cache Link then reads offline.
func TestGoFill(t *testing.T) {
	repo := fixtureRepo(t, map[string]string{"go.mod": appGoMod})
	links := []Link{{Name: "github.com/acme/kit", Dir: ".deployment-io/replace/0"}}
	got, err := goEcosystem{}.Fill(repo, links, []string{"github.com/acme"})
	if err != nil {
		t.Fatal(err)
	}
	link, err := goEcosystem{}.Link(repo, links)
	if err != nil {
		t.Fatal(err)
	}
	want := link
	want.Env = []string{"GOWORK=off", "GOFLAGS=-mod=mod", "GOTOOLCHAIN=local", "GOPRIVATE=github.com/acme", "GOMODCACHE=/cache/gomod", "GOCACHE=/tmp/go-build", "GOTMPDIR=/tmp"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Fill = %#v\nwant %#v", got, want)
	}
}
