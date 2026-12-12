package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/task_previews"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner-kit/types"
	"github.com/deployment-io/deployment-runner/agenttools"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/deployment-io/deployment-runner/utils/reclaim"
)

// RunQAStage is the QA stage: between RunReviewStage and CommitAndPush, a
// separate agent run deploys the Task's static-site previews and checks the
// spec's acceptance criteria in a real browser. The Task's changed backends
// (web services) are deployed as previews by the runner itself before each
// round, and the QA run is told where they are (QA_BACKENDS). With an agentbox
// that reads QA_PREVIEWS (minPreviewsQAAgentboxVersion) the runner deploys every
// preview of the change's stack itself instead, each site built to call this
// change's backend preview, and the QA run only checks them (run_qa_stage_stack.go).
//
// THE QA RUN IS BLIND. It gets no diff, no implementer summary and no
// repository: its /work is a sibling directory holding only agentbox's output
// directories and the read-only deployment context. It deploys previews by
// repository name, and the runner builds them from the Task's working tree.
//
// THE STAGE IS ADVISORY. It never holds the pull request, never makes it a
// draft and never fails the Step. One fix round at most: when round 1 finds an
// acceptance criterion failed, the implementer gets one fix run, the review
// gets one round on the fix's diff, and a final QA round reports. A fix run
// that cannot finish is undone exactly as the Review stage's is — and a
// restore that does not work is the one path that fails the Step.
type RunQAStage struct {
	// stopSignal and progressSink are the outer loop's, exactly as for
	// RunReviewStage.
	stopSignal   <-chan struct{}
	progressSink func(jobs.LiveProgressV1)
}

func (rq *RunQAStage) SetStopSignal(stop <-chan struct{}) { rq.stopSignal = stop }

func (rq *RunQAStage) SetProgressSink(sink func(jobs.LiveProgressV1)) { rq.progressSink = sink }

const (
	// qaRunTimeout is the wall clock for one QA run: deploying the previews,
	// waiting for their builds and checking each criterion in a browser.
	qaRunTimeout = 20 * time.Minute
	// qaRunMaxTurns is a ceiling that catches a looping QA agent, as
	// reviewRunMaxTurns is for a reviewer.
	qaRunMaxTurns = 80
	// qaStageBudget caps the whole stage: both QA rounds, the fix run and the
	// review round after it. Checked before the fix round, which is only
	// started when everything after it fits, and again before the review
	// round and the final QA round, since the fix run can overrun its own
	// timeout (vendoring a missing cache).
	qaStageBudget = 100 * time.Minute
	// qaBackendDeployAllowance is what deploying a QA round's backend previews
	// is allowed out of the stage's budget, before the QA run's own timeout.
	// Counted only when the gate found backend repositories.
	qaBackendDeployAllowance = 15 * time.Minute
)

// qaNoStaticSiteOrBackendReason is the skipped reason when no changed
// repository is a static site the runner can build a preview of or a backend
// it can deploy a preview of.
const qaNoStaticSiteOrBackendReason = "no static site or backend service in this change"

// qaBackendUsesChangedRepositoryReason is, outside the stack path, the skipped
// reason when every backend was left out because it uses a library another
// repository of the Task changes, and no static site is left: a backend preview builds against the
// version its manifest pins, not this Task's change. Formatted with the first
// backend left out and the repository it depends on (the latter twice).
const qaBackendUsesChangedRepositoryReason = "%s depends on %s, which this Task also changes; previews build against the released %s, so QA can't check this change yet"

// minBackendQAAgentboxVersion is the first agentbox that reads QA_BACKENDS: an
// older one would reject a QA run with no QA_REPOSITORIES and tell the agent
// nothing about the backends.
const minBackendQAAgentboxVersion = "1.9.35"

// minPreviewsQAAgentboxVersion is the first agentbox that reads QA_PREVIEWS. With
// it the runner deploys every preview of the change's stack itself before each
// round — unchanged repositories of the Task too, each frontend built to call
// this change's backend preview — and the QA run only checks them ("the stack
// path"). With an older image, or a tag that isn't a version, the QA run deploys
// its static sites itself, as before.
const minPreviewsQAAgentboxVersion = "1.9.37"

