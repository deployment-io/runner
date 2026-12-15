package commands

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2Types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	ecrTypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/smithy-go"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

const testDatabasePreviewID = "64f0c0ffee0123456789db01"

func testPreviewDatabase(engine, version string, variables ...string) *agenttools.PreviewDatabaseDeploy {
	e, _ := task_previews.LookupPreviewDatabaseEngine(engine)
	image, _ := e.Image(version)
	if version == "" {
		version = e.DefaultVersion
	}
	return &agenttools.PreviewDatabaseDeploy{
		PreviewID:  testDatabasePreviewID,
		ServiceKey: "acme-api-services-api-1a2b3c4d-db",
		PreviewDatabasePlan: agenttools.PreviewDatabasePlan{
			Engine: engine, Version: version, Image: image, Port: e.Port, Variables: variables, Source: "detected",
		},
		MigrateCommand: "./migrate",
	}
}

func testPreviewDatabaseParametersInput(buildDir string) previewDatabaseParametersInput {
	in := testWebPreviewInput(buildDir)
	return previewDatabaseParametersInput{
		OrganizationIDNamespace: "orgns",
		OrganizationIdFromJob:   testWebOrgID,
		Region:                  1,
		Database:                *testPreviewDatabase("postgres", "", "DATABASE_URL"),
		Settings:                in.Settings,
		BuildDir:                buildDir,
		SecurityGroupIDs:        []string{"sg-pvsg"},
	}
}

