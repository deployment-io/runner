package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner-kit/types"
	"github.com/deployment-io/deployment-runner/agenttools"
)

// qaRoundDirPath is a QA round's /work: a NEW sibling of the Task dir, never
// inside it, holding nothing but agentbox's output directories (and the
// context mount point). The QA run sees no repository.
func qaRoundDirPath(workDirHost string, round int) string {
	return fmt.Sprintf("%s-qa-round-%d", strings.TrimRight(workDirHost, "/"), round)
}

// runQARound runs one QA container and returns what it reported.
func (s *qaStage) runQARound(round int) (agentResult, error) {
	imageRef, err := jobs.GetParameterValue[string](s.parameters, parameters_enums.AgentboxImage)
	if err != nil {
		return agentResult{}, fmt.Errorf("agentbox image missing: %s", err)
	}
	env, err := s.qaSpawnEnv()
	if err != nil {
		return agentResult{}, err
	}
	qaDir := qaRoundDirPath(s.workDirHost, round)
	_ = os.RemoveAll(qaDir)
	defer os.RemoveAll(qaDir)
	if err := os.MkdirAll(qaDir, 0o755); err != nil {
		return agentResult{}, fmt.Errorf("error preparing the QA directory: %s", err)
	}
	if err := prepareAgentboxHostDirs(qaDir); err != nil {
		return agentResult{}, fmt.Errorf("error preparing the QA directory: %s", err)
	}
	if s.contextCopyDir != "" {
		if err := ensureContextMountPoint(qaDir, s.logsWriter); err != nil {
			io.WriteString(s.logsWriter, fmt.Sprintf("QA round %d: the deployment context cannot be mounted (%s) — running without it\n", round, err))
		}
	}
	return s.deployAndSpawnQA(round, imageRef, qaDir, env)
}

// deployAndSpawnQA is a QA round once its directory is ready: it deploys the
// round's backend previews, adds QA_BACKENDS to env and spawns the QA run. On the
// stack path it deploys every preview instead and adds QA_PREVIEWS.
func (s *qaStage) deployAndSpawnQA(round int, imageRef, qaDir string, env []string) (agentResult, error) {
	if s.stack {
		return s.deployStackAndSpawnQA(round, imageRef, qaDir, env)
	}
	// Previews build from the Task's REAL working tree, which the QA run never
	// sees: the deploy tool copies <Task dir>/<repository> host-side.
	previewDeps := buildStaticSitePreviewDeps(s.ctx, s.parameters, s.workDirHost, s.logsWriter)
	// ...and from the merge result of that tree with the base branch's latest
	// commit, where it can be made: what ships when the pull request merges.
	mergeResults := s.newQAMergeResults()
	defer func() {
		mergeResults.remove()
		s.roundMergeResults = mergeResults.results()
	}()
	previewDeps.MergeResult = mergeResults
	siteIDs := newSitePreviewIDs()
	previewDeps.OnPreviewID = siteIDs.observe
	label := fmt.Sprintf("QA round %d", round)
	backends, err := s.deployBackends(label, previewDeps)
	if err != nil {
		return agentResult{}, err
	}
	env = withQABackends(env, backends)
	spec := s.qaSpawnSpec(round, imageRef, qaDir, env, previewDeps)
	spec.onSiteDeployed = func(repository, url string, err error) {
		// A repository outside the Task is refused by the tool: no preview.
		if name, ok := s.taskEntryName(repository); ok {
			s.emitPreviewDeploy(previewDeployResult{repo: name, kind: qaPreviewSite, previewID: siteIDs.get(repository), url: url, err: err})
		}
	}
	return s.spawnQARound(label, spec)
}