// minOwnBrowserSignInAgentboxVersion is the first agentbox that reads
// browser_roles on a backend entry of QA_PREVIEWS. With it a backend preview
// that serves pages offers its browser sign-in roles on its own URL; with an
// older image they go to the sites connected to it, as before.
const minOwnBrowserSignInAgentboxVersion = "1.9.44"

// minCompanionQAAgentboxVersion is the first agentbox that reads a companion's
// entry of QA_PREVIEWS and a site's backends_not_deployed. With it, on the stack
// path, the runner also deploys unchanged previews of the web services outside
// the Task that the site previews call (run_qa_stage_companions.go); with an
// older image it deploys none, as before.
const minCompanionQAAgentboxVersion = "1.9.48"

// qaNoTimeToDeployBackendReason is round 1's status reason when the stage's
// budget can't fit deploying the backend previews and the QA run.
const qaNoTimeToDeployBackendReason = "no time left to deploy the backend preview"

// qaOlderAgentboxReason names the older-image case: an agentbox before 1.9.32
// rejects AGENT_MODE=qa at startup.
const qaOlderAgentboxReason = "the agentbox image predates QA mode (needs 1.9.32 or later)"

// qaNoTimeForFinalRoundReason is the final round's status reason when a fix
// was kept but the stage's budget left no time to check the fixed tree.
const qaNoTimeForFinalRoundReason = "no time left to check the fixed tree in a final QA round"

func (rq *RunQAStage) Run(parameters map[string]interface{}, logsWriter io.Writer) (newParameters map[string]interface{}, err error) {
	defer func() {
		if err != nil {
			<-MarkStepDone(parameters, err)
		}
	}()
	ctx, err := commandUtils.ParseTaskJobContext(parameters)
	if err != nil {
		return parameters, err
	}
	workDirHost := commandUtils.GetTaskRepositoriesBaseDir(ctx.OrganizationID, ctx.TaskID)
	// Every directory the stage parks beside the work dir — the QA rounds',
	// their screenshots, the context copy, and what the fix run and its review round leave — goes
	// however the stage ends.
	defer cleanupQAStageSiblings(workDirHost)
	qaParams, qaFailure := qaParameters(parameters)
	stage := &qaStage{
		ctx:         ctx,
		parameters:  parameters,
		workDirHost: workDirHost,
		logsWriter:  logsWriter,
		qaParams:    qaParams,
		qaFailure:   qaFailure,
		deadline:    time.Now().Add(qaStageBudget),
		// One memo for every round, as the tool keeps one per agent run.
		webDistributions:    agenttools.NewWebPreviewDistributions(),
		staticDistributions: agenttools.NewWebPreviewDistributions(),
		testUsers:           agenttools.NewPreviewTestUsers(),
		stopSignal:          rq.stopSignal,
		progressSink:        rq.progressSink,
	}
	return stage.run()
}

// qaParameters is the Job's parameters as the QA run sees them: the QA model,
// agent and credentials when the Job names a QA agent (QAAgentType), built
// exactly as the reviewer's view is. (nil, "") when it names none — the QA run
// then uses the Job's own agent, model and credentials.
func qaParameters(parameters map[string]interface{}) (map[string]interface{}, string) {
	return agentViewParameters(parameters, agentViewKeys{
		agentType: parameters_enums.QAAgentType,
		model:     parameters_enums.QAModel,
		provider:  parameters_enums.QAAgentProvider,
		envVars:   parameters_enums.QAAgentEnvVars,
		role:      "QA",
	})
}

// cleanupQAStageSiblings removes every host directory the QA stage parks
// beside the work dir, and what its fix run and review round may leave there
// and inside it.
func cleanupQAStageSiblings(workDirHost string) {
	base := strings.TrimRight(workDirHost, "/")
	for _, pattern := range []string{base + "-qa-round-*", base + "-qa-context-*", base + "-qa-evidence-*"} {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, dir := range matches {
			_ = os.RemoveAll(dir)
		}
	}
	cleanupReviewStageSiblings(workDirHost)
	_ = os.RemoveAll(filepath.Join(workDirHost, reviewDiffDirName))
	_ = os.RemoveAll(filepath.Join(workDirHost, reviewFixDiffDirName))
}

