package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/deployment-io/deployment-runner-kit/enums/build_enums"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbTypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	agentmcp "github.com/deployment-io/deployment-runner/agent_mcp"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

const (
	testWebPreviewID = "64f0c0ffee0123456789abcd"
	testWebOrgID     = "6500000000000000000a1b2c"
)

func testWebPreviewInput(buildDir string) agenttools.WebServicePreviewDeployInput {
	return agenttools.WebServicePreviewDeployInput{
		PreviewID:     testWebPreviewID,
		ServiceKey:    "acme-api-services-api",
		BuildDir:      buildDir,
		RootDirectory: "services/api",
		Service: task_previews.WebServicePreviewSettingsV1{
			DeploymentName: "api", EnvironmentName: "production", Region: "us-east-1", RootDirectory: "services/api",
			DockerFilePath: "docker/Dockerfile.prod", DockerBuildArgs: []string{"A=prod-a", "API_KEY=prod-key", "URL=prod-url"},
			Port: 8080, HealthCheckPath: "/healthz", Cpu: "256", Memory: "512",
			PreDeployCommand: "./migrate", StartCommand: "./server",
		},
		Settings: task_previews.WebServicePreviewSettingsReplyV1{
			ConfigurationSet: true,
			Variables:        map[string]string{"ZED": "last", "API_KEY": "s3cret", "EMPTY": "", "URL": "https://x/?a=b"},
			Files:            []task_previews.PreviewFileV1{{Name: ".env", Contents: "A=b"}},
			Network: task_previews.WebServicePreviewNetworkV1{
				VpcID: "vpc-1", VpcCidr: "10.0.0.0/16", PublicSubnets: []string{"subnet-a", "subnet-b"},
				PrivateSubnets: []string{"subnet-c"}, EcsClusterArn: "arn:cluster", EcsTaskExecutionRoleArn: "arn:role",
			},
			NetworkReady:  true,
			NamespaceName: "previews-1b2c",
		},
		BuildLogs: io.Discard,
		Logs:      io.Discard,
	}
}

func testWebPreviewParametersInput(buildDir string) webPreviewParametersInput {
	return webPreviewParametersInput{
		OrganizationIDNamespace: "orgns",
		OrganizationIdFromJob:   testWebOrgID,
		Region:                  1,
		Now:                     time.Unix(1700000000, 0),
		Deploy:                  testWebPreviewInput(buildDir),
	}
}

func paramValue(t *testing.T, p map[string]interface{}, k parameters_enums.Key) interface{} {
	t.Helper()
	v, ok := p[mustKey(t, k)]
	if !ok {
		t.Fatalf("%s is missing", k)
	}
	return v
}

func TestBuildWebPreviewParametersKeysAndTypes(t *testing.T) {
	buildDir := "/tmp/orgns/task-preview-build-123"
	p, err := buildWebPreviewParameters(testWebPreviewParametersInput(buildDir))
	if err != nil {
		t.Fatal(err)
	}
	want := map[parameters_enums.Key]interface{}{
		parameters_enums.OrganizationIDNamespace: "orgns",
		parameters_enums.OrganizationIdFromJob:   testWebOrgID,
		parameters_enums.DeploymentID:            testWebPreviewID,
		parameters_enums.DeploymentName:          "pv-acme-api-services-api",
		parameters_enums.EnvironmentName:         "previews",
		parameters_enums.EnvironmentID:           testWebOrgID,
		parameters_enums.BuildID:                 "task-preview-build-123",
		parameters_enums.RepoDirectoryPath:       "/tmp/orgns/task-preview-build-123/services/api",
		parameters_enums.CommitHash:              "preview-1700000000",
		parameters_enums.DockerFilePath:          "docker/Dockerfile.prod",
		parameters_enums.DockerBuildArgs:         primitive.A{"API_KEY=s3cret", "URL=https://x/?a=b"},
		parameters_enums.Region:                  int64(1),
		parameters_enums.Port:                    int64(8080),
		parameters_enums.HealthCheckPath:         "/healthz",
		parameters_enums.Cpu:                     "256",
		parameters_enums.Memory:                  "512",
		parameters_enums.VpcID:                   "vpc-1",
		parameters_enums.VpcCidr:                 "10.0.0.0/16",
		parameters_enums.PublicSubnets:           primitive.A{"subnet-a", "subnet-b"},
		parameters_enums.PrivateSubnets:          primitive.A{"subnet-c"},
		parameters_enums.EcsClusterArn:           "arn:cluster",
		parameters_enums.EcsTaskExecutionRoleArn: "arn:role",
		parameters_enums.EnvironmentVariables:    "API_KEY=s3cret\nEMPTY=\nURL=https://x/?a=b\nZED=last\n",
	}
	for k, w := range want {
		got := paramValue(t, p, k)
		if reflect.TypeOf(got) != reflect.TypeOf(w) || !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %#v (%T), want %#v (%T)", k, got, got, w, w)
		}
	}
	if len(p) != len(want) {
		t.Errorf("the map has %d keys, want %d: %v", len(p), len(want), p)
	}
	// The types the commands read them with.
	if _, err := jobs.GetParameterValue[primitive.A](p, parameters_enums.PrivateSubnets); err != nil {
		t.Error(err)
	}
	if _, err := commandUtils.GetDockerBuildArgs(p); err != nil {
		t.Error(err)
	}
	if v, err := jobs.GetParameterValue[int64](p, parameters_enums.Region); err != nil || v != 1 {
		t.Errorf("Region = %d, %v", v, err)
	}
	if image, err := getDockerImageNameAndTag(p); err != nil || image != "orgns-"+testWebPreviewID+":preview-1700000000" {
		t.Errorf("image = %q, %v", image, err)
	}
	if env, err := decodeEnvironmentVariablesToKeyValueSlice(paramValue(t, p, parameters_enums.EnvironmentVariables).(string)); err != nil || len(env) != 4 ||
		aws.ToString(env[2].Name) != "URL" || aws.ToString(env[2].Value) != "https://x/?a=b" {
		t.Errorf("environment = %+v, %v", env, err)
	}
	for _, never := range []parameters_enums.Key{
		parameters_enums.TaskDefinitionArn, parameters_enums.IsPreview, parameters_enums.RestartOnly,
		parameters_enums.JobID, parameters_enums.PreDeployCommand,
		parameters_enums.IsPrivateRegistry, parameters_enums.SecretName, parameters_enums.RepoProviderToken,
		parameters_enums.IsPrivateService, parameters_enums.EcrRepositoryUri, parameters_enums.AlbSecurityGroupId,
		parameters_enums.LoadBalancerArn, parameters_enums.TargetGroupArn, parameters_enums.EcsServiceArn,
	} {
		if _, ok := p[mustKey(t, never)]; ok {
			t.Errorf("%s is set", never)
		}
	}
}

func TestBuildWebPreviewParametersOptionalValues(t *testing.T) {
	in := testWebPreviewParametersInput("/tmp/orgns/b")
	in.Deploy.Service.DockerFilePath = ""
	in.Deploy.Service.DockerBuildArgs = nil
	in.Deploy.Settings.ConfigurationSet = false
	in.Deploy.Settings.Variables = nil
	p, err := buildWebPreviewParameters(in)
	if err != nil {
		t.Fatal(err)
	}
	if paramValue(t, p, parameters_enums.DockerFilePath) != "Dockerfile" || paramValue(t, p, parameters_enums.EnvironmentVariables) != "" {
		t.Errorf("Dockerfile %v, environment %q", p[mustKey(t, parameters_enums.DockerFilePath)], p[mustKey(t, parameters_enums.EnvironmentVariables)])
	}
	if _, ok := p[mustKey(t, parameters_enums.DockerBuildArgs)]; ok {
		t.Error("DockerBuildArgs is set without build args")
	}
}

