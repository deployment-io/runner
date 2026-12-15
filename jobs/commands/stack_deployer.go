package commands

import (
	"context"
	"io"
	"time"

	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

// THE STACK DEPLOYER.
//
// stackDeployer is what deploys a Task's whole stack of previews — every site
// and backend preview, companion backends included — in one code path shared
// by a stack-path QA round (qaStage embeds it) and a Rebuild preview Job
// (RebuildTaskPreview): the classification of the Task's repositories
// (classify), each deploy's plan, companions, wiring and deploys
// (deployPreviewStack). What a QA round does with the deployed previews
// (QA_PREVIEWS, its outputs, the QA run) stays with qaStage.
type stackDeployer struct {
	ctx         commandUtils.TaskJobContext
	parameters  map[string]interface{}
	workDirHost string
	logsWriter  io.Writer
	stopSignal  <-chan struct{}
	// logName names the stack's owner in its log lines: "" is QA's ("QA stage"
	// and "QA"), anything else is used for both.
	logName string
	// repositories are the repositories with a site preview: QA_REPOSITORIES in
	// a QA stage.
	repositories []string
	// backends are the repositories deployed as backend previews, in work-dir
	// order.
	backends []string
	// droppedBackends are, in the stack path, the backends the classification
	// left out because they use a library of another changed repository: each
	// deploy reports them as backend previews that couldn't be planned.
	droppedBackends []droppedBackend
	// linkedBackends are, in the stack path, the kept backends that use a
	// library of another changed repository: each deploy of one builds it
	// against this Task's change (crossRepoPrepareBuild).
	linkedBackends []linkedBackend
	// webDistributions is the stack's one memo of the backend previews'
	// CloudFront distributions, shared by every deploy so a re-deploy keeps its
	// URL (see agenttools.WebPreviewDistributions).
	webDistributions *agenttools.WebPreviewDistributions
	// webDeploys is a QA stage's memo of its backend preview deploys, so a
	// round's deploy from unchanged inputs keeps the running one
	// (webPreviewDeploys); handed to the deployer only by roundWebPreviewDeps.
	// Nil outside a QA stage: every deploy is a full one.
	webDeploys *webPreviewDeploys
	// testUsers are the backend previews' test users, shared by every deploy as
	// webDistributions is, so a re-seed sets the same passwords.
	testUsers *agenttools.PreviewTestUsers
	// staticDistributions is the stack path's memo of the site previews'
	// distributions, shared by every deploy as webDistributions is.
	staticDistributions *agenttools.WebPreviewDistributions
	// wiring is how the stack's previews connect, looked up once per stack
	// (wiringLooked); wiringFailed when the lookup failed.
	wiring       task_previews.StackWiringReplyV1
	wiringLooked bool
	wiringFailed bool
	// companions are the stack's companion backends and companionsNotDeployed
	// the site variables with none, looked up once per stack (companionsLooked)
	// when its deploys deploy companions.
	companions            []*qaCompanion
	companionsNotDeployed []task_previews.CompanionNotDeployedV1
	companionsLooked      bool
	// companionTimeout bounds a companion's source fetch; 0 is
	// qaCompanionSourceTimeout. Tests only.
	companionTimeout time.Duration
	// jobCache is, when the stack has no Step (a Rebuild preview), the
	// dependency cache of its own that a linked backend builds with in place
	// of the Step's (cacheVolumeName); nil in a QA round.
	jobCache *jobModuleCache
	// eventRound is the running QA round's number, for its progress events; 0
	// outside a QA round.
	eventRound int
	// hostnames serves the stack's previews at their hostnames, one for the
	// whole Job (shareHostnames); nil until a deploy brings one.
	hostnames *agenttools.PreviewHostnames

	// Test seams; nil means the real thing. checkPreview is the buildability
	// check for one repository; checkBackend is the backend check for one
	// repository (nil: it has a backend preview); webPreviewDeps builds a
	// deploy's backend deps around its preview record and the stage's
	// webDeploys; cacheExists says
	// whether the Step's cache volume is still there (never asked with a
	// jobCache).
	checkPreview   func(repository string) agenttools.RunnerBuiltPreviewCheck
	checkBackend   func(repository string) error
	webPreviewDeps func(record *agenttools.PreviewRecord, deploys *webPreviewDeploys) *agenttools.DeployWebServicePreviewDeps
	cacheExists    func(name string) bool
	// sendTestUsers sends a backend preview's test users (nil:
	// TaskPreviews.SaveTestUsersV1).
	sendTestUsers sendTestUsers
	// crossRepoSource makes a dependency's build source (nil:
	// agenttools.PreviewBuildSource); crossRepoDocker runs a cross-repo build's
	// container (nil: Docker's).
	crossRepoSource func(ctx context.Context, deps agenttools.DeployStaticSitePreviewDeps, repository string) (string, error)
	crossRepoDocker *crossRepoDocker
	// fixTreesTmpRoot and fixTreesGit are the fix trees' and the gate's
	// temporary root and git binary; "" means the defaults. Tests only.
	fixTreesTmpRoot string
	fixTreesGit     string
	// mergeFetchSource is where a QA round's merge result (and a companion's
	// source) fetches the base branch from, and the secret to scrub; nil means
	// the installation token. Tests only.
	mergeFetchSource func(ctx context.Context, entry tasks.RepositoryEntry) (string, string, error)
	// stackOps are the stack path's lookups and deploys; nil means the real ones.
	stackOps *qaStackOps
}

// logPrefix is qa, QA's prefix of a log line ("QA stage" or "QA"), or the
// stack's logName when it has one.
func (s *stackDeployer) logPrefix(qa string) string {
	if s.logName != "" {
		return s.logName
	}
	return qa
}
