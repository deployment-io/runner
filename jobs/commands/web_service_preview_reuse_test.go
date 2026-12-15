package commands

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/deployment-io/deployment-runner/agenttools"
)

// backendRounds deploys the test preview round after round, each from a fresh build
// copy in org, as a QA stage's rounds do: a new deployer per round, sharing the
// stage's memo (nil: the tool's deploys, which have none).
type backendRounds struct {
	t       *testing.T
	org     string
	fake    *fakeWebPreviewSteps
	deploys *webPreviewDeploys
	round   int
}

func newBackendRounds(t *testing.T, deploys *webPreviewDeploys) *backendRounds {
	t.Helper()
	fakePreDeployClock(t, time.Second)
	_, org := webPreviewBuildDir(t)
	exit0 := ecsTypes.Task{TaskArn: aws.String(testTaskArn), LastStatus: aws.String("STOPPED"),
		Containers: []ecsTypes.Container{{Name: aws.String("c-" + testWebPreviewID), ExitCode: aws.Int32(0)}}}
	fake := &fakeWebPreviewSteps{seedOutcome: agenttools.PreviewSeedSucceeded,
		keepEcs: &fakePreDeployEcs{describeTasks: []ecsTypes.Task{exit0}}}
	return &backendRounds{t: t, org: org, fake: fake, deploys: deploys}
}

// qaRoundDeploy is one round's deploy: its output, its logs and the steps it ran.
type qaRoundDeploy struct {
	out   agenttools.WebServicePreviewDeployOutput
	err   error
	logs  string
	steps string
}

// deploy runs the next round, after change (nil: none) changed its input or
// its build copy.
func (r *backendRounds) deploy(change func(in *agenttools.WebServicePreviewDeployInput, serviceDir string)) qaRoundDeploy {
	r.t.Helper()
	r.round++
	buildDir := filepath.Join("/tmp", r.org, fmt.Sprintf("task-preview-build-%d", r.round))
	serviceDir := filepath.Join(buildDir, "services/api")
	writeFile(r.t, filepath.Join(serviceDir, "docker/Dockerfile.prod"), "FROM scratch\nRUN --mount=type=secret,id=NPM_TOKEN true\n")
	writeFile(r.t, filepath.Join(serviceDir, "app.js"), "v1\n")
	in := testWebPreviewInput(buildDir)
	in.Service.BuildSecrets = map[string]string{"NPM_TOKEN": "npm-1"}
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
	in.Seed = &agenttools.WebServicePreviewSeed{Command: testSeedCommand, Users: testPreviewSeed().seed.Users}
	// The handle round 1's deploy persisted.
	in.Existing.EcrRepositoryUri = "1.dkr.ecr/r"
	if change != nil {
		change(&in, serviceDir)
	}
	var logs bytes.Buffer
	in.Logs, in.BuildLogs = &logs, &logs
	steps := r.fake.steps()
	steps.database = r.fake.databaseStep(nil)
	d := testWebPreviewDeployer(r.org, steps)
	d.deploys = r.deploys
	before := len(r.fake.calls)
	out, err := d.deploy(context.Background(), in)
	return qaRoundDeploy{out: out, err: err, logs: logs.String(), steps: strings.Join(r.fake.calls[before:], ",")}
}

const qaRoundDatabaseStep = "stack task-1 5432,database sg-pvsg acme-api-services-api-1a2b3c4d-db"