// A preview is built with the preview configuration's values under the production
// build args' names, never with production's values: the agent writes the Dockerfile.
func TestWebPreviewBuildArgs(t *testing.T) {
	variables := map[string]string{"API_KEY": "preview-key", "EMPTY": "", "URL": "https://x/?a=b"}
	for _, tt := range []struct {
		name       string
		production []string
		args, left []string
	}{
		{name: "none", production: nil},
		{name: "value from the preview configuration", production: []string{"API_KEY=prod-key"}, args: []string{"API_KEY=preview-key"}},
		{name: "empty preview value", production: []string{"EMPTY=prod"}, args: []string{"EMPTY="}},
		{name: "no preview variable", production: []string{"NPM_TOKEN=prod-token"}, left: []string{"NPM_TOKEN"}},
		{name: "preview value with =", production: []string{"URL=prod"}, args: []string{"URL=https://x/?a=b"}},
		{name: "name only", production: []string{"API_KEY"}, args: []string{"API_KEY=preview-key"}},
		{name: "duplicates and blanks", production: []string{"API_KEY=a", " API_KEY =b", "=c", ""}, args: []string{"API_KEY=preview-key"}},
		{name: "order kept", production: []string{"NPM_TOKEN=t", "EMPTY=e", "API_KEY=k"}, args: []string{"EMPTY=", "API_KEY=preview-key"}, left: []string{"NPM_TOKEN"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args, left := webPreviewBuildArgs(tt.production, variables)
			if !reflect.DeepEqual(args, tt.args) || !reflect.DeepEqual(left, tt.left) {
				t.Errorf("args %q, left %q; want %q, %q", args, left, tt.args, tt.left)
			}
			for _, a := range append(args, left...) {
				for _, prod := range []string{"prod-key", "prod-token", "prod"} {
					if strings.HasSuffix(a, "="+prod) || a == prod {
						t.Errorf("production value %q reached the preview: %q", prod, a)
					}
				}
			}
		})
	}
}

func TestBuildWebPreviewParametersReuseHandles(t *testing.T) {
	for _, tt := range []struct {
		name     string
		existing agenttools.PreviewState
		want     map[parameters_enums.Key]string
	}{
		{name: "first deploy"},
		{name: "all", existing: agenttools.PreviewState{
			EcrRepositoryUri: "1.dkr.ecr/r", AlbSecurityGroupId: "sg-1", LoadBalancerArn: "lb", TargetGroupArn: "tg",
			EcsServiceArn: "svc", ListenerArnPort80: "l80", LoadBalancerDns: "lb.dns", CloudFrontDistributionID: "E1",
		}, want: map[parameters_enums.Key]string{
			parameters_enums.EcrRepositoryUri: "1.dkr.ecr/r", parameters_enums.AlbSecurityGroupId: "sg-1",
			parameters_enums.LoadBalancerArn: "lb", parameters_enums.TargetGroupArn: "tg", parameters_enums.EcsServiceArn: "svc",
		}},
		{name: "load balancer without target group", existing: agenttools.PreviewState{LoadBalancerArn: "lb", EcsServiceArn: "svc"},
			want: map[parameters_enums.Key]string{parameters_enums.EcsServiceArn: "svc"}},
		{name: "target group without load balancer", existing: agenttools.PreviewState{TargetGroupArn: "tg"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := testWebPreviewParametersInput("/tmp/orgns/b")
			in.Deploy.Existing = tt.existing
			p, err := buildWebPreviewParameters(in)
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range []parameters_enums.Key{parameters_enums.EcrRepositoryUri, parameters_enums.AlbSecurityGroupId,
				parameters_enums.LoadBalancerArn, parameters_enums.TargetGroupArn, parameters_enums.EcsServiceArn} {
				got, ok := p[mustKey(t, k)]
				w, wantOK := tt.want[k]
				if ok != wantOK || ok && got != w {
					t.Errorf("%s = %v (set %v), want %q (set %v)", k, got, ok, w, wantOK)
				}
			}
		})
	}
}

func TestBuildWebPreviewParametersFreshMapEachTime(t *testing.T) {
	in := testWebPreviewParametersInput("/tmp/orgns/b")
	a, err := buildWebPreviewParameters(in)
	if err != nil {
		t.Fatal(err)
	}
	jobs.SetParameterValue(a, parameters_enums.EcrRepositoryUri, "set by a command")
	b, err := buildWebPreviewParameters(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := b[mustKey(t, parameters_enums.EcrRepositoryUri)]; ok {
		t.Error("a second map carries what a command wrote into the first")
	}
	if len(in.Deploy.Service.DockerBuildArgs) != 3 || in.Deploy.Settings.Variables["API_KEY"] != "s3cret" {
		t.Error("building the map changed its input")
	}
}

func TestBuildWebPreviewParametersRefusesLineBreak(t *testing.T) {
	in := testWebPreviewParametersInput("/tmp/orgns/b")
	in.Deploy.Settings.Variables = map[string]string{"OK": "fine", "PRIVATE_KEY": "-----BEGIN\nsecretvalue"}
	p, err := buildWebPreviewParameters(in)
	want := "Preview configuration variable PRIVATE_KEY contains a line break; backend previews can't pass it."
	if err == nil || err.Error() != want || p != nil {
		t.Fatalf("got %v, %v; want %q", p, err, want)
	}
	if strings.Contains(err.Error(), "secretvalue") || strings.Contains(err.Error(), "BEGIN") {
		t.Error("the refusal shows the value")
	}
}

func TestWebPreviewDeploymentNameAndAlias(t *testing.T) {
	for key, want := range map[string]string{
		"acme-api":    "pv-acme-api",
		"Acme_API.v2": "pv-acme-api-v2",
		"acme-a-very-long-repository-name-services-api-gateway": "pv-acme-a-very-long-repository-name-serv",
	} {
		got := webPreviewDeploymentName(key)
		if got != want || len(got) > 40 {
			t.Errorf("webPreviewDeploymentName(%q) = %q (%d), want %q", key, got, len(got), want)
		}
		in := testWebPreviewParametersInput("/tmp/orgns/b")
		in.Deploy.ServiceKey = key
		p, err := buildWebPreviewParameters(in)
		if err != nil {
			t.Fatal(err)
		}
		alias, err := getInternalDnsName(p)
		if err != nil || alias != want+"-abcd" || len(alias) > 45 {
			t.Errorf("alias = %q, %v; want %q", alias, err, want+"-abcd")
		}
	}
}

func TestBuildWebPreviewParametersChecksTheNamespace(t *testing.T) {
	in := testWebPreviewParametersInput("/tmp/orgns/b")
	p, err := buildWebPreviewParameters(in)
	if err != nil {
		t.Fatal(err)
	}
	if ns, err := getNamespaceName(p); err != nil || ns != "previews-1b2c" {
		t.Errorf("namespace = %q, %v", ns, err)
	}
	in.Deploy.Settings.NamespaceName = "previews-zzzz"
	_, err = buildWebPreviewParameters(in)
	if err == nil || err.Error() != "The preview namespace doesn't match the server's (previews-1b2c vs previews-zzzz)." {
		t.Errorf("got %v", err)
	}
}

// fakeWebPreviewSteps records the steps a deploy runs.
type fakeWebPreviewSteps struct {
	mu    sync.Mutex
	calls []string
	logs  map[string]io.Writer
	fail  string // the step that fails
	seen  []map[string]interface{}
	// stackCreated says the stack group is new to this deploy; stackErr fails it.
	stackCreated bool
	stackErr     error
	// seeds are the seeds the deploy step was given; seedOutcome is the outcome
	// it records.
	seeds       []*previewSeedRun
	seedOutcome agenttools.PreviewSeedOutcome
	// deploys counts the deploy step's runs; each registers the task definition
	// arn:td:<its run>.
	deploys int
	// liveService is what the service step reads (nil: the preview's service,
	// ACTIVE, on the last deploy's task definition in the stack group);
	// liveServiceErr fails it.
	liveService    *ecsTypes.Service
	liveServiceErr error
	// keepEcs and keepLogs run the keep step's commands; keptBuildIDs are the
	// BuildIDs it was given.
	keepEcs      *fakePreDeployEcs
	keepLogs     *fakePreDeployLogs
	keptBuildIDs []string
	// databaseKept is what the database's keep check reports; databaseDeploys
	// counts its deploys.
	databaseKept    bool
	databaseDeploys int
	// loadBalancers counts the load balancer step's runs; loadBalancerErr fails
	// it, and loadBalancerDNS is what it reports ready.
	loadBalancers   int
	loadBalancerErr error
	loadBalancerDNS string
	// hook, when set, is called as each step ("database deploy", "build",
	// "upload", "loadBalancer", "deploy") starts, outside the fake's lock; the
	// func it returns, once the step has ended.
	hook func(name string) func()
}

// startHook calls f.hook for the step name, returning what to call when it ends.
func (f *fakeWebPreviewSteps) startHook(name string) func() {
	if f.hook == nil {
		return func() {}
	}
	return f.hook(name)
}

func (f *fakeWebPreviewSteps) step(name string) webPreviewStep {
	return func(p map[string]interface{}, logs io.Writer) (map[string]interface{}, error) {
		defer f.startHook(name)()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, name)
		f.logs[name] = logs
		f.seen = append(f.seen, p)
		if name == "upload" {
			jobs.SetParameterValue(p, parameters_enums.EcrRepositoryUri, "1.dkr.ecr/r")
			tag, _ := jobs.GetParameterValue[string](p, parameters_enums.CommitHash)
			jobs.SetParameterValue(p, parameters_enums.DockerRepositoryUriWithTag, "1.dkr.ecr/r:"+tag)
		}
		if name == "deploy" {
			f.deploys++
			jobs.SetParameterValue(p, parameters_enums.TaskDefinitionArn, fmt.Sprintf("arn:td:%d", f.deploys))
		}
		if f.fail == name {
			return p, errors.New(name + " broke")
		}
		return p, nil
	}
}

