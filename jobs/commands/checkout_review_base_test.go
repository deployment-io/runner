package commands

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/deployment-io/deployment-runner-kit/tasks"
)

// The review base is recorded by the checkout itself (runForTask), against
// real repositories on a local git host.

// hostClone is a fresh clone of the host's repository repo, so a test
// can merge, rebase or replace history there and push it back.
func hostClone(t *testing.T, h *startUpHarness, repo string) string {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	gitOutput(t, filepath.Dir(work), "clone", "-q", h.host.RepoDir(repo), work)
	return work
}

func hostGitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitOutput(t, dir, append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
}

func (h *startUpHarness) baseCommit(idx int) baseCommitOutput {
	h.t.Helper()
	out := h.jobOutput()
	if len(out.BaseCommits) <= idx {
		h.t.Fatalf("base commits %+v", out.BaseCommits)
	}
	return out.BaseCommits[idx]
}

func TestReviewBaseOfAContinuedBranchIsItsMergeBase(t *testing.T) {
	h := newStartUpHarness(t)
	mainTip := h.host.Git("acme/app", "rev-parse", "main")
	h.host.Commit("acme/app", bumpBranch, map[string]string{"earlier.txt": "an earlier run\n"})
	// The base branch moves on after the Task branch left it: the merge base
	// is still where the branch left it.
	h.host.Commit("acme/app", "main", map[string]string{"later.txt": "later\n"})
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v\nlog:\n%s", err, h.log.String())
	}
	got := h.baseCommit(0)
	if got.CommitSHA != h.stepTips[0] || got.CommitSHA != h.head(0) {
		t.Errorf("commit_sha = %s, want the branch's latest commit %s", got.CommitSHA, h.stepTips[0])
	}
	if got.ReviewBaseSHA != mainTip || got.ReviewBaseError != "" {
		t.Errorf("review base = %+v, want %s", got, mainTip)
	}
}

func TestReviewBaseAfterUpdateBranchIsTheMergedBaseCommit(t *testing.T) {
	h := newStartUpHarness(t)
	h.host.Commit("acme/app", bumpBranch, map[string]string{"earlier.txt": "an earlier run\n"})
	merged := h.host.Commit("acme/app", "main", map[string]string{"main.txt": "on main\n"})
	// "Update branch": the base branch merged into the Task branch.
	work := hostClone(t, h, "acme/app")
	hostGitIn(t, work, "checkout", "-q", bumpBranch)
	hostGitIn(t, work, "merge", "-q", "--no-edit", "origin/main")
	hostGitIn(t, work, "push", "-q", "origin", bumpBranch)
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v\nlog:\n%s", err, h.log.String())
	}
	if got := h.baseCommit(0); got.ReviewBaseSHA != merged || got.CommitSHA != h.stepTips[0] {
		t.Errorf("base commit = %+v, want review base %s", got, merged)
	}
}

func TestReviewBaseAfterARebaseIsTheNewBaseCommit(t *testing.T) {
	h := newStartUpHarness(t)
	h.host.Commit("acme/app", bumpBranch, map[string]string{"earlier.txt": "an earlier run\n"})
	newer := h.host.Commit("acme/app", "main", map[string]string{"main.txt": "on main\n"})
	work := hostClone(t, h, "acme/app")
	hostGitIn(t, work, "checkout", "-q", bumpBranch)
	hostGitIn(t, work, "rebase", "-q", "origin/main")
	hostGitIn(t, work, "push", "-q", "-f", "origin", bumpBranch)
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v\nlog:\n%s", err, h.log.String())
	}
	if got := h.baseCommit(0); got.ReviewBaseSHA != newer {
		t.Errorf("review base = %s, want the rebased-onto commit %s", got.ReviewBaseSHA, newer)
	}
}

