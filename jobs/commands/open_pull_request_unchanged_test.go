package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/oauth"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

// The pull requests of repositories this run pushed nothing to, but whose
// open pull request it continued and reviewed whole.

// unchangedPRRPC records every call, answering lookups and opens per repo.
type unchangedPRRPC struct {
	lookups    []string
	branchPRs  map[string]oauth.GetOpenPullRequestForBranchDtoV1
	lookupErrs map[string]error
	opened     []oauth.OpenPullRequestArgsV1
	openErrs   map[string]error
	reviews    []oauth.PostPullRequestReviewArgsV1
}

func (r *unchangedPRRPC) GetOpenPullRequestForBranch(_, _, repoName, _ string) (oauth.GetOpenPullRequestForBranchDtoV1, error) {
	r.lookups = append(r.lookups, repoName)
	return r.branchPRs[repoName], r.lookupErrs[repoName]
}

func (r *unchangedPRRPC) OpenPullRequest(_ string, args oauth.OpenPullRequestArgsV1) (oauth.OpenPullRequestDtoV1, error) {
	r.opened = append(r.opened, args)
	if err := r.openErrs[args.RepoName]; err != nil {
		return oauth.OpenPullRequestDtoV1{}, err
	}
	return oauth.OpenPullRequestDtoV1{URL: "https://github.com/" + args.RepoName + "/pull/7", Number: 7, AlreadyExisted: true}, nil
}

func (r *unchangedPRRPC) PostPullRequestReview(_ string, args oauth.PostPullRequestReviewArgsV1) (oauth.PostPullRequestReviewDtoV1, error) {
	r.reviews = append(r.reviews, args)
	return oauth.PostPullRequestReviewDtoV1{Posted: len(args.Comments)}, nil
}

func (r *unchangedPRRPC) openedRepos() []string {
	var out []string
	for _, a := range r.opened {
		out = append(out, a.RepoName)
	}
	return out
}

func (r *unchangedPRRPC) reviewedPRs() []string {
	var out []string
	for _, a := range r.reviews {
		out = append(out, fmt.Sprintf("%s#%d", a.RepoName, a.PRNumber))
	}
	return out
}

// unchangedTestPR is a Task over repos, every one continued unless listed in
// notContinued, with a review that has a finding on a line in each.
func unchangedTestPR(logs io.Writer, repos []string, notContinued ...int) (*taskOpenPR, *unchangedPRRPC) {
	rpc := &unchangedPRRPC{branchPRs: map[string]oauth.GetOpenPullRequestForBranchDtoV1{}, lookupErrs: map[string]error{}, openErrs: map[string]error{}}
	var entries []tasks.RepositoryEntry
	var findings []reviewFindingOutput
	continued := map[int]bool{}
	for i, r := range repos {
		entries = append(entries, tasks.RepositoryEntry{Name: r, BaseBranch: "main", InstallationID: "inst-1"})
		rpc.branchPRs[r] = oauth.GetOpenPullRequestForBranchDtoV1{Found: true, State: "open", PRNumber: 10 + i}
		findings = append(findings, reviewFindingOutput{Key: r, Parameter: "correctness", Severity: "high",
			Location: fmt.Sprintf("%d-%s/main.go:3", i, r), What: "off by one"})
		continued[i] = true
	}
	for _, i := range notContinued {
		delete(continued, i)
	}
	if logs == nil {
		logs = io.Discard
	}
	return &taskOpenPR{
		ctx: commandUtils.TaskJobContext{
			OrganizationID: "org-1", TaskID: "task-1", TaskTitle: "My Task", BranchName: "tasks/x", Entries: entries,
		},
		logsWriter:   logs,
		agentPRTitle: "Fix the off-by-one",
		review:       reviewWith(findings),
		continued:    continued,
		pullRequests: rpc,
	}, rpc
}

