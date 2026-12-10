package commands

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

// What a review compares against: the review base of a repository that
// continued an open pull request, the start commit otherwise.

const reviewBaseErrorText = "couldn't find where acme/web's Task branch left main, so the whole change can't be reviewed"

func withBaseCommits(t *testing.T, parameters map[string]interface{}, bases ...baseCommitOutput) map[string]interface{} {
	t.Helper()
	if err := mergeBaseCommitsIntoJobOutput(parameters, bases); err != nil {
		t.Fatal(err)
	}
	return parameters
}

// reviewBaseStage is a review stage built from the Job output, as
// RunReviewStage.Run builds it.
func reviewBaseStage(t *testing.T, bases ...baseCommitOutput) *reviewStage {
	t.Helper()
	parameters := withBaseCommits(t, implementerJobParameters(t), bases...)
	stage := reviewStageFor(t, parameters)
	stage.setReviewBases(readReviewBasesFromJobOutput(parameters))
	return stage
}

func reviewEnv(t *testing.T, stage *reviewStage, round int) map[string]string {
	t.Helper()
	env, err := stage.reviewSpawnEnv(round)
	if err != nil {
		t.Fatalf("reviewSpawnEnv(%d): %s", round, err)
	}
	return envMap(env)
}

func decodeEnvJSON(t *testing.T, raw string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("%q: %s", raw, err)
	}
	return out
}