// spawnQARound runs a round's QA container once its previews are deployed.
func (s *qaStage) spawnQARound(label string, spec agentboxSpawnSpec) (agentResult, error) {
	io.WriteString(s.logsWriter, fmt.Sprintf("%s: turn cap %s model responses\n", label, envValue(spec.env, "MAX_TURNS")))
	var result agentResult
	var err error
	if s.spawnQA != nil {
		result, err = s.spawnQA(spec)
	} else {
		impl := &RunAgentStep{stopSignal: s.stopSignal, progressSink: s.progressSink}
		result, err = impl.spawnAgentboxAndWait(spec, s.logsWriter)
	}
	logRoundOutput(filepath.Join(spec.workDirHost, agentboxResultDirRel), label, s.logsWriter)
	return result, err
}

// qaBackend is one QA_BACKENDS entry: a backend preview the runner deployed
// (its URL and health URL), or why its deploy failed.
type qaBackend struct {
	Repository string `json:"repository"`
	URL        string `json:"url,omitempty"`
	HealthURL  string `json:"health_url,omitempty"`
	Error      string `json:"error,omitempty"`
}

// deployBackends deploys each backend repository's preview, in work-dir order,
// synchronously and through deploy_web_service_preview's own plan and deploy:
// from the round's merge results, into the round's preview record (so the
// verify tools accept its URL), with the stage's one distributions memo, its
// output in the Step log. Each backend is a single preview outside a stack:
// its hostname's activation runs in the background while the next deploys,
// and the round waits for them all together before naming their URLs
// (finishBackendHostname). A failed deploy is an entry for the agent to
// report; when every backend failed and there is no static site to check, the
// round can't run and the first failure is returned.
func (s *qaStage) deployBackends(label string, previewDeps *agenttools.DeployStaticSitePreviewDeps) ([]qaBackend, error) {
	if len(s.backends) == 0 {
		return nil, nil
	}
	deps := s.roundWebPreviewDeps(previewDeps)
	deploy := s.deployBackend
	if deploy == nil {
		deploy = agenttools.DeployWebServicePreview
	}
	ctx, cancel := s.stopContext()
	defer cancel()
	if deps.Hostnames != nil {
		deps.HostnamePlan = agenttools.NewPreviewHostnamePlan(ctx, deps.Hostnames)
	}
	type deployedBackend struct {
		repository string
		d          agenttools.WebServicePreviewDeployed
		err        error
		facts      *previewDeployFacts
	}
	var deployed []deployedBackend
	for _, repository := range s.backends {
		io.WriteString(s.logsWriter, fmt.Sprintf("%s: deploying the backend preview of %s\n", label, repository))
		repositoryDeps, facts := recordPreviewDeploy(*deps)
		d, err := deploy(ctx, repositoryDeps, repository)
		if s.stopped() {
			return nil, types.ErrJobStoppedByUser
		}
		deployed = append(deployed, deployedBackend{repository: repository, d: d, err: err, facts: facts})
	}
	var out []qaBackend
	firstErr := ""
	succeeded := 0
	for _, b := range deployed {
		d, err := b.d, b.err
		if err == nil {
			d = s.finishBackendHostname(label, b.repository, deps.HostnamePlan, deps.Record, d)
			if s.stopped() {
				return nil, types.ErrJobStoppedByUser
			}
		}
		s.emitPreviewDeploy(previewDeployResult{repo: s.entryName(b.repository), kind: qaPreviewBackend, url: d.URL, err: err, details: b.facts.result(d)})
		if err != nil {
			io.WriteString(s.logsWriter, fmt.Sprintf("%s: the backend preview of %s failed to deploy: %s\n", label, b.repository, err))
			out = append(out, qaBackend{Repository: b.repository, Error: qaBackendError(err)})
			if firstErr == "" {
				firstErr = qaBackendError(err)
			}
			continue
		}
		io.WriteString(s.logsWriter, fmt.Sprintf("%s: the backend preview of %s is deployed at %s (health check %s)\n", label, b.repository, d.URL, d.HealthURL))
		out = append(out, qaBackend{Repository: b.repository, URL: d.URL, HealthURL: d.HealthURL})
		succeeded++
	}
	if succeeded == 0 && len(s.repositories) == 0 {
		return out, fmt.Errorf("the backend preview failed to deploy: %s", firstErr)
	}
	return out, nil
}

