package agenttools

// deploy_web_service_preview.go implements the agent-invoked `deploy_web_service_preview`
// MCP tool: the backend preview of a repository deployment.io deploys as a web service
// built from a Dockerfile. The runner builds the image from a copy of the agent's
// working tree, with the org's preview configuration, and deploys it through the same
// commands production uses — ECR, the preview's own load balancer, an ECS service with
// Service Connect — then puts a CloudFront distribution in front of the load balancer
// so the preview has an https URL. The deploy itself is injected (Deploy) because the
// commands package owns those steps.
//
// Like deploy_static_site_preview's runner-built path, a deploy runs in the background,
// one per service; a call waits for it at most previewBuildCallWait and a later call
// with the same arguments attaches to it.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	agentmcp "github.com/deployment-io/deployment-runner/agent_mcp"
)

// DeployWebServicePreviewDeps is the task-scoped context the deploy_web_service_preview
// handler closes over, built once per agent run.
type DeployWebServicePreviewDeps struct {
	Region      string    // the runner's region string, e.g. "us-east-1"
	WorkDirHost string    // host path of the bind-mounted /work
	LogsWriter  io.Writer // the Step Job's log writer; deploy progress streams here

	// Store find-or-creates the persisted web-service preview record and saves the
	// CloudFront distribution back onto it.
	Store PreviewStore

	// DatabaseStore find-or-creates the persisted record of the preview's own
	// database, a private service of the Task ("<service key>-db"). Nil: no
	// preview databases.
	DatabaseStore PreviewStore

	// Record is the agent run's preview record, shared with the static tool and the
	// verify tools: the URL this tool returns is added to it.
	Record *PreviewRecord

	// Repositories are the Task's repositories in checkout order, as for
	// DeployStaticSitePreviewDeps.
	Repositories []tasks.RepositoryEntry

	// Settings asks deployment-server how the org deploys the repository at cloneURL
	// as a web service, with the org's preview configuration and the region's
	// network. The configuration's values reach the deploy and nothing else.
	Settings func(cloneURL string) (task_previews.WebServicePreviewSettingsReplyV1, error)

	// Deploy builds and deploys the preview with production's web-service steps and
	// returns its load balancer's DNS name. A refusal is returned as is; a failed
	// step as WebPreviewDeployFailed.
	Deploy func(ctx context.Context, in WebServicePreviewDeployInput) (WebServicePreviewDeployOutput, error)

	// BuildCloudFront lazily constructs the CloudFront client (runner IAM role).
	BuildCloudFront func() (WebPreviewCloudFront, error)

	// MergeResult, when set, gives the preview's build the merge result of its
	// repository instead of a copy of the working tree, exactly as
	// DeployStaticSitePreviewDeps.MergeResult does. Set by the QA stage only; nil
	// (implement and fix runs) builds the branch as built.
	MergeResult MergeResultProvider

	// Distributions remembers the distributions created by the deploys that share
	// it: RegisterDeployWebServicePreview makes one per agent run when unset, and
	// the QA stage passes one to every round.
	Distributions *WebPreviewDistributions

	// TestUsers are the test users of the previews these deploys seed, shared as
	// Distributions is: RegisterDeployWebServicePreview makes one per agent run
	// when unset, and the QA stage passes one to every round.
	TestUsers *PreviewTestUsers

	// PrepareBuild, when set, prepares the build copy before the image is
	// built: buildDir is the copy (PreviewBuildSource), serviceDir the service's
	// directory in it. An error fails the deploy as it is. Set by the QA stage
	// only, for a backend built against another repository's change; nil
	// (implement and fix runs, production) builds the copy as it is.
	PrepareBuild func(ctx context.Context, repository, buildDir, serviceDir string) error

	// SaveTestUsers, when set, is told once per deploy that got a preview id the
	// test users that preview's seed created: every user TestUsers has for it
	// when the seed succeeded and the deploy didn't fail, else none. It gets
	// passwords, so it never logs them, and it can't fail the deploy. Nil: not
	// saved.
	SaveTestUsers func(previewID string, users []PreviewTestUser)

	// Hostnames and HostnamePlan serve the previews at their hostnames, as
	// DeployStaticSitePreviewDeps' do; nil Hostnames keeps every preview at its
	// cloudfront.net URL.
	Hostnames    *PreviewHostnames
	HostnamePlan *PreviewHostnamePlan
}

// WebPreviewDistributions are the CloudFront distributions created by the deploys
// that share it, by preview id. SavePreview only queues a save, so a later deploy's
// EnsurePreview can still return none; without these it would create a second
// distribution and the preview's URL would change.
type WebPreviewDistributions struct {
	mu   sync.Mutex
	byID map[string]PreviewState
}

// NewWebPreviewDistributions is an empty distributions memo.
func NewWebPreviewDistributions() *WebPreviewDistributions {
	return &WebPreviewDistributions{byID: map[string]PreviewState{}}
}

func (d *WebPreviewDistributions) remember(previewID string, s PreviewState) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.byID[previewID] = s
}