func TestBuildPreviewDatabaseParametersKeysAndTypes(t *testing.T) {
	p, err := buildPreviewDatabaseParameters(testPreviewDatabaseParametersInput("/tmp/orgns/preview-db-123"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[parameters_enums.Key]interface{}{
		parameters_enums.OrganizationIDNamespace:    "orgns",
		parameters_enums.OrganizationIdFromJob:      testWebOrgID,
		parameters_enums.DeploymentID:               testDatabasePreviewID,
		parameters_enums.DeploymentName:             "pv-acme-api-services-api-1a2b3c4d-db",
		parameters_enums.EnvironmentName:            "previews",
		parameters_enums.EnvironmentID:              testWebOrgID,
		parameters_enums.BuildID:                    "preview-db-123",
		parameters_enums.Region:                     int64(1),
		parameters_enums.Port:                       int64(5432),
		parameters_enums.Cpu:                        "256",
		parameters_enums.Memory:                     "512",
		parameters_enums.VpcID:                      "vpc-1",
		parameters_enums.VpcCidr:                    "10.0.0.0/16",
		parameters_enums.PrivateSubnets:             primitive.A{"subnet-c"},
		parameters_enums.EcsClusterArn:              "arn:cluster",
		parameters_enums.EcsTaskExecutionRoleArn:    "arn:role",
		parameters_enums.EnvironmentVariables:       "POSTGRES_DB=preview\nPOSTGRES_PASSWORD=preview\nPOSTGRES_USER=preview\n",
		parameters_enums.DockerRepositoryUriWithTag: "public.ecr.aws/docker/library/postgres:16",
		parameters_enums.TaskSecurityGroupIds:       primitive.A{"sg-pvsg"},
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
	for _, never := range []parameters_enums.Key{
		parameters_enums.TaskDefinitionArn, parameters_enums.IsPreview, parameters_enums.RestartOnly,
		parameters_enums.JobID, parameters_enums.PreDeployCommand, parameters_enums.IsPrivateRegistry,
		parameters_enums.SecretName, parameters_enums.RepoProviderToken,
	} {
		if _, ok := p[mustKey(t, never)]; ok {
			t.Errorf("%s is set", never)
		}
	}
	// What the commands read it with.
	if groups, err := getTaskSecurityGroupIds(p); err != nil || !reflect.DeepEqual(groups, []string{"sg-pvsg"}) {
		t.Errorf("groups = %v, %v", groups, err)
	}
	if dir, err := commandUtils.GetRepositoryDirectoryPath(p); err != nil || dir != "/tmp/orgns/preview-db-123" {
		t.Errorf("repository directory = %q, %v", dir, err)
	}
	if host, err := previewDatabaseHost(p, "previews-1b2c"); err != nil || host != "pv-acme-api-services-api-1a2b3c4d-db-db01.previews-1b2c" {
		t.Errorf("host = %q, %v", host, err)
	}
}

func TestBuildPreviewDatabaseParametersPerEngine(t *testing.T) {
	for _, tc := range []struct {
		engine, version, image, memory, env string
		port                                int64
	}{
		{"mysql", "8.0", "public.ecr.aws/docker/library/mysql:8.0", "1024",
			"MYSQL_DATABASE=preview\nMYSQL_PASSWORD=preview\nMYSQL_RANDOM_ROOT_PASSWORD=yes\nMYSQL_USER=preview\n", 3306},
		// No user: a single-node replica set without auth.
		{"mongodb", "", "public.ecr.aws/docker/library/mongo:7.0", "1024", "", 27017},
	} {
		in := testPreviewDatabaseParametersInput("/tmp/orgns/b")
		in.Database = *testPreviewDatabase(tc.engine, tc.version, "DATABASE_URL")
		p, err := buildPreviewDatabaseParameters(in)
		if err != nil {
			t.Fatal(err)
		}
		if paramValue(t, p, parameters_enums.DockerRepositoryUriWithTag) != tc.image || paramValue(t, p, parameters_enums.Memory) != tc.memory ||
			paramValue(t, p, parameters_enums.Port) != tc.port || paramValue(t, p, parameters_enums.EnvironmentVariables) != tc.env {
			t.Errorf("%s: %v", tc.engine, p)
		}
	}
}

func TestBuildPreviewDatabaseParametersRefuses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*previewDatabaseParametersInput)
		wantErr string
	}{
		{"unlisted engine", func(in *previewDatabaseParametersInput) { in.Database.Engine = "redis" }, `"redis" isn't a preview database engine`},
		{"unlisted version", func(in *previewDatabaseParametersInput) { in.Database.Version = "12" }, "postgres 12 is not a supported"},
		{"another image", func(in *previewDatabaseParametersInput) { in.Database.Image = "evil/postgres:16" }, "isn't the allowlisted public.ecr.aws/docker/library/postgres:16"},
		{"no security group", func(in *previewDatabaseParametersInput) { in.SecurityGroupIDs = nil }, "no security group"},
		{"namespace", func(in *previewDatabaseParametersInput) { in.Settings.NamespaceName = "previews-zzzz" }, "The preview namespace doesn't match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testPreviewDatabaseParametersInput("/tmp/orgns/b")
			tc.change(&in)
			if _, err := buildPreviewDatabaseParameters(in); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// The database deploy's build directory is a fresh empty one under
// /tmp/<OrganizationIDNamespace>/, and the map's repository directory is it.
func TestNewPreviewDatabaseParametersBuildDir(t *testing.T) {
	orgDir, err := os.MkdirTemp("/tmp", "org")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(orgDir) })
	api := map[string]interface{}{}
	jobs.SetParameterValue(api, parameters_enums.OrganizationIDNamespace, filepath.Base(orgDir))
	jobs.SetParameterValue(api, parameters_enums.OrganizationIdFromJob, testWebOrgID)
	jobs.SetParameterValue(api, parameters_enums.Region, int64(1))
	in := testWebPreviewInput("/unused")
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
	first, err := newPreviewDatabaseParameters(api, in, "sg-pvsg")
	if err != nil {
		t.Fatal(err)
	}
	second, err := newPreviewDatabaseParameters(api, in, "sg-pvsg")
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := commandUtils.GetRepositoryDirectoryPath(first)
	other, _ := commandUtils.GetRepositoryDirectoryPath(second)
	if filepath.Dir(dir) != orgDir || dir == other {
		t.Errorf("build dirs %s and %s; want two fresh directories in %s", dir, other, orgDir)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("build dir %s: %v, %v", dir, entries, err)
	}
	if reflect.ValueOf(first).Pointer() == reflect.ValueOf(second).Pointer() || reflect.ValueOf(first).Pointer() == reflect.ValueOf(api).Pointer() {
		t.Error("the database must deploy on a fresh map")
	}
	// A refused map leaves no directory behind.
	in.Database.Image = "evil/postgres:16"
	if _, err := newPreviewDatabaseParameters(api, in, "sg-pvsg"); err == nil {
		t.Fatal("want a refusal")
	}
	if entries, _ := os.ReadDir(orgDir); len(entries) != 2 {
		t.Errorf("%d directories in %s, want 2", len(entries), orgDir)
	}
}

func TestPreviewDatabaseVariableValues(t *testing.T) {
	host := "pv-api-db-db01.previews-1b2c"
	names := []string{"DATABASE_URL", "DB_HOST", "DB_PORT", "DB_USER", "DB_USERNAME", "DB_PASSWORD", "DB_PASS", "DB_NAME",
		"DB_DATABASE", "MONGO_DB", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE"}
	for engine, url := range map[string]string{
		"postgres": "postgresql://preview:preview@" + host + ":5432/preview",
		"mysql":    "mysql://preview:preview@" + host + ":3306/preview",
		// No user, and reached directly: the driver must not look up the replica
		// set's member, which is named after the container.
		"mongodb": "mongodb://" + host + ":27017/preview?directConnection=true",
	} {
		e, _ := task_previews.LookupPreviewDatabaseEngine(engine)
		got := previewDatabaseVariableValues(engine, host, e.Port, names)
		port := map[string]string{"postgres": "5432", "mysql": "3306", "mongodb": "27017"}[engine]
		user := "preview"
		if engine == "mongodb" {
			user = ""
		}
		want := map[string]string{
			"DATABASE_URL": url, "DB_HOST": host, "DB_PORT": port, "DB_USER": user, "DB_USERNAME": user,
			"DB_PASSWORD": user, "DB_PASS": user, "DB_NAME": "preview", "DB_DATABASE": "preview", "MONGO_DB": "preview",
			"PGHOST": host, "PGPORT": port, "PGUSER": user, "PGPASSWORD": user, "PGDATABASE": "preview",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v\nwant %v", engine, got, want)
		}
	}
	// A MySQL *_DSN variable gets the Go MySQL driver's form; other engines' DSN a URL.
	if got := previewDatabaseVariableValues("mysql", host, 3306, []string{"DATABASE_DSN", "MYSQL_DSN", "DATABASE_URL"}); !reflect.DeepEqual(got, map[string]string{
		"DATABASE_DSN": "preview:preview@tcp(" + host + ":3306)/preview",
		"MYSQL_DSN":    "preview:preview@tcp(" + host + ":3306)/preview",
		"DATABASE_URL": "mysql://preview:preview@" + host + ":3306/preview",
	}) {
		t.Errorf("mysql DSN values = %v", got)
	}
	if got := previewDatabaseVariableValues("postgres", host, 5432, []string{"DATABASE_DSN"}); got["DATABASE_DSN"] != "postgresql://preview:preview@"+host+":5432/preview" {
		t.Errorf("postgres DSN value = %v", got)
	}
	init := map[string]map[string]string{
		"postgres": {"POSTGRES_USER": "preview", "POSTGRES_PASSWORD": "preview", "POSTGRES_DB": "preview"},
		"mysql":    {"MYSQL_USER": "preview", "MYSQL_PASSWORD": "preview", "MYSQL_DATABASE": "preview", "MYSQL_RANDOM_ROOT_PASSWORD": "yes"},
		"mongodb":  {},
	}
	for engine, want := range init {
		if got := previewDatabaseInitVariables(engine); !reflect.DeepEqual(got, want) {
			t.Errorf("%s init variables = %v", engine, got)
		}
	}
}

// --- re-deploys ---------------------------------------------------------------

type fakePreviewDatabaseECS struct {
	calls       []string
	service     *ecsTypes.Service
	image       string
	describeErr error
}

func (f *fakePreviewDatabaseECS) DescribeServices(_ context.Context, in *ecs.DescribeServicesInput, _ ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error) {
	f.calls = append(f.calls, "DescribeServices "+strings.Join(in.Services, ","))
	if f.describeErr != nil {
		return nil, f.describeErr
	}
	if f.service == nil {
		return &ecs.DescribeServicesOutput{Failures: []ecsTypes.Failure{{Reason: aws.String("MISSING")}}}, nil
	}
	return &ecs.DescribeServicesOutput{Services: []ecsTypes.Service{*f.service}}, nil
}

func (f *fakePreviewDatabaseECS) DescribeTaskDefinition(_ context.Context, in *ecs.DescribeTaskDefinitionInput, _ ...func(*ecs.Options)) (*ecs.DescribeTaskDefinitionOutput, error) {
	f.calls = append(f.calls, "DescribeTaskDefinition "+aws.ToString(in.TaskDefinition))
	return &ecs.DescribeTaskDefinitionOutput{TaskDefinition: &ecsTypes.TaskDefinition{
		ContainerDefinitions: []ecsTypes.ContainerDefinition{{Image: aws.String(f.image)}},
	}}, nil
}

func TestDeployPreviewDatabaseIfChanged(t *testing.T) {
	const image = "public.ecr.aws/docker/library/postgres:16"
	active := &ecsTypes.Service{Status: aws.String("ACTIVE"), TaskDefinition: aws.String("arn:td:3"),
		NetworkConfiguration: &ecsTypes.NetworkConfiguration{AwsvpcConfiguration: &ecsTypes.AwsVpcConfiguration{SecurityGroups: []string{"sg-pvsg"}}},
		ServiceRegistries:    []ecsTypes.ServiceRegistry{{RegistryArn: aws.String("arn:servicediscovery:srv-1")}}}
	otherGroup := *active
	otherGroup.NetworkConfiguration = &ecsTypes.NetworkConfiguration{AwsvpcConfiguration: &ecsTypes.AwsVpcConfiguration{SecurityGroups: []string{"sg-gone"}}}
	// Created before its DNS registration failed: redeployed, which registers it.
	noDNS := *active
	noDNS.ServiceRegistries = nil
	for _, tc := range []struct {
		name       string
		ecs        *fakePreviewDatabaseECS
		wantDeploy bool
		wantErr    bool
	}{
		{"first deploy", &fakePreviewDatabaseECS{}, true, false},
		{"unchanged", &fakePreviewDatabaseECS{service: active, image: image}, false, false},
		{"version changed", &fakePreviewDatabaseECS{service: active, image: "public.ecr.aws/docker/library/postgres:15"}, true, false},
		{"engine changed", &fakePreviewDatabaseECS{service: active, image: "public.ecr.aws/docker/library/mysql:8.4"}, true, false},
		{"in an earlier stack group", &fakePreviewDatabaseECS{service: &otherGroup, image: image}, true, false},
		{"no DNS registration", &fakePreviewDatabaseECS{service: &noDNS, image: image}, true, false},
		{"inactive", &fakePreviewDatabaseECS{service: &ecsTypes.Service{Status: aws.String("INACTIVE"), TaskDefinition: aws.String("arn:td:3")}, image: image}, true, false},
		{"describe fails", &fakePreviewDatabaseECS{describeErr: errors.New("ThrottlingException")}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalClient, originalDeploy := getPreviewDatabaseECSClient, runPreviewDatabaseDeploy
			t.Cleanup(func() { getPreviewDatabaseECSClient, runPreviewDatabaseDeploy = originalClient, originalDeploy })
			getPreviewDatabaseECSClient = func(map[string]interface{}) (previewDatabaseECSAPI, error) { return tc.ecs, nil }
			deployed := 0
			runPreviewDatabaseDeploy = func(p map[string]interface{}, _ io.Writer, engine string) (map[string]interface{}, error) {
				deployed++
				if engine != "postgres" {
					t.Errorf("deployed engine %q", engine)
				}
				return p, nil
			}
			p, err := buildPreviewDatabaseParameters(testPreviewDatabaseParametersInput("/tmp/orgns/b"))
			if err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			kept, err := deployPreviewDatabaseIfChanged(p, "postgres", image, "sg-pvsg", &logs)
			if (err != nil) != tc.wantErr || (deployed == 1) != tc.wantDeploy {
				t.Errorf("err %v, deployed %d times; want deploy %v", err, deployed, tc.wantDeploy)
			}
			if wantKept := !tc.wantDeploy && !tc.wantErr; kept != wantKept {
				t.Errorf("kept = %v; want %v", kept, wantKept)
			}
			if tc.ecs.calls[0] != "DescribeServices es-"+testDatabasePreviewID {
				t.Errorf("calls %v", tc.ecs.calls)
			}
			if !tc.wantDeploy && !tc.wantErr && !strings.Contains(logs.String(), "keeping the running "+image) {
				t.Errorf("logs %q", logs.String())
			}
		})
	}
}

// --- the API's map --------------------------------------------------------------

func TestSetWebPreviewDatabaseParameters(t *testing.T) {
	in := testWebPreviewInput("/tmp/orgns/b")
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL", "DIRECT_URL")
	p, err := buildWebPreviewParameters(webPreviewParametersInput{
		OrganizationIDNamespace: "orgns", OrganizationIdFromJob: testWebOrgID, Region: 1, Now: time.Unix(1700000000, 0), Deploy: in,
	})
	if err != nil {
		t.Fatal(err)
	}
	host := "pv-db-db01.previews-1b2c"
	if err := setWebPreviewDatabaseParameters(p, in, webPreviewDatabase{host: host}); err != nil {
		t.Fatal(err)
	}
	url := "postgresql://preview:preview@" + host + ":5432/preview"
	wantEnv := "API_KEY=s3cret\nDATABASE_URL=" + url + "\nDIRECT_URL=" + url + "\nEMPTY=\nURL=https://x/?a=b\nZED=last\n"
	if got := paramValue(t, p, parameters_enums.EnvironmentVariables); got != wantEnv {
		t.Errorf("environment = %q\nwant %q", got, wantEnv)
	}
	// The person-set preview migrate command, never the production one.
	if got := paramValue(t, p, parameters_enums.PreDeployCommand); got != "./migrate" {
		t.Errorf("PreDeployCommand = %v", got)
	}
	if _, ok := p[mustKey(t, parameters_enums.TaskSecurityGroupIds)]; ok {
		t.Error("the database step set the API's security groups; the deployer sets the stack group")
	}
	// The migrate command's one-off task runs in the API's group (the stack group,
	// as the deployer sets it), so it reaches the database.
	jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, primitive.A{"sg-pvsg"})
	runTask, err := getPreDeployRunTaskInput(p, "arn:cluster", "c", "./migrate")
	if err != nil || !reflect.DeepEqual(runTask.NetworkConfiguration.AwsvpcConfiguration.SecurityGroups, []string{"sg-pvsg"}) {
		t.Errorf("pre-deploy network = %+v, %v", runTask.NetworkConfiguration, err)
	}

	// A "use" setting's variable wins over Preview configuration's; with no preview
	// migrate command, nothing runs, whatever production's pre-deploy command is.
	in.Database.Variables = []string{"API_KEY"}
	in.Database.MigrateCommand = ""
	in.Service.PreDeployCommand = "DATABASE_URL=postgres://prod/app ./migrate"
	p, _ = buildWebPreviewParameters(webPreviewParametersInput{OrganizationIDNamespace: "orgns", OrganizationIdFromJob: testWebOrgID, Region: 1, Deploy: in})
	if err := setWebPreviewDatabaseParameters(p, in, webPreviewDatabase{host: host}); err != nil {
		t.Fatal(err)
	}
	if got := paramValue(t, p, parameters_enums.EnvironmentVariables).(string); !strings.Contains(got, "API_KEY="+url+"\n") {
		t.Errorf("environment = %q", got)
	}
	if _, ok := p[mustKey(t, parameters_enums.PreDeployCommand)]; ok {
		t.Error("PreDeployCommand set without a preview migrate command")
	}
}

