package commands

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

const (
	waitingForPreviousLine = "Waiting for the previous version of the backend preview to stop: " + testEcsServiceArn
	previousStoppedLine    = "The previous version of the backend preview stopped"
	testPreviousTaskArn    = "arn:aws:ecs:us-east-1:123456789012:task/cluster/old"
)

var backendPreviewOpts = ecsServiceDeployOptions{skipServiceStableWait: true, previewStack: true, noCircuitBreaker: true}

// fakePreviousPreviewTasksClock makes the wait poll every 5 seconds for at most
// 5 minutes, without sleeping, on a fake clock that sleeping advances. It
// returns how long the wait slept.
func fakePreviousPreviewTasksClock(t *testing.T) *time.Duration {
	t.Helper()
	originalInterval, originalLimit, originalSleep, originalNow := previousPreviewTasksPollInterval,
		previousPreviewTasksWaitLimit, previousPreviewTasksSleep, previousPreviewTasksNow
	t.Cleanup(func() {
		previousPreviewTasksPollInterval, previousPreviewTasksWaitLimit, previousPreviewTasksSleep, previousPreviewTasksNow =
			originalInterval, originalLimit, originalSleep, originalNow
	})
	var slept time.Duration
	now := time.Now()
	previousPreviewTasksPollInterval, previousPreviewTasksWaitLimit = 5*time.Second, 5*time.Minute
	previousPreviewTasksNow = func() time.Time { return now }
	previousPreviewTasksSleep = func(d time.Duration) { slept += d; now = now.Add(d) }
	return &slept
}

// taskRead is a DescribeTasks output with testPreviousTaskArn at lastStatus.
func taskRead(lastStatus string) *ecs.DescribeTasksOutput {
	return &ecs.DescribeTasksOutput{Tasks: []ecsTypes.Task{{TaskArn: aws.String(testPreviousTaskArn), LastStatus: aws.String(lastStatus)}}}
}

// missingTaskRead is a DescribeTasks output where ECS no longer knows
// testPreviousTaskArn.
func missingTaskRead() *ecs.DescribeTasksOutput {
	return &ecs.DescribeTasksOutput{Failures: []ecsTypes.Failure{{Arn: aws.String(testPreviousTaskArn), Reason: aws.String("MISSING")}}}
}

// redeployBackendPreview runs a backend preview's update against ecsService,
// whose service runs testPreviousTaskArn before the update unless its
// runningTasks are set.
func redeployBackendPreview(t *testing.T, ecsService *fakeEcsService) (string, error) {
	t.Helper()
	if ecsService.runningTasks == nil {
		ecsService.runningTasks = []string{testPreviousTaskArn}
	}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs, backendPreviewOpts)
	return logs.String(), err
}

func checkRedeploy(t *testing.T, ecsService *fakeEcsService, logs string, wantReads int, wantWaitLines bool) {
	t.Helper()
	if len(ecsService.describeTasksInputs) != wantReads {
		t.Errorf("DescribeTasks called %d times; want %d", len(ecsService.describeTasksInputs), wantReads)
	}
	if len(ecsService.updateInputs) != 1 {
		t.Errorf("UpdateService called %d times; want 1", len(ecsService.updateInputs))
	}
	if len(ecsService.waits) != 0 {
		t.Errorf("waited for the rollout of %v", ecsService.waits)
	}
	if len(ecsService.calls) < 2 || !strings.HasPrefix(ecsService.calls[0], "ListTasks ") ||
		!strings.HasPrefix(ecsService.calls[1], "UpdateService ") {
		t.Errorf("calls %v; want ListTasks before UpdateService", ecsService.calls)
	}
	for _, in := range ecsService.describeTasksInputs {
		if aws.ToString(in.Cluster) != testClusterArn || strings.Join(in.Tasks, ",") != strings.Join(ecsService.runningTasks, ",") {
			t.Errorf("DescribeTasks read %v in %s", in.Tasks, aws.ToString(in.Cluster))
		}
	}
	updated := strings.Index(logs, "Updated ECS service: "+testEcsServiceArn+"\n")
	waiting, stopped := strings.Index(logs, waitingForPreviousLine+"\n"), strings.Index(logs, previousStoppedLine+"\n")
	if updated < 0 {
		t.Errorf("logs miss the update line:\n%s", logs)
	}
	if wantWaitLines && !(updated < waiting && waiting < stopped) {
		t.Errorf("logs miss the wait's lines in order:\n%s", logs)
	}
	if !wantWaitLines && (waiting >= 0 || stopped >= 0) {
		t.Errorf("logs have the wait's lines:\n%s", logs)
	}
}

