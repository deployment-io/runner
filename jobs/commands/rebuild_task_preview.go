package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner-kit/types"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// RebuildTaskPreview is a Rebuild preview Job's only command. With no agent,
// it checks every repository of the Task out at the latest commit of its own
// Task branch (or of its base branch) into a working directory of the Job's
// own, and redeploys the Task's preview stack exactly as a stack-path QA round
// deploys it (stackDeployer.deployPreviewStack): site reservations, backends
// with their seeds and test-user saves, companion backends, then sites. It is
// all-or-nothing: when a backend preview fails, no site is deployed.
//
// It is not a Step: MarkStepDone never runs for it (isNonStepTaskJob), so the
// Task's /tmp/<org>/<task> and the Step's cache volume are left alone, and it
// closes its own progress events. A backend built against this Task's
// libraries builds with a dependency cache of the Job's own (jobModuleCache),
// removed when it ends.
type RebuildTaskPreview struct {
	stopSignal <-chan struct{}
	// Test seams. workDir is the Job's working directory ("": rebuildWorkDir);
	// configure adjusts the stack deployer before it classifies anything.
	workDir   string
	configure func(d *stackDeployer)
}

func (rb *RebuildTaskPreview) SetStopSignal(stop <-chan struct{}) { rb.stopSignal = stop }

// rebuildLabel starts every log line of the rebuild.
const rebuildLabel = "Rebuild preview"

// rebuildInputs are the Job's parameters.
type rebuildInputs struct {
	orgID, taskID, jobID string
	entries              []tasks.RepositoryEntry
	// branches are each repository's Task branch by its index in entries; a
	// repository with none isn't in it.
	branches map[int]string
}

func (rb *RebuildTaskPreview) Run(parameters map[string]interface{}, logsWriter io.Writer) (map[string]interface{}, error) {
	in, err := readRebuildInputs(parameters)
	if err != nil {
		return parameters, err
	}
	// The Job's previews' events are sent before its result.
	defer commandUtils.CloseTaskEvents(in.jobID, taskEventsCloseTimeout)
	workDir := rb.workDir
	if workDir == "" {
		workDir = rebuildWorkDir(in)
	}
	_ = os.RemoveAll(workDir)
	defer os.RemoveAll(workDir)
	checkout := &rebuildCheckout{orgID: in.orgID, workDir: workDir, tokenCache: map[string]string{}, logsWriter: logsWriter, stopSignal: rb.stopSignal}
	changed, err := checkout.checkoutAll(in)
	if err != nil {
		return parameters, err
	}
	d := &stackDeployer{
		ctx:                 commandUtils.TaskJobContext{OrganizationID: in.orgID, TaskID: in.taskID, Entries: in.entries},
		parameters:          parameters,
		workDirHost:         workDir,
		logsWriter:          logsWriter,
		stopSignal:          rb.stopSignal,
		logName:             rebuildLabel,
		webDistributions:    agenttools.NewWebPreviewDistributions(),
		staticDistributions: agenttools.NewWebPreviewDistributions(),
		testUsers:           agenttools.NewPreviewTestUsers(),
		jobCache: &jobModuleCache{
			volume:     rebuildCacheVolume(in.jobID),
			mirrorsDir: filepath.Join(workDir, rebuildMirrorsDir),
			entries:    in.entries,
			logsWriter: logsWriter,
			withToken:  checkout.withToken,
			scrub:      checkout.scrub,
		},
	}
	defer d.jobCache.remove()
	if rb.configure != nil {
		rb.configure(d)
	}
	return parameters, rebuildStack(d, changed)
}

// rebuildWorkDir is the Job's working directory: beside the Task's
// /tmp/<org>/<task>, never inside it, named after the Job (so the startup
// sweep reclaims one a killed runner left).
func rebuildWorkDir(in rebuildInputs) string {
	return commandUtils.GetTaskRepositoriesBaseDir(in.orgID, in.taskID) + "-rebuild-preview-" + in.jobID
}

