package dependencies

import (
	"path/filepath"
	"strings"
)

// LinkNeeds: repoDir vendors its dependencies, since the image builds with
// -mod=vendor and Link re-vendors, and its go.mod's Go version is plain, since
// Link's image is named after it.
func (goEcosystem) LinkNeeds(repoDir string) string {
	if !goVendors(repoDir) {
		return "it vendors its dependencies (vendor/modules.txt at the repository root)"
	}
	data, err := ReadBoundedRegularFile(filepath.Join(repoDir, "go.mod"), GoModMaxBytes)
	if err != nil {
		return goPlainVersionNeed
	}
	if _, ok := GoBuildVersion(data); !ok {
		return goPlainVersionNeed
	}
	return ""
}

const goPlainVersionNeed = "its go.mod's Go version is a plain version number"

// Link is, in goImage(repoDir), one go mod edit -replace per link to its
// directory, then go list and go mod vendor, offline against the Step's
// module cache at /cache/gomod.
//
// go list, with GOFLAGS=-mod=mod, updates go.mod and go.sum for what the
// repository's packages and their tests import, which go mod vendor doesn't
// do: without it, a library that requires a newer version of a module than
// repoDir's go.mod does, or a module that go.mod doesn't have, stops go mod
// vendor with "updates to go.mod needed". -deps -test loads only what go mod
// vendor needs (the repository's packages, their tests and what those
// import), and the template {{""}} prints nothing. -e keeps a package go list
// can't load (two package names in one directory, or a syntax error) from
// stopping a build go mod vendor allows; if something needed really is
// missing, go mod vendor then fails.
//
// No go mod tidy: tidy also loads the tests of every dependency (testify,
// ginkgo, …), modules that are never in the Step's cache (agentbox fills it
// with go mod download of what the repository's own packages and tests
// need), so offline it fails on modules the build never uses. A module a
// linked library newly requires that isn't in the cache still fails here.
func (goEcosystem) Link(repoDir string, links []Link) (Commands, error) {
	image, err := goImage(repoDir)
	if err != nil {
		return Commands{}, err
	}
	var commands [][]string
	for _, l := range links {
		commands = append(commands, []string{"go", "mod", "edit", "-replace=" + l.Name + "=./" + l.Dir})
	}
	commands = append(commands,
		[]string{"go", "list", "-e", "-deps", "-test", "-f", `{{""}}`, "./..."},
		[]string{"go", "mod", "vendor"},
	)
	return Commands{
		Image:    image,
		Commands: commands,
		// No workspace, no network lookups (the proxy and the checksum
		// database off), modules resolved from the read-only cache, the
		// image's own toolchain, and the build cache and temporary files
		// under /tmp.
		Env: []string{
			"GOWORK=off",
			"GOPROXY=off",
			"GOSUMDB=off",
			"GOFLAGS=-mod=mod",
			"GOTOOLCHAIN=local",
			"GOMODCACHE=/cache/gomod",
			"GOCACHE=/tmp/go-build",
			"GOTMPDIR=/tmp",
		},
		Summary: "go list, go mod vendor",
	}, nil
}

// Fill is Link's commands with network, as Bump runs: public modules from the
// default proxy and checksum database, private ones, by git, from the
// mirrors, all into /cache/gomod, which is then everything Link needs
// offline.
func (g goEcosystem) Fill(repoDir string, links []Link, private []string) (Commands, error) {
	commands, err := g.Link(repoDir, links)
	if err != nil {
		return Commands{}, err
	}
	commands.Env = []string{
		"GOWORK=off",
		"GOFLAGS=-mod=mod",
		"GOTOOLCHAIN=local",
		"GOPRIVATE=" + strings.Join(private, ","),
		"GOMODCACHE=/cache/gomod",
		"GOCACHE=/tmp/go-build",
		"GOTMPDIR=/tmp",
	}
	return commands, nil
}
