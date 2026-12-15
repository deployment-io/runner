package commands

// web_service_preview.go is the deploy behind the agent's deploy_web_service_preview
// tool (agenttools): a Task's backend preview, built and deployed by the SAME commands
// a production web-service deploy runs — BuildDockerImage, UploadDockerImageToEcr and
// DeployAwsWebService's steps (without waiting for the ECS service to settle) — on a
// parameters map of its own. agenttools then puts CloudFront in front of the load
// balancer this returns.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/deployment-io/deployment-runner-kit/cloud_api_clients"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Backend previews share one Service Connect namespace per org and region:
// getNamespaceName makes "previews-<last 4 of the org ID>" from these.
const webPreviewEnvironmentName = "previews"

// webPreviewDeploymentNameMax bounds a preview's DeploymentName, so its Service
// Connect alias (the name, "-" and 4 characters of the preview's id) stays a short
// DNS label.
const webPreviewDeploymentNameMax = 40

// webPreviewParametersInput is what a backend preview's parameters map is built from.
type webPreviewParametersInput struct {
	// Copied from the Step Job's parameters.
	OrganizationIDNamespace string
	OrganizationIdFromJob   string
	Region                  int64 // the runner region's region_enums.Type
	Now                     time.Time
	Deploy                  agenttools.WebServicePreviewDeployInput
}

// buildWebPreviewParameters is the parameters map a backend preview deploys with — a
// new map each time, never a Job's: the commands write into it, and previews deploy
// concurrently. A preview configuration variable the task definition can't carry, or
// a namespace that isn't the one deployment-server expects, is refused.
func buildWebPreviewParameters(in webPreviewParametersInput) (map[string]interface{}, error) {
	d := in.Deploy
	if len(d.PreviewID) < 4 || len(in.OrganizationIdFromJob) < 4 {
		return nil, errors.New("the backend preview has no usable preview or organization id")
	}
	env, err := webPreviewEnvironmentVariables(d.Settings.Variables)
	if err != nil {
		return nil, err
	}
	p := map[string]interface{}{}
	jobs.SetParameterValue(p, parameters_enums.OrganizationIDNamespace, in.OrganizationIDNamespace)
	jobs.SetParameterValue(p, parameters_enums.OrganizationIdFromJob, in.OrganizationIdFromJob)
	jobs.SetParameterValue(p, parameters_enums.DeploymentID, d.PreviewID)
	jobs.SetParameterValue(p, parameters_enums.DeploymentName, webPreviewDeploymentName(d.ServiceKey))
	jobs.SetParameterValue(p, parameters_enums.EnvironmentName, webPreviewEnvironmentName)
	jobs.SetParameterValue(p, parameters_enums.EnvironmentID, in.OrganizationIdFromJob)
	jobs.SetParameterValue(p, parameters_enums.BuildID, filepath.Base(d.BuildDir))
	jobs.SetParameterValue(p, parameters_enums.RepoDirectoryPath, filepath.Join(d.BuildDir, d.RootDirectory))
	jobs.SetParameterValue(p, parameters_enums.CommitHash, fmt.Sprintf("preview-%d", in.Now.Unix()))
	jobs.SetParameterValue(p, parameters_enums.DockerFilePath, webPreviewDockerFile(d.Service.DockerFilePath))
	if buildArgs, _ := webPreviewBuildArgs(d.Service.DockerBuildArgs, d.Settings.Variables); len(buildArgs) > 0 {
		jobs.SetParameterValue(p, parameters_enums.DockerBuildArgs, stringsToPrimitiveA(buildArgs))
	}
	jobs.SetParameterValue(p, parameters_enums.Region, in.Region)
	jobs.SetParameterValue(p, parameters_enums.Port, d.Service.Port)
	jobs.SetParameterValue(p, parameters_enums.HealthCheckPath, d.Service.HealthCheckPath)
	jobs.SetParameterValue(p, parameters_enums.Cpu, d.Service.Cpu)
	jobs.SetParameterValue(p, parameters_enums.Memory, d.Service.Memory)
	network := d.Settings.Network
	jobs.SetParameterValue(p, parameters_enums.VpcID, network.VpcID)
	jobs.SetParameterValue(p, parameters_enums.VpcCidr, network.VpcCidr)
	jobs.SetParameterValue(p, parameters_enums.PublicSubnets, stringsToPrimitiveA(network.PublicSubnets))
	jobs.SetParameterValue(p, parameters_enums.PrivateSubnets, stringsToPrimitiveA(network.PrivateSubnets))
	jobs.SetParameterValue(p, parameters_enums.EcsClusterArn, network.EcsClusterArn)
	jobs.SetParameterValue(p, parameters_enums.EcsTaskExecutionRoleArn, network.EcsTaskExecutionRoleArn)
	jobs.SetParameterValue(p, parameters_enums.EnvironmentVariables, env)
	setWebPreviewHandles(p, d.Existing)

	namespace, err := getNamespaceName(p)
	if err != nil {
		return nil, err
	}
	if namespace != d.Settings.NamespaceName {
		return nil, fmt.Errorf("The preview namespace doesn't match the server's (%s vs %s).", namespace, d.Settings.NamespaceName)
	}
	return p, nil
}

