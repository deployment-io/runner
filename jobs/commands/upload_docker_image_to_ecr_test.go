package commands

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrTypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

// The local image may only be dropped once it is durable in ECR. A failed
// push must leave it exactly where it is — a rollback re-pulls from ECR, and
// there is nothing to re-pull if the push never landed.
func TestPushAndReclaim(t *testing.T) {
	const (
		localTag = "6a8fc4300aaee89eaf15b035-6a8fe8be1bcfd79ebf25c046:abc1234"
		ecrTag   = "1234.dkr.ecr.us-east-1.amazonaws.com/ecr-org-deployment:abc1234"
	)
	pushFailed := errors.New("no space left on device")

	tests := []struct {
		name       string
		pushErr    error
		wantErr    error
		wantRemove []string
	}{
		{
			name:       "a pushed image gives up both commit-scoped local tags",
			wantRemove: []string{ecrTag, localTag},
		},
		{
			name:    "a failed push keeps the image",
			pushErr: pushFailed,
			wantErr: pushFailed,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var removed []string
			pushed := 0
			command := &UploadDockerImageToEcr{
				pushImage: func(_ *ecr.Client, ref string, _ io.Writer) error {
					pushed++
					if ref != ecrTag {
						t.Errorf("pushed %q, want the ECR ref", ref)
					}
					return test.pushErr
				},
				reclaimLocalImages: func(refs []string, _ io.Writer) {
					removed = append(removed, refs...)
				},
			}

			err := command.pushAndReclaim(nil, localTag, ecrTag, &bytes.Buffer{})

			if !errors.Is(err, test.wantErr) {
				t.Fatalf("err = %v, want %v", err, test.wantErr)
			}
			if pushed != 1 {
				t.Errorf("push called %d times, want exactly one", pushed)
			}
			if len(removed) == 0 && len(test.wantRemove) == 0 {
				return
			}
			if !reflect.DeepEqual(removed, test.wantRemove) {
				t.Errorf("removed %v, want %v", removed, test.wantRemove)
			}
		})
	}
}

// The command the job runner hands out must have its seams wired to the
// production implementations — a nil field would panic mid-deploy.
func TestNewUploadDockerImageToEcrIsFullyWired(t *testing.T) {
	command := newUploadDockerImageToEcr()
	if command.pushImage == nil || command.reclaimLocalImages == nil {
		t.Fatal("both seams must default to the production implementations")
	}
}

func TestEcrRegistryPassword(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("AWS:pass:word"))
	if got, err := ecrRegistryPassword(encoded); err != nil || got != "pass:word" {
		t.Errorf("got %q, %v; want the password", got, err)
	}
}

// A malformed token's error carries no part of the token: it is a live credential.
func TestEcrRegistryPasswordMalformedTokenNotInError(t *testing.T) {
	decoded := "liveRegistrySecretNoColon"
	encoded := base64.StdEncoding.EncodeToString([]byte(decoded))
	_, err := ecrRegistryPassword(encoded)
	if err == nil {
		t.Fatal("no error for a token without a colon")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unexpected format") {
		t.Errorf("error %q, want it to say unexpected format", msg)
	}
	for _, secret := range []string{decoded, "liveRegistrySecret", encoded} {
		if strings.Contains(msg, secret) {
			t.Errorf("error %q contains the token %q", msg, secret)
		}
	}
}

type fakeEcrLifecyclePolicyAPI struct {
	getErr         error
	putErr         error
	getHadDeadline bool
	getInputs      []*ecr.GetLifecyclePolicyInput
	putInputs      []*ecr.PutLifecyclePolicyInput
}

func (f *fakeEcrLifecyclePolicyAPI) GetLifecyclePolicy(ctx context.Context, in *ecr.GetLifecyclePolicyInput,
	_ ...func(*ecr.Options)) (*ecr.GetLifecyclePolicyOutput, error) {
	_, f.getHadDeadline = ctx.Deadline()
	f.getInputs = append(f.getInputs, in)
	if f.getErr != nil {
		return nil, f.getErr
	}
	return &ecr.GetLifecyclePolicyOutput{}, nil
}

func (f *fakeEcrLifecyclePolicyAPI) PutLifecyclePolicy(_ context.Context, in *ecr.PutLifecyclePolicyInput,
	_ ...func(*ecr.Options)) (*ecr.PutLifecyclePolicyOutput, error) {
	f.putInputs = append(f.putInputs, in)
	if f.putErr != nil {
		return nil, f.putErr
	}
	return &ecr.PutLifecyclePolicyOutput{}, nil
}