// qaStage holds one Step's QA stage.
type qaStage struct {
	ctx         commandUtils.TaskJobContext
	parameters  map[string]interface{}
	workDirHost string
	logsWriter  io.Writer
	// qaParams is the QA view (qaParameters), nil when the Job names no QA
	// agent; qaFailure is why the named QA agent cannot run, or "".
	qaParams     map[string]interface{}
	qaFailure    string
	deadline     time.Time
	stopSignal   <-chan struct{}
	progressSink func(jobs.LiveProgressV1)
	// contextCopyDir is the stage's read-only copy of the deployment context,
	// bound at /work/context in every QA round and the review round, or "".
	contextCopyDir string
	// repositories is QA_REPOSITORIES: the changed, buildable repositories.
	repositories []string
	// backends are the changed repositories the runner deploys as backend
	// previews before each QA round, in work-dir order.
	backends []string
	// droppedBackends are, in the stack path, the backends the gate left out
	// because they use a library of another changed repository: each round
	// reports them as backend previews that couldn't be planned.
	droppedBackends []droppedBackend
	// linkedBackends are, in the stack path, the kept backends that use a
	// library of another changed repository: each deploy of one builds it
	// against this Task's change (crossRepoPrepareBuild).
	linkedBackends []linkedBackend
	// webDistributions is the stage's one memo of the backend previews'
	// CloudFront distributions, shared by every round's deploys so a
	// re-deploy keeps its URL (see agenttools.WebPreviewDistributions).
	webDistributions *agenttools.WebPreviewDistributions
	// testUsers are the backend previews' test users, shared by every round's
	// deploys as webDistributions is, so a re-seed sets the same passwords.
	testUsers *agenttools.PreviewTestUsers
	// roundSignIns are, in the stack path, the last round's backends QA may
	// sign in at (qaStackRound.signIns).
	roundSignIns []agenttools.APISignInPreview
	// roundBrowserSignIns are, in the stack path, the last round's site
	// previews QA may check signed in (qaStackRound.browserSignIns).
	roundBrowserSignIns []agenttools.BrowserSignInSite
	// roundSeeds are, in the stack path, the last round's Task backends that
	// ran a preview seed command (qaStackRound.seeds).
	roundSeeds []qaSeed
	// sentBackForData are round 1's criteria the fix run was sent for preview
	// data (previewDataCriteria).
	sentBackForData []qaCriterion

	// stack is the stack path (minPreviewsQAAgentboxVersion): the runner deploys
	// every site and backend preview itself and the QA run gets QA_PREVIEWS.
	stack bool
	// staticDistributions is the stack path's memo of the site previews'
	// distributions, shared by every round as webDistributions is.
	staticDistributions *agenttools.WebPreviewDistributions
	// wiring is how the stack's previews connect, looked up once per stage
	// (wiringLooked); wiringFailed when the lookup failed.
	wiring       task_previews.StackWiringReplyV1
	wiringLooked bool
	wiringFailed bool
	// companions are the stage's companion backends and companionsNotDeployed
	// the site variables with none, looked up once per stage (companionsLooked)
	// with an agentbox that reads them.
	companions            []*qaCompanion
	companionsNotDeployed []task_previews.CompanionNotDeployedV1
	companionsLooked      bool
	// companionTimeout bounds a companion's source fetch; 0 is
	// qaCompanionSourceTimeout. Tests only.
	companionTimeout time.Duration

	out *qaOutput
	// screenshots are each QA round's screenshot store, by round number (nil
	// for a round whose store couldn't be created); finish uploads the final
	// round's cited ones. evidenceIDs are, after the upload, the stored ids of
	// each of the final round's criteria, by position.
	screenshots map[int]*agenttools.QAScreenshots
	evidenceIDs map[int][]string
	// uploadEvidence stores one screenshot; nil is client.UploadQAEvidence.
	// Tests only.
	uploadEvidence func(upload tasks.UploadQAEvidenceDtoV1) (string, error)
	// fixStage is the reviewStage the fix run ran in, and the review round
	// after a kept fix runs in.
	fixStage *reviewStage

	// Test seams; nil means the real thing. runQA is one QA round; runFix is
	// the fix run, handed its prompt; checkPreview is the buildability check
	// for one repository; cacheExists says whether the Step's cache volume is
	// still there; reviewer configures the review round's stage.
	runQA        func(round int) (agentResult, error)
	runFix       func(prompt string) (agentResult, error)
	checkPreview func(repository string) agenttools.RunnerBuiltPreviewCheck
	// checkBackend is the backend check for one repository (nil: it has a
	// backend preview); webPreviewDeps builds a round's backend deploy deps
	// around its preview record; deployBackend deploys one backend; spawnQA
	// runs a round's container.
	checkBackend   func(repository string) error
	webPreviewDeps func(record *agenttools.PreviewRecord) *agenttools.DeployWebServicePreviewDeps
	deployBackend  func(ctx context.Context, deps agenttools.DeployWebServicePreviewDeps, repository string) (agenttools.WebServicePreviewDeployed, error)
	spawnQA        func(spec agentboxSpawnSpec) (agentResult, error)
	// sendTestUsers sends a backend preview's test users (nil:
	// TaskPreviews.SaveTestUsersV1).
	sendTestUsers sendTestUsers
	cacheExists   func(name string) bool
	reviewer      func(rs *reviewStage)
	// crossRepoSource makes a dependency's build source (nil:
	// agenttools.PreviewBuildSource); crossRepoDocker runs a cross-repo build's
	// container (nil: Docker's).
	crossRepoSource func(ctx context.Context, deps agenttools.DeployStaticSitePreviewDeps, repository string) (string, error)
	crossRepoDocker *crossRepoDocker
	// prefetchBrowser starts the QA browser image's download before round 1;
	// nil is runnerVerifyBrowser.prefetch.
	prefetchBrowser func(ctx context.Context, jobRef string, logsWriter io.Writer)
	// fixTreesTmpRoot and fixTreesGit are the fix trees' and the gate's
	// temporary root and git binary; "" means the defaults. Tests only.
	fixTreesTmpRoot string
	fixTreesGit     string
	// mergeFetchSource is where a QA round's merge result fetches the base
	// branch from, and the secret to scrub; nil means the installation token.
	// Tests only.
	mergeFetchSource func(ctx context.Context, entry tasks.RepositoryEntry) (string, string, error)
	// stackOps are the stack path's lookups and deploys; nil means the real ones.
	stackOps *qaStackOps

	// roundMergeResults is what the running QA round's previews were built
	// from, set when the round ends.
	roundMergeResults []qaMergeResultOutput
	// roundWiring is how the running stack-path round connected its previews,
	// set when its deploys end.
	roundWiring []qaWiringOutput
	// roundCompanions and roundBackendsNotDeployed are, with an agentbox that
	// reads them, the running stack-path round's companions and site variables
	// with no backend preview, set when its deploys end.
	roundCompanions          []qaCompanionOutput
	roundBackendsNotDeployed []qaBackendNotDeployedOutput
	// eventRound is the running round's number, for its progress events.
	eventRound int
	// pendingRound is round 1 when it is sent back for a fix: whether it is the
	// reported round is known only once the next round starts or the stage
	// finishes, so its qa_round_finished event waits until then.
	pendingRound *qaRoundOutput
}