// finishBackendHostname waits for the activation of the deployed backend d's
// hostname under plan, if one started: d served at https://<hostname> once
// it answered — both hosts recorded for the verify tools — else d as it is,
// at its cloudfront.net URL.
func (s *qaStage) finishBackendHostname(label, repository string, plan *agenttools.PreviewHostnamePlan, record *agenttools.PreviewRecord, d agenttools.WebServicePreviewDeployed) agenttools.WebServicePreviewDeployed {
	hostname, res, ok := plan.Wait(d.PreviewID)
	if !ok {
		return d
	}
	if !res.Answered {
		io.WriteString(s.logsWriter, fmt.Sprintf("%s: the backend preview of %s keeps %s\n", label, repository, d.URL))
		return d
	}
	hostURL := "https://" + hostname
	record.AddURL(d.URL)
	record.AddURL(hostURL)
	record.ShareProbe(d.URL, hostURL)
	if d.HealthURL != "" {
		d.HealthURL = hostURL + strings.TrimPrefix(d.HealthURL, d.URL)
	}
	d.URL = hostURL
	return d
}

// sitePreviewIDs are the preview ids a round's site deploys got, by
// repository ("<idx>-<name>"): DeployStaticSitePreviewDeps.OnPreviewID.
type sitePreviewIDs struct {
	mu           sync.Mutex
	byRepository map[string]string
}

func newSitePreviewIDs() *sitePreviewIDs {
	return &sitePreviewIDs{byRepository: map[string]string{}}
}

func (ids *sitePreviewIDs) observe(repository, previewID string) {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	ids.byRepository[repository] = previewID
}

// get is repository's preview id; "" when its deploy got none.
func (ids *sitePreviewIDs) get(repository string) string {
	ids.mu.Lock()
	defer ids.mu.Unlock()
	return ids.byRepository[repository]
}

// emitPreviewDeploy queues the running round's preview_deploy_finished event.
func (s *stackDeployer) emitPreviewDeploy(r previewDeployResult) {
	s.emitEvent(previewDeployFinishedEvent(s.eventRound, r))
}

// qaBackendErrorMax caps a failed backend's error in QA_BACKENDS.
const qaBackendErrorMax = 300

// qaBackendError is a failed backend deploy's error as the QA run is told it:
// its first line, cut to qaBackendErrorMax bytes. The rest — the deploy's log
// tail, the build's and the migrate command's output — is the code under test's
// own output, so it never reaches the tester's prompt; the Step log has it all.
func qaBackendError(err error) string {
	return qaFirstErrorLine(err, qaBackendErrorMax)
}

// qaPreviewError is a failed preview's error as QA_PREVIEWS tells it: its first
// line, at most qaBackendErrorMax bytes with the "…" that marks a cut.
func qaPreviewError(err error) string {
	return qaFirstErrorLine(err, qaBackendErrorMax-len("…"))
}

// qaFirstErrorLine is err's first line, cut at a rune boundary to max bytes
// followed by "…" when longer.
func qaFirstErrorLine(err error, max int) string {
	msg, _, _ := strings.Cut(err.Error(), "\n")
	msg = strings.TrimSpace(msg)
	if len(msg) > max {
		cut := max
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "…"
	}
	if msg == "" {
		msg = "the deploy failed"
	}
	return msg
}

