package commands

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwTypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
	"github.com/deployment-io/deployment-runner/utils/aws_utils"
	"github.com/deployment-io/deployment-runner/utils/redact"
)

// The pre-deploy command (e.g. database migrations) runs once per deploy of
// new code, as a one-off Fargate task, before the service is created or
// updated. The task runs from a sibling of the newly registered task
// definition whose container's entrypoint is sh -c, so the command runs
// whatever the image's ENTRYPOINT is; the sibling is deregistered once the
// task ends. Its output is copied into the deploy logs; anything but exit code
// 0 fails the deploy, so the service is never moved to the new task
// definition.

const preDeployCommandTimeout = 30 * time.Minute

const (
	// GetLogEvents pages read per poll while the task runs, so a command that
	// writes faster than it is read can't hold off the deadline; the rest is
	// read on the next poll.
	preDeployLogPagesPerPoll = 10
	// How long the read after the task stops may take; output still unread
	// then is reported as missing.
	preDeployFinalLogReadTimeout = 2 * time.Minute
	// Longest run of a line written to the deploy logs: their reader
	// (bufio.Scanner) gives up on lines over 64 KiB.
	preDeployMaxLogLineLength = 16 * 1024
	preDeployStopTaskAttempts = 3
)

// Swapped by tests so the wait runs without real time passing.
var (
	preDeployPollInterval = 5 * time.Second
	preDeployNow          = time.Now
	preDeploySleep        = time.Sleep
	// Bound a stalled AWS call or deploy log write, so none can hold off the
	// deadline and StopTask, or hold the deploy forever.
	preDeployEcsCallTimeout  = time.Minute
	preDeployLogCallTimeout  = time.Minute
	preDeployLogWriteTimeout = time.Minute
)

// Swapped by tests so the service step runs without AWS.
var (
	preDeployEcsClient   = func(ecsClient *ecs.Client) preDeployEcsAPI { return ecsClient }
	createEcsServiceStep = createEcsServiceIfNeeded
	updateEcsServiceStep = updateEcsService
)

// preDeployEcsAPI is the part of *ecs.Client the pre-deploy command uses.
type preDeployEcsAPI interface {
	RunTask(ctx context.Context, params *ecs.RunTaskInput, optFns ...func(*ecs.Options)) (*ecs.RunTaskOutput, error)
	DescribeTasks(ctx context.Context, params *ecs.DescribeTasksInput, optFns ...func(*ecs.Options)) (*ecs.DescribeTasksOutput, error)
	StopTask(ctx context.Context, params *ecs.StopTaskInput, optFns ...func(*ecs.Options)) (*ecs.StopTaskOutput, error)
	DescribeServices(ctx context.Context, params *ecs.DescribeServicesInput, optFns ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error)
	DescribeTaskDefinition(ctx context.Context, params *ecs.DescribeTaskDefinitionInput, optFns ...func(*ecs.Options)) (*ecs.DescribeTaskDefinitionOutput, error)
	RegisterTaskDefinition(ctx context.Context, params *ecs.RegisterTaskDefinitionInput, optFns ...func(*ecs.Options)) (*ecs.RegisterTaskDefinitionOutput, error)
	DeregisterTaskDefinition(ctx context.Context, params *ecs.DeregisterTaskDefinitionInput, optFns ...func(*ecs.Options)) (*ecs.DeregisterTaskDefinitionOutput, error)
}

// preDeployLogsAPI is the part of *cloudwatchlogs.Client the pre-deploy command uses.
type preDeployLogsAPI interface {
	GetLogEvents(ctx context.Context, params *cloudwatchlogs.GetLogEventsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.GetLogEventsOutput, error)
}

