package commands

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

const (
	waitingForPreviousLine = "Waiting for the previous version of the backend preview to stop: " + testEcsServiceArn
	previousStoppedLine    = "The previous version of the backend preview stopped"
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

const testPreviousDeploymentID = "ecs-svc/0000"

func previousDeployment(running int32) ecsTypes.Deployment {
	return ecsTypes.Deployment{Id: aws.String(testPreviousDeploymentID), Status: aws.String("ACTIVE"), RunningCount: running, DesiredCount: 0}
}

func updatedDeployment(running int32) ecsTypes.Deployment {
	return ecsTypes.Deployment{Id: aws.String(testUpdatedDeploymentID), Status: aws.String("PRIMARY"), RunningCount: running, DesiredCount: 1}
}

func previewServiceWith(deployments ...ecsTypes.Deployment) *ecsTypes.Service {
	return &ecsTypes.Service{ServiceArn: aws.String(testEcsServiceArn), Status: aws.String("ACTIVE"), Deployments: deployments}
}

// redeployBackendPreview runs a backend preview's update against ecsService,
// whose UpdateService output lists an earlier ACTIVE deployment running a task.
func redeployBackendPreview(t *testing.T, ecsService *fakeEcsService) (string, error) {
	t.Helper()
	ecsService.earlier = []ecsTypes.Deployment{previousDeployment(1)}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs, backendPreviewOpts)
	return logs.String(), err
}

