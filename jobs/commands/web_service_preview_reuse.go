package commands

// web_service_preview_reuse.go is a QA stage's memo of its backend previews'
// deploys (webPreviewDeploys): a round whose backend preview would be deployed
// from exactly the same inputs as that preview's last deploy in the stage, and
// whose service still runs that deploy, keeps the running image and task
// definition. Only its preview migrate and seed commands run again.

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/deployment-io/deployment-runner-kit/cloud_api_clients"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner/agenttools"
	"github.com/deployment-io/deployment-runner/utils/aws_utils"
)

// webPreviewDeploys is a QA stage's memo of its backend previews' last
// successful deploys, by preview ID. Nil (outside a QA stage) remembers nothing,
// so every deploy is a full one.
type webPreviewDeploys struct {
	mu      sync.Mutex
	entries map[string]webPreviewDeployEntry
}

// webPreviewDeployEntry is what one successful deploy of a preview deployed.
type webPreviewDeployEntry struct {
	// fingerprint covers secret values: it stays in memory, never logged or sent.
	fingerprint       [sha256.Size]byte
	imageURI          string // with its tag
	taskDefinitionArn string
	securityGroupID   string
	// buildID is the deploy's BuildID, which names its task definition's log
	// streams (GetApplicationLogStreamPrefix).
	buildID string
}

func newWebPreviewDeploys() *webPreviewDeploys {
	return &webPreviewDeploys{entries: map[string]webPreviewDeployEntry{}}
}

func (m *webPreviewDeploys) get(previewID string) (webPreviewDeployEntry, bool) {
	if m == nil {
		return webPreviewDeployEntry{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entries[previewID]
	return entry, ok
}

func (m *webPreviewDeploys) record(previewID string, entry webPreviewDeployEntry) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[previewID] = entry
}

// forget drops the preview's entry: its last deploy failed, so what runs is no
// longer known to be what the entry says.
func (m *webPreviewDeploys) forget(previewID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, previewID)
}

// webPreviewStackState is what the deploy's stack and database steps did.
type webPreviewStackState struct {
	groupID string
	// created is true when this call created the stack group.
	created bool
	// database is the preview's own database this deploy deploys; nil when the
	// preview has none or its running one was kept, not redeployed.
	database *webPreviewDatabase
}

// webPreviewFingerprintKeys are the parameters a deploy's fingerprint covers
// after its build context, in this order. Never the image tag (CommitHash) or
// the build ID, which differ on every deploy.
var webPreviewFingerprintKeys = []parameters_enums.Key{
	parameters_enums.DockerFilePath,
	parameters_enums.DockerBuildArgs,
	parameters_enums.BuildSecrets,
	parameters_enums.EnvironmentVariables,
	parameters_enums.PreDeployCommand,
	parameters_enums.Port,
	parameters_enums.HealthCheckPath,
	parameters_enums.Cpu,
	parameters_enums.Memory,
	parameters_enums.VpcID,
	parameters_enums.VpcCidr,
	parameters_enums.PublicSubnets,
	parameters_enums.PrivateSubnets,
	parameters_enums.EcsClusterArn,
	parameters_enums.EcsTaskExecutionRoleArn,
}