// deployEcsServiceAfterPreDeploy runs the pre-deploy command with the newly
// registered task definition and, only when it succeeds, creates or updates
// the service with it. A backend preview runs its preview seed command in
// between, whose failure doesn't stop the deploy. Both deploy commands call it right after
// registerTaskDefinition.
func deployEcsServiceAfterPreDeploy(parameters map[string]interface{}, ecsClient *ecs.Client, logsClient preDeployLogsAPI,
	ecsClusterArn, targetGroupArn, taskDefinitionArn string, logsWriter io.Writer, opts ecsServiceDeployOptions) error {
	err := runPreDeployCommands(parameters, preDeployEcsClient(ecsClient), logsClient, ecsClusterArn, taskDefinitionArn, logsWriter, opts)
	if err != nil {
		return err
	}
	_, shouldUpdateService, err := createEcsServiceStep(parameters, ecsClient, ecsClusterArn, targetGroupArn, taskDefinitionArn, logsWriter, opts)
	if err != nil {
		return err
	}
	if shouldUpdateService {
		return updateEcsServiceStep(parameters, ecsClient, ecsClusterArn, taskDefinitionArn, logsWriter, opts)
	}
	return nil
}

// runPreDeployCommands runs the pre-deploy command from taskDefinitionArn and,
// for a backend preview (opts.previewStack), then its preview seed command,
// whose outcome is recorded on opts.previewSeed. Only the pre-deploy command's
// failure is returned. A backend preview whose deploy is skipped runs them
// from the task definition the service already runs (runKeptWebPreviewCommands).
func runPreDeployCommands(parameters map[string]interface{}, ecsClient preDeployEcsAPI, logsClient preDeployLogsAPI,
	ecsClusterArn, taskDefinitionArn string, logsWriter io.Writer, opts ecsServiceDeployOptions) error {
	err := runPreDeployCommand(parameters, ecsClient, logsClient, ecsClusterArn, taskDefinitionArn, logsWriter, opts.previewStack)
	if err != nil {
		return err
	}
	if opts.previewStack {
		runPreviewSeedCommand(parameters, ecsClient, logsClient, ecsClusterArn, taskDefinitionArn, logsWriter, opts.previewSeed)
	}
	return nil
}

// preDeployCommandName is what the deploy logs and errors call the command: a
// Task's backend preview runs its service's preview migrate command here.
func preDeployCommandName(preview bool) string {
	if preview {
		return "preview migrate command"
	}
	return "pre-deploy command"
}

// runPreDeployCommand runs the deployment's pre-deploy command, if the Job has
// one and isn't a restart, and returns an error the deploy shows as is when it
// doesn't exit with 0. preview is true for a Task's backend preview, whose
// command is the preview migrate command.
func runPreDeployCommand(parameters map[string]interface{}, ecsClient preDeployEcsAPI, logsClient preDeployLogsAPI,
	ecsClusterArn, taskDefinitionArn string, logsWriter io.Writer, preview bool) error {
	command, err := jobs.GetParameterValue[string](parameters, parameters_enums.PreDeployCommand)
	if err != nil || len(command) == 0 {
		return nil
	}
	if restartOnly, _ := jobs.GetParameterValue[bool](parameters, parameters_enums.RestartOnly); restartOnly {
		return nil
	}
	failure, err := runOneOffTask(parameters, ecsClient, logsClient, oneOffTask{
		ecsClusterArn:     ecsClusterArn,
		taskDefinitionArn: taskDefinitionArn,
		command:           command,
		name:              preDeployCommandName(preview),
		logsWriter:        logsWriter,
	})
	if err != nil {
		return err
	}
	if len(failure) > 0 {
		return preDeployFailure(parameters, ecsClient, ecsClusterArn, failure)
	}
	return nil
}

// oneOffTask is a command run once, as a one-off Fargate task, from the
// pre-deploy sibling of the task definition the deploy rolls out.
type oneOffTask struct {
	ecsClusterArn     string
	taskDefinitionArn string
	command           string
	// name is what the deploy logs and messages call the command; never the
	// command itself, which may carry a secret (DATABASE_URL=… inline).
	name string
	// environment is added to the container's for this task only: never to a
	// task definition.
	environment []ecsTypes.KeyValuePair
	// hidden are values (by name) the task's output shows as <NAME>.
	hidden     map[string]string
	logsWriter io.Writer
}