// deployStep is step("deploy"), recording the seed it was given; seedOutcome is
// what it records as the seed's outcome.
func (f *fakeWebPreviewSteps) deployStep() webPreviewDeployStep {
	step := f.step("deploy")
	return func(p map[string]interface{}, logs io.Writer, seed *previewSeedRun) (map[string]interface{}, error) {
		f.mu.Lock()
		f.seeds = append(f.seeds, seed)
		if seed != nil {
			seed.outcome = f.seedOutcome
		}
		f.mu.Unlock()
		return step(p, logs)
	}
}

// loadBalancerStep is the load balancer step: it sets the load balancer's ids
// and reports f.loadBalancerDNS ready, without recording a call (it runs beside
// the build).
func (f *fakeWebPreviewSteps) loadBalancerStep() func(map[string]interface{}, io.Writer, func(string)) (map[string]interface{}, error) {
	return func(p map[string]interface{}, logs io.Writer, ready func(string)) (map[string]interface{}, error) {
		defer f.startHook("loadBalancer")()
		f.mu.Lock()
		f.loadBalancers++
		f.logs["loadBalancer"] = logs
		dns, err := f.loadBalancerDNS, f.loadBalancerErr
		f.mu.Unlock()
		if ready != nil && dns != "" {
			ready(dns)
		}
		if err != nil {
			return p, err
		}
		jobs.SetParameterValue(p, parameters_enums.AlbSecurityGroupId, "sg-alb")
		jobs.SetParameterValue(p, parameters_enums.LoadBalancerArn, "arn:lb")
		jobs.SetParameterValue(p, parameters_enums.TargetGroupArn, "arn:tg")
		return p, nil
	}
}

func (f *fakeWebPreviewSteps) steps() webPreviewSteps {
	f.logs = map[string]io.Writer{}
	return webPreviewSteps{
		build: f.step("build"), upload: f.step("upload"), deploy: f.deployStep(),
		loadBalancer: f.loadBalancerStep(),
		stack: func(taskID string, _ map[string]interface{}, _ agenttools.WebServicePreviewDeployInput, port int64) (string, bool, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, fmt.Sprintf("stack %s %d", taskID, port))
			if f.stackErr != nil {
				return "", false, f.stackErr
			}
			return "sg-pvsg", f.stackCreated, nil
		},
		removeStack: func(_ map[string]interface{}, groupID string, _ io.Writer) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, "removeStack "+groupID)
		},
		loadBalancerDNS: func(p map[string]interface{}) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, "dns")
			if uri, _ := jobs.GetParameterValue[string](p, parameters_enums.EcrRepositoryUri); uri != "1.dkr.ecr/r" {
				return "", errors.New("the map the steps wrote into didn't reach the lookup")
			}
			return "alb-x.elb.amazonaws.com", nil
		},
		service: func(map[string]interface{}) (*ecsTypes.Service, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, "service")
			if f.liveService != nil || f.liveServiceErr != nil {
				return f.liveService, f.liveServiceErr
			}
			return &ecsTypes.Service{Status: aws.String("ACTIVE"), TaskDefinition: aws.String(fmt.Sprintf("arn:td:%d", f.deploys)),
				NetworkConfiguration: &ecsTypes.NetworkConfiguration{AwsvpcConfiguration: &ecsTypes.AwsVpcConfiguration{SecurityGroups: []string{"sg-pvsg"}}}}, nil
		},
		keep: func(p map[string]interface{}, taskDefinitionArn string, logs io.Writer, seed *previewSeedRun) error {
			f.mu.Lock()
			f.calls = append(f.calls, "keep "+taskDefinitionArn)
			buildID, _ := jobs.GetParameterValue[string](p, parameters_enums.BuildID)
			f.keptBuildIDs = append(f.keptBuildIDs, buildID)
			f.mu.Unlock()
			if f.keepLogs == nil {
				f.keepLogs = &fakePreDeployLogs{}
			}
			return runPreDeployCommands(p, f.keepEcs, f.keepLogs, testClusterArn, taskDefinitionArn, logs,
				ecsServiceDeployOptions{previewStack: true, previewSeed: seed})
		},
	}
}

// webPreviewBuildDir is a build copy at /tmp/<org>/<task>-preview-build-1 holding the
// service's Dockerfile, and that org.
func webPreviewBuildDir(t *testing.T) (buildDir, org string) {
	t.Helper()
	orgDir, err := os.MkdirTemp("/tmp", "org")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(orgDir) })
	buildDir = filepath.Join(orgDir, "task-preview-build-1")
	if err := os.MkdirAll(filepath.Join(buildDir, "services/api/docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "services/api/docker/Dockerfile.prod"), []byte("FROM scratch"), 0o644); err != nil {
		t.Fatal(err)
	}
	return buildDir, filepath.Base(orgDir)
}

func testWebPreviewDeployer(org string, steps webPreviewSteps) webPreviewDeployer {
	return webPreviewDeployer{organizationIDNamespace: org, organizationIdFromJob: testWebOrgID, region: 1, taskID: "task-1", steps: steps}
}

func TestWebPreviewDeployRunsProductionStepsInOrder(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{}
	in := testWebPreviewInput(buildDir)
	var buildLogs, logs bytes.Buffer
	in.BuildLogs, in.Logs = &buildLogs, &logs
	out, err := testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), in)
	if err != nil || out.LoadBalancerDNS != "alb-x.elb.amazonaws.com" {
		t.Fatalf("got %+v, %v", out, err)
	}
	if got := strings.Join(fake.calls, ","); got != "stack task-1 0,build,upload,deploy,dns" {
		t.Errorf("steps = %s", got)
	}
	for name, want := range map[string]*bytes.Buffer{"build": &buildLogs, "upload": &logs, "loadBalancer": &logs, "deploy": &logs} {
		before := want.Len()
		io.WriteString(fake.logs[name], name+" wrote\n")
		if want.Len() == before || (want == &buildLogs) == strings.Contains(logs.String(), name+" wrote") {
			t.Errorf("the %s step's log reaches the wrong buffer", name)
		}
	}
	if fake.loadBalancers != 1 {
		t.Errorf("the load balancer step ran %d times", fake.loadBalancers)
	}
	if reflect.ValueOf(fake.seen[0]).Pointer() != reflect.ValueOf(fake.seen[2]).Pointer() {
		t.Error("the deploy step didn't get the image's map")
	}
	if dir, err := commandUtils.GetRepositoryDirectoryPath(fake.seen[0]); err != nil || dir != buildDir {
		t.Errorf("MarkDeploymentDone would remove %q (%v), want the build copy %s", dir, err, buildDir)
	}
	if b, err := os.ReadFile(filepath.Join(buildDir, "services/api/.env")); err != nil || string(b) != "A=b" {
		t.Errorf("secret file = %q, %v", b, err)
	}
}

// The names of build args left out go to the Step log only (BuildLogs), never a
// value and never the deploy log the agent's log tail is cut from.
func TestWebPreviewDeployLogsLeftOutBuildArgNames(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{}
	in := testWebPreviewInput(buildDir)
	var buildLogs, logs bytes.Buffer
	in.BuildLogs, in.Logs = &buildLogs, &logs
	if _, err := testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	want := "Backend preview: build args left out, with no usable Preview configuration variable of the same name: A\n"
	if !strings.Contains(buildLogs.String(), want) {
		t.Errorf("build log %q, want it to contain %q", buildLogs.String(), want)
	}
	for _, out := range []string{buildLogs.String(), logs.String()} {
		if strings.Contains(out, "prod-") {
			t.Errorf("a production value was logged: %q", out)
		}
	}
	if strings.Contains(logs.String(), "build args left out") {
		t.Error("the left-out names reached the deploy log")
	}
	args, err := commandUtils.GetDockerBuildArgs(fake.seen[0])
	if err != nil || len(args) != 2 || args["API_KEY"] == nil || *args["API_KEY"] != "s3cret" ||
		args["URL"] == nil || *args["URL"] != "https://x/?a=b" {
		t.Errorf("the build got %v (%v), want only API_KEY and URL from the preview configuration", args, err)
	}
}

