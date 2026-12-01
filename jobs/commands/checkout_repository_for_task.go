package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/client"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// runForTask is the Tasks-mode entrypoint for CheckoutRepository. It iterates
// the Job's Repositories list and clones each into <baseDir>/<idx>-<name>.
// First Step (StepIndex == 0): checkout each repo's BaseBranch and create the
// shared Task branch locally so subsequent commits land on it.
// Subsequent Steps: fetch + checkout the shared Task branch from origin
// (where the prior Step pushed). Tokens are minted on demand and cached
// per-installation across the loop, so multi-repo Tasks sharing one GitHub
// App installation don't trigger redundant refresh RPCs. When upstream Tasks
// merged libraries the Task's repositories require (StartUpBumpSources), each
// repository is bumped to them right after its checkout, before its base
// commit is recorded (checkout_start_up_bump.go). A repository that continued
// the existing Task branch also records its review base there: where the
// branch left its base branch (recordReviewBase).
func (cr *CheckoutRepository) runForTask(parameters map[string]interface{}, logsWriter io.Writer) (map[string]interface{}, error) {
	ctx, err := commandUtils.ParseTaskJobContext(parameters)
	if err != nil {
		return parameters, err
	}
	// Report the Step as started — the runner has begun this Step, so flip the
	// Task -> Running and Step -> StepRunning now (mirrors how builds report
	// build_enums.Running at checkout), replacing the premature "Running at job
	// creation". Best-effort + batched; the control-plane update is gated, so a
	// no-op (already advanced / cancelled) is harmless.
	jobID, _ := jobs.GetParameterValue[string](parameters, parameters_enums.JobID)
	commandUtils.UpdateTasksPipeline.Add(ctx.OrganizationID, tasks.UpdateTaskStepRunningDtoV1{
		TaskID:    ctx.TaskID,
		StepIndex: int(ctx.StepIndex),
		JobID:     jobID,
	})
	tc := &taskCheckout{
		ctx:        ctx,
		tokenCache: make(map[string]string),
		logsWriter: logsWriter,
	}
	baseDir := commandUtils.GetTaskRepositoriesBaseDir(ctx.OrganizationID, ctx.TaskID)
	baseCommits := make([]baseCommitOutput, 0, len(ctx.Entries))
	startUp := cr.newStartUpBumps(parameters, ctx, jobID, logsWriter)
	var vendorLines []string
	for idx, entry := range ctx.Entries {
		repoDir := commandUtils.GetTaskRepositoryDir(ctx.OrganizationID, ctx.TaskID, idx, entry.Name)
		io.WriteString(logsWriter, fmt.Sprintf("Checking out repo %s into %s\n", entry.Name, repoDir))
		continued, err := tc.checkoutOne(repoDir, entry)
		if err != nil {
			return parameters, fmt.Errorf("error checking out repo %s: %s", entry.Name, err)
		}
		// The start-up bump goes before the base commit, so on a run that
		// starts from the base branch the Review stage's diff and QA see
		// only the agent's change. On a continued branch the review base
		// is older than the bump, and the bump is reviewed with the rest
		// of the pull request.
		if err := startUp.bump(idx, repoDir); err != nil {
			return parameters, fmt.Errorf("error checking out repo %s: %s", entry.Name, err)
		}
		// Read after the bump, so the lines match the checkout the agent gets.
		vendorLines = append(vendorLines, vendorHintLines(repoDirRelativeToWorkDir(repoDir, baseDir), repoDir)...)
		baseCommit := recordBaseCommit(idx, entry.Name, repoDir, baseDir, logsWriter)
		if continued {
			recordReviewBase(&baseCommit, entry.BaseBranch, repoDir, logsWriter)
		}
		baseCommits = append(baseCommits, baseCommit)
	}
	emitTaskEventForJob(ctx, jobID, logsWriter, checkoutDoneEvent(ctx.Entries))
	if err := mergeBaseCommitsIntoJobOutput(parameters, baseCommits); err != nil {
		// Not fatal: the Step's real work is the checkout, which succeeded.
		// A missing baseline costs the Review stage its diff — it records
		// that and proceeds — and costs nothing else.
		io.WriteString(logsWriter, fmt.Sprintf("warning: could not record base commits: %s\n", err))
	}
	startUp.finish(parameters)
	appendVendoredCopiesPrompt(parameters, vendorLines)
	return parameters, nil
}

