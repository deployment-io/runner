package commands

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// QA decides what changed from the same base as the review: the whole pull
// request of a repository that continued one.

// continueWithEarlierChange commits an earlier run's change in dir and returns
// its base commit entry as a continued run records it: the commit this run
// started from, and the review base it left the base branch at.
func continueWithEarlierChange(t *testing.T, workDir string, entry baseCommitOutput) baseCommitOutput {
	t.Helper()
	writeFile(t, filepath.Join(workDir, entry.Dir, "earlier.txt"), "an earlier run\n")
	entry.ReviewBaseSHA = entry.CommitSHA
	entry.CommitSHA = commitEverything(t, filepath.Join(workDir, entry.Dir), "an earlier run's change")
	return entry
}

func TestQAGateCountsAnEarlierRunsChangeInAContinuedRepository(t *testing.T) {
	workDir := t.TempDir()
	site := baseCommitOutput{Index: 0, Dir: "0-acme-site", CommitSHA: qaTestRepo(t, workDir, "0-acme-site")}
	other := baseCommitOutput{Index: 1, Dir: "1-acme-docs", CommitSHA: qaTestRepo(t, workDir, "1-acme-docs")}
	site = continueWithEarlierChange(t, workDir, site)
	// This run changed no files.
	stage := qaTestStage(t, workDir, []baseCommitOutput{site, other}, nil)
	if got := stage.changedRepositories(readQARepositoriesFromJobOutput(stage.parameters)); !reflect.DeepEqual(got, []string{"0-acme-site"}) {
		t.Errorf("changed = %v, want the continued repository an earlier run changed, and not the other", got)
	}
}

func TestQAGateCountsARepositoryWithAReviewBaseErrorAsChanged(t *testing.T) {
	workDir := t.TempDir()
	site := baseCommitOutput{Index: 0, Dir: "0-acme-site", CommitSHA: qaTestRepo(t, workDir, "0-acme-site"), ReviewBaseError: reviewBaseErrorText}
	var logs strings.Builder
	stage := qaTestStage(t, workDir, []baseCommitOutput{site}, &logs)
	if got := stage.changedRepositories(readQARepositoriesFromJobOutput(stage.parameters)); !reflect.DeepEqual(got, []string{"0-acme-site"}) {
		t.Errorf("changed = %v, want the repository whose review base is unknown", got)
	}
	want := "QA stage: could not tell whether 0-acme-site changed (" + reviewBaseErrorText + ") — treating it as changed\n"
	if !strings.Contains(logs.String(), want) {
		t.Errorf("log:\n%s\nwant %q", logs.String(), want)
	}
}

// A backend that uses a library changed only in an earlier run is built
// against that change.
func TestQAGateLinksAnAppToALibraryChangedInAnEarlierRun(t *testing.T) {
	var logs strings.Builder
	stage := crossRepoGateStage(t, &logs, stackQAImage, []crossRepo{
		{crossKit, map[string]string{"go.mod": kitGoModCross}, false},
		{crossApp, vendoredApp(crossAppGoMod), false},
	}, nil, []string{crossApp})
	repos := readQARepositoriesFromJobOutput(stage.parameters)
	repos[0] = continueWithEarlierChange(t, stage.workDirHost, repos[0])
	if err := mergeBaseCommitsIntoJobOutput(stage.parameters, repos); err != nil {
		t.Fatal(err)
	}
	g := stage.gate()
	if !reflect.DeepEqual(g.backends, []string{crossApp}) || g.status != "" {
		t.Fatalf("gate = %+v\nlog:\n%s", g, logs.String())
	}
	want := []string{crossApp + ": " + crossKit + "=github.com/deployment-io/kit|the Go module github.com/deployment-io/kit"}
	if got := linkedDirs(g.linked); !reflect.DeepEqual(got, want) {
		t.Errorf("linked = %v\nwant %v", got, want)
	}
}