func TestWebPreviewDeployRefusesBeforeAnyStep(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	for _, tt := range []struct {
		name    string
		change  func(*agenttools.WebServicePreviewDeployInput, *webPreviewDeployer)
		wantErr string
	}{
		{name: "build dir that would resolve elsewhere", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			in.BuildDir = filepath.Join(t.TempDir(), "task-preview-build-1")
		}, wantErr: "isn't where its deploy would clean up"},
		{name: "another org's directory", change: func(_ *agenttools.WebServicePreviewDeployInput, d *webPreviewDeployer) {
			d.organizationIDNamespace = "other"
		}, wantErr: "isn't where its deploy would clean up"},
		{name: "no Dockerfile", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			in.Service.DockerFilePath = "Dockerfile"
		}, wantErr: `api's Dockerfile Dockerfile isn't in its root directory "services/api"`},
		{name: "Dockerfile outside the root directory", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			if err := os.WriteFile(filepath.Join(buildDir, "services/Dockerfile"), []byte("FROM scratch"), 0o644); err != nil {
				t.Fatal(err)
			}
			in.Service.DockerFilePath = "../Dockerfile"
		}, wantErr: `api's Dockerfile ../Dockerfile isn't in its root directory "services/api"`},
		{name: "Dockerfile symlinked out of the root directory", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile.outside"), []byte("FROM scratch"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("../../Dockerfile.outside", filepath.Join(buildDir, "services/api/Dockerfile.link")); err != nil && !os.IsExist(err) {
				t.Fatal(err)
			}
			in.Service.DockerFilePath = "Dockerfile.link"
		}, wantErr: `api's Dockerfile Dockerfile.link isn't in its root directory "services/api"`},
		{name: "line break", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			in.Settings.Variables = map[string]string{"K": "a\nb"}
		}, wantErr: "Preview configuration variable K contains a line break"},
		{name: "namespace", change: func(in *agenttools.WebServicePreviewDeployInput, _ *webPreviewDeployer) {
			in.Settings.NamespaceName = "previews-other"
		}, wantErr: "The preview namespace doesn't match the server's"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeWebPreviewSteps{}
			d := testWebPreviewDeployer(org, fake.steps())
			in := testWebPreviewInput(buildDir)
			tt.change(&in, &d)
			_, err := d.deploy(context.Background(), in)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.HasPrefix(err.Error(), "The backend preview's deploy failed") {
				t.Fatalf("got %v, want the refusal %q", err, tt.wantErr)
			}
			if len(fake.calls) != 0 {
				t.Errorf("steps ran: %v", fake.calls)
			}
			if _, err := os.Stat(filepath.Join(buildDir, "services/api/.env")); !os.IsNotExist(err) {
				t.Error("secret files were written before the refusal")
			}
		})
	}
	if _, err := os.Stat(buildDir); err != nil {
		t.Errorf("a refusal touched the build copy: %v", err)
	}
}

func TestWebPreviewDeployStepFailure(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{fail: "upload"}
	_, err := testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), testWebPreviewInput(buildDir))
	if err == nil || err.Error() != "The backend preview's deploy failed: upload broke" {
		t.Fatalf("got %v", err)
	}
	if got := strings.Join(fake.calls, ","); got != "stack task-1 0,build,upload" {
		t.Errorf("steps = %s", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fake = &fakeWebPreviewSteps{}
	if _, err := testWebPreviewDeployer(org, fake.steps()).deploy(ctx, testWebPreviewInput(buildDir)); err == nil || len(fake.calls) != 0 {
		t.Errorf("a cancelled deploy: %v, steps %v", err, fake.calls)
	}
}

type fakeELB struct {
	names [][]string
}

func (f *fakeELB) DescribeLoadBalancers(_ context.Context, in *elasticloadbalancingv2.DescribeLoadBalancersInput, _ ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DescribeLoadBalancersOutput, error) {
	f.names = append(f.names, in.Names)
	return &elasticloadbalancingv2.DescribeLoadBalancersOutput{LoadBalancers: []elbTypes.LoadBalancer{{
		LoadBalancerName: aws.String(in.Names[0]), DNSName: aws.String(in.Names[0] + "-1.us-east-1.elb.amazonaws.com"),
	}}}, nil
}

func TestDescribeLoadBalancerDNSByName(t *testing.T) {
	for name, existing := range map[string]agenttools.PreviewState{
		"create": {},
		"reuse":  {LoadBalancerArn: "arn:lb", TargetGroupArn: "arn:tg", LoadBalancerDns: "stale.example"},
	} {
		in := testWebPreviewParametersInput("/tmp/orgns/b")
		in.Deploy.Existing = existing
		p, err := buildWebPreviewParameters(in)
		if err != nil {
			t.Fatal(err)
		}
		elb := &fakeELB{}
		dns, err := describeLoadBalancerDNS(elb, p)
		if err != nil || dns != "alb-"+testWebPreviewID+"-1.us-east-1.elb.amazonaws.com" {
			t.Errorf("%s: dns = %q, %v", name, dns, err)
		}
		if len(elb.names) != 1 || !reflect.DeepEqual(elb.names[0], []string{"alb-" + testWebPreviewID}) {
			t.Errorf("%s: described %v", name, elb.names)
		}
	}
}

// The deploy step gets the input's seed, and its outcome comes back on the output.
func TestWebPreviewDeployPassesTheSeed(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{seedOutcome: agenttools.PreviewSeedFailed}
	in := testWebPreviewInput(buildDir)
	in.Seed = &agenttools.WebServicePreviewSeed{Command: "npm run seed", Users: []agenttools.PreviewTestUser{{Role: "owner"}}}
	out, err := testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.seeds) != 1 || fake.seeds[0] == nil || !reflect.DeepEqual(fake.seeds[0].seed, *in.Seed) {
		t.Errorf("the deploy step got seeds %+v; want the input's", fake.seeds)
	}
	if out.Seed != agenttools.PreviewSeedFailed {
		t.Errorf("output seed = %v; want the deploy's outcome", out.Seed)
	}

	fake = &fakeWebPreviewSteps{}
	out, err = testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), testWebPreviewInput(buildDir))
	if err != nil || len(fake.seeds) != 1 || fake.seeds[0] != nil || out.Seed != agenttools.PreviewSeedNotRun {
		t.Errorf("no seed: seeds %+v, output %+v, %v", fake.seeds, out, err)
	}
}

// --- the skip-wait option -----------------------------------------------------