// runOneOffTask runs t, copying its output into t.logsWriter, and returns the
// first sentence of the failure message when it didn't exit with 0 ("" when it
// did). err is set when the task couldn't be set up, before anything was logged.
func runOneOffTask(parameters map[string]interface{}, ecsClient preDeployEcsAPI, logsClient preDeployLogsAPI,
	t oneOffTask) (failure string, err error) {
	containerName, err := getContainerName(parameters)
	if err != nil {
		return "", err
	}
	runTaskInput, err := getPreDeployRunTaskInput(parameters, t.ecsClusterArn, containerName, t.command)
	if err != nil {
		return "", err
	}
	if len(t.environment) > 0 {
		runTaskInput.Overrides.ContainerOverrides[0].Environment = t.environment
	}
	name := t.name
	logs, err := newPreDeployLogReader(parameters, logsClient, containerName, t.logsWriter, name)
	if err != nil {
		return "", err
	}
	logs.hidden = t.hidden

	logs.write("Running the " + name + "\n")
	preDeployTaskDefinitionArn, err := registerPreDeployTaskDefinition(parameters, ecsClient, t.taskDefinitionArn, containerName)
	if err != nil {
		failure := fmt.Sprintf("The %s couldn't start: %s.", name, err)
		recordPreviewCommandNotRun(t.logsWriter, name, failure)
		return failure, nil
	}
	defer deregisterPreDeployTaskDefinition(ecsClient, preDeployTaskDefinitionArn, logs)
	runTaskInput.TaskDefinition = aws.String(preDeployTaskDefinitionArn)

	start := preDeployNow()
	taskArn, failure := startPreDeployTask(ecsClient, runTaskInput, name)
	if len(failure) > 0 {
		recordPreviewCommandNotRun(t.logsWriter, name, failure)
		return failure, nil
	}
	logs.follow(taskArn)
	stoppedTask, stopErr := waitForPreDeployTask(ecsClient, t.ecsClusterArn, taskArn, logs, start, name)
	// Read once more after the task stops, for its last lines.
	if !logs.read(math.MaxInt, preDeployNow().Add(preDeployFinalLogReadTimeout)) {
		logs.write("The " + name + "'s output is incomplete: the rest couldn't be read in time.\n")
	}

	outcome := getPreDeployOutcome(stoppedTask, containerName)
	if stopErr != nil {
		outcome.stopError = stopErr.Error()
	}
	if outcome.exitCode != nil {
		took := preDeployNow().Sub(start).Round(time.Second)
		logs.write(fmt.Sprintf("%s%s finished (exit code %d) in %s\n", strings.ToUpper(name[:1]), name[1:],
			*outcome.exitCode, took))
		recordPreviewCommand(t.logsWriter, name, tasks.TaskEventCommandV1{Ran: true, ExitCode: int(*outcome.exitCode),
			Summary: fmt.Sprintf("finished (exit code %d) in %s", *outcome.exitCode, took)})
	}
	message, _ := outcome.message(name)
	return message, nil
}

// startPreDeployTask returns the started task's ARN, or the first sentence of
// the deploy's error when ECS started none.
func startPreDeployTask(ecsClient preDeployEcsAPI, runTaskInput *ecs.RunTaskInput, name string) (taskArn string, failure string) {
	ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
	defer cancel()
	runTaskOutput, err := ecsClient.RunTask(ctx, runTaskInput)
	if err != nil {
		return "", fmt.Sprintf("The %s couldn't start: %s.", name, err)
	}
	if len(runTaskOutput.Tasks) == 0 {
		reason := "ECS started no task"
		if len(runTaskOutput.Failures) > 0 && len(aws.ToString(runTaskOutput.Failures[0].Reason)) > 0 {
			reason = aws.ToString(runTaskOutput.Failures[0].Reason)
		}
		return "", fmt.Sprintf("The %s couldn't start: %s.", name, reason)
	}
	return aws.ToString(runTaskOutput.Tasks[0].TaskArn), ""
}

