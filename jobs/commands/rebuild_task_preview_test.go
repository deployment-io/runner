package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	acmTypes "github.com/aws/aws-sdk-go-v2/service/acm/types"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner-kit/types"
	"github.com/deployment-io/deployment-runner/agenttools"
	"github.com/deployment-io/deployment-runner/internal/gittest"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/go-git/go-git/v5"
)

const rebuildJobID = "6611bbbb0000000000000001"

// rebuildParameters are a Rebuild preview Job's parameters over entries, with
// branches as its RebuildTaskPreviewBranches.
func rebuildParameters(t *testing.T, orgID, taskID string, entries []tasks.RepositoryEntry, branches string) map[string]interface{} {
	t.Helper()
	encoded, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	parameters := map[string]interface{}{}
	for k, v := range map[parameters_enums.Key]string{
		parameters_enums.OrganizationIDNamespace:    orgID,
		parameters_enums.TaskID:                     taskID,
		parameters_enums.JobID:                      rebuildJobID,
		parameters_enums.Repositories:               string(encoded),
		parameters_enums.RebuildTaskPreviewBranches: branches,
	} {
		if err := jobs.SetParameterValue(parameters, k, v); err != nil {
			t.Fatal(err)
		}
	}
	return parameters
}

// hostEntry is the repository name on host, in installation.
func hostEntry(host *gittest.Host, name, installation string) tasks.RepositoryEntry {
	return tasks.RepositoryEntry{Name: name, CloneURL: host.URL + "/" + name, BaseBranch: "main", Provider: "GitHub", InstallationID: installation}
}

// rebuildLines are the "Rebuild preview: " lines of log.
func rebuildLines(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "Rebuild preview: ") {
			out = append(out, line)
		}
	}
	return out
}

func checkedOutHead(t *testing.T, dir string) string {
	t.Helper()
	repository, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repository.Head()
	if err != nil {
		t.Fatal(err)
	}
	return head.Hash().String()
}