// recordBaseCommit captures the commit this repository is at RIGHT NOW, the
// moment after checkout and before any agent can move it: the commit the run
// started from.
//
// The timing is the whole point. The Review stage diffs each repository
// against this commit — or, for a repository that continued an open pull
// request, against its review base (recordReviewBase) — and tells the
// reviewer where this run started from it. HEAD at review time is NOT a
// substitute for either: an implementer committing its own work is
// explicitly supported, and on that path HEAD already contains the change,
// so a diff against it would be empty and the review would pass work it
// never saw.
//
// Keyed by BOTH index and directory path: the index is the stable identifier
// the rest of the JobOutput envelope uses (repo names collide across orgs),
// and the path relative to /work is what agentbox needs, because that is how
// the container sees the repository.
func recordBaseCommit(idx int, name, repoDir, baseDir string, logsWriter io.Writer) baseCommitOutput {
	out := baseCommitOutput{Index: idx, Name: name, Dir: repoDirRelativeToWorkDir(repoDir, baseDir)}
	repository, err := git.PlainOpen(repoDir)
	if err == nil {
		var head *plumbing.Reference
		if head, err = repository.Head(); err == nil {
			out.CommitSHA = head.Hash().String()
			return out
		}
	}
	// Best-effort by construction, exactly like agentbox's own start-commit
	// snapshot: a repository with no resolvable HEAD contributes no baseline,
	// the review reports that it could not diff it, and nothing fails.
	io.WriteString(logsWriter, fmt.Sprintf("warning: could not record the base commit for repo %s: %s\n", name, err))
	return out
}

// recordReviewBase records, on a repository that continued the existing Task
// branch, where that branch left its base branch: the merge base of the
// run's start commit and origin's base branch, as the pull request's page
// compares. Reviewing against it covers everything the pull request changes,
// not only what this run changed.
//
// Not the first run's start commit: after "Update branch" merges the base
// branch in, a diff against that would also show the base branch's own
// changes. The merge base moves with the merge (or a rebase), and leaves
// them out.
//
// Recorded here, beside commit_sha, and never worked out again later: the
// agent can change the repository's refs and git config. When it cannot be
// found, review_base_error says so instead — the review then does not run,
// rather than look like a full review of part of the change. Never fails the
// Step.
func recordReviewBase(out *baseCommitOutput, baseBranch, repoDir string, logsWriter io.Writer) {
	sha, err := findReviewBase(out.CommitSHA, baseBranch, repoDir)
	if err == nil {
		out.ReviewBaseSHA = sha
		return
	}
	out.ReviewBaseError = fmt.Sprintf("couldn't find where %s's Task branch left %s, so the whole change can't be reviewed", out.Name, baseBranch)
	io.WriteString(logsWriter, fmt.Sprintf("warning: %s: %s\n", out.ReviewBaseError, err))
}

// findReviewBase is the merge base of commitSHA and refs/remotes/origin/<baseBranch>,
// through go-git rather than the git command, as the rest of the checkout. Of
// several merge bases, the first is taken.
func findReviewBase(commitSHA, baseBranch, repoDir string) (string, error) {
	if commitSHA == "" {
		return "", fmt.Errorf("no start commit was recorded")
	}
	repository, err := git.PlainOpen(repoDir)
	if err != nil {
		return "", err
	}
	baseRef, err := repository.Reference(plumbing.NewRemoteReferenceName("origin", baseBranch), true)
	if err != nil {
		return "", fmt.Errorf("resolving origin/%s: %s", baseBranch, err)
	}
	head, err := repository.CommitObject(plumbing.NewHash(commitSHA))
	if err != nil {
		return "", fmt.Errorf("reading commit %s: %s", commitSHA, err)
	}
	base, err := repository.CommitObject(baseRef.Hash())
	if err != nil {
		return "", fmt.Errorf("reading origin/%s at %s: %s", baseBranch, baseRef.Hash(), err)
	}
	bases, err := head.MergeBase(base)
	if err != nil {
		return "", err
	}
	if len(bases) == 0 {
		return "", fmt.Errorf("%s and origin/%s share no commit", commitSHA, baseBranch)
	}
	return bases[0].Hash.String(), nil
}