// qaView is the parameter view a QA round runs under.
func (s *qaStage) qaView() map[string]interface{} {
	if s.qaParams != nil {
		return s.qaParams
	}
	return s.parameters
}

func (s *qaStage) agentType() string {
	v, _ := jobs.GetParameterValue[string](s.qaView(), parameters_enums.AgentType)
	return v
}

func (s *qaStage) model() string {
	v, _ := jobs.GetParameterValue[string](s.qaView(), parameters_enums.Model)
	return v
}

// run is the gate, round 1, and the one fix round. It returns an error only for
// a user stop and for a fix run whose undo did not work.
func (s *qaStage) run() (map[string]interface{}, error) {
	// The companions' fetched sources go however the stage ends.
	defer s.removeCompanionSources()
	g := s.gate()
	if g.status == "" && len(g.static) == 0 && len(g.backends) == 0 {
		// Nothing changed: nothing to check and nothing to report.
		io.WriteString(s.logsWriter, "QA stage: no repository changed — no QA run\n")
		s.emitEvent(stageFinishedEvent(tasks.TaskEventStageQA, qaStageOutcome(nil)))
		return s.parameters, nil
	}
	s.repositories = g.static
	s.backends = g.backends
	s.droppedBackends = g.dropped
	s.linkedBackends = g.linked
	s.stack = g.stack
	s.out = &qaOutput{Repositories: g.static, Backends: g.backends}
	if g.status != "" {
		s.out.Status, s.out.StatusReason = g.status, g.reason
		return s.finish()
	}
	if (s.stack || len(s.backends) > 0) && !s.canAfford(qaBackendDeployAllowance+qaRunTimeout) {
		io.WriteString(s.logsWriter, "QA: no time left to deploy the backend preview and run QA\n")
		s.out.Rounds = append(s.out.Rounds, s.couldNotRunRound(1, qaNoTimeToDeployBackendReason))
		return s.finish()
	}
	release, reason := s.holdImage()
	defer release()
	if reason != "" {
		s.out.Status, s.out.StatusReason = tasks.QAStatusCouldNotRun, reason
		return s.finish()
	}
	s.prefetchVerifyBrowser()
	defer s.prepareContextCopy()()
	// A fix or its review that ends in an error (a user stop, a restore that
	// did not work) reports no QA result: round 1's held tally goes as not final.
	defer s.emitPendingRound(false)
	round1, err := s.qaRound(1)
	if err != nil {
		return s.parameters, err
	}
	s.logUnseededPreviewData(round1)
	if !s.shouldSendBack(round1) {
		return s.finish()
	}
	if !s.canAfford(mustFixRunTimeout + reviewRunTimeout + qaRunTimeout + s.backendDeployAllowance()) {
		io.WriteString(s.logsWriter, "QA: no time left for a fix round\n")
		return s.finish()
	}
	kept, err := s.fixRound(round1)
	if err != nil {
		return s.parameters, err
	}
	if !kept {
		return s.finish()
	}
	if err := s.reviewFix(); err != nil {
		return s.parameters, err
	}
	if !s.canAfford(qaRunTimeout + s.backendDeployAllowance()) {
		// Round 1 checked the tree before the fix, so its verdicts are not the
		// committed tree's: the final round is recorded as one that could not run.
		io.WriteString(s.logsWriter, "QA: no time left for the final QA round\n")
		s.out.Rounds = append(s.out.Rounds, s.couldNotRunRound(2, qaNoTimeForFinalRoundReason))
		return s.finish()
	}
	final, err := s.qaRound(2)
	if err != nil {
		return s.parameters, err
	}
	s.out.FixedByQA = fixedByQA(round1, final)
	s.out.SeededByQA = seededByQA(s.sentBackForData, final)
	return s.finish()
}