func TestReviewInputWithoutReviewBasesIsUnchanged(t *testing.T) {
	stage := reviewBaseStage(t,
		baseCommitOutput{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa"},
		baseCommitOutput{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb"},
	)
	env := reviewEnv(t, stage, 1)
	if got := decodeEnvJSON(t, env["REVIEW_BASE_COMMITS"]); !reflect.DeepEqual(got, map[string]string{"0-acme/api": "aaa", "1-acme/web": "bbb"}) {
		t.Errorf("REVIEW_BASE_COMMITS = %v", got)
	}
	if v, ok := env["REVIEW_RUN_BASE_COMMITS"]; ok {
		t.Errorf("REVIEW_RUN_BASE_COMMITS = %q sent on a run that continued no pull request", v)
	}
}

func TestReviewInputOfARunThatContinuedAPullRequest(t *testing.T) {
	parameters := withBaseCommits(t, implementerJobParameters(t),
		baseCommitOutput{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
		baseCommitOutput{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb"},
	)
	// An inherited value must never reach a review.
	jobs.SetParameterValue[map[string]string](parameters, parameters_enums.AgentEnvVars,
		map[string]string{"ANTHROPIC_API_KEY": "sk-ant-implementer", "REVIEW_RUN_BASE_COMMITS": `{"0-acme/api":"stale"}`})
	stage := reviewStageFor(t, parameters)
	stage.setReviewBases(readReviewBasesFromJobOutput(parameters))

	wantBases := map[string]string{"0-acme/api": "a00", "1-acme/web": "bbb"}
	wantRun := map[string]string{"0-acme/api": "aaa", "1-acme/web": "bbb"}
	round1, err := stage.reviewSpawnEnv(1)
	if err != nil {
		t.Fatal(err)
	}
	shadow, err := stage.reviewSpawnEnvWithEffort(1, "high")
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][]string{"round 1": round1, "the shadow review": shadow} {
		if n := countEnv(env, "REVIEW_RUN_BASE_COMMITS"); n != 1 {
			t.Errorf("%s has %d REVIEW_RUN_BASE_COMMITS entries, want 1", name, n)
		}
		m := envMap(env)
		if got := decodeEnvJSON(t, m["REVIEW_BASE_COMMITS"]); !reflect.DeepEqual(got, wantBases) {
			t.Errorf("%s: REVIEW_BASE_COMMITS = %v, want %v", name, got, wantBases)
		}
		if got := decodeEnvJSON(t, m["REVIEW_RUN_BASE_COMMITS"]); !reflect.DeepEqual(got, wantRun) {
			t.Errorf("%s: REVIEW_RUN_BASE_COMMITS = %v, want %v", name, got, wantRun)
		}
	}
	round2 := reviewEnv(t, stage, 2)
	if v, ok := round2["REVIEW_RUN_BASE_COMMITS"]; ok {
		t.Errorf("round 2 got REVIEW_RUN_BASE_COMMITS = %q", v)
	}
	if got := decodeEnvJSON(t, round2["REVIEW_BASE_COMMITS"]); !reflect.DeepEqual(got, wantBases) {
		t.Errorf("round 2: REVIEW_BASE_COMMITS = %v, want %v", got, wantBases)
	}
}

func countEnv(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			n++
		}
	}
	return n
}

func TestTheQAFixStageUsesTheReviewBases(t *testing.T) {
	stage := qaTestStage(t, t.TempDir(), []baseCommitOutput{
		{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
		{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb"},
	}, nil)
	rs := stage.newFixStage(nil, nil, nil, nil)
	want := readReviewBasesFromJobOutput(stage.parameters)
	if !reflect.DeepEqual(rs.baseCommits, want.commits) || !reflect.DeepEqual(rs.runBaseCommits, want.runCommits) || rs.reviewBaseError != "" {
		t.Errorf("fix stage bases = %v / %v / %q, want %+v", rs.baseCommits, rs.runBaseCommits, rs.reviewBaseError, want)
	}
	if rs.baseCommits["0-acme/api"] != "a00" {
		t.Errorf("the fix stage reviews 0-acme/api against %q, want its review base", rs.baseCommits["0-acme/api"])
	}
}

// --- a review base that couldn't be found --------------------------------------

var basesWithAnError = []baseCommitOutput{
	{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
	{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb", ReviewBaseError: reviewBaseErrorText},
}

func TestAReviewBaseErrorStopsEveryReviewRun(t *testing.T) {
	stage := reviewBaseStage(t, basesWithAnError...)
	for _, round := range []int{1, 2} {
		if _, err := stage.reviewSpawnEnv(round); err == nil || err.Error() != reviewBaseErrorText {
			t.Errorf("round %d: err = %v, want %q", round, err, reviewBaseErrorText)
		}
	}
	stage.shadowEffort = "high"
	stage.runShadow = func([]string) (agentResult, error) {
		t.Error("the shadow review started")
		return agentResult{}, nil
	}
	if _, err := stage.shadowRun(); err == nil || err.Error() != reviewBaseErrorText {
		t.Errorf("shadow review: err = %v, want %q", err, reviewBaseErrorText)
	}
	// Still mounted read-only, and still covered when a fix is undone.
	if dirs := readRepositoryDirsFromJobOutput(stage.parameters); !reflect.DeepEqual(dirs, []string{"0-acme/api", "1-acme/web"}) {
		t.Errorf("repository dirs = %v, want both", dirs)
	}
}

func TestAReviewBaseErrorRecordsTheRoundAsFailed(t *testing.T) {
	stage := reviewBaseStage(t, basesWithAnError...)
	workDir := t.TempDir()
	stage.workDirHost = workDir
	stage.ctx = commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1"}
	stage.deadline = time.Now().Add(reviewStageBudget)
	stage.thresholds = map[uint]uint{1: 4}
	out, err := stage.run()
	if err != nil {
		t.Fatalf("run: %s", err)
	}
	review := readReviewFromJobOutput(out)
	if review == nil || len(review.Rounds) != 1 {
		t.Fatalf("review = %+v, want one round", review)
	}
	if r := review.Rounds[0]; r.Completed || r.Error != reviewBaseErrorText {
		t.Errorf("round = %+v, want a failed round with reason %q", r, reviewBaseErrorText)
	}
	if _, err := os.Stat(reviewRoundOutputPath(commandUtils.GetTaskRepositoriesBaseDir("org-1", "task-1"), 1)); err == nil {
		t.Error("a review container's output directory was prepared")
	}
}

func TestAReviewBaseErrorStopsTheReviewOfAQAFix(t *testing.T) {
	workDir := t.TempDir()
	apiBase := qaTestRepo(t, workDir, "0-acme/api")
	webBase := qaTestRepo(t, workDir, "1-acme/web")
	writeFile(t, filepath.Join(workDir, "0-acme/api", "index.html"), "<h1>changed</h1>\n")
	stage := qaTestStage(t, workDir, []baseCommitOutput{
		{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: apiBase},
		{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: webBase, ReviewBaseError: reviewBaseErrorText},
	}, nil)
	withReviewRecorded(t, stage, participationOn)
	var ev fixLoopEvents
	wireFixLoop(t, stage, workDir, &ev, qaCompleted(signUpFailed, pricingPassed), qaCompleted(signUpPassed, pricingPassed))
	stage.runFix = func(string) (agentResult, error) {
		ev.add("fix")
		writeFile(t, filepath.Join(workDir, "0-acme/api", "index.html"), "<button>Sign up</button>\n")
		return agentResult{Status: "success", ChangesSummary: "added the button"}, nil
	}
	// The real review path: no container may start.
	stage.reviewer = func(rs *reviewStage) { rs.copyTree = testCopyTree }
	if _, err := stage.run(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"qa 1", "fix", "qa 2"}; !reflect.DeepEqual(ev.events, want) {
		t.Errorf("events = %v, want %v", ev.events, want)
	}
	review := readReviewFromJobOutput(stage.parameters)
	if review == nil || len(review.Rounds) != 2 {
		t.Fatalf("review = %+v, want the recorded round and the fix's", review)
	}
	if r := review.Rounds[1]; r.Round != 2 || r.Completed || r.Error != reviewBaseErrorText {
		t.Errorf("the round after the QA fix = %+v, want failed with %q", r, reviewBaseErrorText)
	}
}

// --- the stage RunReviewStage.Run builds -----------------------------------------

// newReviewBaseStage is the stage RunReviewStage.Run would build from these
// bases: built by newStage itself, so it loads them as Run does.
func newReviewBaseStage(t *testing.T, taskID string, bases ...baseCommitOutput) *reviewStage {
	t.Helper()
	parameters := withBaseCommits(t, implementerJobParameters(t), bases...)
	return (&RunReviewStage{}).newStage(parameters, reviewStageInputs{
		ctx:           commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: taskID},
		workDirHost:   t.TempDir(),
		participation: participationOn,
	}, io.Discard)
}

func TestNewStageLoadsTheReviewBases(t *testing.T) {
	stage := newReviewBaseStage(t, "task-new-stage",
		baseCommitOutput{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
		baseCommitOutput{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb"},
	)
	env := reviewEnv(t, stage, 1)
	if got, want := decodeEnvJSON(t, env["REVIEW_BASE_COMMITS"]), map[string]string{"0-acme/api": "a00", "1-acme/web": "bbb"}; !reflect.DeepEqual(got, want) {
		t.Errorf("REVIEW_BASE_COMMITS = %v, want %v", got, want)
	}
	if got, want := decodeEnvJSON(t, env["REVIEW_RUN_BASE_COMMITS"]), map[string]string{"0-acme/api": "aaa", "1-acme/web": "bbb"}; !reflect.DeepEqual(got, want) {
		t.Errorf("REVIEW_RUN_BASE_COMMITS = %v, want %v", got, want)
	}
}

func TestNewStageLoadsTheReviewBaseError(t *testing.T) {
	stage := newReviewBaseStage(t, "task-new-stage-error", basesWithAnError...)
	if _, err := stage.reviewSpawnEnv(1); err == nil || err.Error() != reviewBaseErrorText {
		t.Errorf("round 1: err = %v, want %q", err, reviewBaseErrorText)
	}
}

func TestTheOnlyRepositorysReviewBaseErrorIsTheRoundsReason(t *testing.T) {
	const taskID = "task-only-repository-base-error"
	stage := newReviewBaseStage(t, taskID,
		baseCommitOutput{Index: 0, Name: "acme/web", Dir: "0-acme/web", CommitSHA: "bbb", ReviewBaseError: reviewBaseErrorText},
	)
	out, err := stage.run()
	if err != nil {
		t.Fatalf("run: %s", err)
	}
	review := readReviewFromJobOutput(out)
	if review == nil || len(review.Rounds) != 1 {
		t.Fatalf("review = %+v, want one round", review)
	}
	if r := review.Rounds[0]; r.Completed || r.Error != reviewBaseErrorText {
		t.Errorf("round = %+v, want a failed round with reason %q", r, reviewBaseErrorText)
	}
	if _, err := os.Stat(reviewRoundOutputPath(commandUtils.GetTaskRepositoriesBaseDir("org-1", taskID), 1)); err == nil {
		t.Error("a review container's output directory was prepared")
	}
}

func TestTheFirstReviewBaseErrorInWorkDirOrderIsKept(t *testing.T) {
	parameters := withBaseCommits(t, map[string]interface{}{},
		baseCommitOutput{Index: 2, Name: "acme/docs", Dir: "2-acme/docs", CommitSHA: "ccc", ReviewBaseError: "third"},
		baseCommitOutput{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb", ReviewBaseError: "second"},
		baseCommitOutput{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
	)
	got := readReviewBasesFromJobOutput(parameters)
	want := reviewBases{
		commits:    map[string]string{"0-acme/api": "a00"},
		runCommits: map[string]string{"0-acme/api": "aaa"},
		err:        "second",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("bases = %+v, want %+v", got, want)
	}
}
