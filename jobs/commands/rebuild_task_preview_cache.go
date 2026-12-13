package commands

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/deployment-io/deployment-runner/utils/reclaim"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/moby/moby/client"
)

// jobModuleCache is a Rebuild preview's own dependency cache. A QA round builds
// a backend against this Task's libraries (prepareCrossRepoBuild) offline,
// from the Step's dependency cache, which the agentbox filled; a rebuild has no
// Step, so before each such build it fills a volume named after the Job
// online (Ecosystem.Fill), as a dependency bump fills its own: public modules
// from the ecosystem's registry, private ones from mirrors fetched with the
// backend's installation token, so no credential enters a container. The
// build then runs offline from it exactly as QA's does. remove removes the
// volume; the mirrors are under the Job's work dir.
type jobModuleCache struct {
	volume string
	// mirrorsDir holds each backend's mirrors, in mirrorsDir/<backend>.
	mirrorsDir string
	entries    []tasks.RepositoryEntry
	logsWriter io.Writer
	// withToken runs op with entry's installation token, refreshed once when
	// the provider asks for authentication; scrub removes the Job's tokens
	// from a message.
	withToken func(entry tasks.RepositoryEntry, op func(auth *http.BasicAuth) error) error
	scrub     func(text string) string
	// createVolume and removeVolume are Docker's; nil means the real ones.
	// Tests only.
	createVolume func(name string) error
	removeVolume func(name string)

	mu      sync.Mutex
	created bool
}

// rebuildCacheVolume is a Rebuild preview Job's dependency cache volume.
func rebuildCacheVolume(jobID string) string {
	return "rebuild-preview-cache-" + jobID
}

// rebuildMirrorsDir is where, in the Job's work dir, the cache fill's mirrors
// are: not a repository's name, which starts with its index.
const rebuildMirrorsDir = "module-mirrors"

// jobCacheFill is one fill: the backend's build in the round labelled label,
// from the Task's work dir workDirHost into the build copy buildDir, with
// links, run by docker.
type jobCacheFill struct {
	label                 string
	docker                *crossRepoDocker
	backend               linkedBackend
	workDirHost, buildDir string
	links                 []dependencies.Link
}