// readRebuildInputs reads the Job's parameters.
func readRebuildInputs(parameters map[string]interface{}) (rebuildInputs, error) {
	var in rebuildInputs
	var err error
	if in.orgID, err = jobs.GetParameterValue[string](parameters, parameters_enums.OrganizationIDNamespace); err != nil {
		return in, fmt.Errorf("%s: organization id missing: %s", rebuildLabel, err)
	}
	if in.taskID, err = jobs.GetParameterValue[string](parameters, parameters_enums.TaskID); err != nil {
		return in, fmt.Errorf("%s: task id missing: %s", rebuildLabel, err)
	}
	if in.jobID, err = jobs.GetParameterValue[string](parameters, parameters_enums.JobID); err != nil {
		return in, fmt.Errorf("%s: job id missing: %s", rebuildLabel, err)
	}
	repositoriesJSON, _ := jobs.GetParameterValue[string](parameters, parameters_enums.Repositories)
	if err := json.Unmarshal([]byte(repositoriesJSON), &in.entries); err != nil || len(in.entries) == 0 {
		return in, fmt.Errorf("%s: couldn't read the Job's repositories", rebuildLabel)
	}
	branchesJSON, _ := jobs.GetParameterValue[string](parameters, parameters_enums.RebuildTaskPreviewBranches)
	var branches []tasks.RebuildTaskPreviewBranchV1
	if err := json.Unmarshal([]byte(branchesJSON), &branches); err != nil {
		return in, fmt.Errorf("%s: couldn't read the Job's branch list", rebuildLabel)
	}
	in.branches = map[int]string{}
	for _, b := range branches {
		if _, seen := in.branches[b.Index]; !seen && b.BranchName != "" {
			in.branches[b.Index] = b.BranchName
		}
	}
	return in, nil
}

// rebuildStack classifies the checked-out repositories as a stack-path QA gate
// does — every one a candidate, changed the ones checked out at their Task
// branch — and deploys them all-or-nothing, with companions, from the
// checked-out commits (no merge result). It returns the Job's error.
func rebuildStack(d *stackDeployer, changed []string) error {
	defer d.removeCompanionSources()
	candidates := make([]string, 0, len(d.ctx.Entries))
	for i, e := range d.ctx.Entries {
		candidates = append(candidates, rebuildRepositoryDir(i, e))
	}
	c := d.classify(candidates, changed, true)
	if len(c.sites) == 0 && len(c.backends) == 0 {
		return fmt.Errorf("%s: no repository of this Task has a site or backend preview", rebuildLabel)
	}
	d.repositories, d.backends, d.droppedBackends, d.linkedBackends = c.sites, c.backends, c.dropped, c.linked
	previewDeps := buildStaticSitePreviewDeps(d.ctx, d.parameters, d.workDirHost, d.logsWriter)
	previewDeps.Distributions = d.staticDistributions
	r, err := d.deployPreviewStack(stackDeployOptions{label: rebuildLabel, companions: true, allOrNothing: true}, previewDeps)
	var backendFailed stackBackendFailedError
	switch {
	case errors.Is(err, types.ErrJobStoppedByUser):
		return err
	case errors.As(err, &backendFailed):
		return fmt.Errorf("%s: %s", rebuildLabel, backendFailed)
	case err != nil:
		return fmt.Errorf("%s: %s", rebuildLabel, err)
	}
	for _, site := range r.sites {
		if site.err != "" {
			return fmt.Errorf("%s: the preview of %s failed to deploy: %s", rebuildLabel, d.entryName(site.repository), site.err)
		}
	}
	return nil
}

// rebuildRepositoryDir is the work-dir name of the i-th repository entry e, as
// a Task's checkout names it.
func rebuildRepositoryDir(i int, e tasks.RepositoryEntry) string {
	return fmt.Sprintf("%d-%s", i, e.Name)
}

// rebuildCheckout checks the Task's repositories out for a rebuild, with one
// git token per installation for the Job (tokenCache). tokens are every token
// it was given, scrubbed from its errors.
type rebuildCheckout struct {
	orgID      string
	workDir    string
	tokenCache map[string]string
	tokens     []string
	logsWriter io.Writer
	stopSignal <-chan struct{}
}

// checkoutAll checks out every repository of in at the commit it is built
// from, and returns the work-dir names of those checked out at their own Task
// branch: the rebuild's changed repositories.
func (c *rebuildCheckout) checkoutAll(in rebuildInputs) ([]string, error) {
	var changed []string
	for i, entry := range in.entries {
		select {
		case <-c.stopSignal:
			return nil, types.ErrJobStoppedByUser
		default:
		}
		dir := rebuildRepositoryDir(i, entry)
		onBranch, err := c.checkoutOne(dir, entry, in.branches[i])
		if err != nil {
			return nil, fmt.Errorf("%s: couldn't check out %s: %s", rebuildLabel, entry.Name, c.scrub(err.Error()))
		}
		if onBranch {
			changed = append(changed, dir)
		}
	}
	return changed, nil
}