// Each repository is built from its own branch's latest commit when that
// branch is on the remote, and from its base branch's otherwise, with one log
// line saying which and why.
func TestRebuildCheckoutBranchChoice(t *testing.T) {
	cases := []struct {
		name string
		// pushed are the branches each repository has besides main.
		pushed   map[string][]string
		repos    []string
		branches string
		// want is, per repository, the branch it is built from ("main" for its
		// base) and its log line with %s for that branch's commit.
		want        []struct{ branch, line string }
		wantChanged []string
	}{
		{
			name: "own branch", repos: []string{"api"}, pushed: map[string][]string{"api": {"task-a"}},
			branches:    `[{"index":0,"branchName":"task-a"}]`,
			want:        []struct{ branch, line string }{{"task-a", "Rebuild preview: api from branch task-a at %s"}},
			wantChanged: []string{"0-api"},
		},
		{
			name: "no branch name", repos: []string{"api"}, pushed: map[string][]string{"api": {"task-a"}},
			branches: `[{"index":0,"branchName":""}]`,
			want:     []struct{ branch, line string }{{"main", "Rebuild preview: api has no Task branch; building from base branch main at %s"}},
		},
		{
			name: "not on the remote", repos: []string{"api"},
			branches: `[{"index":0,"branchName":"task-a"}]`,
			want:     []struct{ branch, line string }{{"main", "Rebuild preview: api: branch task-a isn't on the remote; building from base branch main at %s"}},
		},
		{
			name: "no entry", repos: []string{"web", "api"}, pushed: map[string][]string{"api": {"task-a"}},
			branches: `[{"index":0,"branchName":"task-a"},{"index":7,"branchName":"task-a"}]`,
			want: []struct{ branch, line string }{
				{"main", "Rebuild preview: web: branch task-a isn't on the remote; building from base branch main at %s"},
				{"main", "Rebuild preview: api has no Task branch; building from base branch main at %s"},
			},
		},
		{
			// Both repositories have both branches: each is built from its own.
			name: "two repositories", repos: []string{"web", "api"},
			pushed:   map[string][]string{"web": {"task-web", "task-api"}, "api": {"task-web", "task-api"}},
			branches: `[{"index":1,"branchName":"task-api"},{"index":0,"branchName":"task-web"}]`,
			want: []struct{ branch, line string }{
				{"task-web", "Rebuild preview: web from branch task-web at %s"},
				{"task-api", "Rebuild preview: api from branch task-api at %s"},
			},
			wantChanged: []string{"0-web", "1-api"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host := gittest.NewHost(t)
			commits := map[string]string{}
			var entries []tasks.RepositoryEntry
			for _, name := range c.repos {
				commits[name+"@main"] = host.AddRepo(name)
				for _, branch := range c.pushed[name] {
					commits[name+"@"+branch] = host.Commit(name, branch, map[string]string{"which.txt": branch + " of " + name})
				}
				entries = append(entries, hostEntry(host, name, "inst-1"))
			}
			fakeRefresh(t, "token-1")
			in, err := readRebuildInputs(rebuildParameters(t, "org-1", "task-1", entries, c.branches))
			if err != nil {
				t.Fatal(err)
			}
			var logs strings.Builder
			checkout := &rebuildCheckout{orgID: "org-1", workDir: t.TempDir(), tokenCache: map[string]string{}, logsWriter: &logs}
			changed, err := checkout.checkoutAll(in)
			if err != nil {
				t.Fatal(err)
			}
			var wantLines []string
			for i, w := range c.want {
				commit := commits[c.repos[i]+"@"+w.branch]
				wantLines = append(wantLines, fmt.Sprintf(w.line, commit))
				if got := checkedOutHead(t, filepath.Join(checkout.workDir, fmt.Sprintf("%d-%s", i, c.repos[i]))); got != commit {
					t.Errorf("%s is at %s, want %s's %s", c.repos[i], got, w.branch, commit)
				}
			}
			if got := rebuildLines(logs.String()); !reflect.DeepEqual(got, wantLines) {
				t.Errorf("log lines = %q\nwant %q", got, wantLines)
			}
			if !reflect.DeepEqual(changed, c.wantChanged) {
				t.Errorf("changed = %v, want %v", changed, c.wantChanged)
			}
		})
	}
}

// Repositories sharing an installation share one token for the Job; each
// other installation gets its own.
func TestRebuildCheckoutTokenPerInstallation(t *testing.T) {
	for _, c := range []struct {
		name          string
		installations []string
		want          []refreshCall
	}{
		{"one installation", []string{"inst-1", "inst-1"}, []refreshCall{firstToken("inst-1")}},
		{"two installations", []string{"inst-1", "inst-2"}, []refreshCall{firstToken("inst-1"), firstToken("inst-2")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			host := gittest.NewHost(t)
			var entries []tasks.RepositoryEntry
			for i, installation := range c.installations {
				name := fmt.Sprintf("repo%d", i)
				host.AddRepo(name)
				entries = append(entries, hostEntry(host, name, installation))
			}
			calls := fakeRefresh(t, "token-1", "token-2")
			in, err := readRebuildInputs(rebuildParameters(t, "org-1", "task-1", entries, "[]"))
			if err != nil {
				t.Fatal(err)
			}
			checkout := &rebuildCheckout{orgID: "org-1", workDir: t.TempDir(), tokenCache: map[string]string{}, logsWriter: &strings.Builder{}}
			if _, err := checkout.checkoutAll(in); err != nil {
				t.Fatal(err)
			}
			assertRefreshCalls(t, *calls, c.want...)
		})
	}
}