// fill returns existing with the distribution this run created for previewID when
// existing has none on record yet.
func (d *WebPreviewDistributions) fill(previewID string, existing PreviewState) PreviewState {
	if d == nil || existing.CloudFrontDistributionID != "" {
		return existing
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if s, ok := d.byID[previewID]; ok {
		existing.CloudFrontDistributionID = s.CloudFrontDistributionID
		existing.CloudFrontDistributionArn = s.CloudFrontDistributionArn
		existing.CloudFrontDomainName = s.CloudFrontDomainName
	}
	return existing
}

// WebServicePreviewDeployInput is one backend preview deploy.
type WebServicePreviewDeployInput struct {
	PreviewID string // the preview Deployment's id
	// ServiceKey is the preview's service name in the Task (its record's key).
	ServiceKey string
	// BuildDir is the build copy directory (PreviewBuildSource), beside the work dir.
	BuildDir string
	// RootDirectory is Service.RootDirectory, cleaned: "" for the repository root.
	RootDirectory string
	Service       task_previews.WebServicePreviewSettingsV1
	// Settings is the reply Service came from: the preview configuration, the
	// network and the preview namespace.
	Settings task_previews.WebServicePreviewSettingsReplyV1
	// Existing is what EnsurePreview returned: the handles a prior deploy persisted.
	Existing PreviewState
	// Database is the preview's own database, deployed before the API, which
	// then runs against it (and the preview migrate command, if set, with it). Nil: none, and
	// the API deploys exactly as without one.
	Database *PreviewDatabaseDeploy
	// Seed is the preview seed command the API's deploy runs right after the
	// preview migrate command, and its test users. Nil: none.
	Seed *WebServicePreviewSeed
	// WiredNames are the names of Settings.Variables the QA stage set (sorted; nil
	// for the tool). The database's value of such a name replaces it in the build
	// args as well as the environment.
	WiredNames []string
	// BuildLogs gets the image build's output: the Step log only, since a build can
	// print the preview configuration. Logs gets every later step's.
	BuildLogs io.Writer
	Logs      io.Writer
	// LoadBalancerReady, when set, is called at most once, from any goroutine,
	// with the DNS name of the preview's load balancer as soon as it is known,
	// before the deploy waits for the load balancer to be available. Not called
	// by a deploy that creates no load balancer (one that keeps the running
	// preview).
	LoadBalancerReady func(dns string)
}

// WebServicePreviewDeployOutput is what a deploy that got as far as the load balancer
// returns.
type WebServicePreviewDeployOutput struct {
	LoadBalancerDNS string
	// Seed is how the preview seed command ended.
	Seed PreviewSeedOutcome
}

// WebServicePreviewDeployed is a backend preview deploy that finished: the ECS
// service was created or updated, not necessarily serving yet.
type WebServicePreviewDeployed struct {
	URL        string
	HealthURL  string
	Deployment string // the production deployment it's built like
	// database is the preview's own database (the tool's result reports it);
	// DatabaseNote says why it has none.
	database     *previewDatabaseResult
	DatabaseNote string
	// TestUsers is previewTestUsersSummary: the roles and how the seed ended, ""
	// when the service sets neither.
	TestUsers string
	LogTail   string
	// PreviewID is the preview Deployment's id: its test users' key in
	// DeployWebServicePreviewDeps.TestUsers.
	PreviewID string
	// Seed is how the preview seed command ended.
	Seed PreviewSeedOutcome
	// SeedCommand is the preview seed command the deploy ran; empty when the
	// service has none.
	SeedCommand string
	// Roles are the service's roles in their saved order, and SignIn its
	// sign-in request (nil: none): with a seed that succeeded, QA can sign in
	// as each role's test user.
	Roles  []task_previews.PreviewRoleV1
	SignIn *task_previews.PreviewSignInV1
	// BrowserSignInPath is the service's browser sign-in page (trimmed; "":
	// none): with a seed that succeeded, QA can sign in as each role's test
	// user on the pages of a site preview connected to this one.
	BrowserSignInPath string
}

// WebPreviewDeployFailed is the error of a failed step of a backend preview deploy.
func WebPreviewDeployFailed(err error) error {
	return fmt.Errorf("The backend preview's deploy failed: %w", err)
}

// webPreviewDeployingMessage is a call's answer while its service's deploy is still
// running.
const webPreviewDeployingMessage = "The backend preview is still deploying (a new one takes about 5 minutes). Call deploy_web_service_preview again with the same arguments to wait for it."

// deployWebServicePreviewResult is the JSON the agent receives from a tools/call.
// It never contains a value of the preview configuration.
type deployWebServicePreviewResult struct {
	URL        string `json:"url"`
	HealthURL  string `json:"health_url"`
	Status     string `json:"status"`
	Deployment string `json:"deployment"`
	Note       string `json:"note,omitempty"`
	// Database is the preview's own database; DatabaseNote says why it has none.
	Database     *previewDatabaseResult `json:"database,omitempty"`
	DatabaseNote string                 `json:"database_note,omitempty"`
	// TestUsers says which test users the preview seed command created; never an
	// email or a password.
	TestUsers string `json:"test_users,omitempty"`
	LogTail   string `json:"log_tail,omitempty"`
}

const deployWebServicePreviewInputSchema = `{
  "type": "object",
  "properties": {
    "repository": {
      "type": "string",
      "description": "The repository's directory under /work (e.g. \"0-acme/api\") that deployment.io deploys as a web service."
    },
    "root_directory": {
      "type": "string",
      "description": "Only when the tool asks for it: the root directory of the web service to preview, for a repository deployment.io deploys as several web services (\"\" for the repository root)."
    }
  },
  "required": ["repository"]
}`

// RegisterDeployWebServicePreview registers the deploy_web_service_preview tool. The
// returned stop waits for the deploys still running (their steps can't be cancelled)
// and their build copies to be removed; call it when the agent run ends.
func RegisterDeployWebServicePreview(s *agentmcp.Server, deps DeployWebServicePreviewDeps) (stop func()) {
	builds := newPreviewBuildsPending("deploying", webPreviewDeployingMessage)
	if deps.Distributions == nil {
		deps.Distributions = NewWebPreviewDistributions()
	}
	if deps.TestUsers == nil {
		deps.TestUsers = NewPreviewTestUsers()
	}
	s.Register(agentmcp.Tool{
		Name: "deploy_web_service_preview",
		Description: "Deploy the backend preview of a repository deployment.io deploys as a web service built from a " +
			"Dockerfile, and return its https URL. deployment.io builds the image from your working tree with the service's " +
			"Dockerfile and the org's preview configuration (you never see that configuration) and deploys it the way " +
			"production does, on its own load balancer behind CloudFront. Pass repository (its directory under /work), and " +
			"root_directory only when the tool asks for it. A deploy takes several minutes: while it runs the result is " +
			"status \"deploying\" — call again with the same arguments to wait for it. Status \"deployed\" means the service " +
			"was created or updated, not that it's serving yet: call verify_preview_reachable on health_url until it is live " +
			"(a new preview takes a few minutes). Re-call to redeploy after changes; the same URL is reused. When the service's " +
			"code needs a Postgres, MySQL or MongoDB database, deployment.io runs a throwaway one beside the preview, points the " +
			"service's database variables at it and, when a person set a preview migrate command for the service, runs it " +
			"against the database first: " +
			"`database` in the result says which, from which files, and whether migrations ran; `database_note` says why " +
			"there is none. When a person set a preview seed command, it runs after the migrations on every deploy; " +
			"`test_users` says which test users it created.",
		InputSchema: json.RawMessage(deployWebServicePreviewInputSchema),
		Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
			return handleDeployWebServicePreview(ctx, deps, builds, args)
		},
	})
	return builds.stop
}