// fakeDatabaseStep records the database step in the fake steps' order.
func (f *fakeWebPreviewSteps) databaseStep(fail error) func(string, map[string]interface{}, agenttools.WebServicePreviewDeployInput) (webPreviewDatabase, error) {
	return func(stackGroupID string, _ map[string]interface{}, in agenttools.WebServicePreviewDeployInput) (webPreviewDatabase, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, "database "+stackGroupID+" "+in.Database.ServiceKey)
		if fail != nil {
			return webPreviewDatabase{}, fail
		}
		return webPreviewDatabase{host: "pv-db-db01.previews-1b2c", kept: f.databaseKept}, nil
	}
}

func TestWebPreviewDeployWithDatabase(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{}
	steps := fake.steps()
	steps.database = fake.databaseStep(nil)
	d := testWebPreviewDeployer(org, steps)
	d.taskID = "task-1"
	in := testWebPreviewInput(buildDir)
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
	if _, err := d.deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fake.calls, ","); got != "stack task-1 5432,database sg-pvsg "+in.Database.ServiceKey+",build,upload,deploy,dns" {
		t.Errorf("steps = %s", got)
	}
	p := fake.seen[2]
	if got := paramValue(t, p, parameters_enums.TaskSecurityGroupIds); !reflect.DeepEqual(got, primitive.A{"sg-pvsg"}) {
		t.Errorf("TaskSecurityGroupIds = %v; want the stack group alone", got)
	}
	if paramValue(t, p, parameters_enums.PreDeployCommand) != "./migrate" ||
		!strings.Contains(paramValue(t, p, parameters_enums.EnvironmentVariables).(string), "DATABASE_URL=postgresql://preview:preview@pv-db-db01.previews-1b2c:5432/preview\n") {
		t.Errorf("the API's map = %v", p)
	}

	// The database failing fails the deploy before the API's steps.
	fake = &fakeWebPreviewSteps{}
	steps = fake.steps()
	steps.database = fake.databaseStep(errors.New("ECS said no"))
	_, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in)
	if err == nil || err.Error() != "The backend preview's deploy failed: the preview database: ECS said no" || len(fake.calls) != 2 {
		t.Errorf("got %v, steps %v", err, fake.calls)
	}
}

// Without a preview database the API still runs in the stack group alone (no
// database port), with no pre-deploy command and Preview configuration's
// variables only.
func TestWebPreviewDeployWithoutDatabase(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	fake := &fakeWebPreviewSteps{}
	steps := fake.steps()
	steps.database = fake.databaseStep(nil)
	in := testWebPreviewInput(buildDir)
	if _, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fake.calls, ","); got != "stack task-1 0,build,upload,deploy,dns" {
		t.Errorf("steps = %s", got)
	}
	p := fake.seen[2]
	if _, ok := p[mustKey(t, parameters_enums.PreDeployCommand)]; ok {
		t.Error("PreDeployCommand is set without a preview database")
	}
	if got := paramValue(t, p, parameters_enums.TaskSecurityGroupIds); !reflect.DeepEqual(got, primitive.A{"sg-pvsg"}) {
		t.Errorf("TaskSecurityGroupIds = %v; want the stack group alone", got)
	}
	if got := paramValue(t, p, parameters_enums.EnvironmentVariables); got != "API_KEY=s3cret\nEMPTY=\nURL=https://x/?a=b\nZED=last\n" {
		t.Errorf("environment = %q", got)
	}
}

// --- the network ----------------------------------------------------------------

func TestEcsNetworkConfigurationTaskSecurityGroups(t *testing.T) {
	p := privateServiceDeployParameters()
	network, err := getEcsServiceNetworkConfiguration(p)
	if err != nil || network.AwsvpcConfiguration.SecurityGroups != nil || !reflect.DeepEqual(network.AwsvpcConfiguration.Subnets, []string{"subnet-a"}) {
		t.Errorf("production network = %+v, %v; want no groups of its own", network.AwsvpcConfiguration, err)
	}
	ecsService := &fakeEcsService{service: &ecsTypes.Service{}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	if err := updateEcsService(p, nil, testClusterArn, testTaskDefinitionArn, io.Discard, ecsServiceDeployOptions{}); err != nil {
		t.Fatal(err)
	}
	if ecsService.updateInputs[0].NetworkConfiguration != nil {
		t.Error("a production update changed the service's network")
	}

	jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, primitive.A{"sg-default", "sg-pvsg"})
	network, err = getEcsServiceNetworkConfiguration(p)
	if err != nil || !reflect.DeepEqual(network.AwsvpcConfiguration.SecurityGroups, []string{"sg-default", "sg-pvsg"}) {
		t.Errorf("preview network = %+v, %v", network.AwsvpcConfiguration, err)
	}
	if err := updateEcsService(p, nil, testClusterArn, testTaskDefinitionArn, io.Discard, ecsServiceDeployOptions{skipServiceStableWait: true}); err != nil {
		t.Fatal(err)
	}
	if got := ecsService.updateInputs[1].NetworkConfiguration; got == nil || !reflect.DeepEqual(got.AwsvpcConfiguration.SecurityGroups, []string{"sg-default", "sg-pvsg"}) {
		t.Errorf("the preview's update network = %+v", got)
	}
}

// A preview database whose engine changed updates its service with the new
// port's Service Connect mapping; every other update leaves it as it is.
func TestUpdateEcsServiceConnectOnlyForPreviewDatabase(t *testing.T) {
	p := privateServiceDeployParameters()
	ecsService := &fakeEcsService{service: &ecsTypes.Service{}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	if err := updateEcsService(p, nil, testClusterArn, testTaskDefinitionArn, io.Discard, ecsServiceDeployOptions{registerDnsName: true}); err != nil {
		t.Fatal(err)
	}
	if ecsService.updateInputs[0].ServiceConnectConfiguration != nil {
		t.Error("a production update changed the service's Service Connect configuration")
	}
	jobs.SetParameterValue(p, parameters_enums.Port, int64(3306))
	if err := updateEcsService(p, nil, testClusterArn, testTaskDefinitionArn, io.Discard,
		ecsServiceDeployOptions{registerDnsName: true, updateServiceConnect: true}); err != nil {
		t.Fatal(err)
	}
	got := ecsService.updateInputs[1].ServiceConnectConfiguration
	want, _ := getPortMappingName(p)
	if got == nil || len(got.Services) != 1 || aws.ToString(got.Services[0].PortName) != want ||
		aws.ToInt32(got.Services[0].ClientAliases[0].Port) != 3306 || !strings.HasSuffix(want, "-3306") {
		t.Errorf("the preview database's Service Connect = %+v; want port mapping %s on 3306", got, want)
	}
}

// Only the preview database code sets TaskSecurityGroupIds: no production deploy
// ever runs in groups of its own.
func TestOnlyPreviewsSetTaskSecurityGroupIds(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) < 2 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "SetParameterValue" {
				return true
			}
			if key, ok := call.Args[1].(*ast.SelectorExpr); ok && key.Sel.Name == "TaskSecurityGroupIds" &&
				file != "web_service_preview_database.go" && file != "web_service_preview.go" {
				t.Errorf("%s sets TaskSecurityGroupIds", file)
			}
			return true
		})
	}
}