func TestWebServiceDeployEntryPointsOptions(t *testing.T) {
	original := runAwsWebServiceDeploy
	t.Cleanup(func() { runAwsWebServiceDeploy = original })
	var got []ecsServiceDeployOptions
	runAwsWebServiceDeploy = func(p map[string]interface{}, _ io.Writer, opts ecsServiceDeployOptions) (map[string]interface{}, error) {
		got = append(got, opts)
		return p, nil
	}
	if _, err := (&DeployAwsWebService{}).Run(map[string]interface{}{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := deployAwsWebServicePreview(map[string]interface{}{}, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	seed := &previewSeedRun{}
	if _, err := deployAwsWebServicePreview(map[string]interface{}{}, io.Discard, seed); err != nil {
		t.Fatal(err)
	}
	want := []ecsServiceDeployOptions{{}, {skipServiceStableWait: true, previewStack: true, noCircuitBreaker: true, previewLoadBalancerReady: true},
		{skipServiceStableWait: true, previewStack: true, noCircuitBreaker: true, previewSeed: seed, previewLoadBalancerReady: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("options = %+v, want production waiting in the default group and the preview not waiting, in its stack group", got)
	}
	// And the options reach the service steps.
	steps := &fakeServiceSteps{shouldUpdate: true, preDeployEcsClient: &fakePreDeployEcs{}}
	stubServiceSteps(t, steps)
	if err := deployEcsServiceAfterPreDeploy(preDeployParameters(""), nil, &fakePreDeployLogs{},
		testClusterArn, "", testTaskDefinitionArn, io.Discard, ecsServiceDeployOptions{skipServiceStableWait: true}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(steps.opts, []ecsServiceDeployOptions{{skipServiceStableWait: true}, {skipServiceStableWait: true}}) {
		t.Errorf("service steps got %+v", steps.opts)
	}
}

// fakeEcsHTTP answers ECS's JSON API: UpdateService and DescribeServices.
type fakeEcsHTTP struct{}

func (fakeEcsHTTP) Do(req *http.Request) (*http.Response, error) {
	body := `{}`
	if strings.HasSuffix(req.Header.Get("X-Amz-Target"), ".DescribeServices") {
		body = `{"services":[{"serviceArn":"arn:aws:ecs:us-east-1:1:service/c/es-x"}]}`
	}
	if strings.HasSuffix(req.Header.Get("X-Amz-Target"), ".UpdateService") {
		body = `{"service":{"serviceArn":"arn:aws:ecs:us-east-1:1:service/c/es-x","deployments":[{"id":"ecs-svc/1","status":"PRIMARY"}]}}`
	}
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/x-amz-json-1.1"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestUpdateEcsServiceWaitsOnlyWithoutSkip(t *testing.T) {
	original := waitForEcsDeployment
	t.Cleanup(func() { waitForEcsDeployment = original })
	waits := 0
	waitForEcsDeployment = func(_ ecsServiceAPI, _ *ecs.DescribeServicesInput, deploymentID string, _ io.Writer) error {
		waits++
		if deploymentID != "ecs-svc/1" {
			t.Errorf("waited on deployment %q; want UpdateService's PRIMARY ecs-svc/1", deploymentID)
		}
		return nil
	}
	client := ecs.New(ecs.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, HTTPClient: fakeEcsHTTP{}})
	p := map[string]interface{}{}
	jobs.SetParameterValue(p, parameters_enums.DeploymentID, "x")

	if err := updateEcsService(p, client, "arn:cluster", "arn:td", io.Discard, ecsServiceDeployOptions{}); err != nil {
		t.Fatal(err)
	}
	if waits != 1 {
		t.Errorf("production update waited %d times, want 1", waits)
	}
	if err := updateEcsService(p, client, "arn:cluster", "arn:td", io.Discard, ecsServiceDeployOptions{skipServiceStableWait: true}); err != nil {
		t.Fatal(err)
	}
	if waits != 1 {
		t.Errorf("the preview's update waited (%d waits)", waits)
	}
	// An existing service from a prior deploy: createEcsServiceIfNeeded hands over
	// to the update without creating (or waiting) at all.
	jobs.SetParameterValue(p, parameters_enums.EcsServiceArn, "arn:svc")
	arn, update, err := createEcsServiceIfNeeded(p, client, "arn:cluster", "arn:tg", "arn:td", io.Discard, ecsServiceDeployOptions{skipServiceStableWait: true})
	if err != nil || arn != "arn:svc" || !update || waits != 1 {
		t.Errorf("got %q, %v, %v (waits %d)", arn, update, err, waits)
	}
}

// --- the store ----------------------------------------------------------------

func TestPreviewStoreMapsWebFields(t *testing.T) {
	reply := task_previews.EnsureTaskPreviewReplyV1{
		PreviewID: "p", ExistingDistID: "E1", ExistingDomain: "d1.cloudfront.net", DeploymentName: "task-preview-t-api",
		EcrRepositoryUri: "ecr", AlbSecurityGroupId: "sg", TargetGroupArn: "tg", ListenerArnPort80: "l80",
		LoadBalancerArn: "lb", LoadBalancerDns: "lb.dns", EcsServiceArn: "svc",
	}
	want := agenttools.PreviewState{
		CloudFrontDistributionID: "E1", CloudFrontDomainName: "d1.cloudfront.net", DeploymentName: "task-preview-t-api",
		EcrRepositoryUri: "ecr", AlbSecurityGroupId: "sg", TargetGroupArn: "tg", ListenerArnPort80: "l80",
		LoadBalancerArn: "lb", LoadBalancerDns: "lb.dns", EcsServiceArn: "svc",
	}
	if got := previewStateFromReply(reply); got != want {
		t.Errorf("state = %+v\nwant %+v", got, want)
	}
	dto := previewUpdateDto("p", agenttools.PreviewState{CloudFrontDistributionID: "E1", CloudFrontDistributionArn: "arn:E1", CloudFrontDomainName: "d1", EcsServiceArn: "svc"})
	if dto.ID != "p" || dto.CloudfrontDistributionID != "E1" || dto.CloudfrontDistributionArn != "arn:E1" ||
		dto.CloudfrontDistributionDomainName != "d1" || dto.EcsServiceArn != "svc" || dto.LoadBalancerArn != "" ||
		dto.Status != build_enums.Success {
		t.Errorf("dto = %+v", dto)
	}
	// Saved while the deploy runs: the status is left as it is.
	if dto := previewUpdateDto("p", agenttools.PreviewState{CloudFrontDistributionID: "E1", KeepStatus: true}); dto.Status != 0 || dto.CloudfrontDistributionID != "E1" {
		t.Errorf("dto = %+v; want the distribution without a status", dto)
	}
	deps := buildWebServicePreviewDeps(commandUtils.TaskJobContext{OrganizationID: "o", TaskID: "t"}, webPreviewJobParameters(t), t.TempDir(), io.Discard, nil)
	if store := deps.Store.(taskPreviewStore); store.serviceType != task_previews.ServiceTypeWebService {
		t.Errorf("the web store is bound to %q", store.serviceType)
	}
	// The preview database is a private service of the Task.
	if store := deps.DatabaseStore.(taskPreviewStore); store.serviceType != task_previews.ServiceTypePrivateService || store.taskID != "t" || store.orgID != "o" {
		t.Errorf("the database store is %+v", store)
	}
}

// --- registration ---------------------------------------------------------------

func webPreviewJobParameters(t *testing.T) map[string]interface{} {
	t.Helper()
	p := map[string]interface{}{}
	jobs.SetParameterValue(p, parameters_enums.OrganizationIDNamespace, "orgns")
	jobs.SetParameterValue(p, parameters_enums.OrganizationIdFromJob, testWebOrgID)
	return p
}

func toolNames(spec agentboxSpawnSpec) string {
	srv := agentmcp.New("test", "0")
	tools := registerAgentTools(srv, spec)
	defer tools.stop()
	return strings.Join(srv.ToolNames(), ",")
}

func TestWebServicePreviewToolRegistration(t *testing.T) {
	workDir := t.TempDir()
	ctx := commandUtils.TaskJobContext{OrganizationID: "o", TaskID: "t"}
	tools := buildImplementPreviewTools(ctx, webPreviewJobParameters(t), workDir, io.Discard)
	if tools.web == nil || tools.web.Record != tools.static.Record || tools.web.Deploy == nil {
		t.Fatalf("web deps = %+v, want them sharing the static deps' record", tools.web)
	}

	implement := implementSpawnSpec("img", workDir, "cache", nil, tools)
	fix := (&reviewStage{ctx: ctx}).fixSpawnSpec("img", workDir, nil, tools)
	for name, spec := range map[string]agentboxSpawnSpec{"implement": implement, "fix": fix} {
		if got := toolNames(spec); !strings.Contains(got, "deploy_static_site_preview") || !strings.Contains(got, "deploy_web_service_preview") {
			t.Errorf("%s run tools = %s", name, got)
		}
	}

	stage, qaWorkDir := changedQAStage(t, nil)
	qa := stage.qaSpawnSpec(1, "img", qaRoundDirPath(qaWorkDir, 1), nil, buildStaticSitePreviewDeps(stage.ctx, stage.parameters, qaWorkDir, io.Discard))
	production := agentboxSpawnSpec{productionTools: &productionQATools{record: productionQARecord(productionTestTargets)}}
	for name, spec := range map[string]agentboxSpawnSpec{"QA round": qa, "production QA": production} {
		if got := toolNames(spec); strings.Contains(got, "deploy_web_service_preview") {
			t.Errorf("%s tools = %s", name, got)
		}
	}
	// The QA stage builds the web deps to deploy backends itself, but never
	// hands them to a QA round's spawn; production QA doesn't build them at all.
	if qa.webPreviewDeps != nil {
		t.Error("a QA round's spawn carries the web deps")
	}
	src, err := os.ReadFile("run_qa_stage_round.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "webPreviewDeps:") || strings.Contains(string(src), "buildImplementPreviewTools") {
		t.Error("run_qa_stage_round.go puts the web deps on a spawn")
	}
	src, err = os.ReadFile("run_production_qa.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"webPreviewDeps", "buildImplementPreviewTools", "buildWebServicePreviewDeps"} {
		if strings.Contains(string(src), name) {
			t.Errorf("run_production_qa.go uses %s", name)
		}
	}
}

// --- saving the preview's test users ------------------------------------------------

// seededBackends deploys, through agenttools' own plan and deploy, the backend
// previews of repositories whose Dockerfile is at their root, each with the
// roles admin and viewer and a seed command. A repository's preview id is
// ids[its name] (none: EnsurePreview fails), its seed ends as seeds[name] and
// deployErr[name] fails its deploy.
type seededBackends struct {
	ids       map[string]string
	seeds     map[string]agenttools.PreviewSeedOutcome
	deployErr map[string]error
}

// byKey is m's value of the repository the preview service key is of.
func byKey[V any](m map[string]V, key string) (V, bool) {
	for name, v := range m {
		if strings.HasPrefix(key, name+"-") {
			return v, true
		}
	}
	var zero V
	return zero, false
}

type seededBackendsStore struct{ b seededBackends }

func (s seededBackendsStore) EnsurePreview(serviceName, _ string) (string, agenttools.PreviewState, error) {
	if id, ok := byKey(s.b.ids, serviceName); ok {
		return id, agenttools.PreviewState{}, nil
	}
	return "", agenttools.PreviewState{}, errors.New("deployment-server unavailable")
}

func (seededBackendsStore) SavePreview(string, agenttools.PreviewState) {}

// deps are the backends' deploy deps over workDir, holding names' repositories
// in that order, and the Task's entries.
func (b seededBackends) deps(t *testing.T, workDir string, names []string, logs io.Writer) (*agenttools.DeployWebServicePreviewDeps, []tasks.RepositoryEntry) {
	t.Helper()
	var entries []tasks.RepositoryEntry
	for i, name := range names {
		writeFile(t, filepath.Join(workDir, fmt.Sprintf("%d-%s", i, name), "Dockerfile"), "FROM scratch\n")
		entries = append(entries, tasks.RepositoryEntry{Name: name, CloneURL: "https://github.com/acme/" + name + ".git"})
	}
	service := task_previews.WebServicePreviewSettingsV1{DeploymentName: "api", EnvironmentName: "production", Region: "us-east-1",
		Port: 8080, HealthCheckPath: "/healthz", Cpu: "256", Memory: "512", PreviewSeedCommand: "npm run seed",
		PreviewRoles: []task_previews.PreviewRoleV1{{Name: "viewer"}, {Name: "admin"}}}
	return &agenttools.DeployWebServicePreviewDeps{
		Region: "us-east-1", WorkDirHost: workDir, LogsWriter: logs,
		Store:        seededBackendsStore{b},
		Record:       agenttools.NewPreviewRecord(nil, io.Discard),
		Repositories: entries,
		Settings: func(string) (task_previews.WebServicePreviewSettingsReplyV1, error) {
			return task_previews.WebServicePreviewSettingsReplyV1{Services: []task_previews.WebServicePreviewSettingsV1{service}, NetworkReady: true}, nil
		},
		Deploy: func(_ context.Context, in agenttools.WebServicePreviewDeployInput) (agenttools.WebServicePreviewDeployOutput, error) {
			if err, _ := byKey(b.deployErr, in.ServiceKey); err != nil {
				return agenttools.WebServicePreviewDeployOutput{}, err
			}
			seed, _ := byKey(b.seeds, in.ServiceKey)
			return agenttools.WebServicePreviewDeployOutput{LoadBalancerDNS: "alb.elb.amazonaws.com", Seed: seed}, nil
		},
		BuildCloudFront: func() (agenttools.WebPreviewCloudFront, error) { return &fakeQACloudFront{}, nil },
	}, entries
}

// recordedSends are the SaveTestUsersV1 calls a test's send got.
type recordedSends struct {
	mu    sync.Mutex
	calls []task_previews.SaveTestUsersArgsV1
	orgs  []string
	err   error
}

func (r *recordedSends) send(organizationID string, args task_previews.SaveTestUsersArgsV1, timeout time.Duration) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if timeout <= 0 {
		return errors.New("no deadline")
	}
	r.calls = append(r.calls, args)
	r.orgs = append(r.orgs, organizationID)
	return r.err
}

// A failed save — invalid users, a server without the method, a timeout or any
// other error — is one Job log line naming only the preview and its roles,
// with a fixed reason; the deploy's result is the same as with a save that
// succeeded.
func TestPreviewTestUsersSaveFailures(t *testing.T) {
	const previewID = "6611aaaa0000000000000001"
	timeout := &net.OpError{Op: "read", Net: "tcp", Err: os.ErrDeadlineExceeded}
	tests := []struct {
		name     string
		sendErr  error
		users    func([]agenttools.PreviewTestUser) []agenttools.PreviewTestUser
		wantSend bool
		wantLine string
	}{
		{name: "saved", wantSend: true},
		{name: "invalid", users: func(u []agenttools.PreviewTestUser) []agenttools.PreviewTestUser {
			return append(u, u[0])
		}, wantLine: "Preview test users of preview " + previewID + " (roles: admin, viewer, admin) weren't saved: invalid test users\n"},
		{name: "method missing", sendErr: errors.New("rpc: can't find method TaskPreviews.SaveTestUsersV1"), wantSend: true,
			wantLine: "Preview test users of preview " + previewID + " (roles: admin, viewer) weren't saved: deployment-server doesn't support saving test users yet\n"},
		{name: "timeout", sendErr: timeout, wantSend: true,
			wantLine: "Preview test users of preview " + previewID + " (roles: admin, viewer) weren't saved: save failed\n"},
		{name: "other error", sendErr: errors.New("token rejected for task-1"), wantSend: true,
			wantLine: "Preview test users of preview " + previewID + " (roles: admin, viewer) weren't saved: save failed\n"},
	}
	var reference agenttools.WebServicePreviewDeployed
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := seededBackends{ids: map[string]string{"api": previewID}, seeds: map[string]agenttools.PreviewSeedOutcome{"api": agenttools.PreviewSeedSucceeded}}
			var stepLog lockedBuffer
			deps, _ := b.deps(t, t.TempDir(), []string{"web", "api"}, io.Discard)
			deps.TestUsers = agenttools.NewPreviewTestUsers()
			parameters := webPreviewJobParameters(t)
			jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-1")
			saver := newPreviewTestUsersSaver(commandUtils.TaskJobContext{OrganizationID: "org-1", TaskID: "task-1"}, parameters, &stepLog)
			rec := &recordedSends{err: tt.sendErr}
			saver.send = rec.send
			deps.SaveTestUsers = func(id string, users []agenttools.PreviewTestUser) {
				if tt.users != nil {
					users = tt.users(users)
				}
				saver.save(id, users)
			}
			plan, err := agenttools.PlanWebServicePreview(*deps, "1-api")
			if err != nil {
				t.Fatal(err)
			}
			d, err := agenttools.DeployWebServicePreviewWith(context.Background(), *deps, plan, nil)
			if err != nil {
				t.Fatal(err)
			}
			d.LogTail = ""
			if i == 0 {
				reference = d
			} else if !reflect.DeepEqual(d, reference) {
				t.Errorf("deployed = %+v\nwith a save that succeeded %+v", d, reference)
			}
			if !tt.wantSend {
				if len(rec.calls) != 0 {
					t.Errorf("sent %d calls", len(rec.calls))
				}
			} else {
				if len(rec.calls) != 1 || rec.orgs[0] != "org-1" {
					t.Fatalf("calls = %d (orgs %v), want one", len(rec.calls), rec.orgs)
				}
				got := rec.calls[0]
				var want []task_previews.PreviewTestUserV1
				for _, u := range deps.TestUsers.Users(previewID) {
					want = append(want, task_previews.PreviewTestUserV1{Role: u.Role, Email: u.Email, Password: u.Password})
				}
				if got.TaskID != "task-1" || got.JobID != "job-1" || got.PreviewID != previewID || !reflect.DeepEqual(got.Users, want) || len(want) != 2 {
					t.Errorf("args = %+v, want users %+v", got, want)
				}
				if got.Validate() != nil {
					t.Errorf("sent args that don't validate: %v", got.Validate())
				}
				// What may be printed or JSON-encoded of the args never shows a password.
				encoded, err := json.Marshal(got)
				if err != nil {
					t.Fatal(err)
				}
				shown := fmt.Sprintf("%v\n%+v\n%#v\n%s\n", got, got, got, got.Users) + string(encoded)
				assertNotShown(t, "the args", shown, deps.TestUsers.Passwords()...)
			}
			if stepLog.String() != tt.wantLine {
				t.Errorf("log = %q, want %q", stepLog.String(), tt.wantLine)
			}
			assertNotShown(t, "the Job log", stepLog.String(), append(deps.TestUsers.Passwords(), "@example.com", "can't find method", "token rejected", "timeout")...)
		})
	}
}

