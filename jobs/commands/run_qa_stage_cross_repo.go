package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/deployment-io/deployment-runner/agenttools"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
	"github.com/deployment-io/deployment-runner/jobs/resources"
	"github.com/deployment-io/deployment-runner/utils/reclaim"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

// CROSS-REPO BUILDS (the stack path only).
//
// A backend B that uses a library another changed repository of the Task holds
// would build its preview against the version its manifest pins, not this
// Task's change. When B's ecosystem can link it (dependencies.Ecosystem's
// LinkNeeds), the gate keeps it and records its dependencies; on every deploy
// of B's preview in a QA round, copies of those dependencies' build sources
// are placed in B's build copy and the ecosystem's Link commands run there
// offline in a one-off container (prepareCrossRepoBuild), and the image is
// built from it as usual. Nothing leaves the build copy: the Task's trees, the
// pull request and production are untouched.
//
// The ecosystem-specific parts are the adapters of package dependencies;
// everything here is generic.

// crossRepoDependency is a backend's dependency on a changed repository.
type crossRepoDependency struct {
	// dir is the dependency's work-dir name.
	dir string
	// names is every name dir provides that the backend requires, in
	// Provides' order.
	names []string
	// description is how messages name it: each name's Describe, joined with
	// " and ".
	description string
}

// linkedBackend is a backend the gate kept that builds against the Task's
// change of its dependencies, in work-dir order.
type linkedBackend struct {
	backendDir   string
	ecosystem    dependencies.Ecosystem
	dependencies []crossRepoDependency
}

// dependencyNames is every dependency's work-dir name, joined with " and ".
func (b linkedBackend) dependencyNames() string {
	names := make([]string, 0, len(b.dependencies))
	for _, d := range b.dependencies {
		names = append(names, d.dir)
	}
	return strings.Join(names, " and ")
}

// detectCrossRepo is the first registered ecosystem in which backendDir
// depends on changed repositories, with those dependencies in work-dir order;
// no dependencies when it has none. Only manifests at the repositories' roots
// are read. A name counts as required when the backend's manifest requires or
// overrides it. A repository isn't its own dependency, and one that isn't in
// the ecosystem is skipped. A manifest that can't be read is logged and never
// counts as a dependency.
func (s *stackDeployer) detectCrossRepo(backendDir string, changed []string) (dependencies.Ecosystem, []crossRepoDependency) {
	for _, e := range dependencies.Registered() {
		backend, ok := s.readCrossRepoManifest(e, backendDir)
		if !ok {
			continue
		}
		required := map[string]bool{}
		for name := range backend.Requires {
			required[name] = true
		}
		for _, name := range backend.Overridden {
			required[name] = true
		}
		if len(required) == 0 {
			continue
		}
		var deps []crossRepoDependency
		for _, dir := range changed {
			if dir == backendDir {
				continue
			}
			m, ok := s.readCrossRepoManifest(e, dir)
			if !ok {
				continue
			}
			d := crossRepoDependency{dir: dir}
			var described []string
			for _, name := range m.Provides {
				if required[name] {
					d.names = append(d.names, name)
					described = append(described, e.Describe(name))
				}
			}
			if len(d.names) > 0 {
				d.description = strings.Join(described, " and ")
				deps = append(deps, d)
			}
		}
		if len(deps) > 0 {
			return e, deps
		}
	}
	return nil, nil
}

// readCrossRepoManifest reads dir's manifest in e at its root; ok is false
// when dir isn't in e or its manifest can't be read (logged).
func (s *stackDeployer) readCrossRepoManifest(e dependencies.Ecosystem, dir string) (dependencies.Manifest, bool) {
	m, ok, err := e.ReadManifest(filepath.Join(s.workDirHost, dir))
	if err != nil {
		io.WriteString(s.logsWriter, fmt.Sprintf("%s: %s: %s — not checking it for libraries this Task changes\n", s.logPrefix("QA stage"), dir, err))
		return dependencies.Manifest{}, false
	}
	return m, ok
}