// repoDirRelativeToWorkDir is the repository's path AS THE CONTAINER SEES IT:
// relative to the work dir, which is bind-mounted at /work.
//
// It is not the directory's base name. A repository is checked out into
// "<idx>-<owner>/<repo>", so the path is TWO segments — "0-deployment-io/kit",
// not "kit" — and a key of "kit" would name a directory that does not exist
// inside the container, leaving the review with no diff for that repository
// and no idea why.
func repoDirRelativeToWorkDir(repoDir, baseDir string) string {
	rel, err := filepath.Rel(baseDir, repoDir)
	if err != nil {
		return filepath.Base(repoDir)
	}
	return rel
}

// mergeBaseCommitsIntoJobOutput writes the base_commits block onto the
// accumulated envelope, beside the agent and repositories blocks.
func mergeBaseCommitsIntoJobOutput(parameters map[string]interface{}, baseCommits []baseCommitOutput) error {
	data := jobOutputData{}
	if existing, err := jobs.GetParameterValue[string](parameters, parameters_enums.JobOutput); err == nil && len(existing) > 0 {
		_ = json.Unmarshal([]byte(existing), &data)
	}
	data.SchemaVersion = jobOutputSchemaVersion
	data.BaseCommits = baseCommits
	merged, err := json.Marshal(data)
	if err != nil {
		return err
	}
	jobs.SetParameterValue[string](parameters, parameters_enums.JobOutput, string(merged))
	return nil
}

// taskCheckout bundles the per-Step-Job state shared across the per-repo
// methods. The tokenCache eliminates redundant RefreshGitTokenForInstallation
// RPCs when multiple repos in this Task share one installation.
type taskCheckout struct {
	ctx        commandUtils.TaskJobContext
	tokenCache map[string]string
	logsWriter io.Writer
}

// getToken returns a fresh token for the installation, minting via the
// server's RefreshGitToken RPC on cache miss. Cache hits skip the RPC,
// which is the whole point of this struct.
func (tc *taskCheckout) getToken(installationID string) (string, error) {
	if token, ok := tc.tokenCache[installationID]; ok {
		return token, nil
	}
	token, err := commandUtils.RefreshGitTokenForInstallation(installationID, tc.ctx.OrganizationID, "")
	if err != nil {
		return "", err
	}
	tc.tokenCache[installationID] = token
	return token, nil
}

// refreshToken forces a refresh and overwrites the cache. Called from the
// retry-on-401 paths so a fresh token reaches subsequent repos in the loop
// that share this installation. rejectedToken is the token the provider just
// rejected; the server mints a new one if it still holds it.
func (tc *taskCheckout) refreshToken(installationID, rejectedToken string) (string, error) {
	token, err := commandUtils.RefreshGitTokenForInstallation(installationID, tc.ctx.OrganizationID, rejectedToken)
	if err != nil {
		return "", err
	}
	tc.tokenCache[installationID] = token
	return token, nil
}

// shouldUseExistingTaskBranch decides whether the first Step of a Task
// should iterate on an existing PR (Q15) or branch off base from scratch.
// Asks deployment-server for the most recent PR matching this repo's
// task branch:
//   - Open PR exists → true (caller should fetchAndCheckoutTaskBranch,
//     so the agent's commits stack on the PR's existing tip and the
//     push fast-forwards).
//   - Merged PR     → returns an error (re-running a merged Task is
//     semantically nonsense; the work is already in base).
//   - Closed-unmerged or never-existed PR → false (caller should
//     branch off base — true first-run path).
//
// Any RPC failure (deployment-server older than this PR's deploy,
// provider not supporting the optional interface, transient network)
// degrades gracefully to false. Same effective behavior as before Q15,
// just less informative. Logged so the runner-side ops can see when
// the new path falls back.
func (tc *taskCheckout) shouldUseExistingTaskBranch(entry tasks.RepositoryEntry) (bool, error) {
	result, err := client.Get().GetOpenPullRequestForBranch(tc.ctx.OrganizationID, entry.InstallationID, entry.Name, tc.ctx.BranchName)
	if err != nil {
		io.WriteString(tc.logsWriter, fmt.Sprintf("Could not check existing PR for %s (falling back to base): %s\n", entry.Name, err))
		return false, nil
	}
	if result.Found && result.State == "closed" && result.Merged {
		return false, fmt.Errorf("cannot re-run task: PR #%d for %s is merged (%s); create a new task to extend it further",
			result.PRNumber, entry.Name, result.URL)
	}
	return result.Found && result.State == "open", nil
}