// setWebPreviewHandles puts the handles a prior deploy persisted into p, each only
// when set, so the commands reuse those resources instead of creating new ones.
func setWebPreviewHandles(p map[string]interface{}, existing agenttools.PreviewState) {
	if existing.EcrRepositoryUri != "" {
		jobs.SetParameterValue(p, parameters_enums.EcrRepositoryUri, existing.EcrRepositoryUri)
	}
	if existing.AlbSecurityGroupId != "" {
		jobs.SetParameterValue(p, parameters_enums.AlbSecurityGroupId, existing.AlbSecurityGroupId)
	}
	// createAlbIfNeeded reuses them only as a pair.
	if existing.LoadBalancerArn != "" && existing.TargetGroupArn != "" {
		jobs.SetParameterValue(p, parameters_enums.LoadBalancerArn, existing.LoadBalancerArn)
		jobs.SetParameterValue(p, parameters_enums.TargetGroupArn, existing.TargetGroupArn)
	}
	if existing.EcsServiceArn != "" {
		jobs.SetParameterValue(p, parameters_enums.EcsServiceArn, existing.EcsServiceArn)
	}
}

// webPreviewDeploymentName is a preview's DeploymentName: "pv-" and its service key,
// lower-case, every character outside [a-z0-9-] replaced by "-", at most
// webPreviewDeploymentNameMax characters.
func webPreviewDeploymentName(serviceKey string) string {
	name := []byte("pv-" + strings.ToLower(serviceKey))
	for i, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			name[i] = '-'
		}
	}
	if len(name) > webPreviewDeploymentNameMax {
		name = name[:webPreviewDeploymentNameMax]
	}
	return string(name)
}

// webPreviewDockerFile is the service's Dockerfile, "Dockerfile" when unset.
func webPreviewDockerFile(path string) string {
	if path == "" {
		return "Dockerfile"
	}
	return path
}

// webPreviewBuildArgs is a preview's Docker build args: the NAMES of the production
// service's build args, each with the preview configuration variable of that name as
// its value. Production's values never reach a preview build: the agent writes the
// Dockerfile, so it could serve whatever the image is built with. A name with no such
// variable is left out so the Dockerfile's own ARG default applies; left lists those
// names, never a value.
func webPreviewBuildArgs(productionArgs []string, variables map[string]string) (args, left []string) {
	seen := map[string]bool{}
	for _, arg := range productionArgs {
		name, _, _ := strings.Cut(arg, "=")
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		value, ok := variables[name]
		if !ok {
			left = append(left, name)
			continue
		}
		args = append(args, name+"="+value)
	}
	return args, left
}

// webPreviewEnvironmentVariables is the preview configuration's variables as the task
// definition reads them, "K=V\n" lines sorted by key. A value with a line break can't
// be carried that way and is refused, naming the key and never the value.
func webPreviewEnvironmentVariables(variables map[string]string) (string, error) {
	keys := make([]string, 0, len(variables))
	for k := range variables {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if strings.Contains(variables[k], "\n") {
			return "", fmt.Errorf("Preview configuration variable %s contains a line break; backend previews can't pass it.", k)
		}
		b.WriteString(k + "=" + variables[k] + "\n")
	}
	return b.String(), nil
}