func TestAContinuedUnchangedPullRequestIsUpdatedWithTheOthers(t *testing.T) {
	pr, rpc := unchangedTestPR(nil, []string{"acme/api", "acme/web"})
	outputs, err := pr.openAll(map[int]bool{0: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := rpc.openedRepos(); !reflect.DeepEqual(got, []string{"acme/api", "acme/web"}) {
		t.Fatalf("opened = %v, want both", got)
	}
	if a, b := rpc.opened[0], rpc.opened[1]; a.Title != b.Title || a.Body != b.Body || a.Draft != b.Draft {
		t.Errorf("the two pull requests differ:\n%+v\n%+v", a, b)
	}
	if !reflect.DeepEqual(rpc.lookups, []string{"acme/web"}) {
		t.Errorf("lookups = %v, want only the unchanged repository", rpc.lookups)
	}
	if got := rpc.reviewedPRs(); !reflect.DeepEqual(got, []string{"acme/api#7", "acme/web#7"}) {
		t.Errorf("inline reviews = %v", got)
	}
	if want := (repoOutput{Index: 1, Name: "acme/web", HasChanges: false}); outputs[1] != want {
		t.Errorf("the unchanged repository's output = %+v, want %+v", outputs[1], want)
	}
	if pr.prsUpdated != 2 {
		t.Errorf("updated = %d, want 2", pr.prsUpdated)
	}
}

func TestARunThatPushedNothingOnlyPostsInlineComments(t *testing.T) {
	pr, rpc := unchangedTestPR(nil, []string{"acme/api", "acme/web"})
	outputs, err := pr.openAll(map[int]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rpc.opened) != 0 {
		t.Errorf("updated %v; a run that pushed nothing keeps every title and description", rpc.openedRepos())
	}
	if got := rpc.reviewedPRs(); !reflect.DeepEqual(got, []string{"acme/api#10", "acme/web#11"}) {
		t.Errorf("inline reviews = %v, want one on each looked-up pull request", got)
	}
	for i, out := range outputs {
		if out.HasChanges || out.PRNumber != 0 || out.PRURL != "" || out.Branch != "" {
			t.Errorf("output %d = %+v", i, out)
		}
	}
}

func TestAnUnchangedPullRequestThatIsNotOpenIsLeftAlone(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pr     oauth.GetOpenPullRequestForBranchDtoV1
		err    error
		logged string
	}{
		{name: "closed", pr: oauth.GetOpenPullRequestForBranchDtoV1{Found: true, State: "closed", PRNumber: 11}, logged: "has no open pull request"},
		{name: "merged", pr: oauth.GetOpenPullRequestForBranchDtoV1{Found: true, State: "closed", Merged: true, PRNumber: 11}, logged: "has no open pull request"},
		{name: "not found", pr: oauth.GetOpenPullRequestForBranchDtoV1{}, logged: "has no open pull request"},
		{name: "lookup fails", err: errors.New("provider unreachable"), logged: "could not look up its pull request, leaving it as it is: provider unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pushed := range []map[int]bool{{0: true}, {}} {
				var logs strings.Builder
				pr, rpc := unchangedTestPR(&logs, []string{"acme/api", "acme/web"})
				rpc.branchPRs["acme/web"] = tc.pr
				rpc.lookupErrs["acme/web"] = tc.err
				if _, err := pr.openAll(pushed); err != nil {
					t.Fatal(err)
				}
				for _, a := range rpc.opened {
					if a.RepoName == "acme/web" {
						t.Error("acme/web's pull request was opened")
					}
				}
				for _, a := range rpc.reviews {
					if a.RepoName == "acme/web" {
						t.Error("comments were posted for acme/web")
					}
				}
				if pushed[0] && !reflect.DeepEqual(rpc.openedRepos(), []string{"acme/api"}) {
					t.Errorf("opened = %v, want the changed repository", rpc.openedRepos())
				}
				if n := strings.Count(logs.String(), "acme/web"); n != 1 || !strings.Contains(logs.String(), tc.logged) {
					t.Errorf("log (%d lines on acme/web):\n%s", n, logs.String())
				}
			}
		})
	}
}

func TestAFailedUpdateOfAnUnchangedPullRequestDoesNotFailTheStep(t *testing.T) {
	var logs strings.Builder
	pr, rpc := unchangedTestPR(&logs, []string{"acme/web", "acme/api", "acme/docs"})
	rpc.openErrs["acme/web"] = errors.New("422 from the provider")
	outputs, err := pr.openAll(map[int]bool{1: true})
	if err != nil {
		t.Fatalf("openAll: %s", err)
	}
	if got := rpc.openedRepos(); !reflect.DeepEqual(got, []string{"acme/web", "acme/api", "acme/docs"}) {
		t.Errorf("opened = %v, want every repository handled", got)
	}
	if len(outputs) != 3 || !outputs[1].HasChanges || outputs[0].HasChanges {
		t.Errorf("outputs = %+v", outputs)
	}
	if !strings.Contains(logs.String(), "warning: could not update the pull request for repo acme/web: 422 from the provider") {
		t.Errorf("log:\n%s", logs.String())
	}
}

func TestAnUnchangedRepositoryThatWasNotContinuedIsNotLookedUp(t *testing.T) {
	pr, rpc := unchangedTestPR(nil, []string{"acme/api", "acme/web"}, 1)
	if _, err := pr.openAll(map[int]bool{0: true}); err != nil {
		t.Fatal(err)
	}
	if len(rpc.lookups) != 0 {
		t.Errorf("looked up %v", rpc.lookups)
	}
	if got := rpc.openedRepos(); !reflect.DeepEqual(got, []string{"acme/api"}) {
		t.Errorf("opened = %v", got)
	}
}