// crossRepoReplaceRoot is where, in a build copy, the dependencies' build
// sources go: crossRepoReplaceDir(k) is the k-th's.
const crossRepoReplaceRoot = ".deployment-io/replace"

func crossRepoReplaceDir(k int) string {
	return fmt.Sprintf("%s/%d", crossRepoReplaceRoot, k)
}

// crossRepoBuildTimeout bounds the container's commands; crossRepoOutputLines is
// how many of their last output lines a failure carries.
const (
	crossRepoBuildTimeout = 10 * time.Minute
	crossRepoOutputLines  = 20
	crossRepoOutputMax    = 64 << 10
)

// errCrossRepoTimeout is the container's commands running out of
// crossRepoBuildTimeout.
var errCrossRepoTimeout = errors.New("the commands didn't finish within 10 minutes")

// crossRepoRound is a linked backend's deploy in a QA round labelled label
// whose previews build from mergeResult (nil: the working trees).
type crossRepoRound struct {
	label       string
	backend     linkedBackend
	mergeResult agenttools.MergeResultProvider
}

// crossRepoPrepareBuild is b's PrepareBuild hook in the round labelled label
// whose previews build from mergeResult.
func (s *stackDeployer) crossRepoPrepareBuild(label string, b linkedBackend, mergeResult agenttools.MergeResultProvider) func(ctx context.Context, repository, buildDir, serviceDir string) error {
	round := crossRepoRound{label: label, backend: b, mergeResult: mergeResult}
	return func(ctx context.Context, _, buildDir, serviceDir string) error {
		return s.prepareCrossRepoBuild(ctx, round, buildDir, serviceDir)
	}
}

// prepareCrossRepoBuild prepares the backend's build copy buildDir: it checks
// the planned service is at the repository root (every adapter reads the
// manifest there), puts each dependency's build source at
// crossRepoReplaceDir(k), asks the ecosystem what to run and runs it in a
// container over the Step's dependency cache — in a Rebuild preview, over the
// Job's own, filled first (jobModuleCache). Every failure is "couldn't build <B> against this Task's
// <dependencies>: <reason>".
func (s *stackDeployer) prepareCrossRepoBuild(ctx context.Context, round crossRepoRound, buildDir, serviceDir string) error {
	b := round.backend
	fail := func(reason string) error {
		return fmt.Errorf("couldn't build %s against this Task's %s: %s", b.backendDir, b.dependencyNames(), reason)
	}
	if filepath.Clean(buildDir) != filepath.Clean(serviceDir) {
		return fail("its service's root directory isn't the repository root")
	}
	var volume string
	if s.jobCache == nil {
		exists := s.cacheExists
		if exists == nil {
			exists = cacheVolumeExists
		}
		volume = cacheVolumeName(s.ctx)
		if !exists(volume) {
			return fail("the Step's dependency cache is gone")
		}
	}
	var links []dependencies.Link
	described := make([]string, 0, len(b.dependencies))
	for k, d := range b.dependencies {
		if err := s.placeCrossRepoSource(ctx, round.mergeResult, d.dir, buildDir, k); err != nil {
			return fail(fmt.Sprintf("couldn't make %s's build source: %s", d.dir, err))
		}
		for _, name := range d.names {
			links = append(links, dependencies.Link{Name: name, Dir: crossRepoReplaceDir(k)})
		}
		described = append(described, fmt.Sprintf("%s (%s)", d.dir, strings.Join(d.names, ", ")))
	}
	if s.jobCache != nil {
		v, err := s.jobCache.fill(ctx, jobCacheFill{label: round.label, docker: s.crossRepoContainers(), backend: b, workDirHost: s.workDirHost, buildDir: buildDir, links: links})
		if err != nil {
			return fail(err.Error())
		}
		volume = v
	}
	commands, err := b.ecosystem.Link(buildDir, links)
	if err != nil {
		return fail(err.Error())
	}
	io.WriteString(s.logsWriter, fmt.Sprintf("%s: building %s's preview against this Task's %s — %s in the preview's build copy only\n", round.label, b.backendDir, strings.Join(described, " and "), commands.Summary))
	tail := &tailWriter{max: crossRepoOutputMax}
	out := io.MultiWriter(&buildLogWriter{w: s.logsWriter}, tail)
	spec := crossRepoContainerSpec{commands: commands, buildDir: buildDir, cacheVolume: volume}
	if err := s.crossRepoContainers().run(ctx, spec, out); err != nil {
		reason := err.Error()
		if lines := lastLines(string(tail.buf), crossRepoOutputLines); lines != "" {
			reason += "\n" + lines
		}
		return fail(reason)
	}
	return nil
}