// waitForPreDeployTask copies the task's output into the deploy logs until it
// stops and returns the stopped task, or stops it and returns nil when it
// doesn't finish in time, with StopTask's error if it couldn't be stopped.
func waitForPreDeployTask(ecsClient preDeployEcsAPI, ecsClusterArn, taskArn string, logs *preDeployLogReader,
	start time.Time, name string) (*ecsTypes.Task, error) {
	deadline := start.Add(preDeployCommandTimeout)
	for {
		logs.read(preDeployLogPagesPerPoll, deadline)
		ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
		describeTasksOutput, err := ecsClient.DescribeTasks(ctx, &ecs.DescribeTasksInput{
			Cluster: aws.String(ecsClusterArn),
			Tasks:   []string{taskArn},
		})
		cancel()
		// A failed describe (or a task ECS doesn't return yet) is retried on
		// the next poll; the deadline bounds how long that can go on.
		if err == nil && len(describeTasksOutput.Tasks) > 0 &&
			aws.ToString(describeTasksOutput.Tasks[0].LastStatus) == string(ecsTypes.DesiredStatusStopped) {
			return &describeTasksOutput.Tasks[0], nil
		}
		if !preDeployNow().Before(deadline) {
			return nil, stopPreDeployTask(ecsClient, ecsClusterArn, taskArn, name)
		}
		preDeploySleep(preDeployPollInterval)
	}
}

// stopPreDeployTask stops the timed-out task, trying a few times since a task
// left running could go on changing the database.
func stopPreDeployTask(ecsClient preDeployEcsAPI, ecsClusterArn, taskArn, name string) error {
	var err error
	for attempt := 1; attempt <= preDeployStopTaskAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
		_, err = ecsClient.StopTask(ctx, &ecs.StopTaskInput{
			Cluster: aws.String(ecsClusterArn),
			Task:    aws.String(taskArn),
			Reason:  aws.String("The " + name + " didn't finish within 30 minutes"),
		})
		cancel()
		if err == nil {
			return nil
		}
		if attempt < preDeployStopTaskAttempts {
			preDeploySleep(preDeployPollInterval)
		}
	}
	return err
}

// registerPreDeployTaskDefinition registers the pre-deploy sibling of the
// task definition the deploy rolls out and returns its ARN.
func registerPreDeployTaskDefinition(parameters map[string]interface{}, ecsClient preDeployEcsAPI,
	taskDefinitionArn, containerName string) (string, error) {
	family, err := getTaskDefinitionFamilyName(parameters)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
	described, err := ecsClient.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{
		TaskDefinition: aws.String(taskDefinitionArn),
		Include:        []ecsTypes.TaskDefinitionField{ecsTypes.TaskDefinitionFieldTags},
	})
	cancel()
	if err != nil {
		return "", err
	}
	if described.TaskDefinition == nil {
		return "", errors.New("ECS returned no task definition")
	}
	ctx, cancel = context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
	defer cancel()
	registered, err := ecsClient.RegisterTaskDefinition(ctx,
		getPreDeployTaskDefinitionInput(described, family+"-pre-deploy", containerName))
	if err != nil {
		return "", err
	}
	if registered.TaskDefinition == nil {
		return "", errors.New("ECS returned no task definition")
	}
	return aws.ToString(registered.TaskDefinition.TaskDefinitionArn), nil
}