func TestPrivateServiceDeployEntryPointsOptions(t *testing.T) {
	original := runAwsPrivateServiceDeploy
	t.Cleanup(func() { runAwsPrivateServiceDeploy = original })
	var got []privateServiceDeployOptions
	runAwsPrivateServiceDeploy = func(p map[string]interface{}, _ io.Writer, opts privateServiceDeployOptions) (map[string]interface{}, error) {
		got = append(got, opts)
		return p, nil
	}
	if _, err := (&DeployAwsPrivateService{}).Run(map[string]interface{}{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, engine := range []string{"postgres", "mysql", "mongodb"} {
		if _, err := deployAwsPrivateServicePreview(map[string]interface{}{}, io.Discard, engine); err != nil {
			t.Fatal(err)
		}
	}
	want := []privateServiceDeployOptions{{addDefaultVpcIngressRule: true},
		{updateServiceConnect: true, noCircuitBreaker: true}, {updateServiceConnect: true, noCircuitBreaker: true},
		{updateServiceConnect: true, noCircuitBreaker: true, mongoReplicaSet: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("options = %+v; want production editing the default group, the preview not, and MongoDB a replica set", got)
	}
	if runPreviewDatabaseDeploy == nil || reflect.ValueOf(runPreviewDatabaseDeploy).Pointer() != reflect.ValueOf(deployAwsPrivateServicePreview).Pointer() {
		t.Error("the preview database must deploy through deployAwsPrivateServicePreview")
	}
}

// --- the stack security group -------------------------------------------------------

type fakeStackEC2 struct {
	calls        []string
	groups       []ec2Types.SecurityGroup // what DescribeSecurityGroups finds
	createErr    error
	authorizeErr error
	createInputs []*ec2.CreateSecurityGroupInput
	authorized   []*ec2.AuthorizeSecurityGroupIngressInput
	// createdByOther is a group a concurrent create made (found after DuplicateGroup).
	createdByOther *ec2Types.SecurityGroup
	deleteErr      error
	// The outbound rules: what was added and removed, and the errors of each
	// AuthorizeSecurityGroupEgress call in turn (nil after the last one).
	egressAuthorized    []*ec2.AuthorizeSecurityGroupEgressInput
	egressAuthorizeErrs []error
	egressRevoked       []*ec2.RevokeSecurityGroupEgressInput
	egressRevokeErr     func(*ec2.RevokeSecurityGroupEgressInput) error
	// describedByID is what DescribeSecurityGroups finds by id (default: groups).
	describedByID []ec2Types.SecurityGroup
}

func (f *fakeStackEC2) AuthorizeSecurityGroupEgress(_ context.Context, in *ec2.AuthorizeSecurityGroupEgressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupEgressOutput, error) {
	f.calls = append(f.calls, "AuthorizeSecurityGroupEgress "+aws.ToString(in.GroupId))
	f.egressAuthorized = append(f.egressAuthorized, in)
	var err error
	if len(f.egressAuthorizeErrs) > 0 {
		err, f.egressAuthorizeErrs = f.egressAuthorizeErrs[0], f.egressAuthorizeErrs[1:]
	}
	return &ec2.AuthorizeSecurityGroupEgressOutput{}, err
}

func (f *fakeStackEC2) RevokeSecurityGroupEgress(_ context.Context, in *ec2.RevokeSecurityGroupEgressInput, _ ...func(*ec2.Options)) (*ec2.RevokeSecurityGroupEgressOutput, error) {
	f.calls = append(f.calls, "RevokeSecurityGroupEgress "+aws.ToString(in.GroupId))
	f.egressRevoked = append(f.egressRevoked, in)
	if f.egressRevokeErr != nil {
		return nil, f.egressRevokeErr(in)
	}
	return &ec2.RevokeSecurityGroupEgressOutput{}, nil
}

func (f *fakeStackEC2) DeleteSecurityGroup(_ context.Context, in *ec2.DeleteSecurityGroupInput, _ ...func(*ec2.Options)) (*ec2.DeleteSecurityGroupOutput, error) {
	f.calls = append(f.calls, "DeleteSecurityGroup "+aws.ToString(in.GroupId))
	return &ec2.DeleteSecurityGroupOutput{}, f.deleteErr
}

func (f *fakeStackEC2) DescribeSecurityGroups(_ context.Context, in *ec2.DescribeSecurityGroupsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSecurityGroupsOutput, error) {
	var filters []string
	for _, fl := range in.Filters {
		filters = append(filters, aws.ToString(fl.Name)+"="+strings.Join(fl.Values, ","))
	}
	if len(in.GroupIds) > 0 {
		f.calls = append(f.calls, "DescribeSecurityGroups ids="+strings.Join(in.GroupIds, ","))
		if f.describedByID != nil {
			return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: f.describedByID}, nil
		}
		return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: f.groups}, nil
	}
	f.calls = append(f.calls, "DescribeSecurityGroups "+strings.Join(filters, " "))
	return &ec2.DescribeSecurityGroupsOutput{SecurityGroups: f.groups}, nil
}

func (f *fakeStackEC2) CreateSecurityGroup(_ context.Context, in *ec2.CreateSecurityGroupInput, _ ...func(*ec2.Options)) (*ec2.CreateSecurityGroupOutput, error) {
	f.calls = append(f.calls, "CreateSecurityGroup "+aws.ToString(in.GroupName))
	f.createInputs = append(f.createInputs, in)
	if f.createErr != nil {
		if f.createdByOther != nil {
			f.groups = []ec2Types.SecurityGroup{*f.createdByOther}
		}
		return nil, f.createErr
	}
	return &ec2.CreateSecurityGroupOutput{GroupId: aws.String("sg-new")}, nil
}

func (f *fakeStackEC2) AuthorizeSecurityGroupIngress(_ context.Context, in *ec2.AuthorizeSecurityGroupIngressInput, _ ...func(*ec2.Options)) (*ec2.AuthorizeSecurityGroupIngressOutput, error) {
	f.calls = append(f.calls, "AuthorizeSecurityGroupIngress "+aws.ToString(in.GroupId))
	f.authorized = append(f.authorized, in)
	return &ec2.AuthorizeSecurityGroupIngressOutput{}, f.authorizeErr
}

// stackGroup is a described stack group with the preview outbound rules, admitting
// selfPort (when > 0) from itself.
func stackGroup(id string, selfPort int32) ec2Types.SecurityGroup {
	g := ec2Types.SecurityGroup{GroupId: aws.String(id), GroupName: aws.String("pvsg-task-1"), VpcId: aws.String("vpc-1"),
		IpPermissionsEgress: previewEgressRules(id, previewStackInternetCIDRs)}
	if selfPort > 0 {
		g.IpPermissions = []ec2Types.IpPermission{{
			IpProtocol: aws.String("tcp"), FromPort: aws.Int32(selfPort), ToPort: aws.Int32(selfPort),
			UserIdGroupPairs: []ec2Types.UserIdGroupPair{{GroupId: aws.String(id)}},
		}}
	}
	return g
}

// previewEgressRules are outbound rules as EC2 describes them: protocol "-1" to
// cidrs and to the group itself.
func previewEgressRules(id string, cidrs []string) []ec2Types.IpPermission {
	var ranges []ec2Types.IpRange
	for _, cidr := range cidrs {
		ranges = append(ranges, ec2Types.IpRange{CidrIp: aws.String(cidr)})
	}
	return []ec2Types.IpPermission{
		{IpProtocol: aws.String("-1"), IpRanges: ranges},
		{IpProtocol: aws.String("-1"), UserIdGroupPairs: []ec2Types.UserIdGroupPair{{GroupId: aws.String(id)}}},
	}
}

// awsDefaultEgress is the outbound rule AWS gives every new group.
var awsDefaultEgress = []ec2Types.IpPermission{{IpProtocol: aws.String("-1"),
	IpRanges: []ec2Types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}}, Ipv6Ranges: []ec2Types.Ipv6Range{{CidrIpv6: aws.String("::/0")}}}}

var testStack = previewStack{vpcID: "vpc-1", taskID: "task-1", port: 5432}