func TestQARoundKeepsAnUnchangedBackendPreview(t *testing.T) {
	r := newBackendRounds(t, newWebPreviewDeploys())
	first := r.deploy(nil)
	if first.err != nil || first.steps != qaRoundDatabaseStep+",build,upload,deploy,dns" {
		t.Fatalf("round 1: steps %s, %v", first.steps, first.err)
	}
	entry, ok := r.deploys.get(testWebPreviewID)
	if !ok || entry.taskDefinitionArn != "arn:td:1" || !strings.HasPrefix(entry.imageURI, "1.dkr.ecr/r:preview-") {
		t.Fatalf("round 1 left entry %+v, %v", entry, ok)
	}

	r.fake.databaseKept = true
	second := r.deploy(nil)
	if second.err != nil {
		t.Fatal(second.err)
	}
	if second.steps != qaRoundDatabaseStep+",service,keep arn:td:1,dns" {
		t.Errorf("round 2 steps = %s; want no build, upload or service deploy", second.steps)
	}
	if !reflect.DeepEqual(second.out, first.out) {
		t.Errorf("round 2 returned %+v; want round 1's %+v", second.out, first.out)
	}
	want := "Backend preview: nothing it's built from changed since this preview's last deploy in this QA stage; keeping the running image " +
		entry.imageURI + " and running its preview migrate and seed commands\n"
	if !strings.Contains(second.logs, want) {
		t.Errorf("round 2 logs:\n%s\nwant %q", second.logs, want)
	}
	ecs := r.fake.keepEcs
	var commands []string
	for _, in := range ecs.runTaskInputs {
		commands = append(commands, in.Overrides.ContainerOverrides[0].Command...)
	}
	if !reflect.DeepEqual(commands, []string{"./migrate", testSeedCommand}) {
		t.Errorf("round 2 ran %v; want the migrate command, then the seed", commands)
	}
	for _, in := range ecs.describeTaskDefinitionInputs {
		if aws.ToString(in.TaskDefinition) != "arn:td:1" {
			t.Errorf("a command ran from %s; want round 1's task definition", aws.ToString(in.TaskDefinition))
		}
	}
	// Its output is read from the log streams of round 1's task definition.
	if !reflect.DeepEqual(r.fake.keptBuildIDs, []string{"task-preview-build-1"}) {
		t.Errorf("kept commands ran with build ids %v; want round 1's", r.fake.keptBuildIDs)
	}
	for _, in := range r.fake.keepLogs.inputs {
		if !strings.HasPrefix(aws.ToString(in.LogStreamName), "application/task-preview-build-1/") {
			t.Errorf("read the commands' output from %s", aws.ToString(in.LogStreamName))
		}
	}
	if got, _ := r.deploys.get(testWebPreviewID); got != entry {
		t.Errorf("a kept round changed the entry to %+v", got)
	}
}

func TestQARoundDeploysAChangedBackendPreviewInFull(t *testing.T) {
	inactive := &ecsTypes.Service{Status: aws.String("INACTIVE"), TaskDefinition: aws.String("arn:td:1")}
	for _, tc := range []struct {
		name string
		// before changes the fake before round 2; change, round 2's input.
		before  func(f *fakeWebPreviewSteps)
		change  func(in *agenttools.WebServicePreviewDeployInput, serviceDir string)
		failing bool // round 1 fails
		wantLog string
	}{
		{name: "a file in the build context", change: func(_ *agenttools.WebServicePreviewDeployInput, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "app.js"), []byte("v2\n"), 0o644); err != nil {
				panic(err)
			}
		}, wantLog: "what it's built from changed"},
		{name: "a wired origin", change: func(in *agenttools.WebServicePreviewDeployInput, _ string) {
			in.Settings.Variables["URL"] = "https://d999.cloudfront.net"
			in.WiredNames = []string{"URL"}
		}, wantLog: "what it's built from changed"},
		{name: "an environment variable", change: func(in *agenttools.WebServicePreviewDeployInput, _ string) {
			in.Settings.Variables["ZED"] = "changed"
		}, wantLog: "what it's built from changed"},
		{name: "a build secret value", change: func(in *agenttools.WebServicePreviewDeployInput, _ string) {
			in.Service.BuildSecrets = map[string]string{"NPM_TOKEN": "npm-2"}
		}, wantLog: "what it's built from changed"},
		{name: "the migrate command", change: func(in *agenttools.WebServicePreviewDeployInput, _ string) {
			in.Database.MigrateCommand = "./migrate --all"
		}, wantLog: "what it's built from changed"},
		{name: "the health check path", change: func(in *agenttools.WebServicePreviewDeployInput, _ string) {
			in.Service.HealthCheckPath = "/health"
		}, wantLog: "what it's built from changed"},
		{name: "a stack group this call created", before: func(f *fakeWebPreviewSteps) { f.stackCreated = true },
			wantLog: "its security group changed"},
		{name: "a redeployed preview database", before: func(f *fakeWebPreviewSteps) { f.databaseKept = false },
			wantLog: "its preview database was redeployed"},
		{name: "another task definition running (a fix run's deploy)", before: func(f *fakeWebPreviewSteps) {
			f.liveService = &ecsTypes.Service{Status: aws.String("ACTIVE"), TaskDefinition: aws.String("arn:td:99"),
				NetworkConfiguration: &ecsTypes.NetworkConfiguration{AwsvpcConfiguration: &ecsTypes.AwsVpcConfiguration{SecurityGroups: []string{"sg-pvsg"}}}}
		}, wantLog: "its service runs another task definition"},
		{name: "DescribeServices fails", before: func(f *fakeWebPreviewSteps) { f.liveServiceErr = errors.New("ThrottlingException") },
			wantLog: "Backend preview: deploying it in full: couldn't read its running service: ThrottlingException\n"},
		{name: "an INACTIVE service", before: func(f *fakeWebPreviewSteps) { f.liveService = inactive },
			wantLog: "Backend preview: deploying it in full: its service is INACTIVE\n"},
		{name: "round 1 failed", failing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newBackendRounds(t, newWebPreviewDeploys())
			if tc.failing {
				r.fake.fail = "deploy"
			}
			first := r.deploy(nil)
			if (first.err != nil) != tc.failing {
				t.Fatalf("round 1: %v", first.err)
			}
			r.fake.fail = ""
			r.fake.databaseKept = true
			if tc.before != nil {
				tc.before(r.fake)
			}
			second := r.deploy(tc.change)
			if second.err != nil {
				t.Fatal(second.err)
			}
			if !strings.Contains(second.steps, "build,upload,deploy,dns") || strings.Contains(second.steps, "keep") {
				t.Errorf("round 2 steps = %s; want a full deploy", second.steps)
			}
			if !strings.Contains(second.logs, tc.wantLog) || strings.Contains(second.logs, "nothing it's built from changed") {
				t.Errorf("round 2 logs:\n%s\nwant %q", second.logs, tc.wantLog)
			}
			if entry, ok := r.deploys.get(testWebPreviewID); !ok || entry.taskDefinitionArn != fmt.Sprintf("arn:td:%d", r.fake.deploys) {
				t.Errorf("after round 2 the entry is %+v, %v; want round 2's deploy", entry, ok)
			}
		})
	}
}