func stringsToPrimitiveA(values []string) primitive.A {
	a := make(primitive.A, 0, len(values))
	for _, v := range values {
		a = append(a, v)
	}
	return a
}

// checkWebPreviewBuildDir refuses parameters whose repository directory — what
// MarkDeploymentDone removes when a step finishes — isn't buildDir, the build copy.
func checkWebPreviewBuildDir(parameters map[string]interface{}, buildDir string) error {
	dir, err := commandUtils.GetRepositoryDirectoryPath(parameters)
	if err != nil {
		return err
	}
	if filepath.Clean(dir) != filepath.Clean(buildDir) {
		return fmt.Errorf("the backend preview's build directory %s isn't where its deploy would clean up (%s), so it isn't deployed", buildDir, dir)
	}
	return nil
}

// webPreviewStep is one command's Run.
type webPreviewStep func(parameters map[string]interface{}, logsWriter io.Writer) (map[string]interface{}, error)

// webPreviewDeployStep is the web-service deploy's Run, given the preview seed
// command to run (nil: none) and recording its outcome there.
type webPreviewDeployStep func(parameters map[string]interface{}, logsWriter io.Writer, seed *previewSeedRun) (map[string]interface{}, error)

// webPreviewSteps are the commands a backend preview deploy runs, in order. Tests
// replace them to deploy nowhere.
type webPreviewSteps struct {
	build  webPreviewStep
	upload webPreviewStep
	deploy webPreviewDeployStep
	// stack finds or creates the Task's preview stack security group, admitting
	// port (the database's; 0 without one) from itself: its id, and whether this
	// call created it. Every backend preview runs in it alone.
	stack func(taskID string, apiParameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, port int64) (string, bool, error)
	// removeStack removes a stack group this deploy created when the deploy
	// failed (it keeps one something already uses).
	removeStack func(apiParameters map[string]interface{}, groupID string, logsWriter io.Writer)
	// database prepares the preview's own database (when it has one) in the stack
	// group, with no AWS call: what the API's parameters point at, its keep
	// check and its deploy, which runs beside the API's build.
	database func(stackGroupID string, apiParameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput) (webPreviewDatabase, error)
	// loadBalancer sets up the preview's load balancer before the deploy step,
	// beside the build: the load balancer's security group, the stack group's
	// rule admitting it, the load balancer and target group (waiting until it
	// is available) and the target group's drain. It puts their ids in the
	// parameters it returns (webPreviewLoadBalancerKeys), and calls ready
	// (when not nil) with the load balancer's DNS name as soon as it is known,
	// before the wait. Nil: the deploy step does it all (tests).
	loadBalancer func(parameters map[string]interface{}, logsWriter io.Writer, ready func(dns string)) (map[string]interface{}, error)
	// loadBalancerFailed records the preview's deploy as failed with the load
	// balancer step's error, which the deploy step (deployAwsWebService's
	// MarkDeploymentDone) would have recorded before the step ran beside the
	// build. It runs once every branch has ended, since it removes the build
	// directory. Nil: nothing recorded (tests).
	loadBalancerFailed func(parameters map[string]interface{}, err error)
	// buildkitContext makes the build directory readable by rootless BuildKit
	// (the agentbox user) before a BuildKit build; nil leaves it as it is.
	buildkitContext func(dir string) error
	// loadBalancerDNS reads the DNS name of the load balancer the deploy created or
	// reused.
	loadBalancerDNS func(parameters map[string]interface{}) (string, error)
	// service reads the preview's live ECS service (nil: none), and keep runs
	// the preview migrate and seed commands from a task definition the service
	// already runs: what a deploy whose inputs didn't change does instead of
	// build, upload and deploy (webPreviewDeploys).
	service func(parameters map[string]interface{}) (*ecsTypes.Service, error)
	keep    func(parameters map[string]interface{}, taskDefinitionArn string, logsWriter io.Writer, seed *previewSeedRun) error
}