// roundWebPreviewDeps is a round's backend deploy deps: the tool's, around the
// round's preview record, with its merge results and the stage's distributions
// and test users, saving those test users for the Job, deploying with the
// stage's memo of its backend deploys (nil outside a QA stage).
func (s *stackDeployer) roundWebPreviewDeps(previewDeps *agenttools.DeployStaticSitePreviewDeps) *agenttools.DeployWebServicePreviewDeps {
	var deps *agenttools.DeployWebServicePreviewDeps
	if s.webPreviewDeps != nil {
		deps = s.webPreviewDeps(previewDeps.Record, s.webDeploys)
	} else {
		deps = buildWebServicePreviewDeps(s.ctx, s.parameters, s.workDirHost, s.logsWriter, previewDeps.Record)
		deployer := newWebPreviewDeployer(s.ctx, s.parameters)
		deployer.deploys = s.webDeploys
		deps.Deploy = deployer.deploy
	}
	deps.MergeResult = previewDeps.MergeResult
	deps.Hostnames = previewDeps.Hostnames
	if s.webDistributions == nil {
		s.webDistributions = agenttools.NewWebPreviewDistributions()
	}
	deps.Distributions = s.webDistributions
	if s.testUsers == nil {
		s.testUsers = agenttools.NewPreviewTestUsers()
	}
	deps.TestUsers = s.testUsers
	saver := newPreviewTestUsersSaver(s.ctx, s.parameters, s.logsWriter)
	if s.sendTestUsers != nil {
		saver.send = s.sendTestUsers
	}
	deps.SaveTestUsers = saver.save
	return deps
}

// stopContext is a context cancelled when the user stops the Step, and its
// cancel.
func (s *stackDeployer) stopContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-s.stopSignal:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

// stopped reports whether the user stopped the Step.
func (s *stackDeployer) stopped() bool {
	select {
	case <-s.stopSignal:
		return true
	default:
		return false
	}
}

// withQABackends adds QA_BACKENDS — the round's backend previews as a JSON
// array — to a QA run's environment; env as it is when there are none.
func withQABackends(env []string, backends []qaBackend) []string {
	if len(backends) == 0 {
		return env
	}
	encoded, err := json.Marshal(backends)
	if err != nil {
		return env
	}
	return append(env, "QA_BACKENDS="+string(encoded))
}

// qaSpawnSpec is a QA round's container: /work is the QA dir, the context
// copy is bound read-only over /work/context, the tool socket sits beside the
// QA dir, and the preview tools build from the Task dir. No repository mounts
// and no dependency cache: the QA run builds nothing itself. The round gets a
// fresh screenshot store (qaRoundScreenshots).
func (s *qaStage) qaSpawnSpec(round int, imageRef, qaDir string, env []string, previewDeps *agenttools.DeployStaticSitePreviewDeps) agentboxSpawnSpec {
	return agentboxSpawnSpec{
		imageRef:           imageRef,
		workDirHost:        qaDir,
		env:                env,
		mcpSocketHost:      agentMCPSocketHostPath(qaDir),
		previewDeps:        previewDeps,
		waitTimeout:        qaRunTimeout,
		readOnlyContextDir: s.contextCopyDir,
		qaScreenshots:      s.qaRoundScreenshots(round),
	}
}

// qaEvidenceDirPath is a QA round's screenshot store: a sibling of the Task
// dir, removed with the stage's other siblings however the stage ends.
func qaEvidenceDirPath(workDirHost string, round int) string {
	return fmt.Sprintf("%s-qa-evidence-%d", strings.TrimRight(workDirHost, "/"), round)
}

// qaRoundScreenshots creates the round's screenshot store and keeps it by
// round number for finish's upload. A store that can't be created is nil —
// the round then keeps no screenshots — with a line in the Step log.
func (s *qaStage) qaRoundScreenshots(round int) *agenttools.QAScreenshots {
	if s.screenshots == nil {
		s.screenshots = map[int]*agenttools.QAScreenshots{}
	}
	store, err := agenttools.NewQAScreenshots(qaEvidenceDirPath(s.workDirHost, round))
	if err != nil {
		io.WriteString(s.logsWriter, fmt.Sprintf("QA round %d: no screenshots will be kept (%s)\n", round, err))
		store = nil
	}
	s.screenshots[round] = store
	return store
}