// prefetchVerifyBrowser starts downloading the QA browser image while round 1's
// previews build, so it is usually on the runner by the first check.
func (s *qaStage) prefetchVerifyBrowser() {
	prefetchVerifyBrowserImage(s.prefetchBrowser, s.parameters, s.logsWriter)
}

// prefetchVerifyBrowserImage calls prefetch (nil: runnerVerifyBrowser.prefetch)
// for the Job's VerifyBrowserImage, bounding its presence check so a slow
// Docker daemon can't hold up the run.
func prefetchVerifyBrowserImage(prefetch func(ctx context.Context, jobRef string, logsWriter io.Writer), parameters map[string]interface{}, logsWriter io.Writer) {
	if prefetch == nil {
		prefetch = runnerVerifyBrowser.prefetch
	}
	jobRef, _ := jobs.GetParameterValue[string](parameters, parameters_enums.VerifyBrowserImage)
	ctx, cancel := context.WithTimeout(context.Background(), verifyBrowserPrefetchCheckTimeout)
	defer cancel()
	prefetch(ctx, jobRef, logsWriter)
}

// holdImage re-holds the agentbox image for the stage's runs, as
// RunReviewStage does, so a concurrent Step pulling a newer tag can't prune it
// between rounds; re-pulled only if it went missing. It returns the release
// and, when the image is unavailable, why the stage cannot run.
func (s *qaStage) holdImage() (func(), string) {
	noop := func() {}
	if s.runQA != nil {
		return noop, ""
	}
	imageRef, err := jobs.GetParameterValue[string](s.parameters, parameters_enums.AgentboxImage)
	if err != nil {
		return noop, fmt.Sprintf("agentbox image missing: %s", err)
	}
	release := reclaim.MarkImageInUse(imageRef)
	if err := ensureAgentboxImage(imageRef); err != nil {
		return release, fmt.Sprintf("error pulling the agentbox image: %s", err)
	}
	return release, ""
}