// productionWebPreviewSteps are production's own commands.
func productionWebPreviewSteps() webPreviewSteps {
	return webPreviewSteps{
		build:        (&BuildDockerImage{}).Run,
		upload:       newUploadDockerImageToEcr().Run,
		deploy:       deployAwsWebServicePreview,
		stack:        ensureWebPreviewStack,
		removeStack:  removeWebPreviewStack,
		database:     prepareWebPreviewDatabase,
		loadBalancer: createWebPreviewLoadBalancer,
		loadBalancerFailed: func(parameters map[string]interface{}, err error) {
			<-MarkDeploymentDone(parameters, err)
		},
		// The build directory is the runner's root-owned 0700 copy; rootless
		// BuildKit reads it as the agentbox user.
		buildkitContext: chownTreeToAgentbox,
		loadBalancerDNS: func(parameters map[string]interface{}) (string, error) {
			elbClient, err := cloud_api_clients.GetElbClient(parameters)
			if err != nil {
				return "", err
			}
			return describeLoadBalancerDNS(elbClient, parameters)
		},
		service: describeWebPreviewService,
		keep:    runKeptWebPreviewCommands,
	}
}

// webPreviewDeployer deploys backend previews for one Step Job.
type webPreviewDeployer struct {
	organizationIDNamespace string
	organizationIdFromJob   string
	region                  int64
	// taskID names the Task's preview stack security group.
	taskID string
	steps  webPreviewSteps
	// deploys is the QA stage's memo of its backend preview deploys, so a
	// round's deploy from unchanged inputs keeps the running one; nil
	// everywhere else, where every deploy is a full one.
	deploys *webPreviewDeploys
}

// deploy is DeployWebServicePreviewDeps.Deploy: the parameters map and its checks,
// the secret files, then the preview's own database when it has one, the image's
// build and upload and the load balancer at the same time, then the web-service
// deploy, and the load balancer's DNS name.
func (d webPreviewDeployer) deploy(ctx context.Context, in agenttools.WebServicePreviewDeployInput) (agenttools.WebServicePreviewDeployOutput, error) {
	parameters, err := buildWebPreviewParameters(webPreviewParametersInput{
		OrganizationIDNamespace: d.organizationIDNamespace,
		OrganizationIdFromJob:   d.organizationIdFromJob,
		Region:                  d.region,
		Now:                     time.Now(),
		Deploy:                  in,
	})
	if err != nil {
		return agenttools.WebServicePreviewDeployOutput{}, err
	}
	// Before anything else: every step's failure, and the deploy's success, removes
	// this directory.
	if err := checkWebPreviewBuildDir(parameters, in.BuildDir); err != nil {
		return agenttools.WebServicePreviewDeployOutput{}, err
	}
	repoDir, _ := jobs.GetParameterValue[string](parameters, parameters_enums.RepoDirectoryPath)
	dockerFile, _ := jobs.GetParameterValue[string](parameters, parameters_enums.DockerFilePath)
	dockerFilePath := filepath.Join(repoDir, dockerFile)
	if info, err := os.Stat(dockerFilePath); err != nil || info.IsDir() || agenttools.CheckInside(repoDir, dockerFilePath) != nil {
		return agenttools.WebServicePreviewDeployOutput{}, fmt.Errorf("%s's Dockerfile %s isn't in its root directory %q, so its backend preview can't be built", in.Service.DeploymentName, dockerFile, in.RootDirectory)
	}
	// A Dockerfile that mounts build secrets is built with BuildKit and offered the
	// chosen service's own preview build secrets — never another service's, never
	// Preview configuration variables, QA's wired values or production's build
	// secrets.
	setWebPreviewBuildSecrets(parameters, dockerFilePath, in.Service, in.BuildLogs)
	// The Step log only (BuildLogs never reaches the agent), and names only.
	if _, left := webPreviewBuildArgs(in.Service.DockerBuildArgs, in.Settings.Variables); len(left) > 0 && in.BuildLogs != nil {
		io.WriteString(in.BuildLogs, fmt.Sprintf("Backend preview: build args left out, with no usable Preview configuration variable of the same name: %s\n", strings.Join(left, ", ")))
	}
	if in.Settings.ConfigurationSet {
		if err := agenttools.WritePreviewFiles(repoDir, in.Settings.Files); err != nil {
			return agenttools.WebServicePreviewDeployOutput{}, err
		}
	}
	// After the secret files: BuildKit reads the whole context, them included.
	if _, err := jobs.GetParameterValue[map[string]string](parameters, parameters_enums.BuildSecrets); err == nil && d.steps.buildkitContext != nil {
		if err := d.steps.buildkitContext(in.BuildDir); err != nil {
			return agenttools.WebServicePreviewDeployOutput{}, fmt.Errorf("preparing the backend preview's build directory for BuildKit: %w", err)
		}
	}
	return d.deployInStack(ctx, parameters, in)
}