// A backend preview's redeploy lists the service's running tasks before it
// updates the service, and returns once they have stopped, not before.
func TestBackendPreviewRedeployWaitsForThePreviousTaskToStop(t *testing.T) {
	for _, status := range []string{"STOPPING", "DEPROVISIONING", "STOPPED"} {
		t.Run(status, func(t *testing.T) {
			slept := fakePreviousPreviewTasksClock(t)
			ecsService := &fakeEcsService{taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING"), taskRead(status)}}
			logs, err := redeployBackendPreview(t, ecsService)
			if err != nil {
				t.Fatal(err)
			}
			checkRedeploy(t, ecsService, logs, 2, true)
			if *slept != 5*time.Second {
				t.Errorf("slept %v; want 5s", *slept)
			}
			in := ecsService.listInputs[0]
			if aws.ToString(in.Cluster) != testClusterArn || aws.ToString(in.ServiceName) == "" ||
				in.DesiredStatus != ecsTypes.DesiredStatusRunning {
				t.Errorf("ListTasks input %+v", in)
			}
		})
	}
}

// A task ECS is deactivating is still behind the load balancer: the wait goes
// on until it is STOPPING.
func TestBackendPreviewRedeployWaitsThroughDeactivating(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{taskReads: []*ecs.DescribeTasksOutput{
		taskRead("RUNNING"), taskRead("DEACTIVATING"), taskRead("DEACTIVATING"), taskRead("STOPPING"),
	}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 4, true)
	if *slept != 15*time.Second {
		t.Errorf("slept %v; want 15s", *slept)
	}
}

func TestBackendPreviewRedeployPreviousTaskMissing(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING"), missingTaskRead()}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 2, true)
}

// A task already stopping at the first read: no wait, no lines.
func TestBackendPreviewRedeployPreviousAlreadyStopped(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{taskReads: []*ecs.DescribeTasksOutput{taskRead("STOPPED")}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 1, false)
	if *slept != 0 {
		t.Errorf("slept %v", *slept)
	}
}

// No task ran before the redeploy: it returns at once, without reading tasks.
func TestBackendPreviewRedeployNoPreviousTask(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{runningTasks: []string{}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 0, false)
	if *slept != 0 || len(ecsService.listInputs) != 1 {
		t.Errorf("slept %v, listed %d times", *slept, len(ecsService.listInputs))
	}
}

func TestBackendPreviewRedeployPreviousStillRunningTimesOut(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING"), taskRead("DEACTIVATING")}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "the previous version of the backend preview was still running after 5 minutes" {
		t.Fatalf("error = %v; want the timeout", err)
	}
	if len(ecsService.updateInputs) != 1 || len(ecsService.createInputs) != 0 {
		t.Errorf("UpdateService %d, CreateService %d calls; want 1, 0", len(ecsService.updateInputs), len(ecsService.createInputs))
	}
	if *slept > 5*time.Minute || len(ecsService.describeTasksInputs) < 2 {
		t.Errorf("slept %v over %d reads", *slept, len(ecsService.describeTasksInputs))
	}
	if !strings.Contains(logs, waitingForPreviousLine) || strings.Contains(logs, previousStoppedLine) {
		t.Errorf("logs:\n%s", logs)
	}
}

// A ListTasks error ends the deploy before the service is updated.
func TestBackendPreviewRedeployListTasksFails(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{listErr: errors.New("ThrottlingException")}
	_, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "ThrottlingException" {
		t.Errorf("error = %v; want ThrottlingException", err)
	}
	if len(ecsService.updateInputs) != 0 || len(ecsService.describeTasksInputs) != 0 {
		t.Errorf("UpdateService %d, DescribeTasks %d calls; want 0, 0", len(ecsService.updateInputs), len(ecsService.describeTasksInputs))
	}
}