func TestEnsurePreviewStackSecurityGroupCreates(t *testing.T) {
	ec2Client := &fakeStackEC2{}
	id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard)
	if err != nil || id != "sg-new" {
		t.Fatalf("got %q, %v", id, err)
	}
	want := []string{
		"DescribeSecurityGroups group-name=pvsg-task-1 vpc-id=vpc-1",
		"CreateSecurityGroup pvsg-task-1",
		"AuthorizeSecurityGroupIngress sg-new",
		"AuthorizeSecurityGroupEgress sg-new",
		"RevokeSecurityGroupEgress sg-new",
	}
	if !reflect.DeepEqual(ec2Client.calls, want) {
		t.Errorf("calls %v", ec2Client.calls)
	}
	in := ec2Client.createInputs[0]
	tags := map[string]string{}
	for _, tag := range in.TagSpecifications[0].Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if aws.ToString(in.VpcId) != "vpc-1" || tags["created by"] != "deployment.io" || tags["deployment.io preview task"] != "task-1" {
		t.Errorf("create input %+v, tags %v", in, tags)
	}
	permission := ec2Client.authorized[0].IpPermissions[0]
	if aws.ToInt32(permission.FromPort) != 5432 || aws.ToInt32(permission.ToPort) != 5432 || aws.ToString(permission.IpProtocol) != "tcp" ||
		len(permission.UserIdGroupPairs) != 1 || aws.ToString(permission.UserIdGroupPairs[0].GroupId) != "sg-new" ||
		len(permission.IpRanges) != 0 {
		t.Errorf("ingress %+v; want the port from the group itself only", permission)
	}
	// All 48 outbound rules in one call, then AWS's allow-all rule removed.
	checkPreviewEgressAdded(t, ec2Client.egressAuthorized[0], "sg-new", previewStackInternetCIDRs, true)
	checkRevoked(t, ec2Client.egressRevoked, "-1 0.0.0.0/0")
}

// checkPreviewEgressAdded checks in adds protocol "-1" to exactly cidrs, and to
// the group itself when self.
func checkPreviewEgressAdded(t *testing.T, in *ec2.AuthorizeSecurityGroupEgressInput, id string, cidrs []string, self bool) {
	t.Helper()
	var gotCIDRs, gotSelf []string
	for _, p := range in.IpPermissions {
		if aws.ToString(p.IpProtocol) != "-1" || p.FromPort != nil || p.ToPort != nil || len(p.Ipv6Ranges) != 0 {
			t.Errorf("outbound rule %+v; want protocol -1 only", p)
		}
		for _, r := range p.IpRanges {
			gotCIDRs = append(gotCIDRs, aws.ToString(r.CidrIp))
			if aws.ToString(r.Description) != previewStackInternetRuleDescription {
				t.Errorf("range %s description %q", aws.ToString(r.CidrIp), aws.ToString(r.Description))
			}
		}
		for _, pair := range p.UserIdGroupPairs {
			gotSelf = append(gotSelf, aws.ToString(pair.GroupId))
			if aws.ToString(pair.Description) != "the preview stack" {
				t.Errorf("self rule description %q", aws.ToString(pair.Description))
			}
		}
	}
	if aws.ToString(in.GroupId) != id || !reflect.DeepEqual(gotCIDRs, cidrs) {
		t.Errorf("added to %s: %v\nwant %v", aws.ToString(in.GroupId), gotCIDRs, cidrs)
	}
	if wantSelf := map[bool]int{true: 1}[self]; len(gotSelf) != wantSelf || (self && gotSelf[0] != id) {
		t.Errorf("self rules %v; want %v", gotSelf, self)
	}
}

// checkRevoked checks the revokes each removed exactly one range ("<protocol> <range>").
func checkRevoked(t *testing.T, revoked []*ec2.RevokeSecurityGroupEgressInput, want ...string) {
	t.Helper()
	var got []string
	for _, in := range revoked {
		if len(in.IpPermissions) != 1 {
			t.Fatalf("revoke %+v; want one rule", in)
		}
		p := in.IpPermissions[0]
		var ranges []string
		for _, r := range p.IpRanges {
			ranges = append(ranges, aws.ToString(r.CidrIp))
		}
		for _, r := range p.Ipv6Ranges {
			ranges = append(ranges, aws.ToString(r.CidrIpv6))
		}
		if len(ranges) != 1 || len(p.UserIdGroupPairs) != 0 || len(p.PrefixListIds) != 0 {
			t.Errorf("revoke %+v; want exactly one range", p)
		}
		got = append(got, aws.ToString(p.IpProtocol)+" "+strings.Join(ranges, ","))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("revoked %v; want %v", got, want)
	}
}

func TestEnsurePreviewStackSecurityGroupReuses(t *testing.T) {
	// Found with the rule: nothing to change.
	ec2Client := &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 5432)}}
	if id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-1" || len(ec2Client.calls) != 1 {
		t.Errorf("got %q, %v, calls %v", id, err, ec2Client.calls)
	}
	// Found without the rule for this port (the engine changed): the rule is added.
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 3306)}}
	if id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-1" || len(ec2Client.authorized) != 1 {
		t.Errorf("got %q, %v, calls %v", id, err, ec2Client.calls)
	}
	// A duplicate rule is already in place.
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 0)}, authorizeErr: &smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}}
	if id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-1" {
		t.Errorf("duplicate rule: got %q, %v", id, err)
	}
	// A group of that name in another VPC isn't this one.
	other := stackGroup("sg-other", 5432)
	other.VpcId = aws.String("vpc-2")
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{other}}
	if id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-new" {
		t.Errorf("another VPC's group: got %q, %v", id, err)
	}
}

func TestEnsurePreviewStackSecurityGroupRaceAndErrors(t *testing.T) {
	winner := stackGroup("sg-winner", 5432)
	ec2Client := &fakeStackEC2{createErr: &smithy.GenericAPIError{Code: "InvalidGroup.Duplicate"}, createdByOther: &winner}
	if id, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-winner" {
		t.Errorf("race: got %q, %v (calls %v)", id, err, ec2Client.calls)
	}
	ec2Client = &fakeStackEC2{createErr: &smithy.GenericAPIError{Code: "UnauthorizedOperation"}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil {
		t.Error("a create error must fail")
	}
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 0)}, authorizeErr: &smithy.GenericAPIError{Code: "RulesPerSecurityGroupLimitExceeded"}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil {
		t.Error("an ingress error must fail")
	}
	if _, _, err := ensurePreviewStackSecurityGroup(&fakeStackEC2{}, previewStack{vpcID: "vpc-1", port: 5432}, io.Discard); err == nil {
		t.Error("no Task must fail")
	}
}

// A group this deploy created is removed again when the deploy fails before
// anything uses it: the deletes find the group only through the stack's services.
// A group that was already there, or one something already uses, is kept.
func TestPreviewStackGroupRemovedWhenTheDeployFailsFirst(t *testing.T) {
	// Created, but its rule can't be added.
	ec2Client := &fakeStackEC2{authorizeErr: &smithy.GenericAPIError{Code: "RulesPerSecurityGroupLimitExceeded"}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil ||
		ec2Client.calls[len(ec2Client.calls)-1] != "DeleteSecurityGroup sg-new" {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
	// Found, and its rule can't be added: not this deploy's to remove.
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 0)}, authorizeErr: &smithy.GenericAPIError{Code: "RulesPerSecurityGroupLimitExceeded"}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil || containsCall(ec2Client.calls, "DeleteSecurityGroup sg-1") {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
}

// The deployer removes a stack group this deploy created when the deploy fails
// (removeStack keeps one something already uses); a group that was already there,
// or a deploy that succeeds, keeps it.
func TestWebPreviewDeployRemovesTheStackGroupItCreated(t *testing.T) {
	buildDir, org := webPreviewBuildDir(t)
	in := testWebPreviewInput(buildDir)
	in.Database = testPreviewDatabase("postgres", "", "DATABASE_URL")
	stack, database := "stack task-1 5432", "database sg-pvsg "+in.Database.ServiceKey
	for _, tc := range []struct {
		name        string
		created     bool
		databaseErr error
		fail        string
		want        []string
	}{
		{"created, the database fails", true, errors.New("ECS said no"), "",
			[]string{stack, database, "removeStack sg-pvsg"}},
		{"created, the API's deploy fails", true, nil, "deploy",
			[]string{stack, database, "build", "upload", "deploy", "removeStack sg-pvsg"}},
		{"already there, the database fails", false, errors.New("ECS said no"), "",
			[]string{stack, database}},
		{"created, the deploy succeeds", true, nil, "",
			[]string{stack, database, "build", "upload", "deploy", "dns"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeWebPreviewSteps{fail: tc.fail, stackCreated: tc.created}
			steps := fake.steps()
			steps.database = fake.databaseStep(tc.databaseErr)
			_, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in)
			if (err != nil) != (tc.databaseErr != nil || tc.fail != "") {
				t.Errorf("err %v", err)
			}
			if !reflect.DeepEqual(fake.calls, tc.want) {
				t.Errorf("steps %v\nwant %v", fake.calls, tc.want)
			}
		})
	}
	// The stack group failing fails the deploy before anything else.
	fake := &fakeWebPreviewSteps{stackErr: errors.New("UnauthorizedOperation")}
	steps := fake.steps()
	steps.database = fake.databaseStep(nil)
	_, err := testWebPreviewDeployer(org, steps).deploy(context.Background(), in)
	if err == nil || err.Error() != "The backend preview's deploy failed: the preview's security group: UnauthorizedOperation" ||
		!reflect.DeepEqual(fake.calls, []string{stack}) {
		t.Errorf("err %v, steps %v", err, fake.calls)
	}
}