// deployInStack deploys the preview in the Task's preview stack group, never
// the VPC's default group: its database (when it has one), its image and its
// load balancer at the same time, then its service. A stack group this call
// created is removed again when the deploy fails.
func (d webPreviewDeployer) deployInStack(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput) (out agenttools.WebServicePreviewDeployOutput, err error) {
	if ctx.Err() != nil {
		return out, errors.New("the backend preview's deploy was cancelled")
	}
	if d.steps.stack == nil {
		return out, errors.New("deployment.io can't deploy backend previews here")
	}
	var port int64
	if in.Database != nil {
		port = in.Database.Port
	}
	// In production this also grants the runner the web-service deploy policy
	// (ensureWebPreviewStack), the one grant the load balancer, database and
	// service steps make: it runs here alone, so their own grant calls, at the
	// same time, find it made and only read the policy.
	groupID, created, err := d.steps.stack(d.taskID, parameters, in, port)
	if err != nil {
		return out, agenttools.WebPreviewDeployFailed(fmt.Errorf("the preview's security group: %w", err))
	}
	if created && d.steps.removeStack != nil {
		defer func() {
			if err != nil {
				d.steps.removeStack(parameters, groupID, in.Logs)
			}
		}()
	}
	jobs.SetParameterValue(parameters, parameters_enums.TaskSecurityGroupIds, stringsToPrimitiveA([]string{groupID}))
	stack := webPreviewStackState{groupID: groupID, created: created}
	if in.Database != nil {
		db, err := d.prepareDatabase(ctx, groupID, parameters, in)
		if err != nil {
			return out, err
		}
		if db.release != nil {
			defer db.release()
		}
		kept, err := d.keepDatabase(db, in)
		if err != nil {
			return out, err
		}
		if !kept {
			stack.database = &db
		}
	}
	if d.deploys == nil {
		return d.runSteps(ctx, parameters, in, stack.database)
	}
	// Here the environment, build args, preview migrate command and preview
	// files are final, and whether the database was kept is known.
	return d.deployUnlessUnchanged(ctx, parameters, in, stack)
}

// prepareDatabase prepares the preview's own database and points the API's
// parameters at it, before the build reads them.
func (d webPreviewDeployer) prepareDatabase(ctx context.Context, stackGroupID string, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput) (webPreviewDatabase, error) {
	if err := ctx.Err(); err != nil {
		return webPreviewDatabase{}, errors.New("the backend preview's deploy was cancelled")
	}
	if d.steps.database == nil {
		return webPreviewDatabase{}, errors.New("deployment.io can't deploy preview databases here")
	}
	db, err := d.steps.database(stackGroupID, parameters, in)
	if err != nil {
		return webPreviewDatabase{}, agenttools.WebPreviewDeployFailed(fmt.Errorf("the preview database: %w", err))
	}
	if err := setWebPreviewDatabaseParameters(parameters, in, db); err != nil {
		if db.release != nil {
			db.release()
		}
		return webPreviewDatabase{}, err
	}
	return db, nil
}

// keepDatabase is db's keep check: true when its running database is kept,
// with its data, instead of deployed.
func (d webPreviewDeployer) keepDatabase(db webPreviewDatabase, in agenttools.WebServicePreviewDeployInput) (bool, error) {
	if db.unchanged == nil {
		return false, nil
	}
	kept, err := db.unchanged()
	if err != nil {
		return false, agenttools.WebPreviewDeployFailed(fmt.Errorf("the preview database: %w", err))
	}
	if kept {
		logWebPreview(in.Logs, fmt.Sprintf("Preview database: keeping the running %s and its data\n", in.Database.Image))
	}
	return kept, nil
}