func checkRedeploy(t *testing.T, ecsService *fakeEcsService, logs string, wantDescribes int, wantWaitLines bool) {
	t.Helper()
	if ecsService.describes != wantDescribes {
		t.Errorf("DescribeServices called %d times; want %d", ecsService.describes, wantDescribes)
	}
	if len(ecsService.updateInputs) != 1 {
		t.Errorf("UpdateService called %d times; want 1", len(ecsService.updateInputs))
	}
	if len(ecsService.waits) != 0 {
		t.Errorf("waited for the rollout of %v", ecsService.waits)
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

// A backend preview's redeploy returns once the previous version's task has
// stopped, not before.
func TestBackendPreviewRedeployWaitsForThePreviousTaskToStop(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{services: []*ecsTypes.Service{
		previewServiceWith(previousDeployment(1), updatedDeployment(0)),
		previewServiceWith(previousDeployment(0), updatedDeployment(0)),
	}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 2, true)
	if *slept != 5*time.Second {
		t.Errorf("slept %v; want 5s", *slept)
	}
}

func TestBackendPreviewRedeployPreviousDeploymentGone(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{services: []*ecsTypes.Service{
		previewServiceWith(previousDeployment(1), updatedDeployment(0)),
		previewServiceWith(updatedDeployment(0)),
	}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 2, true)
}

func TestBackendPreviewRedeployPreviousAlreadyStopped(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{services: []*ecsTypes.Service{previewServiceWith(previousDeployment(0), updatedDeployment(0))}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 1, false)
	if *slept != 0 {
		t.Errorf("slept %v", *slept)
	}
}

func TestBackendPreviewRedeployPreviousStillRunningTimesOut(t *testing.T) {
	slept := fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{services: []*ecsTypes.Service{previewServiceWith(previousDeployment(1), updatedDeployment(0))}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "the previous version of the backend preview was still running after 5 minutes" {
		t.Fatalf("error = %v; want the timeout", err)
	}
	if len(ecsService.updateInputs) != 1 || len(ecsService.createInputs) != 0 {
		t.Errorf("UpdateService %d, CreateService %d calls; want 1, 0", len(ecsService.updateInputs), len(ecsService.createInputs))
	}
	if *slept > 5*time.Minute || ecsService.describes < 2 {
		t.Errorf("slept %v over %d reads", *slept, ecsService.describes)
	}
	if !strings.Contains(logs, waitingForPreviousLine) || strings.Contains(logs, previousStoppedLine) {
		t.Errorf("logs:\n%s", logs)
	}
}

func TestBackendPreviewRedeployDescribeFails(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{describeErr: errors.New("ThrottlingException")}
	_, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "ThrottlingException" {
		t.Errorf("error = %v; want ThrottlingException", err)
	}
	if len(ecsService.updateInputs) != 1 {
		t.Errorf("UpdateService called %d times; want 1", len(ecsService.updateInputs))
	}
}

func TestBackendPreviewRedeployDescribeFailsMidWait(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	for _, tt := range []struct {
		name    string
		service *ecsTypes.Service
		wantErr string
	}{
		{"inactive", &ecsTypes.Service{ServiceArn: aws.String(testEcsServiceArn), Status: aws.String("INACTIVE")}, "is INACTIVE"},
		{"draining", &ecsTypes.Service{ServiceArn: aws.String(testEcsServiceArn), Status: aws.String("DRAINING")}, "is DRAINING"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ecsService := &fakeEcsService{services: []*ecsTypes.Service{previewServiceWith(previousDeployment(1), updatedDeployment(0)), tt.service}}
			_, err := redeployBackendPreview(t, ecsService)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v; want %q", err, tt.wantErr)
			}
		})
	}
	ecsService := &fakeEcsService{}
	_, err := redeployBackendPreview(t, ecsService)
	if err == nil || err.Error() != "ECS service is missing" {
		t.Errorf("missing service: error = %v", err)
	}
}

// Only deployments other than the update's PRIMARY one count: the new task
// running doesn't keep the wait going.
func TestBackendPreviewRedeployIgnoresItsOwnTask(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{services: []*ecsTypes.Service{previewServiceWith(previousDeployment(0), updatedDeployment(1))}}
	logs, err := redeployBackendPreview(t, ecsService)
	if err != nil {
		t.Fatal(err)
	}
	checkRedeploy(t, ecsService, logs, 1, false)
}

// Only a backend preview's redeploy waits for its previous version: a preview
// database, production, and an update skipping the stable wait outside a
// preview stack don't read the service for it.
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
			ecsService := &fakeEcsService{earlier: []ecsTypes.Deployment{previousDeployment(1)},
				services: []*ecsTypes.Service{previewServiceWith(previousDeployment(1), updatedDeployment(0))}}
			stubServiceAWS(t, ecsService, newFakeCloudMap())
			var logs bytes.Buffer
			if err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs, tt.opts); err != nil {
				t.Fatal(err)
			}
			if ecsService.describes != 0 || len(ecsService.waits) != tt.wantWaits || strings.Contains(logs.String(), waitingForPreviousLine) {
				t.Errorf("%d reads, waits %v, logs:\n%s", ecsService.describes, ecsService.waits, logs.String())
			}
		})
	}
	// The preview database reads its service once, for its DNS registry.
	ecsService := &fakeEcsService{earlier: []ecsTypes.Deployment{previousDeployment(1)}, service: liveService(testNamespaceArn)}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	if err := updateEcsService(privateServiceDeployParameters(), nil, testClusterArn, testTaskDefinitionArn, &logs,
		ecsServiceDeployOptions{registerDnsName: true, updateServiceConnect: true, noCircuitBreaker: true}); err != nil {
		t.Fatal(err)
	}
	if ecsService.describes != 1 || len(ecsService.waits) != 1 || strings.Contains(logs.String(), waitingForPreviousLine) {
		t.Errorf("preview database: %d reads, waits %v, logs:\n%s", ecsService.describes, ecsService.waits, logs.String())
	}
}

// A backend preview's first deploy has no earlier task to wait for: it reads
// the service once (to find it doesn't exist yet), creates it and returns.
func TestBackendPreviewFirstDeployDoesntWaitForAPreviousTask(t *testing.T) {
	fakePreviousPreviewTasksClock(t)
	ecsService := &fakeEcsService{earlier: []ecsTypes.Deployment{previousDeployment(1)}}
	stubServiceAWS(t, ecsService, newFakeCloudMap())
	var logs bytes.Buffer
	_, shouldUpdate, err := createEcsServiceIfNeeded(privateServiceDeployParameters(), nil, testClusterArn, "arn:tg", testTaskDefinitionArn,
		&logs, backendPreviewOpts)
	if err != nil {
		t.Fatal(err)
	}
	if shouldUpdate || len(ecsService.createInputs) != 1 || ecsService.describes != 1 || len(ecsService.waits) != 0 ||
		strings.Contains(logs.String(), waitingForPreviousLine) {
		t.Errorf("update %v, creates %d, reads %d, waits %v, logs:\n%s", shouldUpdate, len(ecsService.createInputs),
			ecsService.describes, ecsService.waits, logs.String())
	}
}