// crossRepoContainers runs the cross-repo builds' containers.
func (s *stackDeployer) crossRepoContainers() *crossRepoDocker {
	if s.crossRepoDocker != nil {
		return s.crossRepoDocker
	}
	return defaultCrossRepoDocker()
}

// placeCrossRepoSource makes dependency's build source as for a preview of it
// (agenttools.PreviewBuildSource) and moves it, or copies it when it can't be
// moved, to crossRepoReplaceDir(k) in buildDir. Its own directory is removed
// in every case.
func (s *stackDeployer) placeCrossRepoSource(ctx context.Context, mergeResult agenttools.MergeResultProvider, dependency, buildDir string, k int) error {
	source := s.crossRepoSource
	if source == nil {
		source = agenttools.PreviewBuildSource
	}
	dir, err := source(ctx, agenttools.DeployStaticSitePreviewDeps{WorkDirHost: s.workDirHost, LogsWriter: s.logsWriter, MergeResult: mergeResult}, dependency)
	if dir != "" {
		defer os.RemoveAll(dir)
	}
	if err != nil {
		return err
	}
	parent := buildDir
	for _, name := range strings.Split(crossRepoReplaceRoot, "/") {
		parent = filepath.Join(parent, name)
		if err := ensureRealDir(parent); err != nil {
			return err
		}
	}
	dst := filepath.Join(buildDir, filepath.FromSlash(crossRepoReplaceDir(k)))
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	if err := os.Rename(dir, dst); err == nil {
		return nil
	}
	return copyTree(dir, dst)
}

// ensureRealDir makes path a directory of its own: whatever else is there — a
// file, or a symlink the build copy brought — is removed first.
func ensureRealDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil && info.IsDir() {
		return nil
	}
	if err == nil {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Mkdir(path, 0o755)
}

// copyTree copies src into the new directory dst: directories, regular files
// and symlinks as they are (a build source has none that leaves it).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.Mkdir(target, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(target, data, info.Mode().Perm())
		}
		return nil
	})
}

// lastLines is text's last n lines, trailing newlines left out.
func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// crossRepoContainerSpec is one run of an ecosystem's Link commands in a
// build copy.
type crossRepoContainerSpec struct {
	commands    dependencies.Commands
	buildDir    string
	cacheVolume string
	// fill is a Rebuild preview's fill of its own cache (jobModuleCache):
	// network on, the cache read-write, the mirrors (a host directory)
	// read-only at crossRepoMirrorsMount, and env added to the commands'.
	fill *crossRepoFill
}

// crossRepoFill is what a cache fill's container has more than a link's.
type crossRepoFill struct {
	mirrors string
	env     []string
}

// crossRepoBuildMount is where the build copy is mounted in the container, and
// the commands' working directory; crossRepoCacheMount the dependency cache's.
const (
	crossRepoBuildMount   = "/src"
	crossRepoCacheMount   = "/cache"
	crossRepoMirrorsMount = "/mirrors"
)