// A stack without a database gets its group and no rule within it.
func TestEnsurePreviewStackSecurityGroupWithoutDatabase(t *testing.T) {
	ec2Client := &fakeStackEC2{}
	id, created, err := ensurePreviewStackSecurityGroup(ec2Client, previewStack{vpcID: "vpc-1", taskID: "task-1"}, io.Discard)
	if err != nil || id != "sg-new" || !created || len(ec2Client.authorized) != 0 {
		t.Errorf("got %q, %v, %v; authorized %v", id, created, err, ec2Client.authorized)
	}
	// It still gets the outbound rules.
	if len(ec2Client.egressAuthorized) != 1 {
		t.Fatalf("calls %v", ec2Client.calls)
	}
	checkPreviewEgressAdded(t, ec2Client.egressAuthorized[0], "sg-new", previewStackInternetCIDRs, true)
	checkRevoked(t, ec2Client.egressRevoked, "-1 0.0.0.0/0")
	// A found group without a database, with AWS's default rule, too.
	g := stackGroup("sg-1", 0)
	g.IpPermissionsEgress = awsDefaultEgress
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, previewStack{vpcID: "vpc-1", taskID: "task-1"}, io.Discard); err != nil ||
		len(ec2Client.egressAuthorized) != 1 || len(ec2Client.egressRevoked) != 2 {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
}

// A found group's outbound rules become the preview outbound rules: only what's
// missing is added, the open ranges are removed after, and nothing else.
func TestEnsurePreviewStackEgressOfAFoundGroup(t *testing.T) {
	const logLine = "Limited the preview's outbound traffic to the internet and its own stack (security group sg-1)\n"
	// AWS's default rule: all 48 added, then both open ranges removed.
	g := stackGroup("sg-1", 5432)
	g.IpPermissionsEgress = awsDefaultEgress
	ec2Client, logs := &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}}, &bytes.Buffer{}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, logs); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DescribeSecurityGroups group-name=pvsg-task-1 vpc-id=vpc-1",
		"AuthorizeSecurityGroupEgress sg-1",
		"RevokeSecurityGroupEgress sg-1",
		"RevokeSecurityGroupEgress sg-1",
	}
	if !reflect.DeepEqual(ec2Client.calls, want) || logs.String() != logLine {
		t.Errorf("calls %v, logs %q", ec2Client.calls, logs.String())
	}
	checkPreviewEgressAdded(t, ec2Client.egressAuthorized[0], "sg-1", previewStackInternetCIDRs, true)
	checkRevoked(t, ec2Client.egressRevoked, "-1 0.0.0.0/0", "-1 ::/0")

	// Already right: no outbound calls and no log line.
	ec2Client, logs = &fakeStackEC2{groups: []ec2Types.SecurityGroup{stackGroup("sg-1", 5432)}}, &bytes.Buffer{}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, logs); err != nil || len(ec2Client.calls) != 1 || logs.Len() != 0 {
		t.Errorf("err %v, calls %v, logs %q", err, ec2Client.calls, logs.String())
	}

	// Some blocks missing (and the self rule there): only those are added. Other
	// rules — a tcp rule to 0.0.0.0/0 among them — keep all but the open range.
	g = stackGroup("sg-1", 5432)
	g.IpPermissionsEgress = append(previewEgressRules("sg-1", previewStackInternetCIDRs[2:]),
		ec2Types.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(443), ToPort: aws.Int32(443),
			IpRanges: []ec2Types.IpRange{{CidrIp: aws.String("0.0.0.0/0")}, {CidrIp: aws.String("10.0.0.0/8")}}},
		ec2Types.IpPermission{IpProtocol: aws.String("-1"), UserIdGroupPairs: []ec2Types.UserIdGroupPair{{GroupId: aws.String("sg-other")}}})
	ec2Client, logs = &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}}, &bytes.Buffer{}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, logs); err != nil || logs.String() != logLine {
		t.Fatalf("err %v, logs %q", err, logs.String())
	}
	checkPreviewEgressAdded(t, ec2Client.egressAuthorized[0], "sg-1", previewStackInternetCIDRs[:2], false)
	checkRevoked(t, ec2Client.egressRevoked, "tcp 0.0.0.0/0")
	if p := ec2Client.egressRevoked[0].IpPermissions[0]; aws.ToInt32(p.FromPort) != 443 || aws.ToInt32(p.ToPort) != 443 {
		t.Errorf("revoked %+v; want that rule's ports", p)
	}
	// The inbound rules are left alone.
	if len(ec2Client.authorized) != 0 {
		t.Errorf("calls %v", ec2Client.calls)
	}
}

// A concurrent deploy adding some of the rules first (Duplicate): the group is
// described again and only what's still missing is added.
func TestEnsurePreviewStackEgressDuplicate(t *testing.T) {
	g := stackGroup("sg-1", 5432)
	g.IpPermissionsEgress = awsDefaultEgress
	meanwhile := stackGroup("sg-1", 5432)
	meanwhile.IpPermissionsEgress = append(previewEgressRules("sg-1", previewStackInternetCIDRs[:40])[:1], awsDefaultEgress...)
	ec2Client := &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}, describedByID: []ec2Types.SecurityGroup{meanwhile},
		egressAuthorizeErrs: []error{&smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"DescribeSecurityGroups group-name=pvsg-task-1 vpc-id=vpc-1",
		"AuthorizeSecurityGroupEgress sg-1",
		"DescribeSecurityGroups ids=sg-1",
		"AuthorizeSecurityGroupEgress sg-1",
		"RevokeSecurityGroupEgress sg-1",
		"RevokeSecurityGroupEgress sg-1",
	}
	if !reflect.DeepEqual(ec2Client.calls, want) {
		t.Errorf("calls %v", ec2Client.calls)
	}
	checkPreviewEgressAdded(t, ec2Client.egressAuthorized[1], "sg-1", previewStackInternetCIDRs[40:], true)

	// Everything there by then: no second add.
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}, describedByID: []ec2Types.SecurityGroup{stackGroup("sg-1", 5432)},
		egressAuthorizeErrs: []error{&smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || len(ec2Client.egressAuthorized) != 1 {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}

	// Any error on the second add fails, a Duplicate too.
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}, describedByID: []ec2Types.SecurityGroup{meanwhile},
		egressAuthorizeErrs: []error{&smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}, &smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil || len(ec2Client.egressRevoked) != 0 {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
}

