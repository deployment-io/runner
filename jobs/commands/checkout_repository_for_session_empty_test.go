package commands

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	commandUtils "github.com/deployment-io/deployment-runner/jobs/commands/utils"
)

const noRepositoriesLogLine = "No repositories to check out: the session starts without one.\n"

// emptySessionParameters builds session checkout parameters under a unique
// org/job id, so the base dir under /tmp belongs to this test alone.
func emptySessionParameters(t *testing.T, repositories *string) (map[string]interface{}, string) {
	t.Helper()
	orgID := fmt.Sprintf("test-org-%d", time.Now().UnixNano())
	t.Cleanup(func() { os.RemoveAll(filepath.Join("/tmp", orgID)) })
	jobID := "test-job"
	parameters := map[string]interface{}{}
	jobs.SetParameterValue[string](parameters, parameters_enums.OrganizationIDNamespace, orgID)
	jobs.SetParameterValue[string](parameters, parameters_enums.JobID, jobID)
	if repositories != nil {
		jobs.SetParameterValue[string](parameters, parameters_enums.Repositories, *repositories)
	}
	return parameters, commandUtils.GetSessionRepositoriesBaseDir(orgID, jobID)
}

func TestRunForSession_NoRepositoriesLeavesEmptyBaseDir(t *testing.T) {
	for _, repositories := range []string{"[]", "null"} {
		t.Run(repositories, func(t *testing.T) {
			parameters, baseDir := emptySessionParameters(t, &repositories)
			if err := os.MkdirAll(baseDir, 0o755); err != nil {
				t.Fatal(err)
			}
			stale := filepath.Join(baseDir, "stale.txt")
			if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			if _, err := (&CheckoutRepository{}).runForSession(parameters, &logs); err != nil {
				t.Fatalf("runForSession: %v", err)
			}
			entries, err := os.ReadDir(baseDir)
			if err != nil {
				t.Fatalf("base dir missing: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("base dir not empty: %v", entries)
			}
			if !strings.Contains(logs.String(), noRepositoriesLogLine) {
				t.Errorf("log %q lacks %q", logs.String(), noRepositoriesLogLine)
			}
		})
	}
}

func TestRunForSession_BadRepositoriesStillFail(t *testing.T) {
	malformed := "{"
	for name, repositories := range map[string]*string{"missing": nil, "malformed": &malformed} {
		t.Run(name, func(t *testing.T) {
			parameters, _ := emptySessionParameters(t, repositories)
			if _, err := (&CheckoutRepository{}).runForSession(parameters, &bytes.Buffer{}); err == nil {
				t.Error("runForSession: want an error, got nil")
			}
		})
	}
}

func TestPlanModePromptCoversZeroRepositorySessions(t *testing.T) {
	const rule = "Never write a task-plan block while no repository is checked out."
	if !strings.Contains(planModePrompt, rule) {
		t.Errorf("planModePrompt lacks %q", rule)
	}
	if strings.Contains(askPrompt, rule) {
		t.Errorf("askPrompt must not carry %q", rule)
	}
}
