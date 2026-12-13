package commands

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
)

// moduleMirrors are the private repositories of one org scope mirrored bare
// under root, for containers that fetch private modules by git with no
// credentials (an insteadOf rule maps https://<host>/<owner>/ onto the
// mirrors): a dependency bump's, and a Rebuild preview's module cache fill.
// withToken runs a fetch with the token, refreshed once when the provider
// asks for authentication.
type moduleMirrors struct {
	root      string
	scope     orgScope
	repos     []tasks.RepositoryEntry
	withToken func(op func(auth *http.BasicAuth) error) error
	byKey     map[string]*bumpMirror
	order     []string
}

func newModuleMirrors(root string, scope orgScope, repos []tasks.RepositoryEntry, withToken func(op func(auth *http.BasicAuth) error) error) *moduleMirrors {
	return &moduleMirrors{root: root, scope: scope, repos: repos, withToken: withToken, byKey: map[string]*bumpMirror{}}
}

// dir is where the mirror (or spelling) name is.
func (s *moduleMirrors) dir(name string) string {
	return filepath.Join(s.root, name)
}

// count is how many repositories are recorded.
func (s *moduleMirrors) count() int { return len(s.order) }

// all is every recorded mirror, in the order recorded.
func (s *moduleMirrors) all() []*bumpMirror {
	out := make([]*bumpMirror, 0, len(s.order))
	for _, key := range s.order {
		out = append(out, s.byKey[key])
	}
	return out
}

// add records a repository to mirror, once: names that differ only in case or
// a ".git" suffix are the same repository.
func (s *moduleMirrors) add(ref dependencies.RepositoryRef) *bumpMirror {
	name := strings.TrimSuffix(ref.Name, ".git")
	key := strings.ToLower(name)
	if m, ok := s.byKey[key]; ok {
		m.alias(ref.Name)
		return m
	}
	m := &bumpMirror{ref: ref, dir: name, url: "https://" + ref.Host + "/" + ref.Owner + "/" + name}
	// A Task repository is fetched from its clone URL.
	for _, entry := range s.repos {
		if r, ok := cloneURLRef(entry.CloneURL); ok && s.scope.contains(r) && strings.EqualFold(r.Name, name) {
			m.ref, m.dir, m.url, m.head = r, r.Name, entry.CloneURL, entry.BaseBranch
			break
		}
	}
	m.alias(ref.Name)
	s.byKey[key] = m
	s.order = append(s.order, key)
	return m
}

// addInScope records a mirror for every name of m, but those in skip, that a
// repository in the org scope provides.
func (s *moduleMirrors) addInScope(eco dependencies.Ecosystem, m dependencies.Manifest, skip map[string]bool) {
	names := make([]string, 0, len(m.Requires))
	for name := range m.Requires {
		if !skip[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if ref, ok := eco.Source(name); ok && s.scope.contains(ref) {
			s.add(ref)
		}
	}
}

// link points every other spelling of m's name at its mirror: some hosts
// (GitLab) advertise their repositories with ".git", and a module path may
// spell the repository in another case than its clone URL does.
func (s *moduleMirrors) link(m *bumpMirror) error {
	links := []string{m.dir + ".git"}
	for _, a := range m.aliases {
		name := strings.TrimSuffix(a, ".git")
		links = append(links, name, name+".git")
	}
	done := map[string]bool{m.dir: true}
	for _, link := range links {
		if done[link] {
			continue
		}
		done[link] = true
		// On a case-insensitive filesystem the spelling already resolves.
		if _, err := os.Lstat(s.dir(link)); err == nil {
			continue
		}
		if err := os.Symlink(m.dir, s.dir(link)); err != nil {
			return err
		}
	}
	return nil
}

// fetch fetches every branch and every tag of m into a bare repository whose
// config names only the plain URL.
func (s *moduleMirrors) fetch(m *bumpMirror) error {
	repository, err := git.PlainInit(s.dir(m.dir), true)
	if err != nil {
		return err
	}
	if _, err := repository.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{m.url}}); err != nil {
		return err
	}
	err = s.withToken(func(auth *http.BasicAuth) error {
		err := repository.Fetch(&git.FetchOptions{
			RemoteName: "origin",
			RemoteURL:  m.url,
			Auth:       auth,
			RefSpecs:   []config.RefSpec{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"},
			Tags:       git.NoTags,
			Force:      true,
		})
		if errors.Is(err, git.NoErrAlreadyUpToDate) {
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	// HEAD names the default branch when it's known, so the mirror reads as
	// its repository does.
	for _, head := range []string{m.head, "main", "master"} {
		if head == "" {
			continue
		}
		if _, err := repository.Reference(plumbing.NewBranchReferenceName(head), false); err == nil {
			return repository.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName(head)))
		}
	}
	return nil
}

// gitEnv is a container's git settings for the mirrors mounted at mount: no
// system config, no prompt, the org's https URLs read from the mirrors, and
// any owner's repository trusted.
func (s orgScope) gitEnv(mount string) []string {
	return []string{
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=url.file://" + mount + "/.insteadOf",
		"GIT_CONFIG_VALUE_0=https://" + s.prefix() + "/",
		"GIT_CONFIG_KEY_1=safe.directory",
		"GIT_CONFIG_VALUE_1=*",
	}
}