// getPreDeployTaskDefinitionInput copies the described task definition into
// the family named family, with the deployment's container's entrypoint
// replaced by sh -c and no command, so the command given to RunTask runs as
// is. The command itself is never stored in a task definition: it may carry a
// secret.
func getPreDeployTaskDefinitionInput(described *ecs.DescribeTaskDefinitionOutput, family,
	containerName string) *ecs.RegisterTaskDefinitionInput {
	source := described.TaskDefinition
	containerDefinitions := make([]ecsTypes.ContainerDefinition, len(source.ContainerDefinitions))
	copy(containerDefinitions, source.ContainerDefinitions)
	for i := range containerDefinitions {
		if aws.ToString(containerDefinitions[i].Name) == containerName {
			containerDefinitions[i].EntryPoint = []string{"sh", "-c"}
			containerDefinitions[i].Command = nil
		}
	}
	tags := make([]ecsTypes.Tag, len(described.Tags))
	copy(tags, described.Tags)
	for i := range tags {
		if aws.ToString(tags[i].Key) == "Name" {
			tags[i].Value = aws.String(family)
		}
	}
	return &ecs.RegisterTaskDefinitionInput{
		ContainerDefinitions:    containerDefinitions,
		Family:                  aws.String(family),
		Cpu:                     source.Cpu,
		EphemeralStorage:        source.EphemeralStorage,
		ExecutionRoleArn:        source.ExecutionRoleArn,
		InferenceAccelerators:   source.InferenceAccelerators,
		IpcMode:                 source.IpcMode,
		Memory:                  source.Memory,
		NetworkMode:             source.NetworkMode,
		PidMode:                 source.PidMode,
		PlacementConstraints:    source.PlacementConstraints,
		ProxyConfiguration:      source.ProxyConfiguration,
		RequiresCompatibilities: source.RequiresCompatibilities,
		RuntimePlatform:         source.RuntimePlatform,
		Tags:                    tags,
		TaskRoleArn:             source.TaskRoleArn,
		Volumes:                 source.Volumes,
	}
}

// deregisterPreDeployTaskDefinition removes the pre-deploy task definition
// once its task has ended (a running task isn't affected). It's best-effort:
// a failure is only noted in the deploy logs.
func deregisterPreDeployTaskDefinition(ecsClient preDeployEcsAPI, taskDefinitionArn string, logs *preDeployLogReader) {
	ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
	defer cancel()
	_, err := ecsClient.DeregisterTaskDefinition(ctx, &ecs.DeregisterTaskDefinitionInput{
		TaskDefinition: aws.String(taskDefinitionArn),
	})
	if err != nil {
		logs.write(fmt.Sprintf("Couldn't remove the pre-deploy task definition: %s\n", err))
	}
}

// getPreDeployRunTaskInput runs a task once, in the network the service uses,
// with the deployment's container running the command. The caller sets the
// task definition: the pre-deploy one, whose entrypoint is sh -c.
func getPreDeployRunTaskInput(parameters map[string]interface{}, ecsClusterArn, containerName,
	command string) (*ecs.RunTaskInput, error) {
	networkConfiguration, err := getEcsServiceNetworkConfiguration(parameters)
	if err != nil {
		return nil, err
	}
	return &ecs.RunTaskInput{
		Cluster:              aws.String(ecsClusterArn),
		Count:                aws.Int32(1),
		LaunchType:           ecsTypes.LaunchTypeFargate,
		NetworkConfiguration: networkConfiguration,
		Overrides: &ecsTypes.TaskOverride{
			ContainerOverrides: []ecsTypes.ContainerOverride{{
				Name:    aws.String(containerName),
				Command: []string{command},
			}},
		},
		StartedBy: aws.String("deployment-io-pre-deploy"),
	}, nil
}

// getPreDeployLogStreamName is the awslogs stream of the task's container:
// <prefix>/<container name>/<task ID>.
func getPreDeployLogStreamName(logStreamPrefix, containerName, taskArn string) string {
	taskID := taskArn[strings.LastIndex(taskArn, "/")+1:]
	return fmt.Sprintf("%s/%s/%s", logStreamPrefix, containerName, taskID)
}

type preDeployOutcome struct {
	exitCode      *int32
	stoppedReason string
	timedOut      bool
	stopError     string // StopTask's error, when a timed-out task couldn't be stopped
}