// shouldSendBack is round 1's question: a completed check of real acceptance
// criteria with at least one failed, or one that needs preview data a seeded
// backend of the Task could add (previewDataCriteria). A smoke check (no criteria) is never sent
// back — without a comparison against the current deployment, a page error
// cannot be attributed to the change.
func (s *qaStage) shouldSendBack(round qaRoundOutput) bool {
	if round.Status != tasks.QAStatusCompleted || round.NoCriteria {
		return false
	}
	return len(failedCriteria(round)) > 0 || len(previewDataCriteria(round, s.roundSeeds)) > 0
}

// logUnseededPreviewData says, when round 1 has criteria that need preview data
// but no backend preview of the Task's repositories ran a preview seed command,
// that they are not sent back. Only the stack path records the seeds a round
// ran (roundSeeds), so the QA_BACKENDS path, whose deploys may run one, says
// nothing.
func (s *qaStage) logUnseededPreviewData(round qaRoundOutput) {
	if !s.stack || len(s.roundSeeds) > 0 {
		return
	}
	n := 0
	for _, c := range round.Criteria {
		if needsPreviewData(c) {
			n++
		}
	}
	if n > 0 {
		io.WriteString(s.logsWriter, fmt.Sprintf("QA: %d acceptance criteria need data the preview database doesn't have, but no backend preview of this Task's repositories ran a preview seed command — not sending them back\n", n))
	}
}

func (s *qaStage) canAfford(d time.Duration) bool {
	return time.Now().Add(d).Before(s.deadline)
}

// backendDeployAllowance is what a QA round's backend deploys add to its time:
// qaBackendDeployAllowance when the gate found backends or the stage has a
// companion, else nothing.
func (s *qaStage) backendDeployAllowance() time.Duration {
	if len(s.backends) == 0 && len(s.companions) == 0 {
		return 0
	}
	return qaBackendDeployAllowance
}

// couldNotRunRound is a round recorded as one that could not run, for why,
// without anything spawned.
func (s *qaStage) couldNotRunRound(round int, why string) qaRoundOutput {
	return qaRoundOutput{
		Round:        round,
		Status:       tasks.QAStatusCouldNotRun,
		StatusReason: why,
		AgentType:    s.agentType(),
		Model:        s.model(),
	}
}

// qaRoundSubject names what a QA round checks, for its log line.
func (s *qaStage) qaRoundSubject() string {
	switch {
	case len(s.backends) == 0:
		return "a preview of " + strings.Join(s.repositories, ", ")
	case len(s.repositories) == 0:
		return "the backend preview of " + strings.Join(s.backends, ", ")
	}
	return fmt.Sprintf("a preview of %s and the backend preview of %s", strings.Join(s.repositories, ", "), strings.Join(s.backends, ", "))
}

// qaRound runs one QA round, records it and folds its usage into the "qa"
// stage. A user stop is returned; everything else is a recorded round.
func (s *qaStage) qaRound(round int) (qaRoundOutput, error) {
	reportTaskStepStage(s.parameters, s.ctx, tasks.StageQA, s.logsWriter)
	io.WriteString(s.logsWriter, fmt.Sprintf("QA round %d: checking the acceptance criteria on %s\n", round, s.qaRoundSubject()))
	s.emitPendingRound(false)
	s.eventRound = round
	s.emitEvent(qaRoundStartedEvent(round))
	var result agentResult
	var err error
	s.roundMergeResults, s.roundWiring = nil, nil
	s.roundCompanions, s.roundBackendsNotDeployed = nil, nil
	if s.runQA != nil {
		result, err = s.runQA(round)
	} else {
		result, err = s.runQARound(round)
	}
	s.accumulateQARun(round, result)
	if errors.Is(err, types.ErrJobStoppedByUser) {
		return qaRoundOutput{}, err
	}
	out := s.roundOutput(round, result, err)
	out.MergeResults = s.roundMergeResults
	out.Wiring = s.roundWiring
	out.Companions = s.roundCompanions
	out.BackendsNotDeployed = s.roundBackendsNotDeployed
	s.out.Rounds = append(s.out.Rounds, out)
	s.emitRoundEvents(out)
	return out, nil
}