// A token the provider rejects is refreshed once, naming it, and the clone
// carries on with the new one.
func TestRebuildCheckoutRefreshesARejectedToken(t *testing.T) {
	srv := gittest.New(t, "fresh")
	calls := fakeRefresh(t, "stale", "fresh")
	entry := tasks.RepositoryEntry{Name: "acme/api", CloneURL: srv.URL, BaseBranch: "main", Provider: "GitHub", InstallationID: "inst-1"}
	in, err := readRebuildInputs(rebuildParameters(t, "org-1", "task-1", []tasks.RepositoryEntry{entry}, "[]"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := &rebuildCheckout{orgID: "org-1", workDir: t.TempDir(), tokenCache: map[string]string{}, logsWriter: &strings.Builder{}}
	if _, err := checkout.checkoutAll(in); err != nil {
		t.Fatal(err)
	}
	assertRefreshCalls(t, *calls, firstToken("inst-1"), rejected("inst-1", "stale"))
	assertSeenTokens(t, srv, "stale", "fresh")
}

// rebuildStackOps fakes the stack's deploys for a rebuild of the repositories
// web (a site) and api (a backend), linked to each other.
func rebuildStackOps() *fakeStackOps {
	return &fakeStackOps{sites: map[string]string{"0-web": "web"}, backends: map[string]string{"1-api": "api"},
		links: []task_previews.StackLinkV1{webLink(urlVar("VITE_API_URL", ""), originVar("CORS_ORIGINS", ","))}}
}

// configureRebuild has d deploy through f: the repositories in sites have a
// site preview, those in backends a backend preview.
func configureRebuild(f *fakeStackOps, sites, backends []string, rec *recordedSends) func(d *stackDeployer) {
	return func(d *stackDeployer) {
		d.checkPreview = func(dir string) agenttools.RunnerBuiltPreviewCheck {
			for _, s := range sites {
				if s == dir {
					return agenttools.RunnerBuiltPreviewCheck{OK: true}
				}
			}
			return agenttools.RunnerBuiltPreviewCheck{Reason: "not a static site"}
		}
		d.checkBackend = func(dir string) error {
			for _, b := range backends {
				if b == dir {
					return nil
				}
			}
			return errors.New("not a web service")
		}
		d.stackOps = f.ops()
		d.webPreviewDeps = func(record *agenttools.PreviewRecord, _ *webPreviewDeploys) *agenttools.DeployWebServicePreviewDeps {
			return &agenttools.DeployWebServicePreviewDeps{Record: record, LogsWriter: d.logsWriter}
		}
		d.sendTestUsers = rec.send
	}
}

// A Rebuild preview Job checks the Task out in a working directory of its own,
// deploys every preview — backends before sites, and no site once a backend
// failed — and says why it failed. Its working directory goes whatever the
// outcome, and the Task's /tmp/<org>/<task> stays.
func TestRebuildTaskPreviewRun(t *testing.T) {
	buildFailed := errors.New("the image build failed\nstep 3/7: RUN npm ci")
	for _, c := range []struct {
		name            string
		branches        string
		sites, backends []string
		deployErr       map[string]error
		wantErr         string
		wantEvents      string
	}{
		{name: "deployed", branches: `[{"index":0,"branchName":"task-web"}]`, sites: []string{"0-web"}, backends: []string{"1-api"},
			wantEvents: "plan site 0-web,plan backend 1-api,companions,wiring,reserve 0-web,deploy backend 1-api,deploy site 0-web"},
		{name: "backend failed", branches: "[]", sites: []string{"0-web"}, backends: []string{"1-api"},
			deployErr:  map[string]error{"backend:1-api": buildFailed},
			wantErr:    "Rebuild preview: the backend preview of api failed to deploy: the image build failed",
			wantEvents: "plan site 0-web,plan backend 1-api,companions,wiring,reserve 0-web,deploy backend 1-api"},
		{name: "site failed", branches: "[]", sites: []string{"0-web"}, backends: []string{"1-api"},
			deployErr:  map[string]error{"site:0-web": errors.New("the preview build of web failed\nnpm ERR!")},
			wantErr:    "Rebuild preview: the preview of web failed to deploy: the preview build of web failed",
			wantEvents: "plan site 0-web,plan backend 1-api,companions,wiring,reserve 0-web,deploy backend 1-api,deploy site 0-web"},
		{name: "nothing to preview", branches: "[]",
			wantErr: "Rebuild preview: no repository of this Task has a site or backend preview"},
		{name: "branch list unreadable", branches: `{"index":0}`,
			wantErr: "Rebuild preview: couldn't read the Job's branch list"},
	} {
		t.Run(c.name, func(t *testing.T) {
			recordTaskEvents(t)
			host := gittest.NewHost(t)
			host.AddRepo("web")
			host.Commit("web", "task-web", map[string]string{"index.html": "the change"})
			host.AddRepo("api")
			fakeRefresh(t, "token-1")
			orgID := fmt.Sprintf("rebuild-test-%d", time.Now().UnixNano())
			t.Cleanup(func() { os.RemoveAll("/tmp/" + orgID) })
			taskDir := commandUtils.GetTaskRepositoriesBaseDir(orgID, "task-1")
			writeFile(t, filepath.Join(taskDir, "0-web", "index.html"), "a Step's work")
			parameters := rebuildParameters(t, orgID, "task-1", []tasks.RepositoryEntry{hostEntry(host, "web", "inst-1"), hostEntry(host, "api", "inst-1")}, c.branches)
			f := rebuildStackOps()
			f.deployErr = c.deployErr
			var workDir string
			rb := &RebuildTaskPreview{configure: func(d *stackDeployer) {
				workDir = d.workDirHost
				configureRebuild(f, c.sites, c.backends, &recordedSends{})(d)
			}}
			_, err := rb.Run(parameters, &lockedBuffer{})
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || err.Error() != c.wantErr) {
				t.Fatalf("error = %v, want %q", err, c.wantErr)
			}
			if got := strings.Join(f.events, ","); got != c.wantEvents {
				t.Errorf("events = %s\nwant %s", got, c.wantEvents)
			}
			if workDir != "" && (strings.HasPrefix(workDir, taskDir+"/") || !strings.Contains(workDir, rebuildJobID)) {
				t.Errorf("work dir %s, want one named after the Job outside %s", workDir, taskDir)
			}
			if _, err := os.Stat(rebuildWorkDir(rebuildInputs{orgID: orgID, taskID: "task-1", jobID: rebuildJobID})); !os.IsNotExist(err) {
				t.Errorf("the Job's work dir is still there: %v", err)
			}
			if _, err := os.Stat(filepath.Join(taskDir, "0-web", "index.html")); err != nil {
				t.Errorf("the Task's work dir lost a Step's file: %v", err)
			}
		})
	}
}

// rebuildTestDeployer is a rebuild's stack deployer over the Task repositories
// names, deploying through f.
func rebuildTestDeployer(t *testing.T, f *fakeStackOps, names, sites, backends []string) (*stackDeployer, *lockedBuffer) {
	t.Helper()
	logs := &lockedBuffer{}
	var entries []tasks.RepositoryEntry
	for _, name := range names {
		entries = append(entries, tasks.RepositoryEntry{Name: name, CloneURL: "https://github.com/acme/" + name + ".git"})
	}
	d := &stackDeployer{
		ctx:                 commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1", Entries: entries},
		parameters:          rebuildParameters(t, "org-1", "task-1", entries, "[]"),
		workDirHost:         t.TempDir(),
		logsWriter:          logs,
		logName:             rebuildLabel,
		webDistributions:    agenttools.NewWebPreviewDistributions(),
		staticDistributions: agenttools.NewWebPreviewDistributions(),
		testUsers:           agenttools.NewPreviewTestUsers(),
	}
	configureRebuild(f, sites, backends, &recordedSends{})(d)
	return d, logs
}

// A Stop of the Job stops the rebuild's deploy as it stops a QA round's: no
// site is deployed after it, and the Job ends Stopped.
func TestRebuildStackStops(t *testing.T) {
	f := rebuildStackOps()
	d, _ := rebuildTestDeployer(t, f, []string{"web", "api"}, []string{"0-web"}, []string{"1-api"})
	stop := make(chan struct{})
	d.stopSignal = stop
	deployBackend := d.stackOps.deployBackend
	d.stackOps.deployBackend = func(ctx context.Context, deps agenttools.DeployWebServicePreviewDeps, p agenttools.WebServicePreviewPlan, vars map[string]string) (agenttools.WebServicePreviewDeployed, error) {
		close(stop)
		<-ctx.Done()
		return deployBackend(ctx, deps, p, vars)
	}
	if err := rebuildStack(d, nil); !errors.Is(err, types.ErrJobStoppedByUser) {
		t.Fatalf("error = %v, want the user's stop", err)
	}
	if strings.Contains(strings.Join(f.events, ","), "deploy site") {
		t.Errorf("a site deployed after the stop: %v", f.events)
	}
}

// A rebuild whose second backend fails still sends the event of the first,
// deployed and awaiting its hostname, at its cloudfront.net URL, without
// waiting for that hostname to answer.
func TestRebuildBackendFailedSendsAwaitingBackendEvents(t *testing.T) {
	rpc := recordTaskEvents(t)
	f := rebuildStackOps()
	f.backends["2-orders"] = "orders"
	f.ensured = map[string]agenttools.PreviewState{"0-web": hostnamed(webHostname), "1-api": hostnamed(apiHostname), "2-orders": {}}
	f.deployErr = map[string]error{"backend:2-orders": errors.New("the image build failed")}
	d, _ := rebuildTestDeployer(t, f, []string{"web", "api", "orders"}, []string{"0-web"}, []string{"1-api", "2-orders"})
	// The API's hostname never answers, and isn't given up on for 25 minutes.
	server := &fakeHostnameServer{cert: acmTypes.CertificateStatusIssued, silent: map[string]bool{apiHostname: true}}
	d.hostnames = server.hostnames()
	done := make(chan error, 1)
	go func() { done <- rebuildStack(d, nil) }()
	select {
	case err := <-done:
		if err == nil || !strings.HasPrefix(err.Error(), "Rebuild preview: the backend preview of orders failed to deploy: ") {
			t.Fatalf("error = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the rebuild waited for the API's hostname")
	}
	got := map[string]string{}
	for _, e := range sentEvents(t, rpc, rebuildJobID) {
		if p := e.PreviewDeploy; p != nil {
			got[p.Kind+":"+e.Repo] = p.URL + p.Error
		}
	}
	if got["backend:api"] != "https://b-1-api.cloudfront.net" || !strings.Contains(got["backend:orders"], "the image build failed") {
		t.Errorf("events = %v", got)
	}
}

// Each backend's test users are saved, and each preview's event sent, with
// this Job's ID; an empty list when the seed failed or the deploy failed after
// the preview had an id. No password reaches the log, an error or an event,
// however they are printed or encoded.
func TestRebuildStackSavesTestUsersAndSendsEventsForTheJob(t *testing.T) {
	rpc := recordTaskEvents(t)
	ids := map[string]string{"api": "6611aaaa0000000000000001", "billing": "6611aaaa0000000000000002", "orders": "6611aaaa0000000000000003"}
	b := seededBackends{ids: ids,
		seeds:     map[string]agenttools.PreviewSeedOutcome{"api": agenttools.PreviewSeedSucceeded, "billing": agenttools.PreviewSeedFailed, "orders": agenttools.PreviewSeedSucceeded},
		deployErr: map[string]error{"orders": agenttools.WebPreviewDeployFailed(errors.New("the service didn't become healthy"))}}
	f := &fakeStackOps{sites: map[string]string{"0-web": "web"}}
	names := []string{"web", "api", "billing", "orders", "users"}
	d, logs := rebuildTestDeployer(t, f, names, []string{"0-web"}, []string{"1-api", "2-billing", "3-orders", "4-users"})
	deps, entries := b.deps(t, d.workDirHost, names, logs)
	d.ctx.Entries = entries
	d.webPreviewDeps = func(record *agenttools.PreviewRecord, _ *webPreviewDeploys) *agenttools.DeployWebServicePreviewDeps {
		dd := *deps
		dd.Record = record
		return &dd
	}
	d.stackOps.planBackend = agenttools.PlanWebServicePreview
	d.stackOps.deployBackend = agenttools.DeployWebServicePreviewWith
	rec := &recordedSends{}
	d.sendTestUsers = rec.send

	err := rebuildStack(d, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "Rebuild preview: the backend preview of orders failed to deploy: ") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(strings.Join(f.events, ","), "deploy site") {
		t.Errorf("a site deployed after a backend failed: %v", f.events)
	}

	var want []task_previews.PreviewTestUserV1
	for _, u := range d.testUsers.Users(ids["api"]) {
		want = append(want, task_previews.PreviewTestUserV1{Role: u.Role, Email: u.Email, Password: u.Password})
	}
	if len(want) != 2 {
		t.Fatalf("api's test users = %v", want)
	}
	wantCalls := []task_previews.SaveTestUsersArgsV1{
		{TaskID: "task-1", JobID: rebuildJobID, PreviewID: ids["api"], Users: want},
		{TaskID: "task-1", JobID: rebuildJobID, PreviewID: ids["billing"], Users: []task_previews.PreviewTestUserV1{}},
		{TaskID: "task-1", JobID: rebuildJobID, PreviewID: ids["orders"], Users: []task_previews.PreviewTestUserV1{}},
	}
	if !reflect.DeepEqual(rec.calls, wantCalls) {
		t.Errorf("sends = %+v\nwant %+v", rec.calls, wantCalls)
	}

	events := sentEvents(t, rpc, rebuildJobID)
	gotIDs := map[string]string{}
	for _, e := range events {
		if e.PreviewDeploy != nil {
			gotIDs[e.PreviewDeploy.Kind+":"+e.Repo] = e.PreviewDeploy.PreviewID
		}
	}
	wantIDs := map[string]string{"backend:api": ids["api"], "backend:billing": ids["billing"], "backend:orders": ids["orders"], "backend:users": ""}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Errorf("preview ids = %v\nwant %v", gotIDs, wantIDs)
	}
	rpc.mu.Lock()
	for _, batch := range rpc.batches {
		if batch.JobID != rebuildJobID || batch.TaskID != "task-1" {
			t.Errorf("events sent for job %q, task %q", batch.JobID, batch.TaskID)
		}
	}
	rpc.mu.Unlock()

	passwords := d.testUsers.Passwords()
	if len(passwords) == 0 {
		t.Fatal("no test user has a password")
	}
	shown := logs.String()
	for _, v := range []interface{}{err, events, rec.calls} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			shown += fmt.Sprintf(verb, v)
		}
		encoded, jsonErr := json.Marshal(v)
		if jsonErr == nil {
			shown += string(encoded)
		}
	}
	shown += err.Error()
	assertNotShown(t, "the Job log, its error, an event or a save's print", shown, passwords...)
}