// runSteps runs the deploy's commands on parameters, deploying database (nil:
// none, or kept) beside them, stopping between them once ctx is cancelled (a
// command itself runs to its end), and reads the load balancer.
func (d webPreviewDeployer) runSteps(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, database *webPreviewDatabase) (agenttools.WebServicePreviewDeployOutput, error) {
	run := webPreviewRun{database: database, seed: newWebPreviewSeedRun(in)}
	parameters, err := d.runCommands(ctx, parameters, in, run)
	if err != nil {
		return agenttools.WebServicePreviewDeployOutput{}, err
	}
	return d.deployedOutput(parameters, run.seed)
}

// newWebPreviewSeedRun is the seed in's API deploy runs (nil: none). Only the
// API's own deploy runs the seed: never the preview database's.
func newWebPreviewSeedRun(in agenttools.WebServicePreviewDeployInput) *previewSeedRun {
	if in.Seed == nil {
		return nil
	}
	return &previewSeedRun{seed: *in.Seed}
}

// webPreviewLoadBalancerKeys are the parameters the load balancer step sets for
// the deploy step.
var webPreviewLoadBalancerKeys = []parameters_enums.Key{
	parameters_enums.AlbSecurityGroupId,
	parameters_enums.LoadBalancerArn,
	parameters_enums.TargetGroupArn,
}

// webPreviewRun is what a full deploy deploys beside the API's image.
type webPreviewRun struct {
	// database is the preview's own database to deploy; nil: none, or kept.
	database *webPreviewDatabase
	// seed is the preview seed command the deploy step runs; nil: none.
	seed *previewSeedRun
}

// runCommands runs, at the same time, run's database deploy, the build then
// the upload, and the load balancer step; once all have ended, the web-service
// deploy on the build's parameters with the load balancer's ids. It returns the
// parameters the deploy returned.
func (d webPreviewDeployer) runCommands(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, run webPreviewRun) (map[string]interface{}, error) {
	parameters, err := d.runBranches(ctx, parameters, in, run.database)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.New("the backend preview's deploy was cancelled")
	}
	next, err := d.steps.deploy(parameters, in.Logs, run.seed)
	if err != nil {
		return nil, agenttools.WebPreviewDeployFailed(err)
	}
	if next != nil {
		parameters = next
	}
	return parameters, nil
}

// runBranches runs the deploy's branches at the same time, each on its own
// shallow copy of parameters, and waits for all of them: the database's deploy
// (database; nil: none), the image's build and upload, and the load balancer.
// When any fails it returns the first failure in that order; else the image's
// parameters with the load balancer's ids. The branches write to in's logs
// through writers that serialize each write.
func (d webPreviewDeployer) runBranches(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, database *webPreviewDatabase) (map[string]interface{}, error) {
	writers := agenttools.SerializedWriters(in.Logs, in.BuildLogs)
	logs, buildLogs := writers[0], writers[1]
	var ready func(string)
	if in.LoadBalancerReady != nil {
		var once sync.Once
		ready = func(dns string) { once.Do(func() { in.LoadBalancerReady(dns) }) }
	}
	var wg sync.WaitGroup
	var databaseErr, imageErr, loadBalancerErr error
	var imageParameters, loadBalancerParameters map[string]interface{}
	if database != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			databaseErr = d.deployDatabase(ctx, *database, in, logs)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		imageParameters, imageErr = d.buildImage(ctx, maps.Clone(parameters), buildLogs, logs)
	}()
	if d.steps.loadBalancer != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loadBalancerParameters, loadBalancerErr = d.createLoadBalancer(ctx, maps.Clone(parameters), logs, ready)
		}()
	}
	wg.Wait()
	for _, err := range []error{databaseErr, imageErr} {
		if err != nil {
			return nil, err
		}
	}
	if loadBalancerErr != nil {
		if d.steps.loadBalancerFailed != nil {
			d.steps.loadBalancerFailed(imageParameters, loadBalancerErr)
		}
		return nil, loadBalancerErr
	}
	return withLoadBalancerKeys(imageParameters, loadBalancerParameters)
}

// withLoadBalancerKeys is parameters with the load balancer step's
// webPreviewLoadBalancerKeys from loadBalancer (nil: none ran).
func withLoadBalancerKeys(parameters, loadBalancer map[string]interface{}) (map[string]interface{}, error) {
	for _, k := range webPreviewLoadBalancerKeys {
		key, err := k.Key()
		if err != nil {
			return nil, err
		}
		if v, ok := loadBalancer[key]; ok {
			parameters[key] = v
		}
	}
	return parameters, nil
}