// qaSpawnEnv builds the QA container's environment: the QA view's agent and
// credentials, then the QA inputs.
func (s *qaStage) qaSpawnEnv() ([]string, error) {
	env, err := buildAgentSpawnEnvVars(s.qaView(), s.logsWriter)
	if err != nil {
		return nil, err
	}
	spec, _ := jobs.GetParameterValue[string](s.parameters, parameters_enums.ReviewSpec)
	repositories := s.repositories
	if s.stack {
		// QA_PREVIEWS says it all: QA_REPOSITORIES is blank.
		repositories = nil
	}
	// QA_EVIDENCE: the round's verify_preview_rendered results carry check_id
	// for QA to cite. Not in applyQAEnv: production QA keeps no screenshots.
	return append(applyQAEnv(env, spec, repositories), "QA_EVIDENCE=1"), nil
}

// applyQAEnv turns an implement-run environment into a QA-run one.
//
// THE QA RUN IS BLIND, and this is where that is enforced for the environment:
// the step prompt, the previous steps' summary and every REVIEW_* input are
// REMOVED, so the run cannot learn what the implementer was told or what the
// reviewer saw. QA_SPEC is the Task's spec as-is — what the change is for, which
// is what QA checks against.
func applyQAEnv(env []string, spec string, repositories []string) []string {
	out := make([]string, 0, len(env)+5)
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		switch {
		case key == "STEP_PROMPT", key == "PREVIOUS_STEPS_SUMMARY", key == "AGENT_MODE", key == "MAX_TURNS", key == agentMCPSocketEnvVar:
			continue
		case strings.HasPrefix(key, "REVIEW_"), strings.HasPrefix(key, "QA_"):
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"AGENT_MODE=qa",
		"QA_REPOSITORIES="+strings.Join(repositories, ","),
		agentMCPSocketEnvVar+"="+agentboxMCPSocketInContainer,
		"MAX_TURNS="+strconv.Itoa(qaRunMaxTurns),
	)
	if strings.TrimSpace(spec) != "" {
		out = append(out, "QA_SPEC="+spec)
	}
	return out
}

// roundOutput turns a QA run's outcome into its round record. The status is
// agentbox's qa_result status, except where the runner knows better: a spawn
// that failed, an image that predates QA mode, or no qa_result at all is
// couldnt_run naming why. "skipped" is the runner's alone, set before any run,
// so an agent-reported one reads as couldnt_run, as agentbox itself reads it.
func (s *qaStage) roundOutput(round int, result agentResult, err error) qaRoundOutput {
	out := qaRoundOutput{
		Round:      round,
		AgentType:  s.agentType(),
		Model:      s.model(),
		Turns:      result.Turns,
		TokenUsage: result.TokenUsage,
	}
	if cost := resolveRunCost(s.qaView(), result); cost != nil {
		usd := cost.USD
		out.CostUSD = &usd
	}
	// Whatever qa_result agentbox wrote is kept, even beside a failure (a run
	// stopped at its timeout still leaves one): its per-criterion accounting
	// and evidence stand, only the status says the run did not finish.
	if qa := result.QAResult; qa != nil {
		out.Status, out.StatusReason, out.NoCriteria = qa.Status, strings.TrimSpace(qa.StatusReason), qa.NoCriteria
		out.Criteria = qa.Criteria
		out.Observations = qa.Observations
		for _, f := range qa.Findings {
			out.Findings = append(out.Findings, reviewFindingOutput{
				Key: f.Key, Parameter: f.Parameter, Severity: f.Severity, Location: f.Location,
				What: f.What, Why: f.Why, Stage: f.Stage, Pass: f.Pass,
			})
		}
	}
	if reason := qaRoundFailure(result, err); reason != "" {
		out.Status, out.StatusReason = tasks.QAStatusCouldNotRun, reason
		return out
	}
	qa := result.QAResult
	if out.Status != tasks.QAStatusCompleted && out.Status != tasks.QAStatusCouldNotRun {
		if out.StatusReason == "" {
			out.StatusReason = fmt.Sprintf("the QA run reported status %q", qa.Status)
		}
		out.Status = tasks.QAStatusCouldNotRun
	}
	if out.Status == tasks.QAStatusCouldNotRun && out.StatusReason == "" {
		out.StatusReason = "the QA run gave no reason"
	}
	return out
}