// A revoke of a rule already gone is fine; another error fails, and a group this
// call created is removed again (one it found is kept).
func TestEnsurePreviewStackEgressRevokeErrors(t *testing.T) {
	notFound := func(*ec2.RevokeSecurityGroupEgressInput) error {
		return &smithy.GenericAPIError{Code: "InvalidPermission.NotFound"}
	}
	ec2Client := &fakeStackEC2{egressRevokeErr: notFound}
	if id, created, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err != nil || id != "sg-new" || !created {
		t.Errorf("got %q, %v, %v", id, created, err)
	}
	failing := func(*ec2.RevokeSecurityGroupEgressInput) error {
		return &smithy.GenericAPIError{Code: "UnauthorizedOperation"}
	}
	ec2Client = &fakeStackEC2{egressRevokeErr: failing}
	_, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "limit outbound traffic of security group sg-new") ||
		ec2Client.calls[len(ec2Client.calls)-1] != "DeleteSecurityGroup sg-new" {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
	g := stackGroup("sg-1", 5432)
	g.IpPermissionsEgress = awsDefaultEgress
	ec2Client = &fakeStackEC2{groups: []ec2Types.SecurityGroup{g}, egressRevokeErr: failing}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil || containsCall(ec2Client.calls, "DeleteSecurityGroup sg-1") {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
	// An add error fails and removes a created group, before any revoke.
	ec2Client = &fakeStackEC2{egressAuthorizeErrs: []error{&smithy.GenericAPIError{Code: "RulesPerSecurityGroupLimitExceeded"}}}
	if _, _, err := ensurePreviewStackSecurityGroup(ec2Client, testStack, io.Discard); err == nil || len(ec2Client.egressRevoked) != 0 ||
		ec2Client.calls[len(ec2Client.calls)-1] != "DeleteSecurityGroup sg-new" {
		t.Errorf("err %v, calls %v", err, ec2Client.calls)
	}
}

// The preview's internet blocks don't overlap each other or the private ranges,
// and with those cover every IPv4 address.
func TestPreviewStackInternetCIDRsCoverPublicIPv4(t *testing.T) {
	excluded := []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16"}
	if len(previewStackInternetCIDRs) != 47 {
		t.Errorf("%d blocks; want 47", len(previewStackInternetCIDRs))
	}
	var blocks []netip.Prefix
	for _, cidr := range append(append([]string(nil), previewStackInternetCIDRs...), excluded...) {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil || !prefix.Addr().Is4() || prefix.Masked() != prefix {
			t.Fatalf("%s: %v (not a canonical IPv4 block)", cidr, err)
		}
		blocks = append(blocks, prefix)
	}
	var total uint64
	for i, a := range blocks {
		total += uint64(1) << (32 - a.Bits())
		for _, b := range blocks[:i] {
			if a.Overlaps(b) {
				t.Errorf("%s overlaps %s", a, b)
			}
		}
	}
	if total != uint64(1)<<32 {
		t.Errorf("the blocks cover %d addresses; want 2^32", total)
	}
}

// The API preview's port is admitted into its stack group from its load
// balancer's group only.
func TestAllowPreviewStackPortFromLoadBalancer(t *testing.T) {
	p := map[string]interface{}{}
	jobs.SetParameterValue(p, parameters_enums.Port, int64(8080))
	jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, primitive.A{"sg-pvsg"})
	ec2Client := &fakeStackEC2{}
	if err := allowPreviewStackPortFromLoadBalancer(p, ec2Client, "sg-alb"); err != nil {
		t.Fatal(err)
	}
	in := ec2Client.authorized[0]
	permission := in.IpPermissions[0]
	if aws.ToString(in.GroupId) != "sg-pvsg" || aws.ToInt32(permission.FromPort) != 8080 || aws.ToInt32(permission.ToPort) != 8080 ||
		len(permission.UserIdGroupPairs) != 1 || aws.ToString(permission.UserIdGroupPairs[0].GroupId) != "sg-alb" || len(permission.IpRanges) != 0 {
		t.Errorf("ingress %+v into %s", permission, aws.ToString(in.GroupId))
	}
	// A rule already there is fine; another error fails the deploy.
	ec2Client = &fakeStackEC2{authorizeErr: &smithy.GenericAPIError{Code: "InvalidPermission.Duplicate"}}
	if err := allowPreviewStackPortFromLoadBalancer(p, ec2Client, "sg-alb"); err != nil {
		t.Errorf("duplicate: %v", err)
	}
	ec2Client = &fakeStackEC2{authorizeErr: &smithy.GenericAPIError{Code: "RulesPerSecurityGroupLimitExceeded"}}
	if err := allowPreviewStackPortFromLoadBalancer(p, ec2Client, "sg-alb"); err == nil {
		t.Error("an ingress error must fail")
	}
	// Exactly one group: the stack's.
	for _, groups := range []primitive.A{nil, {"sg-default", "sg-pvsg"}} {
		jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, groups)
		if err := allowPreviewStackPortFromLoadBalancer(p, &fakeStackEC2{}, "sg-alb"); err == nil {
			t.Errorf("groups %v: want a refusal", groups)
		}
	}
}

// A MongoDB preview database is a single-node replica set its own health check
// initiates.
func TestMongoReplicaSetContainer(t *testing.T) {
	container := ecsTypes.ContainerDefinition{Name: aws.String("c")}
	mongoReplicaSetContainer(&container)
	if !reflect.DeepEqual(container.Command, []string{"--replSet", "rs0", "--bind_ip_all"}) {
		t.Errorf("command %v", container.Command)
	}
	check := container.HealthCheck
	if check == nil || len(check.Command) != 2 || check.Command[0] != "CMD-SHELL" ||
		!strings.Contains(check.Command[1], "rs.initiate({_id: 'rs0', members: [{_id: 0, host: '127.0.0.1:27017'}]})") ||
		!strings.Contains(check.Command[1], "rs.status()") || !strings.HasSuffix(check.Command[1], "| grep -qx 1") ||
		aws.ToInt32(check.StartPeriod) == 0 || aws.ToInt32(check.Retries) == 0 {
		t.Errorf("health check %+v", check)
	}
}

// --- deletes ----------------------------------------------------------------------

func taggedGroup(id string) ec2Types.SecurityGroup {
	return ec2Types.SecurityGroup{GroupId: aws.String(id), GroupName: aws.String("pvsg-task-1"),
		Tags: []ec2Types.Tag{{Key: aws.String("deployment.io preview task"), Value: aws.String("task-1")}}}
}

func stubSecurityGroupSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	original := previewSecurityGroupDeleteSleep
	t.Cleanup(func() { previewSecurityGroupDeleteSleep = original })
	var sleeps []time.Duration
	previewSecurityGroupDeleteSleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	return &sleeps
}

// albRule admits port from the load balancer's group sg-alb.
func albRule(port int32) ec2Types.IpPermission {
	return ec2Types.IpPermission{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(port), ToPort: aws.Int32(port),
		UserIdGroupPairs: []ec2Types.UserIdGroupPair{{GroupId: aws.String("sg-alb")}}}
}

// previewStackFake is a service in the default group, its Task's stack group
// (admitting the database's port from itself and the API's from the load
// balancer) and a team's group. Only the stack group is the preview's.
func previewStackFake() *fakeWebServiceAWS {
	pvsg := taggedGroup("sg-pvsg")
	pvsg.IpPermissions = []ec2Types.IpPermission{
		{IpProtocol: aws.String("tcp"), FromPort: aws.Int32(5432), ToPort: aws.Int32(5432),
			UserIdGroupPairs: []ec2Types.UserIdGroupPair{{GroupId: aws.String("sg-pvsg")}}},
		albRule(8080),
	}
	return &fakeWebServiceAWS{
		serviceGroups: []string{"sg-default", "sg-pvsg", "sg-team"},
		groups: map[string]ec2Types.SecurityGroup{
			"sg-default": {GroupId: aws.String("sg-default"), GroupName: aws.String("default"), IpPermissions: []ec2Types.IpPermission{albRule(80)}},
			"sg-pvsg":    pvsg,
			"sg-team": {GroupId: aws.String("sg-team"), GroupName: aws.String("team"), IpPermissions: []ec2Types.IpPermission{albRule(81)},
				Tags: []ec2Types.Tag{{Key: aws.String("created by"), Value: aws.String("deployment.io")}}},
		},
	}
}

// The web delete removes the stack group's rule for the load balancer's group
// before deleting that group (EC2 refuses while a rule references it), then the
// stack's tagged group, last. No other group is touched.
func TestDeleteWebServiceRemovesTheStackGroupLast(t *testing.T) {
	stubSecurityGroupSleep(t)
	fake := previewStackFake()
	logs, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake)
	if err != nil {
		t.Fatal(err)
	}
	want := append(append([]string{}, productionDeleteCalls[:len(productionDeleteCalls)-1]...),
		"DescribeSecurityGroups id=sg-default",
		"DescribeSecurityGroups id=sg-pvsg",
		"RevokeSecurityGroupIngress sg-pvsg sg-alb:8080",
		"DescribeSecurityGroups id=sg-team",
		"DeleteSecurityGroup sg-alb",
		"DescribeSecurityGroups id=sg-default",
		"DescribeSecurityGroups id=sg-pvsg",
		"DeleteSecurityGroup sg-pvsg",
		"DescribeSecurityGroups id=sg-team",
	)
	if !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(fake.calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(logs, "Deleting the preview's security group: sg-pvsg") {
		t.Errorf("logs:\n%s", logs)
	}
}

