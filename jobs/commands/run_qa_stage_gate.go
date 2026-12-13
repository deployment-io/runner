package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/agenttools"
)

// gitEmptyTree is git's empty tree: the base a repository with no recorded
// start commit (a new, empty repository) is compared against.
const gitEmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// qaGate is the gate's decision: the static sites and backends QA checks, and
// the status ("skipped" or "couldnt_run") and why when it spawns nothing.
type qaGate struct {
	static, backends []string
	status, reason   string
	// stack is the stack path: static and backends are every repository of the
	// Task with a site or a backend preview, unchanged ones included.
	stack bool
	// dropped is, in the stack path, every backend left out because it uses a
	// library of another changed repository and QA can't build it against the
	// change: the round reports it as a backend preview that couldn't be
	// planned, and deploys nothing for it.
	dropped []droppedBackend
	// linked is, in the stack path, every kept backend that uses a library of
	// another changed repository: its preview builds against this Task's
	// change (prepareCrossRepoBuild).
	linked []linkedBackend
}

// gate decides whether QA runs, before anything is spawned. It classifies
// every CHANGED repository: a static site the runner can build a preview of,
// a backend the runner deploys as a web-service preview itself, or both. A
// backend that uses a library of another changed repository is built
// against the change in the stack path when its ecosystem can link it, and
// left out otherwise (dropBackendsUsingChangedRepositories). It returns:
//
//	{static, backends, "", ""}       run QA on these repositories;
//	{nil, nil, "", ""}               no repository changed — no QA run, no result;
//	{static, backends, status, why}  record status with why, and spawn nothing.
func (s *qaStage) gate() qaGate {
	repos := readQARepositoriesFromJobOutput(s.parameters)
	if !anyBaseCommit(repos) {
		return qaGate{status: tasks.QAStatusCouldNotRun, reason: "no start-of-run commit was recorded"}
	}
	changed := s.changedRepositories(repos)
	if len(changed) == 0 {
		return qaGate{}
	}
	stack := s.stackPath()
	candidates := changed
	if stack {
		// The whole stack, so a new frontend is never checked against the old
		// backend, or the other way round.
		candidates = make([]string, 0, len(repos))
		for _, repo := range repos {
			candidates = append(candidates, repo.Dir)
		}
	}
	c := s.classify(candidates, changed, stack)
	buildable, lookupErr, backends, dropped, linked := c.sites, c.lookupErr, c.backends, c.dropped, c.linked
	if len(buildable) == 0 && len(backends) == 0 {
		if lookupErr != "" {
			return qaGate{status: tasks.QAStatusCouldNotRun, reason: lookupErr}
		}
		if len(dropped) > 0 {
			return qaGate{status: tasks.QAStatusSkipped, reason: dropped[0].skippedReason()}
		}
		return qaGate{status: tasks.QAStatusSkipped, reason: qaNoStaticSiteOrBackendReason}
	}
	if stack {
		s.logUnchangedInStack(changed, buildable, backends)
	}
	g := qaGate{static: buildable, backends: backends, stack: stack}
	if stack {
		g.dropped, g.linked = dropped, linked
	}
	if s.qaFailure != "" {
		g.status, g.reason = tasks.QAStatusCouldNotRun, s.qaFailure
	}
	return g
}

// stackClassification is which of a stack's repositories get a preview: sites
// have a site preview and backends a backend preview; lookupErr is
// buildableRepositories'. dropped and linked are
// dropBackendsUsingChangedRepositories'.
type stackClassification struct {
	sites, backends []string
	lookupErr       string
	dropped         []droppedBackend
	linked          []linkedBackend
}

// classify sorts candidates into the repositories with a site preview and those
// with a backend preview, then sorts out the backends that use a library of a
// changed repository (dropBackendsUsingChangedRepositories). On the stack path
// every repository of the Task is a candidate; off it, only the changed ones,
// and a backend is kept only when the agentbox reads QA_BACKENDS (the stack
// path's agentbox always does).
func (s *stackDeployer) classify(candidates, changed []string, stack bool) stackClassification {
	var c stackClassification
	c.sites, c.lookupErr = s.buildableRepositories(candidates)
	backends := s.backendRepositories(candidates)
	if !stack {
		backends = s.backendsTheAgentboxReads(backends)
	}
	c.backends, c.dropped, c.linked = s.dropBackendsUsingChangedRepositories(backends, changed, stack)
	return c
}

// stackPath reports whether the agentbox image reads QA_PREVIEWS, so the runner
// deploys the change's whole stack itself (minPreviewsQAAgentboxVersion).
func (s *qaStage) stackPath() bool {
	imageRef, _ := jobs.GetParameterValue[string](s.parameters, parameters_enums.AgentboxImage)
	return imageVersionAtLeast(imageRef, minPreviewsQAAgentboxVersion)
}