// The tool's deps, in implement and fix runs and QA alike, save the test users
// with the Job's ID.
func TestWebServicePreviewDepsSaveTestUsers(t *testing.T) {
	rec := &recordedSends{}
	saved := sendTestUsersRPC
	sendTestUsersRPC = rec.send
	defer func() { sendTestUsersRPC = saved }()
	parameters := webPreviewJobParameters(t)
	jobs.SetParameterValue(parameters, parameters_enums.JobID, "job-7")
	tools := buildImplementPreviewTools(commandUtils.TaskJobContext{OrganizationID: "o", TaskID: "t"}, parameters, t.TempDir(), io.Discard)
	if tools.web.SaveTestUsers == nil {
		t.Fatal("the tool's deps don't save test users")
	}
	tools.web.SaveTestUsers("p1", []agenttools.PreviewTestUser{{Role: "admin", Email: "qa-admin-p1@example.com", Password: "pw"}})
	if len(rec.calls) != 1 || rec.orgs[0] != "o" || rec.calls[0].TaskID != "t" || rec.calls[0].JobID != "job-7" || rec.calls[0].PreviewID != "p1" || len(rec.calls[0].Users) != 1 {
		t.Errorf("calls = %+v", rec.calls)
	}
}

// --- the branches -------------------------------------------------------------