// A group the stack's other service still uses is retried every 15 s for 3
// minutes, then left to that service's delete, which still succeeds.
func TestDeletePreviewStackGroupStillInUse(t *testing.T) {
	sleeps := stubSecurityGroupSleep(t)
	fake := previewStackFake()
	inUse := &smithy.GenericAPIError{Code: "DependencyViolation"}
	fake.deleteGroupErrs = map[string][]error{"sg-pvsg": make([]error, 20)}
	for i := range fake.deleteGroupErrs["sg-pvsg"] {
		fake.deleteGroupErrs["sg-pvsg"][i] = inUse
	}
	logs, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake)
	if err != nil {
		t.Fatalf("the delete failed: %v", err)
	}
	deletes := 0
	for _, c := range fake.calls {
		if c == "DeleteSecurityGroup sg-pvsg" {
			deletes++
		}
	}
	if deletes != 13 || len(*sleeps) != 12 || (*sleeps)[0] != 15*time.Second {
		t.Errorf("%d deletes, sleeps %v; want 13 and 12 × 15s", deletes, *sleeps)
	}
	if !strings.Contains(logs, "Security group sg-pvsg is still in use; the preview's other service removes it") {
		t.Errorf("logs:\n%s", logs)
	}

	// Freed after two tries.
	*sleeps = nil
	fake = previewStackFake()
	fake.deleteGroupErrs = map[string][]error{"sg-pvsg": {inUse, inUse}}
	if _, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake); err != nil || len(*sleeps) != 2 {
		t.Errorf("err %v, sleeps %v", err, *sleeps)
	}

	// Already gone, or another error: logged, the delete finishes.
	for code, line := range map[string]string{
		"InvalidGroup.NotFound": "Security group sg-pvsg was already gone",
		"UnauthorizedOperation": "Couldn't delete security group sg-pvsg",
	} {
		fake = previewStackFake()
		fake.deleteGroupErrs = map[string][]error{"sg-pvsg": {&smithy.GenericAPIError{Code: code}}}
		logs, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake)
		if err != nil || !strings.Contains(logs, line) {
			t.Errorf("%s: err %v, logs:\n%s", code, err, logs)
		}
	}
}

// A service that can't be described before its delete isn't deleted: the stack
// group's id would be lost with it. The job fails, to be retried.
func TestDeleteWebServiceDescribeFailsDeletesNothing(t *testing.T) {
	stubSecurityGroupSleep(t)
	fake := previewStackFake()
	fake.errs = map[string]error{"DescribeServices": errors.New("ThrottlingException")}
	_, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake)
	if err == nil || !strings.Contains(err.Error(), "ThrottlingException") {
		t.Fatalf("err %v", err)
	}
	for _, c := range fake.calls {
		if strings.HasPrefix(c, "DeleteService") || strings.HasPrefix(c, "DeleteSecurityGroup") {
			t.Errorf("deleted after a failed describe: %v", fake.calls)
		}
	}
}

// A production service (in no group of its own) deletes and edits no group but
// its load balancer's.
func TestDeleteWithoutStackGroupTouchesNoGroup(t *testing.T) {
	var deleted []string
	for _, groups := range [][]string{nil, {"sg-default"}, {"sg-default", "sg-team"}} {
		fake := previewStackFake()
		fake.serviceGroups = groups
		if _, err := runWebServiceDelete(t, webServiceDeleteParameters(), fake); err != nil {
			t.Fatal(err)
		}
		for _, c := range fake.calls {
			if (strings.HasPrefix(c, "DeleteSecurityGroup") && c != "DeleteSecurityGroup sg-alb") || strings.HasPrefix(c, "RevokeSecurityGroupIngress") {
				deleted = append(deleted, c)
			}
		}
	}
	if len(deleted) != 0 {
		t.Errorf("deleted %v", deleted)
	}
}

func runPrivateServiceResourcesDelete(t *testing.T, parameters map[string]interface{}, fake *fakeWebServiceAWS) (string, error) {
	t.Helper()
	originalCloudMap := getServiceDiscoveryClient
	t.Cleanup(func() { getServiceDiscoveryClient = originalCloudMap })
	getServiceDiscoveryClient = func(map[string]interface{}) (serviceDiscoveryAPI, error) { return newFakeCloudMap(), nil }
	var logs bytes.Buffer
	err := deletePrivateServiceResources(parameters, deletePrivateServiceClients{ecs: fake, ecr: fake, ec2: fake}, &logs)
	return logs.String(), err
}

// A preview database's delete finishes though its ECR repository never existed,
// and removes the stack group after everything else.
func TestDeletePrivateServicePreviewDatabase(t *testing.T) {
	stubSecurityGroupSleep(t)
	fake := previewStackFake()
	fake.serviceGroups = []string{"sg-pvsg"}
	fake.errs = map[string]error{"DeleteRepository": &ecrTypes.RepositoryNotFoundException{Message: aws.String("none")}}
	logs, err := runPrivateServiceResourcesDelete(t, webServiceDeleteParameters(), fake)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	want := []string{
		"DescribeServices es-deployment-1",
		"DeleteService es-deployment-1",
		"DescribeServices es-deployment-1",
		"ListTaskDefinitions td-deployment-1",
		"ListTaskDefinitions td-deployment-1-pre-deploy",
		"DeleteRepository ecr-org-1-deployment-1",
		"DescribeSecurityGroups id=sg-pvsg",
		"DeleteSecurityGroup sg-pvsg",
	}
	if !reflect.DeepEqual(fake.calls, want) {
		t.Errorf("calls:\n%s\nwant:\n%s", strings.Join(fake.calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(logs, "ECR repository ecr-org-1-deployment-1 was already gone") {
		t.Errorf("logs:\n%s", logs)
	}
}

// An ECS service that's already gone skips the inactive wait; other errors still fail.
func TestDeletePrivateServiceAlreadyGone(t *testing.T) {
	fake := &fakeWebServiceAWS{errs: map[string]error{"DeleteService": &ecsTypes.ServiceNotFoundException{Message: aws.String("gone")}}}
	logs, err := runPrivateServiceResourcesDelete(t, webServiceDeleteParameters(), fake)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if fake.calls[0] != "DescribeServices es-deployment-1" || fake.calls[1] != "DeleteService es-deployment-1" || fake.calls[2] != "ListTaskDefinitions td-deployment-1" {
		t.Errorf("calls %v; want no inactive wait", fake.calls)
	}
	if !strings.Contains(logs, "ECS service es-deployment-1 was already gone") {
		t.Errorf("logs:\n%s", logs)
	}
	for _, operation := range []string{"DeleteService", "DeleteRepository"} {
		failure := &smithy.GenericAPIError{Code: "AccessDenied"}
		fake := &fakeWebServiceAWS{errs: map[string]error{operation: failure}}
		if _, err := runPrivateServiceResourcesDelete(t, webServiceDeleteParameters(), fake); !errors.Is(err, failure) {
			t.Errorf("%s: err = %v, want %v", operation, err, failure)
		}
	}
	// Deployed from an image: no repository call.
	parameters := webServiceDeleteParameters()
	jobs.SetParameterValue(parameters, parameters_enums.DeployedFromImage, true)
	fake = &fakeWebServiceAWS{}
	if _, err := runPrivateServiceResourcesDelete(t, parameters, fake); err != nil || containsCall(fake.calls, "DeleteRepository ecr-org-1-deployment-1") {
		t.Errorf("err %v, calls %v", err, fake.calls)
	}
}

// ec2DescriptionRe is the set EC2 accepts for security group and rule
// descriptions ("strings less than 256 characters from a-zA-Z0-9. _-:/()#,@[]+=&;{}!$*").
// The fakes accept anything, so a description outside it only fails against AWS
// (an apostrophe in "the preview's load balancer" did, in the first live run).
var ec2DescriptionRe = regexp.MustCompile(`^[a-zA-Z0-9. _\-:/()#,@\[\]+=&;{}!$*]{0,255}$`)

// Every description the preview stack sends to EC2 is one EC2 accepts.
func TestPreviewStackDescriptionsAreValidForEC2(t *testing.T) {
	check := func(what, description string) {
		t.Helper()
		if !ec2DescriptionRe.MatchString(description) {
			t.Errorf("%s description %q isn't one EC2 accepts", what, description)
		}
	}

	stackEC2 := &fakeStackEC2{}
	if _, _, err := ensurePreviewStackSecurityGroup(stackEC2, testStack, io.Discard); err != nil {
		t.Fatal(err)
	}
	check("stack group", aws.ToString(stackEC2.createInputs[0].Description))
	for _, in := range stackEC2.authorized {
		for _, p := range in.IpPermissions {
			for _, pair := range p.UserIdGroupPairs {
				check("stack self rule", aws.ToString(pair.Description))
			}
		}
	}
	if len(stackEC2.egressAuthorized) == 0 {
		t.Fatal("no outbound rules added")
	}
	for _, in := range stackEC2.egressAuthorized {
		for _, p := range in.IpPermissions {
			for _, r := range p.IpRanges {
				check("stack internet rule", aws.ToString(r.Description))
			}
			for _, pair := range p.UserIdGroupPairs {
				check("stack outbound self rule", aws.ToString(pair.Description))
			}
		}
	}

	p := map[string]interface{}{}
	jobs.SetParameterValue(p, parameters_enums.Port, int64(8080))
	jobs.SetParameterValue(p, parameters_enums.TaskSecurityGroupIds, primitive.A{"sg-pvsg"})
	albEC2 := &fakeStackEC2{}
	if err := allowPreviewStackPortFromLoadBalancer(p, albEC2, "sg-alb"); err != nil {
		t.Fatal(err)
	}
	for _, p := range albEC2.authorized[0].IpPermissions {
		for _, pair := range p.UserIdGroupPairs {
			check("load balancer rule", aws.ToString(pair.Description))
		}
	}
}