// containerConfig is the container spec runs in: the commands' image and env, as
// root in the build copy (read-write) with the dependency cache read-only, no
// network, and the static-site build container's limits, cloud-metadata pins
// and reclaim labels. A fill's has network, the cache read-write, the mirrors
// read-only, the fill's env too and the Rebuild preview's reclaim labels.
func (spec crossRepoContainerSpec) containerConfig() (*container.Config, *container.HostConfig) {
	memoryBytes, nanoCPUs := resources.LimitsForStaticSiteBuild()
	env := append([]string{}, spec.commands.Env...)
	labels := reclaim.Labels(reclaim.PurposeStaticSiteBuild)
	network := container.NetworkMode("none")
	mounts := []mount.Mount{
		{Type: mount.TypeBind, Source: spec.buildDir, Target: crossRepoBuildMount},
		{Type: mount.TypeVolume, Source: spec.cacheVolume, Target: crossRepoCacheMount, ReadOnly: spec.fill == nil},
	}
	if spec.fill != nil {
		env = append(env, spec.fill.env...)
		labels = reclaim.Labels(reclaim.PurposeRebuildPreview)
		network = "bridge"
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: spec.fill.mirrors, Target: crossRepoMirrorsMount, ReadOnly: true})
	}
	return &container.Config{
		Image:      spec.commands.Image,
		Cmd:        []string{"tail", "-f", "/dev/null"},
		User:       "root",
		WorkingDir: crossRepoBuildMount,
		Env:        env,
		Labels:     labels,
	}, &container.HostConfig{
		NetworkMode: network,
		Mounts:      mounts,
		Resources: container.Resources{
			Memory:    memoryBytes,
			NanoCPUs:  nanoCPUs,
			PidsLimit: pidsLimitPtr(defaultBuildPidsLimit),
		},
		ExtraHosts: cloudMetadataExtraHosts(),
	}
}

// crossRepoDocker runs a crossRepoContainerSpec; its fields are the Docker
// calls, seams for tests.
type crossRepoDocker struct {
	pull    func(ctx context.Context, image string) error
	create  func(ctx context.Context, cfg *container.Config, hostCfg *container.HostConfig) (string, error)
	start   func(ctx context.Context, id string) error
	exec    func(ctx context.Context, id string, cmd, env []string, out io.Writer) (int, error)
	remove  func(id string)
	timeout time.Duration
}

func defaultCrossRepoDocker() *crossRepoDocker {
	return &crossRepoDocker{
		pull:    pullDockerImageForBuilding,
		create:  dockerCreateContainer,
		start:   dockerStartContainer,
		exec:    dockerExec,
		remove:  func(id string) { _ = removeBuildContainer(id) },
		timeout: crossRepoBuildTimeout,
	}
}

// run pulls spec's image, starts its container and runs its commands in order
// within the timeout, their output to out, stopping at the first that fails.
// The container is removed in every case.
func (d *crossRepoDocker) run(ctx context.Context, spec crossRepoContainerSpec, out io.Writer) error {
	cfg, hostCfg := spec.containerConfig()
	return d.runContainer(ctx, cfg, hostCfg, spec.commands.Commands, out)
}

// runContainer pulls cfg's image, starts a container of cfg and hostCfg and
// runs commands in it in order within the timeout, their output to out,
// stopping at the first that fails. The container is removed in every case.
func (d *crossRepoDocker) runContainer(ctx context.Context, cfg *container.Config, hostCfg *container.HostConfig, commands [][]string, out io.Writer) error {
	image := cfg.Image
	// Held until the container is gone, so no cleanup removes the image under it.
	release := reclaim.MarkImageInUse(image)
	defer release()
	if err := d.pull(ctx, image); err != nil {
		return fmt.Errorf("couldn't pull %s: %w", image, err)
	}
	timeout := d.timeout
	if timeout <= 0 {
		timeout = crossRepoBuildTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Not cancelled: a create cut off mid-request can leave a container
	// without returning its ID to remove.
	id, err := d.create(context.Background(), cfg, hostCfg)
	if err != nil {
		return fmt.Errorf("couldn't create the container: %w", err)
	}
	defer d.remove(id)
	timedOut := func(err error) error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errCrossRepoTimeout
		}
		return err
	}
	if err := d.start(ctx, id); err != nil {
		return timedOut(fmt.Errorf("couldn't start the container: %w", err))
	}
	for _, cmd := range commands {
		code, err := d.exec(ctx, id, cmd, nil, out)
		if err != nil {
			return timedOut(fmt.Errorf("%s: %w", strings.Join(cmd, " "), err))
		}
		if code != 0 {
			return fmt.Errorf("%s exited with code %d", strings.Join(cmd, " "), code)
		}
	}
	return nil
}