// The deploy_web_service_preview tool (no memo) deploys in full every time.
func TestToolDeploysAnUnchangedBackendPreviewEveryTime(t *testing.T) {
	r := newBackendRounds(t, nil)
	for i := 0; i < 2; i++ {
		r.fake.databaseKept = i > 0
		if got := r.deploy(nil); got.err != nil || got.steps != qaRoundDatabaseStep+",build,upload,deploy,dns" {
			t.Errorf("deploy %d: steps %s, %v", i+1, got.steps, got.err)
		}
	}
}

// The QA stage's rounds deploy with its one memo.
func TestRoundWebPreviewDepsHandTheStagesMemo(t *testing.T) {
	stage := &stackDeployer{webDeploys: newWebPreviewDeploys()}
	var got []*webPreviewDeploys
	stage.webPreviewDeps = func(record *agenttools.PreviewRecord, deploys *webPreviewDeploys) *agenttools.DeployWebServicePreviewDeps {
		got = append(got, deploys)
		return &agenttools.DeployWebServicePreviewDeps{Record: record}
	}
	for i := 0; i < 2; i++ {
		stage.roundWebPreviewDeps(&agenttools.DeployStaticSitePreviewDeps{})
	}
	if len(got) != 2 || got[0] != stage.webDeploys || got[1] != stage.webDeploys {
		t.Errorf("rounds got memos %v; want the stage's %p twice", got, stage.webDeploys)
	}
}

func TestBuildContextFingerprint(t *testing.T) {
	tree := func(t *testing.T, touched time.Time) string {
		root := filepath.Join(t.TempDir(), fmt.Sprintf("preview-build-%d", touched.Unix()))
		writeFile(t, filepath.Join(root, "Dockerfile"), "FROM scratch\n")
		writeFile(t, filepath.Join(root, "src/app.js"), "v1\n")
		if err := os.Symlink("src/app.js", filepath.Join(root, "main.js")); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"Dockerfile", "src/app.js", "src", "."} {
			if err := os.Chtimes(filepath.Join(root, p), touched, touched); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	sum := func(t *testing.T, root string) [sha256.Size]byte {
		h := sha256.New()
		if err := hashBuildContext(h, root); err != nil {
			t.Fatal(err)
		}
		var s [sha256.Size]byte
		copy(s[:], h.Sum(nil))
		return s
	}
	a := tree(t, time.Unix(1_700_000_000, 0))
	b := tree(t, time.Unix(1_800_000_000, 0))
	if sum(t, a) != sum(t, b) {
		t.Fatal("two copies of one tree, in different directories and touched at different times, hash differently")
	}
	for name, change := range map[string]func(root string) error{
		"a permission bit": func(root string) error { return os.Chmod(filepath.Join(root, "src/app.js"), 0o755) },
		"a symlink target": func(root string) error {
			os.Remove(filepath.Join(root, "main.js"))
			return os.Symlink("src/other.js", filepath.Join(root, "main.js"))
		},
		"a file's content": func(root string) error { return os.WriteFile(filepath.Join(root, "src/app.js"), []byte("v2\n"), 0o644) },
		"a new directory":  func(root string) error { return os.Mkdir(filepath.Join(root, "empty"), 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			c := tree(t, time.Unix(1_700_000_000, 0))
			if err := change(c); err != nil {
				t.Fatal(err)
			}
			if sum(t, c) == sum(t, a) {
				t.Errorf("changing %s didn't change the hash", name)
			}
		})
	}
}