// logUnchangedInStack logs each repository of the stack that didn't change.
func (s *qaStage) logUnchangedInStack(changed, static, backends []string) {
	seen := map[string]bool{}
	for _, dir := range changed {
		seen[dir] = true
	}
	for _, dir := range qaStackRepositories(static, backends) {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: deploying %s too: unchanged, but part of this change's stack\n", dir))
	}
}

// changedRepositories is every repository directory whose working tree differs
// from its review's base, in work-dir order: the review base of a repository
// that continued an open pull request, so a change an earlier run made counts
// even when this run changed nothing, and the start-of-run commit otherwise.
// A repository whose review base could not be found counts as changed.
//
// The comparison is the WORKING TREE against the base commit, not against
// HEAD, so a commit the agent made itself counts, and so do untracked files.
// It runs host-side with the fix trees' throwaway GIT_DIR: the repository's
// own git config is never read. A repository that cannot be compared counts
// as changed — QA is the safer answer than silently skipping it.
func (s *qaStage) changedRepositories(repos []baseCommitOutput) []string {
	var changed []string
	for _, repo := range repos {
		if repo.ReviewBaseError != "" {
			io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: could not tell whether %s changed (%s) — treating it as changed\n", repo.Dir, repo.ReviewBaseError))
			changed = append(changed, repo.Dir)
			continue
		}
		base := repo.CommitSHA
		if repo.ReviewBaseSHA != "" {
			base = repo.ReviewBaseSHA
		}
		same, err := s.treeMatchesBase(repo.Dir, base)
		if err != nil {
			io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: could not tell whether %s changed (%s) — treating it as changed\n", repo.Dir, err))
			changed = append(changed, repo.Dir)
			continue
		}
		if !same {
			changed = append(changed, repo.Dir)
		}
	}
	return changed
}