// stepTimeline is a fakeWebPreviewSteps hook recording when each step starts
// and ends. Each step in together, once started, waits until all of them have
// started; a step in after, once it returned, waits until the step it names has
// ended before it ends.
type stepTimeline struct {
	t        *testing.T
	together map[string]bool
	after    map[string]string

	mu      sync.Mutex
	events  []string
	started int
	all     chan struct{}
	ended   map[string]chan struct{}
}

func newStepTimeline(t *testing.T, together []string, after map[string]string) *stepTimeline {
	tl := &stepTimeline{t: t, together: map[string]bool{}, after: after, all: make(chan struct{}), ended: map[string]chan struct{}{}}
	for _, name := range together {
		tl.together[name] = true
	}
	for _, name := range []string{"database deploy", "build", "upload", "loadBalancer", "deploy"} {
		tl.ended[name] = make(chan struct{})
	}
	return tl
}

func (tl *stepTimeline) record(event string) {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	tl.events = append(tl.events, event)
}

func (tl *stepTimeline) wait(ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		tl.t.Errorf("timed out waiting for %s", what)
	}
}

func (tl *stepTimeline) hook(name string) func() {
	tl.record("start " + name)
	if tl.together[name] {
		tl.mu.Lock()
		tl.started++
		if tl.started == len(tl.together) {
			close(tl.all)
		}
		tl.mu.Unlock()
		tl.wait(tl.all, name+": the other branches to start")
	}
	return func() {
		if other, ok := tl.after[name]; ok {
			tl.wait(tl.ended[other], name+": "+other+" to end")
		}
		tl.record("end " + name)
		close(tl.ended[name])
	}
}

// index is the position of event in the timeline, -1 when it never happened.
func (tl *stepTimeline) index(event string) int {
	tl.mu.Lock()
	defer tl.mu.Unlock()
	for i, e := range tl.events {
		if e == event {
			return i
		}
	}
	return -1
}

func TestWebPreviewDeployRunsItsBranchesTogether(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	in := testWebPreviewInput(buildDir)
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
	in.Service.DockerBuildArgs = append(in.Service.DockerBuildArgs, "DATABASE_URL")
	in.Settings.Variables["DATABASE_URL"] = "wired"
	in.WiredNames = []string{"DATABASE_URL"}
	tl := newStepTimeline(t, []string{"database deploy", "build", "loadBalancer"}, nil)
	fake := &fakeWebPreviewSteps{hook: tl.hook}
	steps := fake.steps()
	steps.database = fake.databaseStep(nil)
	if _, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	deploy := tl.index("start deploy")
	for _, branch := range []string{"database deploy", "upload", "loadBalancer"} {
		if end := tl.index("end " + branch); end < 0 || end > deploy {
			t.Errorf("the deploy step started before %s ended: %v", branch, tl.events)
		}
	}
	// The build got the database's address in its environment and build args.
	url := "postgresql://preview:preview@pv-db-db01.previews-1b2c:5432/preview"
	build := fake.seen[0]
	if env := paramValue(t, build, parameters_enums.EnvironmentVariables).(string); !strings.Contains(env, "DATABASE_URL="+url+"\n") {
		t.Errorf("the build's environment = %q", env)
	}
	if args, err := commandUtils.GetDockerBuildArgs(build); err != nil || args["DATABASE_URL"] == nil || *args["DATABASE_URL"] != url {
		t.Errorf("the build's args = %v, %v", args, err)
	}
	// The deploy step got the load balancer's ids.
	deployed := fake.seen[len(fake.seen)-1]
	for k, want := range map[parameters_enums.Key]string{parameters_enums.AlbSecurityGroupId: "sg-alb",
		parameters_enums.LoadBalancerArn: "arn:lb", parameters_enums.TargetGroupArn: "arn:tg"} {
		if got, _ := jobs.GetParameterValue[string](deployed, k); got != want {
			t.Errorf("the deploy step's %s = %q, want %q", k, got, want)
		}
	}
}

func TestWebPreviewDeployWithoutADatabaseToDeploy(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	for _, kept := range []bool{false, true} {
		in := testWebPreviewInput(buildDir)
		var logs bytes.Buffer
		in.Logs = &logs
		if kept {
			in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
		}
		tl := newStepTimeline(t, []string{"build", "loadBalancer"}, nil)
		fake := &fakeWebPreviewSteps{hook: tl.hook, databaseKept: kept}
		steps := fake.steps()
		steps.database = fake.databaseStep(nil)
		if _, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		if fake.databaseDeploys != 0 || tl.index("start database deploy") >= 0 {
			t.Errorf("kept %v: the database was deployed", kept)
		}
		keeping := strings.Count(logs.String(), "Preview database: keeping the running ")
		if kept && keeping != 1 || !kept && keeping != 0 {
			t.Errorf("kept %v: logs %q", kept, logs.String())
		}
	}
}

// A failed branch fails the deploy only once every branch ended, with the
// first failure in the order database, image, load balancer.
func TestWebPreviewDeployBranchFailures(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	databaseErr := "The backend preview's deploy failed: the preview database: ECS said no"
	for _, tc := range []struct {
		name         string
		database     bool
		databaseFail bool
		fail         string // the image step that fails
		loadBalancer bool   // the load balancer step fails
		after        map[string]string
		want         string
	}{
		{name: "the database", database: true, databaseFail: true,
			after: map[string]string{"upload": "database deploy", "loadBalancer": "database deploy"}, want: databaseErr},
		{name: "the build, the load balancer still running", fail: "build",
			after: map[string]string{"loadBalancer": "build"}, want: "The backend preview's deploy failed: build broke"},
		{name: "the database after the build", database: true, databaseFail: true, fail: "build",
			after: map[string]string{"database deploy": "build"}, want: databaseErr},
		{name: "the build after the load balancer", fail: "build", loadBalancer: true,
			after: map[string]string{"build": "loadBalancer"}, want: "The backend preview's deploy failed: build broke"},
		{name: "the load balancer", loadBalancer: true, want: "The backend preview's deploy failed: no load balancer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testWebPreviewInput(buildDir)
			if tc.database {
				in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
			}
			tl := newStepTimeline(t, nil, tc.after)
			fake := &fakeWebPreviewSteps{hook: tl.hook, fail: tc.fail, stackCreated: true}
			if tc.loadBalancer {
				fake.loadBalancerErr = errors.New("no load balancer")
			}
			steps := fake.steps()
			var databaseFail error
			if tc.databaseFail {
				databaseFail = errors.New("ECS said no")
			}
			steps.database = fake.databaseStep(databaseFail)
			// Only the load balancer's own failure is recorded here, once every
			// branch has ended; the build's and the database's steps record theirs.
			var marked []string
			steps.loadBalancerFailed = func(p map[string]interface{}, err error) {
				if dir, _ := commandUtils.GetRepositoryDirectoryPath(p); dir != buildDir {
					t.Errorf("recorded on parameters for %q, want the build's %q", dir, buildDir)
				}
				marked = append(marked, fmt.Sprintf("%v; ended %v", err, tl.events))
			}
			_, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in)
			if err == nil || err.Error() != tc.want {
				t.Errorf("err %v, want %s", err, tc.want)
			}
			wantMarked := 0
			if tc.loadBalancer && tc.fail == "" && !tc.databaseFail {
				wantMarked = 1
			}
			if len(marked) != wantMarked {
				t.Errorf("the load balancer's failure was recorded %d times, want %d: %v", len(marked), wantMarked, marked)
			}
			for step := range tc.after {
				if tl.index("end "+step) < 0 {
					t.Errorf("the deploy returned before %s ended: %v", step, tl.events)
				}
			}
			if containsCall(fake.calls, "deploy") {
				t.Errorf("the deploy step ran: %v", fake.calls)
			}
			if fake.calls[len(fake.calls)-1] != "removeStack sg-pvsg" {
				t.Errorf("the stack group this deploy created wasn't removed: %v", fake.calls)
			}
		})
	}
}