// webPreviewFingerprint is the SHA-256 of what a deploy on parameters, in the
// stack group groupID, is built and deployed from.
func webPreviewFingerprint(parameters map[string]interface{}, groupID string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	h := sha256.New()
	contextDir, err := jobs.GetParameterValue[string](parameters, parameters_enums.RepoDirectoryPath)
	if err != nil {
		return sum, err
	}
	if err := hashBuildContext(h, contextDir); err != nil {
		return sum, err
	}
	for _, k := range webPreviewFingerprintKeys {
		key, err := k.Key()
		if err != nil {
			return sum, err
		}
		// JSON sorts a map's keys and keeps a list's items apart; a missing
		// parameter is null.
		value, err := json.Marshal(parameters[key])
		if err != nil {
			return sum, fmt.Errorf("parameter %s: %w", key, err)
		}
		writeFingerprintField(h, []byte(key))
		writeFingerprintField(h, value)
	}
	writeFingerprintField(h, []byte(groupID))
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// hashBuildContext writes every entry under root into h, sorted by relative
// path: its path, type, permission bits, and a file's content or a symlink's
// target. Never modification times, owners or root's own name.
func hashBuildContext(h hash.Hash, root string) error {
	type entry struct {
		rel  string
		path string
		mode fs.FileMode
	}
	var entries []entry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entries = append(entries, entry{rel: filepath.ToSlash(rel), path: path, mode: info.Mode()})
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	for _, e := range entries {
		writeFingerprintField(h, []byte(e.rel))
		perm := e.mode & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		switch {
		case e.mode.IsRegular():
			sum, err := fileSHA256(e.path)
			if err != nil {
				return err
			}
			writeFingerprintField(h, []byte(fmt.Sprintf("file %o", perm)))
			writeFingerprintField(h, sum)
		case e.mode.IsDir():
			writeFingerprintField(h, []byte(fmt.Sprintf("directory %o", perm)))
		case e.mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(e.path)
			if err != nil {
				return err
			}
			writeFingerprintField(h, []byte(fmt.Sprintf("symlink %o", perm)))
			writeFingerprintField(h, []byte(target))
		default:
			writeFingerprintField(h, []byte(fmt.Sprintf("%s %o", e.mode.Type(), perm)))
		}
	}
	return nil
}

func fileSHA256(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}

// writeFingerprintField writes b into h behind its length, so no two lists of
// fields write the same bytes.
func writeFingerprintField(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}

// keptWebPreview is the memo's entry for in's preview when its deploy can be
// skipped: the same fingerprint, the same stack group (not new), a kept or no
// database, and a live service still running the entry's task definition in
// that group alone. Otherwise false, the reason logged when there was an entry.
func (d webPreviewDeployer) keptWebPreview(parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, stack webPreviewStackState, fingerprint [sha256.Size]byte) (webPreviewDeployEntry, bool) {
	entry, ok := d.deploys.get(in.PreviewID)
	if !ok {
		return entry, false
	}
	reason := ""
	switch {
	case entry.fingerprint != fingerprint:
		reason = "what it's built from changed since this preview's last deploy in this QA stage"
	case stack.created || stack.groupID != entry.securityGroupID:
		reason = "its security group changed"
	case stack.database != nil:
		reason = "its preview database was redeployed"
	case d.steps.service == nil:
		reason = "its running service can't be read here"
	default:
		reason = webPreviewServiceDiffers(d.steps.service, parameters, entry)
	}
	if reason != "" {
		logWebPreview(in.Logs, fmt.Sprintf("Backend preview: deploying it in full: %s\n", reason))
		return entry, false
	}
	return entry, true
}

// webPreviewServiceDiffers is why the preview's live service isn't what entry
// deployed ("" when it is): it must be ACTIVE, on entry's task definition and in
// entry's security group alone.
func webPreviewServiceDiffers(describe func(map[string]interface{}) (*ecsTypes.Service, error), parameters map[string]interface{}, entry webPreviewDeployEntry) string {
	service, err := describe(parameters)
	switch {
	case err != nil:
		return fmt.Sprintf("couldn't read its running service: %s", err)
	case service == nil:
		return "its service no longer exists"
	case aws.ToString(service.Status) != "ACTIVE":
		return fmt.Sprintf("its service is %s", aws.ToString(service.Status))
	case aws.ToString(service.TaskDefinition) != entry.taskDefinitionArn:
		return "its service runs another task definition"
	}
	if groups := serviceSecurityGroupIDs(service); len(groups) != 1 || groups[0] != entry.securityGroupID {
		return "its service runs in other security groups"
	}
	return ""
}

// deployUnlessUnchanged deploys in's preview in full, remembering the deploy
// when every step succeeded, or keeps what its last deploy in the stage left
// running when nothing it's built from changed (keptWebPreview).
func (d webPreviewDeployer) deployUnlessUnchanged(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, stack webPreviewStackState) (agenttools.WebServicePreviewDeployOutput, error) {
	fingerprint, err := webPreviewFingerprint(parameters, stack.groupID)
	if err != nil {
		logWebPreview(in.Logs, fmt.Sprintf("Backend preview: deploying it in full: couldn't fingerprint what it's built from: %s\n", err))
		d.deploys.forget(in.PreviewID)
		return d.runSteps(ctx, parameters, in, stack.database)
	}
	if entry, ok := d.keptWebPreview(parameters, in, stack, fingerprint); ok {
		out, err := d.runKept(ctx, parameters, in, entry)
		if err != nil {
			d.deploys.forget(in.PreviewID)
		}
		return out, err
	}
	run := webPreviewRun{database: stack.database, seed: newWebPreviewSeedRun(in)}
	deployed, err := d.runCommands(ctx, parameters, in, run)
	var out agenttools.WebServicePreviewDeployOutput
	if err == nil {
		out, err = d.deployedOutput(deployed, run.seed)
	}
	if err != nil {
		d.deploys.forget(in.PreviewID)
		return out, err
	}
	imageURI, _ := jobs.GetParameterValue[string](deployed, parameters_enums.DockerRepositoryUriWithTag)
	taskDefinitionArn, _ := jobs.GetParameterValue[string](deployed, parameters_enums.TaskDefinitionArn)
	buildID, _ := jobs.GetParameterValue[string](deployed, parameters_enums.BuildID)
	if imageURI == "" || taskDefinitionArn == "" || buildID == "" {
		d.deploys.forget(in.PreviewID)
		return out, nil
	}
	d.deploys.record(in.PreviewID, webPreviewDeployEntry{fingerprint: fingerprint, imageURI: imageURI,
		taskDefinitionArn: taskDefinitionArn, securityGroupID: stack.groupID, buildID: buildID})
	return out, nil
}

// runKept is a deploy whose build, ECR push, task definition registration and
// service create or update are skipped: the preview migrate and seed commands
// run from entry's task definition, as before a service deploy.
//
// Nor are the records a full deploy sends at its end (deployAwsWebService's
// UpdateBuildsPipeline and MarkDeploymentDone) sent: for a Task's backend
// preview they name the build copy's temporary directory as the build, which
// is no Build, and the preview Deployment's last deploy time and status, which
// nothing reads back (EnsurePreview returns only the resource handles).
func (d webPreviewDeployer) runKept(ctx context.Context, parameters map[string]interface{}, in agenttools.WebServicePreviewDeployInput, entry webPreviewDeployEntry) (agenttools.WebServicePreviewDeployOutput, error) {
	if ctx.Err() != nil {
		return agenttools.WebServicePreviewDeployOutput{}, errors.New("the backend preview's deploy was cancelled")
	}
	if d.steps.keep == nil {
		return agenttools.WebServicePreviewDeployOutput{}, errors.New("deployment.io can't keep backend previews here")
	}
	logWebPreview(in.Logs, fmt.Sprintf("Backend preview: nothing it's built from changed since this preview's last deploy in this QA stage; keeping the running image %s and running its preview migrate and seed commands\n", entry.imageURI))
	seed := newWebPreviewSeedRun(in)
	// The commands' output is read from the log streams of the build that
	// registered the task definition, not this round's.
	keptParameters := maps.Clone(parameters)
	jobs.SetParameterValue(keptParameters, parameters_enums.BuildID, entry.buildID)
	if err := d.steps.keep(keptParameters, entry.taskDefinitionArn, in.Logs, seed); err != nil {
		return agenttools.WebServicePreviewDeployOutput{}, agenttools.WebPreviewDeployFailed(err)
	}
	return d.deployedOutput(parameters, seed)
}

func logWebPreview(w io.Writer, line string) {
	if w != nil {
		io.WriteString(w, line)
	}
}

// describeWebPreviewService is webPreviewSteps.service in production: the
// preview's ECS service, nil when ECS has none.
func describeWebPreviewService(parameters map[string]interface{}) (*ecsTypes.Service, error) {
	ecsClient, err := cloud_api_clients.GetEcsClient(parameters)
	if err != nil {
		return nil, err
	}
	clusterArn, err := jobs.GetParameterValue[string](parameters, parameters_enums.EcsClusterArn)
	if err != nil {
		return nil, err
	}
	serviceName, err := aws_utils.GetEcsServiceName(parameters)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := ecsClient.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: aws.String(clusterArn), Services: []string{serviceName}})
	if err != nil {
		return nil, err
	}
	if len(out.Services) == 0 {
		return nil, nil
	}
	return &out.Services[0], nil
}

// runKeptWebPreviewCommands is webPreviewSteps.keep in production: the preview
// migrate command, then the preview seed command, from taskDefinitionArn.
func runKeptWebPreviewCommands(parameters map[string]interface{}, taskDefinitionArn string, logsWriter io.Writer, seed *previewSeedRun) error {
	ecsClient, err := cloud_api_clients.GetEcsClient(parameters)
	if err != nil {
		return err
	}
	logsClient, err := cloud_api_clients.GetCloudwatchLogsClient(parameters)
	if err != nil {
		return err
	}
	clusterArn, err := jobs.GetParameterValue[string](parameters, parameters_enums.EcsClusterArn)
	if err != nil {
		return err
	}
	return runPreDeployCommands(parameters, preDeployEcsClient(ecsClient), logsClient, clusterArn, taskDefinitionArn, logsWriter,
		ecsServiceDeployOptions{previewStack: true, previewSeed: seed})
}