// getPreDeployOutcome reads the container's exit code from the stopped task;
// stoppedTask is nil when the command timed out.
func getPreDeployOutcome(stoppedTask *ecsTypes.Task, containerName string) preDeployOutcome {
	if stoppedTask == nil {
		return preDeployOutcome{timedOut: true}
	}
	outcome := preDeployOutcome{stoppedReason: aws.ToString(stoppedTask.StoppedReason)}
	for _, container := range stoppedTask.Containers {
		if aws.ToString(container.Name) != containerName {
			continue
		}
		outcome.exitCode = container.ExitCode
		if len(outcome.stoppedReason) == 0 {
			outcome.stoppedReason = aws.ToString(container.Reason)
		}
	}
	return outcome
}

// message is the first sentence of the deploy's error, naming the command
// name; ok means exit code 0.
func (o preDeployOutcome) message(name string) (message string, ok bool) {
	switch {
	case o.timedOut && len(o.stopError) > 0:
		return fmt.Sprintf("The %s didn't finish within 30 minutes and couldn't be stopped: %s.",
			name, strings.TrimSuffix(o.stopError, ".")), false
	case o.timedOut:
		return "The " + name + " didn't finish within 30 minutes and was stopped.", false
	case o.exitCode == nil:
		reason := o.stoppedReason
		if len(reason) == 0 {
			reason = "ECS gave no reason"
		}
		return fmt.Sprintf("The %s couldn't run: %s.", name, strings.TrimSuffix(reason, ".")), false
	case *o.exitCode != 0:
		return fmt.Sprintf("The %s failed with exit code %d.", name, *o.exitCode), false
	}
	return "", true
}

// preDeployFailure completes the message with what is serving now.
func preDeployFailure(parameters map[string]interface{}, ecsClient preDeployEcsAPI, ecsClusterArn, message string) error {
	return errors.New(preDeployFailureMessage(message, hasPreviousVersion(parameters, ecsClient, ecsClusterArn)))
}

func preDeployFailureMessage(message string, previousVersion bool) string {
	if previousVersion {
		return message + " The deploy was stopped; the previous version keeps running."
	}
	return message + " Nothing was deployed."
}

// hasPreviousVersion is whether the deployment's service already exists. When
// that can't be told, the message says only that nothing was deployed, which
// is true either way.
func hasPreviousVersion(parameters map[string]interface{}, ecsClient preDeployEcsAPI, ecsClusterArn string) bool {
	if ecsServiceArn, err := jobs.GetParameterValue[string](parameters, parameters_enums.EcsServiceArn); err == nil && len(ecsServiceArn) > 0 {
		return true
	}
	ecsServiceName, err := aws_utils.GetEcsServiceName(parameters)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), preDeployEcsCallTimeout)
	defer cancel()
	describeServicesOutput, err := ecsClient.DescribeServices(ctx, &ecs.DescribeServicesInput{
		Cluster:  aws.String(ecsClusterArn),
		Services: []string{ecsServiceName},
	})
	if err != nil {
		return false
	}
	for _, service := range describeServicesOutput.Services {
		if aws.ToString(service.Status) == "ACTIVE" {
			return true
		}
	}
	return false
}

// preDeployLogReader copies the task's log stream into the deploy logs as it
// grows. The stream doesn't exist until the container starts.
type preDeployLogReader struct {
	client          preDeployLogsAPI
	logGroupName    string
	logStreamPrefix string
	containerName   string
	logStreamName   string
	logsWriter      io.Writer
	commandName     string // what the deploy logs call the command
	hidden          map[string]string
	nextToken       *string
	reportedError   bool
	writeFailed     bool
}

// newPreDeployLogReader reads from the task definition's awslogs group and
// stream prefix; commandName is what its messages call the command.
func newPreDeployLogReader(parameters map[string]interface{}, client preDeployLogsAPI, containerName string,
	logsWriter io.Writer, commandName string) (*preDeployLogReader, error) {
	logGroupName, err := commandUtils.GetLogGroupName(parameters)
	if err != nil {
		return nil, err
	}
	logStreamPrefix, err := commandUtils.GetApplicationLogStreamPrefix(parameters)
	if err != nil {
		return nil, err
	}
	return &preDeployLogReader{
		client:          client,
		logGroupName:    logGroupName,
		logStreamPrefix: logStreamPrefix,
		containerName:   containerName,
		logsWriter:      logsWriter,
		commandName:     commandName,
	}, nil
}