// webServicePreviewPlan is everything a backend preview deploy needs, decided before
// it starts.
type webServicePreviewPlan struct {
	repository    string // "<idx>-<name>"
	service       task_previews.WebServicePreviewSettingsV1
	rootDirectory string // service.RootDirectory, cleaned
	serviceName   string
	settings      task_previews.WebServicePreviewSettingsReplyV1
	// wired are variables the QA stage sets on top of the preview configuration's
	// (the origins of the site previews that call it); nil for the tool.
	wired map[string]string
	// checkout, set for a companion (PlanCompanionWebServicePreview), writes its
	// source into a new build directory: its preview never builds from the work
	// dir (PreviewBuildSource).
	checkout func(ctx context.Context, dir string) error
}

func handleDeployWebServicePreview(ctx context.Context, deps DeployWebServicePreviewDeps, builds *previewBuilds, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Repository    string  `json:"repository"`
		RootDirectory *string `json:"root_directory"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("invalid arguments: %w", err)
		}
	}
	if strings.TrimSpace(args.Repository) == "" {
		return "", errors.New("repository is required: the repository's directory under /work")
	}
	started := time.Now()
	request := strings.TrimSpace(args.Repository) + "\x00"
	if args.RootDirectory != nil {
		request += "root:" + trimRootDirectory(*args.RootDirectory)
	}
	if out, err, ok := builds.attach(ctx, request, previewBuildCallWait); ok {
		return out, err
	}
	plan, err := planWebServicePreview(ctx, deps, args.Repository, args.RootDirectory)
	if err != nil {
		return "", err
	}
	return builds.callFor(ctx, request, plan.serviceName, func(buildCtx context.Context) (string, error) {
		deployed, err := runWebServicePreview(buildCtx, deps, plan)
		if err != nil {
			return "", err
		}
		return marshalResult(deployWebServicePreviewResult{
			URL:        deployed.URL,
			HealthURL:  deployed.HealthURL,
			Status:     "deployed",
			Deployment: deployed.Deployment,
			Note: "The ECS service was created or updated; it isn't known to be serving yet. Call verify_preview_reachable on " +
				"health_url until it is live — a new preview takes a few minutes to start and for CloudFront to propagate.",
			Database:     deployed.database,
			DatabaseNote: deployed.DatabaseNote,
			TestUsers:    deployed.TestUsers,
			LogTail:      deployed.LogTail,
		})
	}, previewBuildCallWait-time.Since(started))
}

// DeployWebServicePreview is deploy_web_service_preview's plan and deploy of the
// backend preview of repository (its only web service: no root_directory), run
// synchronously. The QA stage deploys backends with it; the tool runs the same
// planWebServicePreview and runWebServicePreview, the deploy in the background.
func DeployWebServicePreview(ctx context.Context, deps DeployWebServicePreviewDeps, repository string) (WebServicePreviewDeployed, error) {
	plan, err := planWebServicePreview(ctx, deps, repository, nil)
	if err != nil {
		return WebServicePreviewDeployed{}, err
	}
	return runWebServicePreview(ctx, deps, plan)
}

// CheckWebServicePreview is deploy_web_service_preview's own decision, without
// deploying anything: nil when repository has a backend preview (one managed web
// service built from a Dockerfile in the runner's region), else the refusal.
func CheckWebServicePreview(deps DeployWebServicePreviewDeps, repository string) error {
	_, err := planWebServicePreview(context.Background(), deps, repository, nil)
	return err
}

// planWebServicePreview resolves repository among the Task's repositories, asks
// deployment-server how it's deployed as a web service and chooses the service.
func planWebServicePreview(ctx context.Context, deps DeployWebServicePreviewDeps, repository string, rootDirectory *string) (webServicePreviewPlan, error) {
	repoDir, entry, err := resolveTaskRepository(deps.Repositories, repository)
	if err != nil {
		return webServicePreviewPlan{}, err
	}
	if deps.Settings == nil || deps.Deploy == nil {
		return webServicePreviewPlan{}, fmt.Errorf("deployment.io can't deploy backend previews here")
	}
	settings, err := lookupWithin(ctx, deps.Settings, entry.CloneURL,
		"deployment.io didn't answer in time; call deploy_web_service_preview again")
	if err != nil {
		return webServicePreviewPlan{}, fmt.Errorf("look up how deployment.io deploys %s: %w", repoDir, err)
	}
	service, err := chooseWebService(settings, repoDir, rootDirectory, deps.Region, entry.BaseBranch)
	if err != nil {
		return webServicePreviewPlan{}, err
	}
	root, err := cleanRelativeDir(service.RootDirectory)
	if err != nil {
		return webServicePreviewPlan{}, fmt.Errorf("%s's root directory: %w", service.DeploymentName, err)
	}
	serviceName, ok := webPreviewServiceKey(repoDir, root)
	if !ok {
		return webServicePreviewPlan{}, fmt.Errorf("could not derive a service name for %s", service.DeploymentName)
	}
	return webServicePreviewPlan{
		repository:    repoDir,
		service:       service,
		rootDirectory: root,
		serviceName:   serviceName,
		settings:      settings,
	}, nil
}

// webPreviewServiceKey is the key of the backend preview of the service at root in
// repoDir: deriveServiceName's readable key with a hash of the exact repository and
// root appended, since that key collapses distinct paths ("services/api-v1" and
// "services/api/v1") into one. The repository's "<idx>-" prefix is left out of the
// hash, as deriveServiceName leaves it out of the key.
func webPreviewServiceKey(repoDir, root string) (string, bool) {
	key, ok := deriveServiceName(repoDir + "/" + root)
	if !ok {
		return "", false
	}
	repo := strings.Trim(filepath.ToSlash(repoDir), "/")
	if i := strings.IndexByte(repo, '-'); i > 0 && isAllDigits(repo[:i]) {
		repo = repo[i+1:]
	}
	sum := sha256.Sum256([]byte(repo + "\x00" + root))
	return key + "-" + hex.EncodeToString(sum[:4]), true
}

// chooseWebService picks the web service to preview from settings: the one whose
// root directory is rootDirectory (when given) and whose region is region. Several
// there with different root directories are different services: the agent passes
// root_directory. Several with the same one are copies of one service (Staging and
// Production): the one preferTaskBranchServices leaves, deploying baseBranch (the
// Task repository's base branch) in a Production environment. Every other outcome
// is the refusal the agent sees.
func chooseWebService(settings task_previews.WebServicePreviewSettingsReplyV1, repository string, rootDirectory *string, region, baseBranch string) (task_previews.WebServicePreviewSettingsV1, error) {
	if len(settings.Services) == 0 {
		if len(settings.RuntimeBuiltServices) == 0 {
			return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("deployment.io doesn't deploy %s as a web service, so it has no backend preview.", repository)
		}
		return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("%s build from a language runtime; backend previews need a Dockerfile.", strings.Join(settings.RuntimeBuiltServices, ", "))
	}
	if !settings.NetworkReady {
		return task_previews.WebServicePreviewSettingsV1{}, errors.New(settings.NetworkMissingReason)
	}
	candidates := settings.Services
	if rootDirectory != nil {
		want := trimRootDirectory(*rootDirectory)
		var matches []task_previews.WebServicePreviewSettingsV1
		for _, s := range candidates {
			if trimRootDirectory(s.RootDirectory) == want {
				matches = append(matches, s)
			}
		}
		if len(matches) == 0 {
			return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("%s has no web service with root directory %q here (%s).", repository, want, webServiceRoots(candidates))
		}
		candidates = matches
	}
	var inRegion []task_previews.WebServicePreviewSettingsV1
	for _, s := range candidates {
		if s.Region == region {
			inRegion = append(inRegion, s)
		}
	}
	switch len(inRegion) {
	case 0:
		return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("%s's web service is deployed in %s, not in this runner's region (%s).", repository, webServiceRegions(candidates), region)
	case 1:
		return inRegion[0], nil
	}
	// Different services of the repository (different root directories): the agent
	// chooses one with root_directory. The branch and environment only choose
	// between copies of one service, never between services.
	if rootDirectory == nil && !sameWebServiceRoot(inRegion) {
		names := make([]string, 0, len(inRegion))
		for _, s := range inRegion {
			names = append(names, s.DeploymentName)
		}
		return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("%s is deployed as several web services here (%s); pass root_directory to choose one.", repository, strings.Join(names, ", "))
	}
	remaining := preferTaskBranchServices(inRegion, baseBranch)
	if len(remaining) == 1 {
		return remaining[0], nil
	}
	described := make([]string, 0, len(remaining))
	for _, s := range remaining {
		d := fmt.Sprintf("%s in %s", s.DeploymentName, s.EnvironmentName)
		if s.Branch != "" {
			d += ", from " + s.Branch
		}
		described = append(described, d)
	}
	return task_previews.WebServicePreviewSettingsV1{}, fmt.Errorf("%s is deployed as several web services here that a preview can't choose between (%s). "+
		"A preview uses the one that deploys the Task's base branch (%s) and, among those, one in an environment classified Production.",
		repository, strings.Join(described, "; "), baseBranch)
}

// sameWebServiceRoot reports whether every service has the same root directory
// (trimRootDirectory).
func sameWebServiceRoot(services []task_previews.WebServicePreviewSettingsV1) bool {
	for _, s := range services[1:] {
		if trimRootDirectory(s.RootDirectory) != trimRootDirectory(services[0].RootDirectory) {
			return false
		}
	}
	return true
}

// trimRootDirectory is a root directory as chooseWebService compares it: surrounding
// space, a leading "./" and surrounding "/" trimmed; "." is the repository root, "".
func trimRootDirectory(dir string) string {
	d := strings.TrimSpace(dir)
	d = strings.TrimPrefix(d, "./")
	d = strings.Trim(d, "/")
	if d == "." {
		return ""
	}
	return d
}

// webServiceRegions lists the distinct regions of services, sorted.
func webServiceRegions(services []task_previews.WebServicePreviewSettingsV1) string {
	seen := map[string]bool{}
	var regions []string
	for _, s := range services {
		if !seen[s.Region] {
			seen[s.Region] = true
			regions = append(regions, s.Region)
		}
	}
	sort.Strings(regions)
	return strings.Join(regions, ", ")
}

// webServiceRoots lists each service with its root directory.
func webServiceRoots(services []task_previews.WebServicePreviewSettingsV1) string {
	parts := make([]string, 0, len(services))
	for _, s := range services {
		parts = append(parts, fmt.Sprintf("%s: root_directory %q", s.DeploymentName, trimRootDirectory(s.RootDirectory)))
	}
	return strings.Join(parts, "; ")
}

// runWebServicePreview deploys p from a copy of the agent's working tree (or the
// merge result, when deps.MergeResult can make it; for a companion, its own
// checkout) and puts a CloudFront
// distribution in front of it on the first deploy, removing the copy in every case.
func runWebServicePreview(ctx context.Context, deps DeployWebServicePreviewDeps, p webServicePreviewPlan) (WebServicePreviewDeployed, error) {
	previewID, existing, err := ensurePreview(ctx, deps.Store, p.serviceName, p.service.DeploymentName)
	if err != nil {
		return WebServicePreviewDeployed{}, fmt.Errorf("ensure preview record: %w", err)
	}
	if deps.TestUsers == nil {
		// The seed's users, kept for saveTestUsers.
		deps.TestUsers = NewPreviewTestUsers()
	}
	deployed, err := deployWebServicePreviewAs(ctx, deps, p, previewID, existing)
	saveTestUsers(deps, previewID, deployed.Seed, err)
	return deployed, err
}

// saveTestUsers hands deps.SaveTestUsers the test users of the preview
// previewID: those deps.TestUsers has for it when its seed succeeded and the
// deploy didn't fail (deployErr), else none.
func saveTestUsers(deps DeployWebServicePreviewDeps, previewID string, seed PreviewSeedOutcome, deployErr error) {
	if deps.SaveTestUsers == nil {
		return
	}
	users := []PreviewTestUser{}
	if deployErr == nil && seed == PreviewSeedSucceeded {
		users = append(users, deps.TestUsers.Users(previewID)...)
	}
	deps.SaveTestUsers(previewID, users)
}

// deployWebServicePreviewAs is runWebServicePreview's deploy of p as the
// preview previewID, which has existing on record.
func deployWebServicePreviewAs(ctx context.Context, deps DeployWebServicePreviewDeps, p webServicePreviewPlan, previewID string, existing PreviewState) (WebServicePreviewDeployed, error) {
	existing = deps.Distributions.fill(previewID, existing)
	serving := previewServing{hostnames: deps.Hostnames, plan: deps.HostnamePlan, record: deps.Record}
	alias := serving.alias(ctx, previewID, existing)
	var err error
	var copyDir string
	if p.checkout != nil {
		copyDir, err = companionBuildSource(ctx, deps, p)
	} else {
		copyDir, err = PreviewBuildSource(ctx, DeployStaticSitePreviewDeps{WorkDirHost: deps.WorkDirHost, LogsWriter: deps.LogsWriter, MergeResult: deps.MergeResult}, p.repository)
	}
	if copyDir != "" {
		defer os.RemoveAll(copyDir)
	}
	if err != nil {
		if p.checkout != nil {
			return WebServicePreviewDeployed{}, fmt.Errorf("check out %s for the preview build: %w", p.repository, err)
		}
		return WebServicePreviewDeployed{}, fmt.Errorf("copy %s for the preview build: %w", p.repository, err)
	}
	serviceDir := filepath.Join(copyDir, p.rootDirectory)
	if info, err := os.Stat(serviceDir); err != nil || !info.IsDir() {
		return WebServicePreviewDeployed{}, fmt.Errorf("%s's root directory %q isn't a directory in %s", p.service.DeploymentName, p.service.RootDirectory, p.repository)
	}
	if err := checkInside(copyDir, serviceDir); err != nil {
		return WebServicePreviewDeployed{}, fmt.Errorf("%s's root directory: %w", p.service.DeploymentName, err)
	}
	if deps.PrepareBuild != nil {
		if err := deps.PrepareBuild(ctx, p.repository, copyDir, serviceDir); err != nil {
			return WebServicePreviewDeployed{}, err
		}
	}

	database, databaseNote, err := planPreviewDatabase(ctx, deps, p, serviceDir)
	if err != nil {
		return WebServicePreviewDeployed{}, err
	}
	settings := withWiredVariables(p.settings, p.wired, database, deps.LogsWriter)
	seed, err := planPreviewSeed(deps, previewID, p.service)
	if err != nil {
		return WebServicePreviewDeployed{}, err
	}

	var tail bytes.Buffer
	// The distribution may be created while the deploy runs (earlyDistribution),
	// writing to the same logs: one lock serializes every write to them until
	// both have ended.
	writers := SerializedWriters(deps.LogsWriter, io.MultiWriter(deps.LogsWriter, &tail))
	stepLogs, logs := writers[0], writers[1]
	io.WriteString(deps.LogsWriter, fmt.Sprintf("Backend preview: %s built by deployment.io like %s\n", p.serviceName, webServiceDeploymentName(p.service)))
	target := webPreviewTarget{previewID: previewID, existing: existing, alias: alias}
	var early *earlyWebPreviewDistribution
	var loadBalancerReady func(dns string)
	if existing.CloudFrontDistributionID == "" {
		early = newEarlyWebPreviewDistribution(ctx, deps, target, logs)
		loadBalancerReady = early.ready
	}
	out, err := deps.Deploy(ctx, WebServicePreviewDeployInput{
		PreviewID:     previewID,
		ServiceKey:    p.serviceName,
		BuildDir:      copyDir,
		RootDirectory: p.rootDirectory,
		Service:       p.service,
		Settings:      settings,
		Existing:      existing,
		Database:      database,
		Seed:          seed,
		WiredNames:    wiredNames(p.wired),
		BuildLogs:     stepLogs,
		Logs:          logs,

		LoadBalancerReady: loadBalancerReady,
	})
	// From here on nothing writes to the logs but this goroutine.
	earlyStarted := early.wait()
	if err != nil {
		if earlyStarted && early.err != nil {
			io.WriteString(deps.LogsWriter, fmt.Sprintf("Couldn't create the backend preview's CloudFront distribution: %s\n", early.err))
		}
		return WebServicePreviewDeployed{}, webPreviewDeployFailure(err, database, deps.LogsWriter, tail.Bytes())
	}
	var databaseResult *previewDatabaseResult
	if database != nil {
		// The API's service deploy runs only after the preview migrate command, if set, succeeded.
		migrations := database.Migrations.summary()
		logPreviewDatabaseMigrations(deps.LogsWriter, migrations)
		databaseResult = newPreviewDatabaseResult(database.PreviewDatabasePlan, migrations)
	}
	var dist webPreviewDistribution
	if earlyStarted {
		dist, err = early.dist, early.err
		if err == nil {
			if early.dns != out.LoadBalancerDNS {
				io.WriteString(deps.LogsWriter, fmt.Sprintf("Backend preview: the distribution was created in front of %s; the deploy's load balancer is %s. Keeping the distribution.\n", early.dns, out.LoadBalancerDNS))
			}
			// Saved while the deploy ran without its status; the deploy
			// succeeded, so save it as a distribution created after it is.
			deps.Store.SavePreview(previewID, dist.savedState())
		}
	} else {
		target.loadBalancerDNS = out.LoadBalancerDNS
		dist, err = ensureWebPreviewDistribution(ctx, deps, target, logs)
	}
	if err != nil {
		return WebServicePreviewDeployed{}, webPreviewFailureWithDetails(err, databaseResult, tail.Bytes())
	}
	// Only once nothing more can fail the deploy.
	testUsers := previewTestUsersSummary(p.service, out.Seed)
	logPreviewTestUsers(deps.LogsWriter, testUsers)

	deps.Record.AddURL("https://" + dist.domain)
	if !dist.aliased {
		serving.refused(previewID, alias, dist.aliasErr)
		alias = nil
	}
	previewURL := serving.url(ctx, previewID, alias, dist.domain)
	seedCommand := ""
	if seed != nil {
		seedCommand = seed.Command
	}
	return WebServicePreviewDeployed{
		URL:          previewURL,
		HealthURL:    previewURL + healthCheckPath(p.service.HealthCheckPath),
		Deployment:   webServiceDeploymentName(p.service),
		database:     databaseResult,
		DatabaseNote: databaseNote,
		TestUsers:    testUsers,
		LogTail:      tailString(tail.Bytes(), logTailMaxBytes),
		PreviewID:    previewID,
		Seed:         out.Seed,
		SeedCommand:  seedCommand,
		Roles:        p.service.PreviewRoles,
		SignIn:       p.service.PreviewSignIn,

		BrowserSignInPath: strings.TrimSpace(p.service.PreviewBrowserSignInPath),
	}, nil
}

// withWiredVariables is settings with wired's variables replacing the preview
// configuration's of the same name, so the task definition and the build args read
// them. The preview database's variables still win over both (the deployer puts the
// database's values in the environment and, for a wired name, the build args too);
// a wired one the database sets is logged by name.
func withWiredVariables(settings task_previews.WebServicePreviewSettingsReplyV1, wired map[string]string, database *PreviewDatabaseDeploy, logs io.Writer) task_previews.WebServicePreviewSettingsReplyV1 {
	if len(wired) == 0 {
		return settings
	}
	databaseSets := map[string]bool{}
	if database != nil {
		for _, name := range database.Variables {
			databaseSets[name] = true
		}
	}
	variables := make(map[string]string, len(settings.Variables)+len(wired))
	for k, v := range settings.Variables {
		variables[k] = v
	}
	for _, k := range sortedKeys(wired) {
		if databaseSets[k] {
			io.WriteString(logs, fmt.Sprintf("Backend preview: the preview database's %s replaces the value QA set for it\n", k))
		}
		variables[k] = wired[k]
	}
	settings.Variables = variables
	return settings
}

// wiredNames is wired's names, sorted; nil when there are none.
func wiredNames(wired map[string]string) []string {
	if len(wired) == 0 {
		return nil
	}
	return sortedKeys(wired)
}

// webPreviewFailureDetails is what a failed deploy's error carries after its
// message when the preview has its own database: the database, and the log tail
// (the preview migrate command's output when it failed). Never a password or a URL.
type webPreviewFailureDetails struct {
	Database *previewDatabaseResult `json:"database"`
	LogTail  string                 `json:"log_tail,omitempty"`
}

// webPreviewDeployFailure is a failed deploy's error, with its details when the
// preview has a database (a preview without one fails as it always did).
func webPreviewDeployFailure(err error, database *PreviewDatabaseDeploy, stepLog io.Writer, tail []byte) error {
	if database == nil {
		return err
	}
	migrations := database.Migrations.failedSummary()
	logPreviewDatabaseMigrations(stepLog, migrations)
	return webPreviewFailureWithDetails(err, newPreviewDatabaseResult(database.PreviewDatabasePlan, migrations), tail)
}

func webPreviewFailureWithDetails(err error, database *previewDatabaseResult, tail []byte) error {
	if database == nil {
		return err
	}
	encoded, marshalErr := json.Marshal(webPreviewFailureDetails{Database: database, LogTail: tailString(tail, logTailMaxBytes)})
	if marshalErr != nil {
		return err
	}
	return fmt.Errorf("%w\n%s", err, encoded)
}

// planPreviewDatabase decides the preview's own database (resolvePreviewDatabase,
// detecting over the service directory of the build copy) and find-or-creates its
// preview record. It writes what it decided to the Step log. No database: nil and
// the note saying why.
func planPreviewDatabase(ctx context.Context, deps DeployWebServicePreviewDeps, p webServicePreviewPlan, serviceDir string) (*PreviewDatabaseDeploy, string, error) {
	plan, note := resolvePreviewDatabase(p.service, p.settings.Variables, detectPreviewDatabaseIn(os.DirFS(serviceDir), p.service.VariableNames))
	if plan != nil && deps.DatabaseStore == nil {
		plan, note = nil, "deployment.io can't run preview databases here"
	}
	if plan == nil {
		logPreviewDatabaseNote(deps.LogsWriter, note)
		return nil, note, nil
	}
	serviceKey := previewDatabaseServiceKey(p.serviceName)
	previewID, _, err := ensurePreview(ctx, deps.DatabaseStore, serviceKey, "")
	if err != nil {
		return nil, "", fmt.Errorf("ensure preview database record: %w", err)
	}
	logPreviewDatabasePlan(deps.LogsWriter, *plan)
	command, migrations := previewDatabaseMigrations(p.service.PreviewMigrateCommand)
	return &PreviewDatabaseDeploy{
		PreviewID:           previewID,
		ServiceKey:          serviceKey,
		PreviewDatabasePlan: *plan,
		MigrateCommand:      command,
		Migrations:          migrations,
	}, "", nil
}

// webPreviewTarget is the distribution a backend preview deploy needs: the
// preview previewID's, with existing on record, in front of the load balancer
// at loadBalancerDNS and serving alias (nil: no alias change).
type webPreviewTarget struct {
	previewID       string
	existing        PreviewState
	loadBalancerDNS string
	alias           *PreviewHostname
	// deployRunning: the deploy is still running, so a distribution created
	// now is saved without marking the deploy successful (KeepStatus).
	deployRunning bool
}

// earlyWebPreviewDistribution is the distribution of a preview with none on
// record, created (ensureWebPreviewDistribution, which saves it on the preview
// record) as soon as the deploy knows its load balancer's DNS name, while the
// deploy goes on.
type earlyWebPreviewDistribution struct {
	create func(dns string) (webPreviewDistribution, error)
	done   chan struct{}

	mu      sync.Mutex
	started bool
	waited  bool

	// Set before done is closed.
	dns  string
	dist webPreviewDistribution
	err  error
}

func newEarlyWebPreviewDistribution(ctx context.Context, deps DeployWebServicePreviewDeps, t webPreviewTarget, logs io.Writer) *earlyWebPreviewDistribution {
	return &earlyWebPreviewDistribution{
		create: func(dns string) (webPreviewDistribution, error) {
			t.loadBalancerDNS = dns
			t.deployRunning = true
			return ensureWebPreviewDistribution(ctx, deps, t, logs)
		},
		done: make(chan struct{}),
	}
}

// ready is WebServicePreviewDeployInput.LoadBalancerReady: the first call
// starts creating the distribution in front of dns; later calls, and any after
// wait, do nothing.
func (e *earlyWebPreviewDistribution) ready(dns string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started || e.waited {
		return
	}
	e.started = true
	e.dns = dns
	go func() {
		defer close(e.done)
		e.dist, e.err = e.create(dns)
	}()
}

// wait waits for the distribution's creation when ready started it, and
// reports whether it did. Nil e: none was to be created early.
func (e *earlyWebPreviewDistribution) wait() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	e.waited = true
	started := e.started
	e.mu.Unlock()
	if started {
		<-e.done
	}
	return started
}

// ensureWebPreviewDistribution returns the preview's CloudFront distribution:
// the existing one, given t.alias when it is set (else left as it is), or one
// created in front of the load balancer and saved on the preview record.
// Failing to give it the alias is logged, and it is returned without.
func ensureWebPreviewDistribution(ctx context.Context, deps DeployWebServicePreviewDeps, t webPreviewTarget, logs io.Writer) (webPreviewDistribution, error) {
	existing := t.existing
	if existing.CloudFrontDistributionID != "" {
		if existing.CloudFrontDomainName == "" {
			return webPreviewDistribution{}, WebPreviewDeployFailed(fmt.Errorf("the preview's distribution %s has no domain on record", existing.CloudFrontDistributionID))
		}
		io.WriteString(logs, fmt.Sprintf("Reusing the preview's CloudFront distribution: %s\n", existing.CloudFrontDistributionID))
		d := webPreviewDistribution{id: existing.CloudFrontDistributionID, arn: existing.CloudFrontDistributionArn, domain: existing.CloudFrontDomainName}
		if t.alias != nil {
			d.aliasErr = aliasWebPreviewDistribution(ctx, deps, d.id, t.alias, logs)
			d.aliased = d.aliasErr == nil
		}
		return d, nil
	}
	if deps.BuildCloudFront == nil {
		return webPreviewDistribution{}, WebPreviewDeployFailed(errors.New("no CloudFront client"))
	}
	cf, err := deps.BuildCloudFront()
	if err != nil {
		return webPreviewDistribution{}, WebPreviewDeployFailed(fmt.Errorf("build the CloudFront client: %w", err))
	}
	dist, err := createWebPreviewDistribution(ctx, cf, t, logs)
	if err != nil {
		return webPreviewDistribution{}, WebPreviewDeployFailed(err)
	}
	saved := dist.savedState()
	deps.Distributions.remember(t.previewID, saved)
	saved.KeepStatus = t.deployRunning
	deps.Store.SavePreview(t.previewID, saved)
	return dist, nil
}

// savedState is what ensureWebPreviewDistribution saves on the preview record
// for d, a distribution it created.
func (d webPreviewDistribution) savedState() PreviewState {
	return PreviewState{
		CloudFrontDistributionID:  d.id,
		CloudFrontDistributionArn: d.arn,
		CloudFrontDomainName:      d.domain,
	}
}

// aliasWebPreviewDistribution gives the reused distribution id the alias,
// keeping every alias it has: nil once it serves it, else why not (logged).
func aliasWebPreviewDistribution(ctx context.Context, deps DeployWebServicePreviewDeps, id string, alias *PreviewHostname, logs io.Writer) error {
	err := errors.New("no CloudFront client")
	if deps.BuildCloudFront != nil {
		var cf WebPreviewCloudFront
		if cf, err = deps.BuildCloudFront(); err == nil {
			err = updateDistributionAlias(ctx, cf, id, alias)
		}
	}
	if err != nil {
		io.WriteString(logs, fmt.Sprintf("Could not give the preview's distribution %s its hostname %s (%s); it keeps its cloudfront.net domain\n", id, alias.Hostname, err))
		return err
	}
	return nil
}

// updateDistributionAlias gives the distribution id alias (withPreviewAlias),
// updating it only when that changes its config.
func updateDistributionAlias(ctx context.Context, cf WebPreviewCloudFront, id string, alias *PreviewHostname) error {
	got, err := cf.GetDistributionConfig(ctx, &cloudfront.GetDistributionConfigInput{Id: aws.String(id)})
	if err != nil {
		return fmt.Errorf("get the distribution's config: %w", err)
	}
	if got == nil || got.DistributionConfig == nil {
		return errors.New("get the distribution's config: no config in the reply")
	}
	if !withPreviewAlias(got.DistributionConfig, alias) {
		return nil
	}
	_, err = cf.UpdateDistribution(ctx, &cloudfront.UpdateDistributionInput{Id: aws.String(id), IfMatch: got.ETag, DistributionConfig: got.DistributionConfig})
	if err != nil {
		return fmt.Errorf("update the distribution: %w", err)
	}
	return nil
}

// webServiceDeploymentName names the production deployment a preview is built like.
func webServiceDeploymentName(s task_previews.WebServicePreviewSettingsV1) string {
	return fmt.Sprintf("%s (%s)", s.DeploymentName, s.EnvironmentName)
}

// healthCheckPath is path with a leading "/", "/" when empty.
func healthCheckPath(path string) string {
	if !strings.HasPrefix(path, "/") {
		return "/" + path
	}
	return path
}

// lookupWithin calls lookup, giving up after PreviewBuildSettingsTimeout with
// timeoutMessage so a stalled request never holds the tool call past the agent CLI's
// timeout, or with ctx's error once ctx is cancelled.
func lookupWithin[T any](ctx context.Context, lookup func(string) (T, error), cloneURL, timeoutMessage string) (T, error) {
	type answer struct {
		reply T
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		reply, err := lookup(cloneURL)
		ch <- answer{reply, err}
	}()
	timer := time.NewTimer(PreviewBuildSettingsTimeout)
	defer timer.Stop()
	select {
	case a := <-ch:
		return a.reply, a.err
	case <-timer.C:
		var zero T
		return zero, errors.New(timeoutMessage)
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// WebPreviewCloudFront is the part of *cloudfront.Client a backend preview uses.
type WebPreviewCloudFront interface {
	CreateDistribution(ctx context.Context, params *cloudfront.CreateDistributionInput, optFns ...func(*cloudfront.Options)) (*cloudfront.CreateDistributionOutput, error)
	GetDistributionConfig(ctx context.Context, params *cloudfront.GetDistributionConfigInput, optFns ...func(*cloudfront.Options)) (*cloudfront.GetDistributionConfigOutput, error)
	UpdateDistribution(ctx context.Context, params *cloudfront.UpdateDistributionInput, optFns ...func(*cloudfront.Options)) (*cloudfront.UpdateDistributionOutput, error)
}

// WritePreviewFiles writes the preview configuration's secret files into dir, as
// the static preview's build does (writePreviewFiles).
func WritePreviewFiles(dir string, files []task_previews.PreviewFileV1) error {
	return writePreviewFiles(dir, files)
}

// CheckInside returns an error unless p, its symlinks resolved, is inside base.
func CheckInside(base, p string) error {
	return checkInside(base, p)
}
