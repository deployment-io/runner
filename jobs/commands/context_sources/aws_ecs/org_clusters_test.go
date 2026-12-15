package aws_ecs

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	ecsTypes "github.com/aws/aws-sdk-go-v2/service/ecs/types"
)

const (
	ownOrgID   = "0123456789abcdef01234567"
	otherOrgID = "fedcba9876543210fedcba98"
)

func TestIsOtherOrgCluster(t *testing.T) {
	own := ownClusterName(ownOrgID)
	cases := []struct {
		name string
		want bool
	}{
		{"ecs-" + ownOrgID, false},                    // own
		{"ecs-" + otherOrgID, true},                   // another organization's
		{"dr-runner", false},                          // dr- (skipped separately)
		{"ecs-production", false},                     // client's own
		{"ecs-" + otherOrgID[:23], false},             // 23 characters
		{"ecs-" + otherOrgID + "a", false},            // 25 characters
		{"ecs-" + strings.ToUpper(otherOrgID), false}, // upper-case hex
	}
	for _, tc := range cases {
		if got := isOtherOrgCluster(tc.name, own); got != tc.want {
			t.Errorf("isOtherOrgCluster(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fakeECS records which clusters it was called for and returns one service per cluster.
type fakeECS struct {
	calledFor map[string]int
}

func (f *fakeECS) ListServices(_ context.Context, in *ecs.ListServicesInput, _ ...func(*ecs.Options)) (*ecs.ListServicesOutput, error) {
	cluster := aws.ToString(in.Cluster)
	f.calledFor[cluster]++
	return &ecs.ListServicesOutput{ServiceArns: []string{cluster + "/svc"}}, nil
}

func (f *fakeECS) DescribeServices(_ context.Context, in *ecs.DescribeServicesInput, _ ...func(*ecs.Options)) (*ecs.DescribeServicesOutput, error) {
	cluster := aws.ToString(in.Cluster)
	f.calledFor[cluster]++
	return &ecs.DescribeServicesOutput{Services: []ecsTypes.Service{{
		ServiceName:    aws.String("svc"),
		ServiceArn:     aws.String(cluster + "/svc"),
		Status:         aws.String("ACTIVE"),
		DesiredCount:   1,
		RunningCount:   1,
		TaskDefinition: aws.String(cluster + "/td:1"),
	}}}, nil
}

func (f *fakeECS) DescribeTaskDefinition(_ context.Context, in *ecs.DescribeTaskDefinitionInput, _ ...func(*ecs.Options)) (*ecs.DescribeTaskDefinitionOutput, error) {
	td := aws.ToString(in.TaskDefinition)
	f.calledFor[strings.TrimSuffix(td, "/td:1")]++
	return &ecs.DescribeTaskDefinitionOutput{TaskDefinition: &ecsTypes.TaskDefinition{
		ContainerDefinitions: []ecsTypes.ContainerDefinition{{Image: aws.String("app:latest")}},
	}}, nil
}

func TestObserveClusters_SkipsOtherOrgCluster(t *testing.T) {
	const arnPrefix = "arn:aws:ecs:us-east-1:123456789012:cluster/"
	own := arnPrefix + "ecs-" + ownOrgID
	other := arnPrefix + "ecs-" + otherOrgID
	foreign := arnPrefix + "billing-prod"

	f := &fakeECS{calledFor: map[string]int{}}
	var logs strings.Builder
	results := observeClusters(context.Background(), f, []string{own, other, foreign}, ownClusterName(ownOrgID), 1, &logs)

	if n := f.calledFor[other]; n != 0 {
		t.Errorf("made %d service call(s) for another organization's cluster", n)
	}
	for _, c := range []string{own, foreign} {
		if f.calledFor[c] == 0 {
			t.Errorf("cluster %s was not scanned", c)
		}
	}
	var scopes []string
	for _, r := range results {
		scopes = append(scopes, r.Scope.ID)
	}
	if len(scopes) != 2 || scopes[0] != own || scopes[1] != foreign {
		t.Errorf("result scopes = %v, want [%s %s]", scopes, own, foreign)
	}
	log := logs.String()
	if !strings.Contains(log, "skipped 1 other deployment.io organization cluster(s)") {
		t.Errorf("log does not report the skip count: %q", log)
	}
	if strings.Contains(log, otherOrgID) {
		t.Errorf("log contains the other organization's ID: %q", log)
	}
}