// qaRoundFailure names why a QA run produced no usable qa_result, or "".
func qaRoundFailure(result agentResult, err error) string {
	if isOlderAgentboxRejection(result) {
		return qaOlderAgentboxReason
	}
	if err != nil {
		return err.Error()
	}
	if result.QAResult == nil {
		if strings.TrimSpace(result.Error) != "" {
			return fmt.Sprintf("the QA run produced no qa_result: %s", result.Error)
		}
		return "the QA run produced no qa_result"
	}
	return ""
}

// failedCriteria is the round's criteria QA found not met.
func failedCriteria(round qaRoundOutput) []qaCriterion {
	var out []qaCriterion
	for _, c := range round.Criteria {
		if c.State == tasks.QACriterionFailed {
			out = append(out, c)
		}
	}
	return out
}

// qaReasonNeedsPreviewData is the not_checked reason agentbox's QA agent gives a
// criterion about records the preview database doesn't have. It mirrors
// agentbox internal/qa/prompt.go ReasonNeedsPreviewData and must change with it.
const qaReasonNeedsPreviewData = "needs data the preview database doesn't have"

// needsPreviewData says whether QA left c unchecked because the preview
// database lacks its data: a not_checked criterion whose reason carries
// qaReasonNeedsPreviewData, in any letter case and with either apostrophe.
func needsPreviewData(c qaCriterion) bool {
	if c.State != tasks.QACriterionNotChecked {
		return false
	}
	reason := strings.TrimSpace(strings.ReplaceAll(strings.ToLower(c.Reason), "’", "'"))
	return strings.Contains(reason, qaReasonNeedsPreviewData)
}

// previewDataCriteria is the round's criteria that need preview data
// (needsPreviewData), in order; nil when no backend preview of the Task's
// repositories ran a preview seed command, since then the implementer has no
// seed to add them to.
func previewDataCriteria(round qaRoundOutput, seeds []qaSeed) []qaCriterion {
	if len(seeds) == 0 {
		return nil
	}
	var out []qaCriterion
	for _, c := range round.Criteria {
		if needsPreviewData(c) {
			out = append(out, c)
		}
	}
	return out
}

// seededByQA is every criterion sent back for preview data whose final-round
// state is passed or failed, by its round-1 text.
func seededByQA(sent []qaCriterion, final qaRoundOutput) []string {
	checked := map[string]bool{}
	for _, c := range final.Criteria {
		if c.State == tasks.QACriterionPassed || c.State == tasks.QACriterionFailed {
			checked[criterionKey(c.Criterion)] = true
		}
	}
	var out []string
	for _, c := range sent {
		if checked[criterionKey(c.Criterion)] {
			out = append(out, c.Criterion)
		}
	}
	return out
}

// fixedByQA is every criterion that failed in round 1 and passed in the final
// round, by its text.
func fixedByQA(first, final qaRoundOutput) []string {
	passed := map[string]bool{}
	for _, c := range final.Criteria {
		if c.State == tasks.QACriterionPassed {
			passed[criterionKey(c.Criterion)] = true
		}
	}
	var out []string
	for _, c := range failedCriteria(first) {
		if passed[criterionKey(c.Criterion)] {
			out = append(out, c.Criterion)
		}
	}
	return out
}

func criterionKey(criterion string) string {
	return strings.ToLower(strings.Join(strings.Fields(criterion), " "))
}