// emitRoundEvents queues a QA round's verdicts: one per criterion, then the
// round's tally. A round 1 sent back for a fix may still be the reported round
// (no time for the fix, or the fix isn't kept), so its tally waits for
// emitPendingRound.
func (s *qaStage) emitRoundEvents(out qaRoundOutput) {
	for _, e := range qaCriterionEvents(out) {
		s.emitEvent(e)
	}
	if out.Round == 1 && s.shouldSendBack(out) {
		s.pendingRound = &out
		return
	}
	s.emitEvent(qaRoundFinishedEvent(out, true))
}

// emitPendingRound queues the held round's tally, final as given.
func (s *qaStage) emitPendingRound(final bool) {
	if s.pendingRound == nil {
		return
	}
	s.emitEvent(qaRoundFinishedEvent(*s.pendingRound, final))
	s.pendingRound = nil
}

// emitEvent queues one of the stage's progress events on the Step's sender.
func (s *qaStage) emitEvent(e tasks.TaskEventV1) {
	emitTaskEvent(s.parameters, s.ctx, s.logsWriter, e)
}

// accumulateQARun folds a QA round's usage and cost into the Step's totals
// under the "qa" stage. Its blocked hosts are the QA agent's own and go to the
// job log, never to the Step's record — see accumulateReviewRun.
func (s *qaStage) accumulateQARun(round int, result agentResult) {
	if len(result.DeniedHosts) > 0 {
		io.WriteString(s.logsWriter, fmt.Sprintf("QA round %d: the QA agent's requests to these hosts were blocked: %s\n",
			round, strings.Join(result.DeniedHosts, ", ")))
	}
	result.DeniedHosts = nil
	if err := accumulateReviewRunUsage(s.parameters, s.qaView(), usageStageQA, result); err != nil {
		io.WriteString(s.logsWriter, fmt.Sprintf("warning: could not record QA round %d's usage: %s\n", round, err))
	}
}

// prepareContextCopy writes the stage's read-only copy of the deployment
// context, as the Review stage does, and returns its removal.
func (s *qaStage) prepareContextCopy() func() {
	base := filepath.Base(strings.TrimRight(s.workDirHost, "/"))
	dir, written, cleanup, reason := writeContextCopy(s.ctx, s.workDirHost, base+"-qa-context-*", s.logsWriter)
	if reason != "" {
		io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: deployment context unavailable (%s) — the QA run works without it\n", reason))
		return func() {}
	}
	s.contextCopyDir = dir
	io.WriteString(s.logsWriter, fmt.Sprintf("QA stage: %d deployment context file(s) mounted read-only at /work/context\n", written))
	return func() {
		cleanup()
		s.contextCopyDir = ""
	}
}

// finish logs, records and reports the stage's final result. Always nil error.
func (s *qaStage) finish() (map[string]interface{}, error) {
	if final := s.out.finalRound(); final != nil {
		s.out.Status, s.out.StatusReason, s.out.NoCriteria = final.Status, final.StatusReason, final.NoCriteria
	}
	s.logFullQA()
	if err := mergeQAIntoJobOutput(s.parameters, s.out); err != nil {
		io.WriteString(s.logsWriter, fmt.Sprintf("warning: could not record QA on the job output: %s\n", err))
	}
	s.uploadQAEvidence()
	s.reportQAResult()
	if s.pendingRound != nil {
		final := s.out.finalRound()
		s.emitPendingRound(final != nil && final.Round == s.pendingRound.Round)
	}
	s.emitEvent(stageFinishedEvent(tasks.TaskEventStageQA, qaStageOutcome(s.out)))
	return s.parameters, nil
}