// checkoutOne clones one repo and positions it on the right branch for the
// current Step. continued reports that it checked out the existing Task
// branch (fetchAndCheckoutTaskBranch), whatever the Step index, rather than
// starting from the base branch.
func (tc *taskCheckout) checkoutOne(repoDir string, entry tasks.RepositoryEntry) (continued bool, err error) {
	token, err := tc.getToken(entry.InstallationID)
	if err != nil {
		return false, fmt.Errorf("error getting installation token: %s", err)
	}
	repository, token, err := tc.cloneWithRetry(repoDir, entry, token)
	if err != nil {
		return false, err
	}
	worktree, err := repository.Worktree()
	if err != nil {
		return false, fmt.Errorf("error getting worktree: %s", err)
	}
	continued, err = tc.positionOnBranch(repository, worktree, entry, token)
	if err != nil {
		return false, err
	}
	return continued, finishCheckout(repository, repoDir, entry)
}

// positionOnBranch checks out the branch the current Step works on, and
// reports whether that was the existing Task branch (true) or a new one off
// the base branch (false).
func (tc *taskCheckout) positionOnBranch(repository *git.Repository, worktree *git.Worktree, entry tasks.RepositoryEntry, token string) (bool, error) {
	if tc.ctx.StepIndex == 0 {
		// First-Step path. For a fresh first run, branch off base and
		// create the task branch locally. For a re-run, the dashboard
		// has already pushed a PR for the task branch — the agent
		// should iterate on it, not start over from base (Q15 in
		// PLAN_tasks_verification.md). Branching from base when an
		// open PR exists leads to sibling commits and a
		// non-fast-forward push that silently drops the agent's
		// verified work.
		useExisting, err := tc.shouldUseExistingTaskBranch(entry)
		if err != nil {
			return false, err
		}
		if !useExisting {
			return false, checkoutBaseBranchAndCreateTaskBranch(worktree, entry.BaseBranch, tc.ctx.BranchName)
		}
	}
	return true, tc.fetchAndCheckoutTaskBranch(repository, worktree, entry, token)
}

// finishCheckout scrubs and chowns a positioned checkout.
func finishCheckout(repository *git.Repository, repoDir string, entry tasks.RepositoryEntry) error {
	// Make sure .git/config holds no installation token before the agent
	// runs: clones no longer embed it, but a reused repository directory may
	// still carry one. commit_and_push authenticates with its own token via
	// PushOptions.Auth and names its URL, so origin's URL isn't relied on.
	if err := commandUtils.ScrubRemoteToken(repository, entry.CloneURL); err != nil {
		return err
	}
	// go-git's PlainClone + Checkout ran as the runner process (root inside
	// its container). Chown the entire repo tree to the agentbox `agent`
	// user so the spawned RunAgentStep container can modify these files
	// through the bind mount.
	return chownTaskCheckout(repoDir)
}

// chownTaskCheckout hands a Task repository's checkout to the agentbox user:
// after checkoutOne and after a start-up bump. A seam so tests run as a user
// that may not chown to the agentbox user.
var chownTaskCheckout = chownTreeToAgentbox

// chownTreeToAgentbox lchowns every entry under root (including root itself)
// to the agentbox `agent` user. lchown so symlinks themselves are retargeted
// rather than whatever they point to (symlinks created by git can point
// outside the work tree).
func chownTreeToAgentbox(root string) error {
	return filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, commandUtils.AgentboxUID, commandUtils.AgentboxGID)
	})
}