// treeMatchesBase reports whether dir's working tree is exactly its base
// commit's tree (the empty tree when no base was recorded).
func (s *qaStage) treeMatchesBase(dir, base string) (bool, error) {
	t := &fixTrees{workDirHost: s.workDirHost, logsWriter: io.Discard, git: s.fixTreesGit}
	if t.git == "" {
		t.git = "git"
	}
	root, err := os.MkdirTemp(s.fixTreesTmpRoot, "qa-changed-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(root)
	tree, err := t.prepare(dir, root)
	if err != nil {
		return false, err
	}
	baseTree := gitEmptyTree
	if base != "" {
		out, err := t.run(dir, root, nil, "rev-parse", "--verify", "--quiet", base+"^{tree}")
		if err != nil {
			return false, fmt.Errorf("the base commit %s cannot be read: %s", base, err)
		}
		baseTree = strings.TrimSpace(out)
	}
	return tree == baseTree, nil
}

// buildableRepositories keeps the changed repositories the runner can build a
// preview of — deploy_static_site_preview's own decision, made without
// building anything. A repository whose build settings could not be looked up
// is left out and logged; the first such error is returned so a gate that left
// out EVERY repository for that reason says it could not run rather than that
// there was nothing to check.
func (s *stackDeployer) buildableRepositories(changed []string) ([]string, string) {
	check := s.checkPreview
	if check == nil {
		deps := buildStaticSitePreviewDeps(s.ctx, s.parameters, s.workDirHost, s.logsWriter)
		check = func(repository string) agenttools.RunnerBuiltPreviewCheck {
			return agenttools.CheckRunnerBuiltPreview(*deps, repository)
		}
	}
	var buildable []string
	firstLookupErr := ""
	lookupErrs := 0
	for _, dir := range changed {
		result := check(dir)
		switch {
		case result.LookupErr != nil:
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: leaving %s out — %s\n", s.logPrefix("QA stage"), dir, result.LookupErr))
			lookupErrs++
			if firstLookupErr == "" {
				firstLookupErr = result.LookupErr.Error()
			}
		case result.OK:
			buildable = append(buildable, dir)
		default:
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: %s has no static-site preview (%s)\n", s.logPrefix("QA stage"), dir, result.Reason))
		}
	}
	if lookupErrs < len(changed) {
		firstLookupErr = ""
	}
	return buildable, firstLookupErr
}

// backendRepositories keeps the changed repositories that have a backend
// preview — deploy_web_service_preview's own decision without root_directory
// (one managed web service built from a Dockerfile in the runner's region),
// made without deploying anything. A refused plan is logged with its reason.
func (s *stackDeployer) backendRepositories(changed []string) []string {
	check := s.checkBackend
	if check == nil {
		deps := buildWebServicePreviewDeps(s.ctx, s.parameters, s.workDirHost, s.logsWriter, nil)
		check = func(repository string) error {
			return agenttools.CheckWebServicePreview(*deps, repository)
		}
	}
	var backends []string
	for _, dir := range changed {
		if err := check(dir); err != nil {
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: %s has no backend preview (%s)\n", s.logPrefix("QA stage"), dir, err))
			continue
		}
		backends = append(backends, dir)
	}
	return backends
}

// backendsTheAgentboxReads is backends when the agentbox image reads
// QA_BACKENDS; with an image that predates backend QA, every backend is left
// out (logged) and QA proceeds with the static sites alone, as before.
func (s *stackDeployer) backendsTheAgentboxReads(backends []string) []string {
	if len(backends) == 0 {
		return nil
	}
	imageRef, _ := jobs.GetParameterValue[string](s.parameters, parameters_enums.AgentboxImage)
	if !imageVersionAtLeast(imageRef, minBackendQAAgentboxVersion) {
		for _, dir := range backends {
			io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: leaving %s's backend out — the agentbox image predates backend QA (needs %s or later)\n", dir, minBackendQAAgentboxVersion))
		}
		return nil
	}
	return backends
}

// droppedBackend is a backend left out because it uses description (as its
// ecosystem's Describe names it) from dependencyDir, a repository this Task
// changes; why is what QA needs to build it against the change ("" outside
// the stack path).
type droppedBackend struct {
	backendDir, dependencyDir, description, why string
}

// previewError is the dropped backend's QA_PREVIEWS error.
func (d droppedBackend) previewError() string {
	return fmt.Sprintf("left out: it uses %s from %s, which this Task also changes, and QA builds it against this Task's change only when %s", d.description, d.dependencyDir, d.why)
}

// skippedReason is the gate's skipped reason when d is the first backend left
// out and nothing else is left to check.
func (d droppedBackend) skippedReason() string {
	if d.why == "" {
		return fmt.Sprintf(qaBackendUsesChangedRepositoryReason, d.backendDir, d.dependencyDir, d.dependencyDir)
	}
	return fmt.Sprintf("%s depends on %s, which this Task also changes, and QA builds it against this Task's change only when %s, so QA can't check this change yet", d.backendDir, d.dependencyDir, d.why)
}

// dropBackendsUsingChangedRepositories sorts out every backend that uses a
// library of another CHANGED repository of the Task (detectCrossRepo): its
// preview would build against the version its manifest pins. In the stack
// path a backend its ecosystem can link (LinkNeeds is "") is kept and linked
// — its preview builds against this Task's change (prepareCrossRepoBuild) —
// and one that doesn't is left out; outside it every such backend is left
// out. An unchanged repository's released version is what the build uses
// anyway, so depending on one is fine. It returns, in work-dir order, the
// backends kept, those left out and the linked ones among the kept.
func (s *stackDeployer) dropBackendsUsingChangedRepositories(backends, changed []string, stack bool) ([]string, []droppedBackend, []linkedBackend) {
	var kept []string
	var dropped []droppedBackend
	var linked []linkedBackend
	for _, dir := range backends {
		ecosystem, deps := s.detectCrossRepo(dir, changed)
		if len(deps) == 0 {
			kept = append(kept, dir)
			continue
		}
		first := deps[0]
		if !stack {
			io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: leaving %s's backend preview out — it uses %s from %s, which this Task also changes, and a preview builds against the version its manifest pins; QA can check it once that change is released\n", dir, first.description, first.dir))
			dropped = append(dropped, droppedBackend{backendDir: dir, dependencyDir: first.dir, description: first.description})
			continue
		}
		if why := ecosystem.LinkNeeds(filepath.Join(s.workDirHost, dir)); why != "" {
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: leaving %s's backend preview out — it uses %s from %s, which this Task also changes, and QA builds it against this Task's change only when %s\n", s.logPrefix("QA stage"), dir, first.description, first.dir, why))
			dropped = append(dropped, droppedBackend{backendDir: dir, dependencyDir: first.dir, description: first.description, why: why})
			continue
		}
		for _, d := range deps {
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: %s uses %s from %s, which this Task also changes — its preview builds against this Task's change\n", s.logPrefix("QA stage"), dir, d.description, d.dir))
		}
		kept = append(kept, dir)
		linked = append(linked, linkedBackend{backendDir: dir, ecosystem: ecosystem, dependencies: deps})
	}
	return kept, dropped, linked
}

// readQARepositoriesFromJobOutput is every checked-out repository recorded in
// the Job output's base_commits, in work-dir order (Task.Repositories' order),
// with its start commit when one was recorded.
func readQARepositoriesFromJobOutput(parameters map[string]interface{}) []baseCommitOutput {
	existing, err := jobs.GetParameterValue[string](parameters, parameters_enums.JobOutput)
	if err != nil || len(existing) == 0 {
		return nil
	}
	var data jobOutputData
	if err := json.Unmarshal([]byte(existing), &data); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []baseCommitOutput
	for _, bc := range data.BaseCommits {
		if bc.Dir == "" || seen[bc.Dir] || !filepath.IsLocal(bc.Dir) {
			continue
		}
		seen[bc.Dir] = true
		out = append(out, bc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Index < out[j].Index })
	return out
}

func anyBaseCommit(repos []baseCommitOutput) bool {
	for _, r := range repos {
		if r.CommitSHA != "" {
			return true
		}
	}
	return false
}