func TestReadContinuedFromJobOutput(t *testing.T) {
	parameters := withBaseCommits(t, map[string]interface{}{},
		baseCommitOutput{Index: 0, Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
		baseCommitOutput{Index: 1, Dir: "1-acme/web", CommitSHA: "bbb"},
		baseCommitOutput{Index: 2, Dir: "2-acme/docs", CommitSHA: "ccc", ReviewBaseError: reviewBaseErrorText},
	)
	if got := readContinuedFromJobOutput(parameters); !reflect.DeepEqual(got, map[int]bool{0: true, 2: true}) {
		t.Errorf("continued = %v", got)
	}
}

// Run itself reads which repositories were continued from the Job output.
func TestRunUpdatesTheContinuedRepositoriesItDidNotPushTo(t *testing.T) {
	entries := []tasks.RepositoryEntry{
		{Name: "acme/api", BaseBranch: "main", InstallationID: "inst-1"},
		{Name: "acme/web", BaseBranch: "main", InstallationID: "inst-1"},
		{Name: "acme/docs", BaseBranch: "main", InstallationID: "inst-1"},
	}
	output, err := json.Marshal(jobOutputData{
		SchemaVersion: jobOutputSchemaVersion,
		Repositories: []repoOutput{
			{Index: 0, Name: "acme/api", HasChanges: true, CommitSHA: "a11", Branch: "tasks/x"},
			{Index: 1, Name: "acme/web", HasChanges: false},
			{Index: 2, Name: "acme/docs", HasChanges: false},
		},
		BaseCommits: []baseCommitOutput{
			{Index: 0, Name: "acme/api", Dir: "0-acme/api", CommitSHA: "aaa", ReviewBaseSHA: "a00"},
			{Index: 1, Name: "acme/web", Dir: "1-acme/web", CommitSHA: "bbb", ReviewBaseSHA: "b00"},
			{Index: 2, Name: "acme/docs", Dir: "2-acme/docs", CommitSHA: "ccc"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The field's name on the wire, which CheckoutRepository writes: only
	// acme/api's review base is a00.
	if !strings.Contains(string(output), `"review_base_sha":"a00"`) {
		t.Fatalf("the Job output does not carry acme/api's review_base_sha: %s", output)
	}
	repositories, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	parameters := map[string]interface{}{}
	jobs.SetParameterValue(parameters, parameters_enums.OrganizationIDNamespace, "org-1")
	jobs.SetParameterValue(parameters, parameters_enums.TaskID, "task-1")
	jobs.SetParameterValue(parameters, parameters_enums.TaskTitle, "My Task")
	jobs.SetParameterValue[int64](parameters, parameters_enums.StepIndex, 0)
	jobs.SetParameterValue(parameters, parameters_enums.TaskBranchName, "tasks/x")
	jobs.SetParameterValue(parameters, parameters_enums.Repositories, string(repositories))
	jobs.SetParameterValue(parameters, parameters_enums.JobOutput, string(output))

	rpc := &unchangedPRRPC{branchPRs: map[string]oauth.GetOpenPullRequestForBranchDtoV1{
		"acme/web":  {Found: true, State: "open", PRNumber: 11},
		"acme/docs": {Found: true, State: "open", PRNumber: 12},
	}}
	opr := &OpenPullRequest{pullRequests: rpc, taskPreviews: stubPreviewLister{}}
	out, err := opr.Run(parameters, io.Discard)
	if err != nil {
		t.Fatalf("Run: %s", err)
	}
	if !reflect.DeepEqual(rpc.lookups, []string{"acme/web"}) {
		t.Errorf("lookups = %v, want only acme/web", rpc.lookups)
	}
	if got := rpc.openedRepos(); !reflect.DeepEqual(got, []string{"acme/api", "acme/web"}) {
		t.Errorf("updated = %v, want acme/api then acme/web", got)
	}
	raw, err := jobs.GetParameterValue[string](out, parameters_enums.JobOutput)
	if err != nil {
		t.Fatal(err)
	}
	var data jobOutputData
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	byName := map[string]repoOutput{}
	for _, r := range data.Repositories {
		byName[r.Name] = r
	}
	if api := byName["acme/api"]; !api.HasChanges || api.PRNumber != 7 || api.PRURL != "https://github.com/acme/api/pull/7" {
		t.Errorf("acme/api = %+v, want has_changes and its pull request", api)
	}
	for _, name := range []string{"acme/web", "acme/docs"} {
		if r, ok := byName[name]; !ok || r.HasChanges || r.PRNumber != 0 || r.PRURL != "" {
			t.Errorf("%s = %+v (present %v), want no changes and no pull request", name, r, ok)
		}
	}
}