// A rebuild has no Step, so no Step dependency cache: a backend that uses a
// library another of its changed repositories holds is still linked, as QA
// links it, and builds against a cache volume of the Job's own, filled first
// online with the private modules it and the library require served from
// mirrors (never the library itself, which the build copy holds); the build
// then runs offline from that volume, read-only, and the volume goes with the
// Job. The Step's cache volume is never looked for.
func TestRebuildBuildsALinkedBackendWithTheJobsCache(t *testing.T) {
	host := gittest.NewHost(t)
	for _, name := range []string{"acme/kit", "acme/app", "acme/priv", "acme/other"} {
		host.AddRepo(name)
	}
	t.Cleanup(dependencies.SetRegistryForTest([]dependencies.Ecosystem{&fakeEcosystem{}}))
	module := strings.TrimPrefix(host.URL, "https://") + "/acme/"
	entries := []tasks.RepositoryEntry{hostEntry(host, "acme/kit", "inst-1"), hostEntry(host, "acme/app", "inst-1")}
	workDir := t.TempDir()
	writeFile(t, filepath.Join(workDir, "0-acme/kit", "deps.txt"), "provides "+module+"kit\nrequires "+module+"other v1\n")
	appDeps := "requires " + module + "kit v1\nrequires " + module + "priv v1\nrequires example.com/pub/x v1\n"
	writeFile(t, filepath.Join(workDir, "1-acme/app", "deps.txt"), appDeps)
	logs := &lockedBuffer{}
	checkout := &rebuildCheckout{orgID: "org-1", tokenCache: map[string]string{"inst-1": "job-token"}, logsWriter: logs}
	var volumes []string
	cache := &jobModuleCache{
		volume: rebuildCacheVolume(rebuildJobID), mirrorsDir: filepath.Join(workDir, rebuildMirrorsDir), entries: entries, logsWriter: logs,
		withToken: checkout.withToken, scrub: checkout.scrub,
		createVolume: func(name string) error { volumes = append(volumes, "create "+name); return nil },
		removeVolume: func(name string) { volumes = append(volumes, "remove "+name) },
	}
	docker := &fakeCrossRepoDocker{}
	d := &stackDeployer{
		ctx:         commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1", Entries: entries},
		workDirHost: workDir, logsWriter: logs, logName: rebuildLabel, jobCache: cache,
		cacheExists:     func(name string) bool { t.Errorf("the rebuild looked for the cache volume %s", name); return true },
		crossRepoDocker: docker.docker(time.Minute),
		crossRepoSource: func(context.Context, agenttools.DeployStaticSitePreviewDeps, string) (string, error) {
			return t.TempDir(), nil
		},
	}
	kept, dropped, linked := d.dropBackendsUsingChangedRepositories([]string{"1-acme/app"}, []string{"0-acme/kit", "1-acme/app"}, true)
	if !reflect.DeepEqual(kept, []string{"1-acme/app"}) || len(dropped) != 0 || len(linked) != 1 {
		t.Fatalf("kept %v, dropped %v, linked %v", kept, dropped, linked)
	}
	buildDir := t.TempDir()
	writeFile(t, filepath.Join(buildDir, "deps.txt"), appDeps)
	for i := 0; i < 2; i++ {
		if err := d.crossRepoPrepareBuild(rebuildLabel, linked[0], nil)(context.Background(), "1-acme/app", buildDir, buildDir); err != nil {
			t.Fatalf("build %d: %v\n%s", i, err, logs.String())
		}
	}
	cache.remove()

	volume := rebuildCacheVolume(rebuildJobID)
	if want := []string{"create " + volume, "remove " + volume}; !reflect.DeepEqual(volumes, want) {
		t.Errorf("volumes = %v, want %v", volumes, want)
	}
	if want := []string{"fake-fill", "fake-link", "fake-fill", "fake-link"}; !reflect.DeepEqual(docker.commands, want) {
		t.Fatalf("commands = %v, want %v", docker.commands, want)
	}
	mirrors := filepath.Join(workDir, rebuildMirrorsDir, "1-acme/app")
	fill, build := docker.hosts[0], docker.hosts[1]
	if fill.NetworkMode != "bridge" || fill.Mounts[1].Source != volume || fill.Mounts[1].ReadOnly || fill.Mounts[2].Source != mirrors || !fill.Mounts[2].ReadOnly {
		t.Errorf("fill container = %+v", fill)
	}
	if build.NetworkMode != "none" || build.Mounts[1].Source != volume || !build.Mounts[1].ReadOnly || len(build.Mounts) != 2 {
		t.Errorf("build container = %+v", build)
	}
	env := strings.Join(docker.created[0].Env, " ")
	if !strings.Contains(env, "FAKE_PRIVATE="+strings.TrimPrefix(host.URL, "https://")+"/acme") || !strings.Contains(env, "GIT_CONFIG_VALUE_0="+host.URL+"/acme/") || strings.Contains(env, "job-token") {
		t.Errorf("fill env = %s", env)
	}
	var mirrored []string
	entriesInDir, err := os.ReadDir(mirrors)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entriesInDir {
		if e.IsDir() {
			mirrored = append(mirrored, e.Name())
		}
	}
	if !reflect.DeepEqual(mirrored, []string{"other", "priv"}) {
		t.Errorf("mirrored %v, want other and priv only", mirrored)
	}
	for _, r := range host.Requests("acme/priv") {
		if r.Authorization == "" {
			t.Errorf("a mirror fetch without the installation token: %+v", r)
		}
	}
}