func TestBackendPreviewRedeployDescribeTasksFails(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{describeTasksErr: errors.New("ThrottlingException")}
	_, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "ThrottlingException" {
		t.Errorf("error = %v; want ThrottlingException", err)
	}
	if len(ecsService.updateInputs) != 1 {
		t.Errorf("UpdateService called %d times; want 1", len(ecsService.updateInputs))
	}
}

// More than 100 earlier tasks are read 100 at a time, and every one counts.
func TestBackendPreviewRedeployReadsTasksInBatches(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	var arns []string
	var stopped []ecsTypes.Task
	for i := 0; i < 101; i++ {
		arn := fmt.Sprintf("arn:task/%d", i)
		arns = append(arns, arn)
		stopped = append(stopped, ecsTypes.Task{TaskArn: aws.String(arn), LastStatus: aws.String("STOPPED")})
	}
	ecsService := &fakeEcsService{runningTasks: arns, taskReads: []*ecs.DescribeTasksOutput{{Tasks: stopped}}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	if err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs, backendPreviewOpts); err != nil {
		t.Fatal(err)
	}
	if len(ecsService.describeTasksInputs) != 2 || len(ecsService.describeTasksInputs[0].Tasks) != 100 ||
		len(ecsService.describeTasksInputs[1].Tasks) != 1 {
		t.Errorf("DescribeTasks inputs %v", ecsService.describeTasksInputs)
	}
}

func listsOrReadsTasks(ecsService *fakeEcsService) bool {
	return len(ecsService.listInputs) != 0 || len(ecsService.describeTasksInputs) != 0
}

// Only a backend preview's redeploy waits for its previous version: a preview
// database, production, and an update skipping the stable wait outside a
// preview stack don't list or read tasks.
func TestOnlyBackendPreviewRedeployWaitsForThePreviousTask(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	for _, tt := range []struct {
		name      string
		opts      ecsServiceDeployOptions
		wantWaits int
	}{
		{"production", ecsServiceDeployOptions{}, 1},
		{"skip without preview stack", ecsServiceDeployOptions{skipServiceStableWait: true}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ecsService := &fakeEcsService{runningTasks: []string{testPreviousTaskArn}, taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING")}}
			stubServiceAWS(t, ecsService, newFakeCloudMap())
			var logs bytes.Buffer
			if err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs, tt.opts); err != nil {
				t.Fatal(err)
			}
			if listsOrReadsTasks(ecsService) || len(ecsService.waits) != tt.wantWaits || strings.Contains(logs.String(), waitingForPreviousLine) {
				t.Errorf("calls %v, waits %v, logs:\n%s", ecsService.calls, ecsService.waits, logs.String())
			}
		})
	}
	ecsService := &fakeEcsService{service: liveService(testNamespaceArn), runningTasks: []string{testPreviousTaskArn},
		taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING")}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	if err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs,
		ecsServiceDeployOptions{registerDnsName: true, updateServiceConnect: true, noCircuitBreaker: true}); err != nil {
		t.Fatal(err)
	}
	if listsOrReadsTasks(ecsService) || len(ecsService.waits) != 1 || strings.Contains(logs.String(), waitingForPreviousLine) {
		t.Errorf("preview database: calls %v, waits %v, logs:\n%s", ecsService.calls, ecsService.waits, logs.String())
	}
}

// A backend preview's first deploy has no earlier task to wait for: it creates
// the service and returns.
func TestBackendPreviewFirstDeployDoesntWaitForAPreviousTask(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{runningTasks: []string{testPreviousTaskArn}, taskReads: []*ecs.DescribeTasksOutput{taskRead("RUNNING")}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	_, shouldUpdate, err := createEcsServiceIfNeeded(privateServiceDeployParameters(), nil, testClusterArn, "arn:tg", testTaskDefinitionArn,
		&logs, backendPreviewOpts)
	if err != nil {
		t.Fatal(err)
	}
	if shouldUpdate || len(ecsService.createInputs) != 1 || listsOrReadsTasks(ecsService) || len(ecsService.waits) != 0 ||
		strings.Contains(logs.String(), waitingForPreviousLine) {
		t.Errorf("update %v, creates %d, calls %v, waits %v, logs:\n%s", shouldUpdate, len(ecsService.createInputs),
			ecsService.calls, ecsService.waits, logs.String())
	}
}