// fill fills the Job's cache with what f's build needs and returns the cache
// volume. Its error is the reason the build can't be made.
func (c *jobModuleCache) fill(ctx context.Context, f jobCacheFill) (string, error) {
	b, buildDir, links := f.backend, f.buildDir, f.links
	entry, ok := c.entry(b.backendDir)
	if !ok {
		return "", fmt.Errorf("it isn't one of this Task's repositories")
	}
	ref, ok := cloneURLRef(entry.CloneURL)
	if !ok {
		return "", fmt.Errorf("couldn't tell its owner from its clone URL")
	}
	scope := orgScope{host: ref.Host, owner: ref.Owner}
	root := filepath.Join(c.mirrorsDir, b.backendDir)
	if err := os.RemoveAll(root); err != nil {
		return "", fmt.Errorf("couldn't make the mirrors' directory: %s", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("couldn't make the mirrors' directory: %s", err)
	}
	mirrors := newModuleMirrors(root, scope, c.entries, func(op func(auth *http.BasicAuth) error) error {
		return c.withToken(entry, op)
	})
	if err := c.mirror(mirrors, f); err != nil {
		return "", err
	}
	if err := c.ensureVolume(); err != nil {
		return "", fmt.Errorf("couldn't create the Job's dependency cache: %s", err)
	}
	commands, err := b.ecosystem.Fill(buildDir, links, []string{scope.prefix()})
	if err != nil {
		return "", err
	}
	io.WriteString(c.logsWriter, fmt.Sprintf("%s: filling the Job's dependency cache for %s — %s with network, private modules from %d mirrored repositories\n", f.label, b.backendDir, commands.Summary, mirrors.count()))
	tail := &tailWriter{max: crossRepoOutputMax}
	out := io.MultiWriter(&buildLogWriter{w: c.logsWriter}, tail)
	spec := crossRepoContainerSpec{commands: commands, buildDir: buildDir, cacheVolume: c.volume, fill: &crossRepoFill{mirrors: root, env: scope.gitEnv(crossRepoMirrorsMount)}}
	if err := f.docker.run(ctx, spec, out); err != nil {
		reason := "couldn't fill the Job's dependency cache: " + err.Error()
		if lines := lastLines(string(tail.buf), crossRepoOutputLines); lines != "" {
			reason += "\n" + lines
		}
		return "", fmt.Errorf("%s", c.scrub(reason))
	}
	return c.volume, nil
}

// mirror mirrors every private repository in the backend's org scope that the
// backend, or a library it links, requires, but the linked libraries
// themselves, which the build takes from the build copy.
func (c *jobModuleCache) mirror(mirrors *moduleMirrors, f jobCacheFill) error {
	linked := map[string]bool{}
	for _, l := range f.links {
		linked[l.Name] = true
	}
	b := f.backend
	manifests := []string{f.buildDir}
	for _, d := range b.dependencies {
		manifests = append(manifests, filepath.Join(f.workDirHost, d.dir))
	}
	for _, dir := range manifests {
		m, ok, err := b.ecosystem.ReadManifest(dir)
		if err != nil {
			return fmt.Errorf("couldn't read a manifest to fill the Job's dependency cache: %s", err)
		}
		if ok {
			mirrors.addInScope(b.ecosystem, m, linked)
		}
	}
	if mirrors.count() > dependencyBumpMaxMirrors {
		return fmt.Errorf("filling the Job's dependency cache needs more than %d private repositories", dependencyBumpMaxMirrors)
	}
	for _, m := range mirrors.all() {
		name := m.ref.Host + "/" + m.ref.Owner + "/" + m.ref.Name
		if err := mirrors.fetch(m); err != nil {
			return fmt.Errorf("couldn't fetch %s: %s", name, c.scrub(err.Error()))
		}
		if err := mirrors.link(m); err != nil {
			return fmt.Errorf("couldn't fetch %s: %s", name, err)
		}
	}
	return nil
}

// entry is the Task repository checked out at dir.
func (c *jobModuleCache) entry(dir string) (tasks.RepositoryEntry, bool) {
	for i, e := range c.entries {
		if rebuildRepositoryDir(i, e) == dir {
			return e, true
		}
	}
	return tasks.RepositoryEntry{}, false
}

// ensureVolume creates the cache volume once.
func (c *jobModuleCache) ensureVolume() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.created {
		return nil
	}
	create := c.createVolume
	if create == nil {
		create = createRebuildCacheVolume
	}
	if err := create(c.volume); err != nil {
		return err
	}
	c.created = true
	return nil
}

// remove removes the cache volume, when it was created.
func (c *jobModuleCache) remove() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.created {
		return
	}
	remove := c.removeVolume
	if remove == nil {
		remove = removeCacheVolume
	}
	remove(c.volume)
	c.created = false
}

// createRebuildCacheVolume creates a Rebuild preview's cache volume, labelled
// for the startup sweep.
func createRebuildCacheVolume(name string) error {
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return err
	}
	defer cli.Close()
	_, err = cli.VolumeCreate(context.Background(), client.VolumeCreateOptions{
		Name:   name,
		Labels: reclaim.Labels(reclaim.PurposeRebuildPreview),
	})
	return err
}

// withToken runs op with entry's installation token for the Job, and once more
// with a refreshed one when the provider asks for authentication.
func (c *rebuildCheckout) withToken(entry tasks.RepositoryEntry, op func(auth *http.BasicAuth) error) error {
	token, err := c.token(entry.InstallationID)
	if err != nil {
		return fmt.Errorf("error getting installation token: %s", err)
	}
	username := commandUtils.GetUsernameForProvider(entry.Provider)
	err = op(&http.BasicAuth{Username: username, Password: token})
	if !commandUtils.IsErrorAuthenticationRequired(err) {
		return err
	}
	if token, err = c.refreshToken(entry.InstallationID, token); err != nil {
		return fmt.Errorf("error getting installation token: %s", err)
	}
	return op(&http.BasicAuth{Username: username, Password: token})
}