// follow points the reader at the stream of the started task.
func (r *preDeployLogReader) follow(taskArn string) {
	r.logStreamName = getPreDeployLogStreamName(r.logStreamPrefix, r.containerName, taskArn)
}

// read copies at most maxPages pages of new events into the deploy logs,
// stopping at deadline. complete is false when the stream may hold more.
func (r *preDeployLogReader) read(maxPages int, deadline time.Time) (complete bool) {
	for page := 0; page < maxPages; page++ {
		if r.writeFailed {
			// Nothing more can be shown; there is nothing to report missing to.
			return true
		}
		if !preDeployNow().Before(deadline) {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), preDeployLogCallTimeout)
		output, err := r.client.GetLogEvents(ctx, &cloudwatchlogs.GetLogEventsInput{
			LogGroupName:  aws.String(r.logGroupName),
			LogStreamName: aws.String(r.logStreamName),
			NextToken:     r.nextToken,
			StartFromHead: aws.Bool(true),
		})
		cancel()
		if err != nil {
			var notFound *cwTypes.ResourceNotFoundException
			if errors.As(err, &notFound) {
				// No output yet.
				return true
			}
			if !r.reportedError {
				// The output is best-effort; the exit code decides the deploy.
				r.reportedError = true
				r.write(fmt.Sprintf("Couldn't read the %s's output: %s\n", r.commandName, err))
			}
			return false
		}
		var lines strings.Builder
		for _, event := range output.Events {
			// Hidden before the split, which could break a value in two.
			lines.WriteString(splitLongLogLines(redactText(aws.ToString(event.Message), r.hidden)))
		}
		if lines.Len() > 0 {
			r.write(lines.String())
		}
		// Only an unchanged forward token marks the end of the stream; a page
		// in between may be empty.
		if output.NextForwardToken == nil || aws.ToString(output.NextForwardToken) == aws.ToString(r.nextToken) {
			return true
		}
		r.nextToken = output.NextForwardToken
	}
	return false
}

// write copies text into the deploy logs, giving up on them when a write
// fails or doesn't finish within preDeployLogWriteTimeout.
func (r *preDeployLogReader) write(text string) {
	if r.writeFailed {
		return
	}
	r.writeFailed = !writePreDeployLog(r.logsWriter, text)
}

// writePreDeployLog copies text into logsWriter, waiting at most
// preDeployLogWriteTimeout; false when the write failed (the deploy logs are
// closed) or didn't finish in time.
func writePreDeployLog(logsWriter io.Writer, text string) bool {
	done := make(chan error, 1)
	go func() {
		_, err := io.WriteString(logsWriter, text)
		done <- err
	}()
	timer := time.NewTimer(preDeployLogWriteTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err == nil
	case <-timer.C:
		return false
	}
}

// redactText is text with each value of hidden replaced by <NAME>.
func redactText(text string, hidden map[string]string) string {
	if len(hidden) == 0 {
		return text
	}
	var b strings.Builder
	w, flush := redact.NewWriter(&b, hidden)
	io.WriteString(w, text)
	flush()
	return b.String()
}

// splitLongLogLines ends message with a newline and breaks any line longer
// than preDeployMaxLogLineLength, at a character boundary, so the deploy logs'
// reader can take it.
func splitLongLogLines(message string) string {
	message = strings.TrimSuffix(message, "\n")
	var b strings.Builder
	b.Grow(len(message) + len(message)/preDeployMaxLogLineLength + 1)
	lineLength := 0
	for i := 0; i < len(message); i++ {
		c := message[i]
		if c == '\n' || c == '\r' {
			b.WriteByte(c)
			lineLength = 0
			continue
		}
		if lineLength >= preDeployMaxLogLineLength && utf8.RuneStart(c) {
			b.WriteByte('\n')
			lineLength = 0
		}
		b.WriteByte(c)
		lineLength++
	}
	b.WriteByte('\n')
	return b.String()
}