func TestEcrLifecyclePolicyText(t *testing.T) {
	type rule struct {
		RulePriority int `json:"rulePriority"`
		Selection    struct {
			TagStatus   string `json:"tagStatus"`
			CountType   string `json:"countType"`
			CountUnit   string `json:"countUnit"`
			CountNumber int    `json:"countNumber"`
		} `json:"selection"`
		Action struct {
			Type string `json:"type"`
		} `json:"action"`
	}
	var policy struct {
		Rules []rule `json:"rules"`
	}
	if err := json.Unmarshal([]byte(ecrLifecyclePolicyText), &policy); err != nil {
		t.Fatalf("policy is not valid JSON: %v", err)
	}
	if len(policy.Rules) != 2 {
		t.Fatalf("got %d rules, want 2", len(policy.Rules))
	}

	tests := []struct {
		name            string
		rule            rule
		wantTagStatus   string
		wantCountType   string
		wantCountUnit   string
		wantCountNumber int
	}{
		{
			name:            "untagged images expire 1 day after push",
			rule:            policy.Rules[0],
			wantTagStatus:   "untagged",
			wantCountType:   "sinceImagePushed",
			wantCountUnit:   "days",
			wantCountNumber: 1,
		},
		{
			name:            "only the newest 20 images are kept",
			rule:            policy.Rules[1],
			wantTagStatus:   "any",
			wantCountType:   "imageCountMoreThan",
			wantCountNumber: 20,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selection := test.rule.Selection
			if selection.TagStatus != test.wantTagStatus || selection.CountType != test.wantCountType ||
				selection.CountUnit != test.wantCountUnit || selection.CountNumber != test.wantCountNumber {
				t.Errorf("selection = %+v, want tagStatus %q countType %q countUnit %q countNumber %d", selection,
					test.wantTagStatus, test.wantCountType, test.wantCountUnit, test.wantCountNumber)
			}
			if test.rule.Action.Type != "expire" {
				t.Errorf("action = %q, want expire", test.rule.Action.Type)
			}
		})
	}

	// ECR rejects a policy whose tagStatus "any" rule is not the highest priority.
	if policy.Rules[1].RulePriority <= policy.Rules[0].RulePriority {
		t.Errorf("the tagStatus any rule has priority %d, want it higher than %d",
			policy.Rules[1].RulePriority, policy.Rules[0].RulePriority)
	}
}

func TestEnsureEcrLifecyclePolicy(t *testing.T) {
	const repo = "ecr-org-deployment"
	notFound := &ecrTypes.LifecyclePolicyNotFoundException{Message: aws.String("no policy")}

	tests := []struct {
		name        string
		getErr      error
		putErr      error
		wantPut     bool
		wantLog     string
		wantLogNone bool
	}{
		{
			name:    "a repository without a policy gets ours",
			getErr:  notFound,
			wantPut: true,
			wantLog: "Applied ECR lifecycle policy to " + repo,
		},
		{
			name:        "an existing policy is left alone",
			wantLogNone: true,
		},
		{
			name:    "any other Get error is logged and skips Put",
			getErr:  errors.New("AccessDeniedException"),
			wantLog: "Could not apply ECR lifecycle policy to " + repo,
		},
		{
			name:    "a failed Put is logged",
			getErr:  notFound,
			putErr:  errors.New("throttled"),
			wantPut: true,
			wantLog: "Could not apply ECR lifecycle policy to " + repo,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			api := &fakeEcrLifecyclePolicyAPI{getErr: test.getErr, putErr: test.putErr}
			logs := &bytes.Buffer{}

			ensureEcrLifecyclePolicy(context.Background(), api, repo, logs)

			if len(api.getInputs) != 1 || aws.ToString(api.getInputs[0].RepositoryName) != repo {
				t.Fatalf("Get calls = %v, want one for %q", api.getInputs, repo)
			}
			if !api.getHadDeadline {
				t.Error("the Get call's context has no deadline")
			}
			if !test.wantPut {
				if len(api.putInputs) != 0 {
					t.Errorf("Put called %d times, want none", len(api.putInputs))
				}
			} else {
				if len(api.putInputs) != 1 {
					t.Fatalf("Put called %d times, want once", len(api.putInputs))
				}
				put := api.putInputs[0]
				if aws.ToString(put.RepositoryName) != repo {
					t.Errorf("Put repository = %q, want %q", aws.ToString(put.RepositoryName), repo)
				}
				if aws.ToString(put.LifecyclePolicyText) != ecrLifecyclePolicyText {
					t.Errorf("Put policy = %q, want the default policy", aws.ToString(put.LifecyclePolicyText))
				}
			}
			if test.wantLogNone && logs.Len() != 0 {
				t.Errorf("log = %q, want empty", logs.String())
			}
			if !strings.Contains(logs.String(), test.wantLog) {
				t.Errorf("log = %q, want it to contain %q", logs.String(), test.wantLog)
			}
		})
	}
}

func TestEcrRepositoryNameFromUri(t *testing.T) {
	tests := []struct {
		uri  string
		want string
	}{
		{uri: "123456789012.dkr.ecr.eu-west-1.amazonaws.com/ecr-a-b", want: "ecr-a-b"},
		{uri: "ecr-a-b", want: "ecr-a-b"},
	}
	for _, test := range tests {
		t.Run(test.uri, func(t *testing.T) {
			if got := ecrRepositoryNameFromUri(test.uri); got != test.want {
				t.Errorf("ecrRepositoryNameFromUri(%q) = %q, want %q", test.uri, got, test.want)
			}
		})
	}
}