// deployDatabase deploys the preview's own database, waiting until it runs.
func (d webPreviewDeployer) deployDatabase(ctx context.Context, db webPreviewDatabase, in agenttools.WebServicePreviewDeployInput, logs io.Writer) error {
	if err := ctx.Err(); err != nil {
		return errors.New("the backend preview's deploy was cancelled")
	}
	if db.deploy == nil {
		return agenttools.WebPreviewDeployFailed(errors.New("the preview database: deployment.io can't deploy preview databases here"))
	}
	logWebPreview(logs, fmt.Sprintf("Preview database: deploying %s\n", in.Database.Image))
	if err := db.deploy(logs); err != nil {
		return agenttools.WebPreviewDeployFailed(fmt.Errorf("the preview database: %w", err))
	}
	return nil
}

// buildImage builds the preview's image, then uploads it, on parameters, and
// returns the parameters the upload returned.
func (d webPreviewDeployer) buildImage(ctx context.Context, parameters map[string]interface{}, buildLogs, logs io.Writer) (map[string]interface{}, error) {
	for _, step := range []struct {
		run  webPreviewStep
		logs io.Writer
	}{{d.steps.build, buildLogs}, {d.steps.upload, logs}} {
		if err := ctx.Err(); err != nil {
			return nil, errors.New("the backend preview's deploy was cancelled")
		}
		next, err := step.run(parameters, step.logs)
		if err != nil {
			return nil, agenttools.WebPreviewDeployFailed(err)
		}
		if next != nil {
			parameters = next
		}
	}
	return parameters, nil
}

// createLoadBalancer runs the load balancer step on parameters.
func (d webPreviewDeployer) createLoadBalancer(ctx context.Context, parameters map[string]interface{}, logs io.Writer, ready func(string)) (map[string]interface{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.New("the backend preview's deploy was cancelled")
	}
	next, err := d.steps.loadBalancer(parameters, logs, ready)
	if err != nil {
		return nil, agenttools.WebPreviewDeployFailed(err)
	}
	if next == nil {
		next = parameters
	}
	return next, nil
}

// deployedOutput is a deploy's output: its load balancer's DNS name and how
// seed (nil: none) ended.
func (d webPreviewDeployer) deployedOutput(parameters map[string]interface{}, seed *previewSeedRun) (agenttools.WebServicePreviewDeployOutput, error) {
	dns, err := d.steps.loadBalancerDNS(parameters)
	if err != nil {
		return agenttools.WebServicePreviewDeployOutput{}, agenttools.WebPreviewDeployFailed(err)
	}
	out := agenttools.WebServicePreviewDeployOutput{LoadBalancerDNS: dns}
	if seed != nil {
		out.Seed = seed.outcome
	}
	return out, nil
}

// elbLoadBalancersAPI is the part of the ELB client describeLoadBalancerDNS uses.
type elbLoadBalancersAPI interface {
	DescribeLoadBalancers(ctx context.Context, params *elasticloadbalancingv2.DescribeLoadBalancersInput, optFns ...func(*elasticloadbalancingv2.Options)) (*elasticloadbalancingv2.DescribeLoadBalancersOutput, error)
}

// describeLoadBalancerDNS reads the DNS name of the deploy's load balancer by its name
// (getAlbName). createAlbIfNeeded never puts it in the parameters map, and returns
// without it when it reuses the load balancer, so the map can't say.
func describeLoadBalancerDNS(elbClient elbLoadBalancersAPI, parameters map[string]interface{}) (string, error) {
	name, err := getAlbName(parameters)
	if err != nil {
		return "", err
	}
	out, err := elbClient.DescribeLoadBalancers(context.TODO(), &elasticloadbalancingv2.DescribeLoadBalancersInput{
		Names: []string{name},
	})
	if err != nil {
		return "", fmt.Errorf("describe load balancer %s: %w", name, err)
	}
	if out == nil || len(out.LoadBalancers) == 0 || aws.ToString(out.LoadBalancers[0].DNSName) == "" {
		return "", fmt.Errorf("load balancer %s has no DNS name", name)
	}
	return aws.ToString(out.LoadBalancers[0].DNSName), nil
}