// deployAwsWebService after the load balancer step (previewLoadBalancerReady,
// its ids in the parameters) makes no request before its task definition: no
// load balancer created or waited for, no rule or drain set again.
func TestDeployAwsWebServiceLoadBalancerAfterItsStep(t *testing.T) {
	p, err := buildWebPreviewParameters(testWebPreviewParametersInput("/tmp/orgns/b"))
	if err != nil {
		t.Fatal(err)
	}
	ec2HTTP := &fakeELBHTTP{}
	elbHTTP := &fakeELBHTTP{waiter: make(chan struct{})}
	close(elbHTTP.waiter)
	oldEC2, oldElb := awsWebServiceEC2Client, awsWebServiceElbClient
	t.Cleanup(func() { awsWebServiceEC2Client, awsWebServiceElbClient = oldEC2, oldElb })
	awsWebServiceEC2Client = func(map[string]interface{}) (*ec2.Client, error) {
		return ec2.New(ec2.Options{Region: "us-east-1", HTTPClient: ec2HTTP, Credentials: aws.AnonymousCredentials{},
			BaseEndpoint: aws.String("http://ec2.test"), RetryMaxAttempts: 1}), nil
	}
	awsWebServiceElbClient = func(map[string]interface{}) (*elasticloadbalancingv2.Client, error) {
		return fakeELBClient(elbHTTP), nil
	}
	jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, stringsToPrimitiveA([]string{"sg-pvsg"}))
	jobs.SetParameterValue(p, parameters_enums.AlbSecurityGroupId, "sg-alb")
	jobs.SetParameterValue(p, parameters_enums.LoadBalancerArn, "arn:lb")
	jobs.SetParameterValue(p, parameters_enums.TargetGroupArn, "arn:tg")

	opts := ecsServiceDeployOptions{previewStack: true, previewLoadBalancerReady: true}
	tg, err := deployAwsWebServiceLoadBalancer(p, io.Discard, opts)
	if err != nil || tg != "arn:tg" {
		t.Errorf("got %s, %v; want arn:tg", tg, err)
	}
	if len(ec2HTTP.actions) != 0 || len(elbHTTP.actions) != 0 {
		t.Errorf("requests: EC2 %v, ELB %v; want none", ec2HTTP.actions, elbHTTP.actions)
	}

	// Without the load balancer step, a preview's deploy sets the stack
	// group's rule itself (the fake EC2 API refuses it).
	opts.previewLoadBalancerReady = false
	if _, err := deployAwsWebServiceLoadBalancer(p, io.Discard, opts); err == nil || len(ec2HTTP.actions) == 0 {
		t.Errorf("err %v, EC2 requests %v; want the rule's request and its error", err, ec2HTTP.actions)
	}
	if len(elbHTTP.actions) != 0 {
		t.Errorf("ELB requests %v", elbHTTP.actions)
	}
}

// LoadBalancerReady gets the load balancer's DNS name once, while its step
// still runs.
func TestWebPreviewDeployLoadBalancerReady(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{loadBalancerDNS: "alb-x.elb.amazonaws.com"}
	steps := fake.steps()
	lb := steps.loadBalancer
	var mu sync.Mutex
	var got []string
	running := false
	steps.loadBalancer = func(p map[string]interface{}, logs io.Writer, ready func(string)) (map[string]interface{}, error) {
		mu.Lock()
		running = true
		mu.Unlock()
		defer func() { mu.Lock(); running = false; mu.Unlock() }()
		// Its DNS name again, as a found load balancer would report it.
		ready("alb-x.elb.amazonaws.com")
		return lb(p, logs, ready)
	}
	in := testWebPreviewInput(buildDir)
	in.LoadBalancerReady = func(dns string) {
		mu.Lock()
		defer mu.Unlock()
		if !running {
			t.Error("LoadBalancerReady was called outside the load balancer step")
		}
		got = append(got, dns)
	}
	if _, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"alb-x.elb.amazonaws.com"}) {
		t.Errorf("LoadBalancerReady got %v; want the DNS name once", got)
	}
	// A deploy without it set works as well.
	in.LoadBalancerReady = nil
	if _, err := testWebPreviewDeployer(org, fake.steps()).deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
}

// fakeELBHTTP answers the ELB API's CreateTargetGroup and CreateLoadBalancer,
// and the availability waiter's DescribeLoadBalancers (by ARN), once waiter is
// closed, with an active load balancer. Every other request fails as not
// found, so createAlbIfNeeded ends at CreateListener.
type fakeELBHTTP struct {
	mu      sync.Mutex
	actions []string
	waiter  chan struct{}
}

func (f *fakeELBHTTP) Do(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	form, _ := url.ParseQuery(string(body))
	action := form.Get("Action")
	f.mu.Lock()
	f.actions = append(f.actions, action)
	f.mu.Unlock()
	reply := func(status int, xml string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"text/xml"}},
			Body: io.NopCloser(strings.NewReader(xml)), Request: r}, nil
	}
	ok := func(inner string) (*http.Response, error) {
		return reply(200, "<"+action+"Response><"+action+"Result>"+inner+"</"+action+"Result></"+action+"Response>")
	}
	switch {
	case action == "CreateTargetGroup":
		return ok("<TargetGroups><member><TargetGroupArn>arn:tg</TargetGroupArn></member></TargetGroups>")
	case action == "CreateLoadBalancer":
		return ok("<LoadBalancers><member><LoadBalancerArn>arn:lb</LoadBalancerArn><DNSName>alb-new.elb.amazonaws.com</DNSName></member></LoadBalancers>")
	case action == "DescribeLoadBalancers" && form.Get("LoadBalancerArns.member.1") != "":
		<-f.waiter
		return ok("<LoadBalancers><member><LoadBalancerArn>arn:lb</LoadBalancerArn><State><Code>active</Code></State></member></LoadBalancers>")
	}
	return reply(400, "<ErrorResponse><Error><Type>Sender</Type><Code>NotFound</Code><Message>none</Message></Error></ErrorResponse>")
}

func fakeELBClient(f *fakeELBHTTP) *elasticloadbalancingv2.Client {
	return elasticloadbalancingv2.New(elasticloadbalancingv2.Options{
		Region: "us-east-1", HTTPClient: f, Credentials: aws.AnonymousCredentials{},
		BaseEndpoint: aws.String("http://elb.test"), RetryMaxAttempts: 1,
	})
}

func TestCreateAlbIfNeededNotifying(t *testing.T) {
	p, err := buildWebPreviewParameters(testWebPreviewParametersInput("/tmp/orgns/b"))
	if err != nil {
		t.Fatal(err)
	}
	// A new load balancer: its DNS name from CreateLoadBalancer's reply, before
	// the wait until it is available ends.
	f := &fakeELBHTTP{waiter: make(chan struct{})}
	var got []string
	ready := func(dns string) {
		got = append(got, dns)
		close(f.waiter)
	}
	if _, _, err := createAlbIfNeededNotifying(p, fakeELBClient(f), "sg-alb", io.Discard, ready); err == nil {
		t.Error("the fake's CreateListener fails; want its error")
	}
	if !reflect.DeepEqual(got, []string{"alb-new.elb.amazonaws.com"}) {
		t.Errorf("ready got %v", got)
	}
	if strings.Count(strings.Join(f.actions, ","), "CreateLoadBalancer") != 1 {
		t.Errorf("actions %v", f.actions)
	}

	// The load balancer named in the parameters (the load balancer step's, or
	// one on record): returned as it is, with no request and no wait.
	jobs.SetParameterValue(p, parameters_enums.LoadBalancerArn, "arn:lb")
	jobs.SetParameterValue(p, parameters_enums.TargetGroupArn, "arn:tg")
	f = &fakeELBHTTP{}
	lb, tg, err := createAlbIfNeeded(p, fakeELBClient(f), "sg-alb", io.Discard)
	if err != nil || lb != "arn:lb" || tg != "arn:tg" || len(f.actions) != 0 {
		t.Errorf("got %s, %s, %v; requests %v", lb, tg, err, f.actions)
	}
}