// checkoutOne clones entry into dir under the work dir and checks out the
// latest commit of branch when it is on the remote, else of its base branch;
// it logs which, and reports whether it is branch's.
func (c *rebuildCheckout) checkoutOne(dir string, entry tasks.RepositoryEntry, branch string) (bool, error) {
	token, err := c.token(entry.InstallationID)
	if err != nil {
		return false, fmt.Errorf("error getting installation token: %s", err)
	}
	repository, token, err := c.cloneWithRetry(filepath.Join(c.workDir, dir), entry, token)
	if err != nil {
		return false, err
	}
	if err := c.fetchWithRetry(repository, entry, token); err != nil {
		return false, err
	}
	commit, onBranch, err := rebuildCommit(repository, entry, branch)
	if err != nil {
		return false, err
	}
	worktree, err := repository.Worktree()
	if err != nil {
		return false, fmt.Errorf("error getting worktree: %s", err)
	}
	if err := worktree.Checkout(&git.CheckoutOptions{Hash: commit, Force: true}); err != nil {
		return false, fmt.Errorf("error checking out %s: %s", commit, err)
	}
	if err := commandUtils.ScrubRemoteToken(repository, entry.CloneURL); err != nil {
		return false, err
	}
	switch {
	case onBranch:
		io.WriteString(c.logsWriter, fmt.Sprintf("%s: %s from branch %s at %s\n", rebuildLabel, entry.Name, branch, commit))
	case branch == "":
		io.WriteString(c.logsWriter, fmt.Sprintf("%s: %s has no Task branch; building from base branch %s at %s\n", rebuildLabel, entry.Name, entry.BaseBranch, commit))
	default:
		io.WriteString(c.logsWriter, fmt.Sprintf("%s: %s: branch %s isn't on the remote; building from base branch %s at %s\n", rebuildLabel, entry.Name, branch, entry.BaseBranch, commit))
	}
	return onBranch, nil
}

// rebuildCommit is the fetched commit a repository is built from: branch's
// on the remote when it is there, else its base branch's; true when it is
// branch's. Only the remote is asked, never the working tree.
func rebuildCommit(repository *git.Repository, entry tasks.RepositoryEntry, branch string) (plumbing.Hash, bool, error) {
	if branch != "" {
		ref, err := repository.Reference(plumbing.NewRemoteReferenceName("origin", branch), true)
		if err == nil {
			return ref.Hash(), true, nil
		}
		if !errors.Is(err, plumbing.ErrReferenceNotFound) {
			return plumbing.ZeroHash, false, fmt.Errorf("error resolving branch %s: %s", branch, err)
		}
	}
	ref, err := repository.Reference(plumbing.NewRemoteReferenceName("origin", entry.BaseBranch), true)
	if err != nil {
		return plumbing.ZeroHash, false, fmt.Errorf("the base branch %s isn't on the remote", entry.BaseBranch)
	}
	return ref.Hash(), false, nil
}

// token is the installation's token for the Job, asked for once.
func (c *rebuildCheckout) token(installationID string) (string, error) {
	if token, ok := c.tokenCache[installationID]; ok {
		return token, nil
	}
	return c.refreshToken(installationID, "")
}

// refreshToken asks for a new token in place of rejectedToken ("" for a first
// one) and keeps it for the repositories after.
func (c *rebuildCheckout) refreshToken(installationID, rejectedToken string) (string, error) {
	token, err := commandUtils.RefreshGitTokenForInstallation(installationID, c.orgID, rejectedToken)
	if err != nil {
		return "", err
	}
	c.tokenCache[installationID] = token
	c.tokens = append(c.tokens, token)
	return token, nil
}

// cloneWithRetry clones, refreshing the token and retrying once when the
// provider rejects it; it returns the token that worked.
func (c *rebuildCheckout) cloneWithRetry(repoDir string, entry tasks.RepositoryEntry, token string) (*git.Repository, string, error) {
	repository, err := commandUtils.CloneRepository(repoDir, entry.CloneURL, token, entry.Provider, c.logsWriter)
	if err == nil || !commandUtils.IsErrorAuthenticationRequired(err) {
		return repository, token, err
	}
	if token, err = c.refreshToken(entry.InstallationID, token); err != nil {
		return nil, token, err
	}
	repository, err = commandUtils.CloneRepository(repoDir, entry.CloneURL, token, entry.Provider, c.logsWriter)
	return repository, token, err
}

// fetchWithRetry fetches every branch (+refs/heads/*), refreshing the token
// and retrying once when the provider rejects it.
func (c *rebuildCheckout) fetchWithRetry(repository *git.Repository, entry tasks.RepositoryEntry, token string) error {
	err := commandUtils.FetchRepository(repository, entry.CloneURL, token, entry.Provider, c.logsWriter)
	if err == nil || !commandUtils.IsErrorAuthenticationRequired(err) {
		return err
	}
	if token, err = c.refreshToken(entry.InstallationID, token); err != nil {
		return err
	}
	return commandUtils.FetchRepository(repository, entry.CloneURL, token, entry.Provider, c.logsWriter)
}

// urlCredentials are the credentials of a URL in an error's text.
var urlCredentials = regexp.MustCompile(`://[^/@\s]+@`)

// scrub is text without any of the Job's tokens or a URL's credentials.
func (c *rebuildCheckout) scrub(text string) string {
	for _, token := range c.tokens {
		if token != "" {
			text = strings.ReplaceAll(text, token, "***")
		}
	}
	return urlCredentials.ReplaceAllString(text, "://")
}