// cloneWithRetry runs the clone, refreshes the token + retries once on
// go-git's "authentication required" error. Returns the (possibly-refreshed)
// token used for the successful clone so the caller can pass it to the
// subsequent fetch.
func (tc *taskCheckout) cloneWithRetry(repoDir string, entry tasks.RepositoryEntry, token string) (*git.Repository, string, error) {
	repository, err := commandUtils.CloneRepository(repoDir, entry.CloneURL, token, entry.Provider, tc.logsWriter)
	if err == nil {
		return repository, token, nil
	}
	if !commandUtils.IsErrorAuthenticationRequired(err) {
		return nil, token, err
	}
	token, err = tc.refreshToken(entry.InstallationID, token)
	if err != nil {
		return nil, token, err
	}
	repository, err = commandUtils.CloneRepository(repoDir, entry.CloneURL, token, entry.Provider, tc.logsWriter)
	return repository, token, err
}

// fetchAndCheckoutTaskBranch is the StepIndex>0 / Q15-re-run path: pull the
// shared Task branch (where prior Steps or the dashboard's first PR push
// landed) and check it out so this Step's commits stack on top.
//
// Materializes the fetched remote ref as a local branch ref before
// checking out. Without this step we'd be checking out refs/remotes/origin/<branch>
// directly, which puts HEAD in detached state. The agent's commits
// would advance detached HEAD but not refs/heads/<branch>, and
// commit_and_push.go's push refspec ("refs/heads/<branch>:refs/heads/<branch>")
// would find no new local commits to send — go-git reports "already
// up-to-date" and the verified work is silently dropped on the floor.
func (tc *taskCheckout) fetchAndCheckoutTaskBranch(repository *git.Repository, worktree *git.Worktree, entry tasks.RepositoryEntry, token string) error {
	if err := tc.fetchWithRetry(repository, entry, token); err != nil {
		return err
	}
	remoteRefName := plumbing.NewRemoteReferenceName("origin", tc.ctx.BranchName)
	remoteRef, err := repository.Reference(remoteRefName, true)
	if err != nil {
		return fmt.Errorf("error resolving fetched ref for task branch %s: %s", tc.ctx.BranchName, err)
	}
	localRefName := plumbing.NewBranchReferenceName(tc.ctx.BranchName)
	if err := repository.Storer.SetReference(plumbing.NewHashReference(localRefName, remoteRef.Hash())); err != nil {
		return fmt.Errorf("error creating local task branch %s: %s", tc.ctx.BranchName, err)
	}
	if err := worktree.Checkout(&git.CheckoutOptions{Branch: localRefName}); err != nil {
		return fmt.Errorf("error checking out task branch %s: %s", tc.ctx.BranchName, err)
	}
	return nil
}

// fetchWithRetry runs FetchRepository, refreshes the token + retries once on
// "authentication required". Mirrors the clone retry shape.
func (tc *taskCheckout) fetchWithRetry(repository *git.Repository, entry tasks.RepositoryEntry, token string) error {
	if err := commandUtils.FetchRepository(repository, entry.CloneURL, token, entry.Provider, tc.logsWriter); err == nil {
		return nil
	} else if !commandUtils.IsErrorAuthenticationRequired(err) {
		return err
	}
	token, err := tc.refreshToken(entry.InstallationID, token)
	if err != nil {
		return err
	}
	return commandUtils.FetchRepository(repository, entry.CloneURL, token, entry.Provider, tc.logsWriter)
}

// checkoutBaseBranchAndCreateTaskBranch is the StepIndex==0 path: position
// the worktree on the repo's base branch, then create the shared Task branch
// locally so subsequent commits land on it. Stateless — kept as a free
// function since it doesn't need any taskCheckout state.
func checkoutBaseBranchAndCreateTaskBranch(worktree *git.Worktree, baseBranch, taskBranchName string) error {
	baseRef := plumbing.NewRemoteReferenceName("origin", baseBranch)
	if err := worktree.Checkout(&git.CheckoutOptions{Branch: baseRef}); err != nil {
		return fmt.Errorf("error checking out base branch %s: %s", baseBranch, err)
	}
	taskBranchRef := plumbing.NewBranchReferenceName(taskBranchName)
	if err := worktree.Checkout(&git.CheckoutOptions{Create: true, Branch: taskBranchRef}); err != nil {
		return fmt.Errorf("error creating task branch %s: %s", taskBranchName, err)
	}
	return nil
}