// The start-up bump moves the run's start, not where the branch left main: on
// a continued branch it is reviewed with the rest of the pull request.
func TestStartUpBumpOnAContinuedBranchKeepsTheReviewBase(t *testing.T) {
	h := newStartUpHarness(t)
	mainTip := h.host.Git("acme/app", "rev-parse", "main")
	if err := h.run([]tasks.StartUpBumpSourceV1{h.kitSource()}); err != nil {
		t.Fatalf("err = %v\nlog:\n%s", err, h.log.String())
	}
	got := h.baseCommit(0)
	if head := h.head(0); head == h.stepTips[0] || got.CommitSHA != head {
		t.Errorf("commit_sha = %s, want the bumped HEAD %s (step tip %s)", got.CommitSHA, head, h.stepTips[0])
	}
	if got.ReviewBaseSHA != mainTip {
		t.Errorf("review base = %s, want %s", got.ReviewBaseSHA, mainTip)
	}
}

// A repository started from the base branch records exactly what it did
// before: its start commit, after the start-up bump, and no review base.
func TestARepositoryStartedFromTheBaseBranchGetsNoReviewBase(t *testing.T) {
	h := newStartUpHarness(t)
	h.fromBase = true
	mainTip := h.host.Git("acme/app", "rev-parse", "main")
	if err := h.run([]tasks.StartUpBumpSourceV1{h.kitSource()}); err != nil {
		t.Fatalf("err = %v\nlog:\n%s", err, h.log.String())
	}
	got := h.baseCommit(0)
	head := h.head(0)
	if head == mainTip || h.gitIn(0, "rev-parse", head+"^") != mainTip {
		t.Fatalf("HEAD %s isn't the bump on main %s", head, mainTip)
	}
	if got.CommitSHA != head {
		t.Errorf("commit_sha = %s, want the bumped HEAD %s, so the bump stays out of the review", got.CommitSHA, head)
	}
	if got.ReviewBaseSHA != "" || got.ReviewBaseError != "" {
		t.Errorf("a repository started from the base branch got a review base: %+v", got)
	}
}

func TestReviewBaseErrorForAMissingBaseBranch(t *testing.T) {
	h := newStartUpHarness(t)
	h.entries[0].BaseBranch = "release"
	if err := h.run(nil); err != nil {
		t.Fatalf("the checkout failed: %v\nlog:\n%s", err, h.log.String())
	}
	wantReviewBaseError(t, h, "couldn't find where acme/app's Task branch left release, so the whole change can't be reviewed", "origin/release")
}

func TestReviewBaseErrorForUnrelatedHistories(t *testing.T) {
	h := newStartUpHarness(t)
	h.host.Commit("acme/app", bumpBranch, map[string]string{"earlier.txt": "an earlier run\n"})
	work := hostClone(t, h, "acme/app")
	hostGitIn(t, work, "checkout", "-q", "--orphan", "replaced")
	hostGitIn(t, work, "commit", "-q", "--allow-empty", "-m", "unrelated")
	hostGitIn(t, work, "push", "-q", "-f", "origin", "replaced:main")
	if err := h.run(nil); err != nil {
		t.Fatalf("the checkout failed: %v\nlog:\n%s", err, h.log.String())
	}
	wantReviewBaseError(t, h, "couldn't find where acme/app's Task branch left main, so the whole change can't be reviewed", "share no commit")
}

// wantReviewBaseError checks the exact review_base_error, with the commit the
// run started from still recorded, and its cause in the log only.
func wantReviewBaseError(t *testing.T, h *startUpHarness, want, cause string) {
	t.Helper()
	got := h.baseCommit(0)
	if got.ReviewBaseError != want || got.ReviewBaseSHA != "" {
		t.Errorf("base commit = %+v\nwant review_base_error %q", got, want)
	}
	if got.CommitSHA != h.stepTips[0] {
		t.Errorf("commit_sha = %s, want %s", got.CommitSHA, h.stepTips[0])
	}
	if strings.Contains(got.ReviewBaseError, cause) {
		t.Errorf("the cause reached the Job output: %q", got.ReviewBaseError)
	}
	line := "warning: " + want + ": "
	log := h.log.String()
	i := strings.Index(log, line)
	if i < 0 || !strings.Contains(strings.SplitN(log[i+len(line):], "\n", 2)[0], cause) {
		t.Errorf("log has no %q followed by %q:\n%s", line, cause, log)
	}
}
