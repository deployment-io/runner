package commands

import (
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

// runDeadlines returns every RUN_DEADLINE value in env, in order.
func runDeadlines(env []string) []string {
	var out []string
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == runDeadlineEnvVar {
			out = append(out, v)
		}
	}
	return out
}

// RUN_DEADLINE is now plus THE SAME CAP the wait uses: 4 hours for an implement
// run, 30 minutes for a fix run. agentbox times its recheck against it, so a
// deadline later than the wait's would let the recheck run past it.
func TestRunDeadlineMatchesTheWaitCap(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	stage := &reviewStage{}
	cases := []struct {
		name string
		spec agentboxSpawnSpec
		want time.Duration
	}{
		{"implement", implementSpawnSpec("img", t.TempDir(), "cache", []string{"AGENT_MODE=implement"}, implementPreviewTools{}), defaultWallClockTimeout},
		{"fix run", stage.fixSpawnSpec("img", t.TempDir(), []string{"STEP_PROMPT=fix it"}, implementPreviewTools{}), mustFixRunTimeout},
	}
	if mustFixRunTimeout != 30*time.Minute || defaultWallClockTimeout != 4*time.Hour {
		t.Fatalf("caps changed: fix %s, implement %s", mustFixRunTimeout, defaultWallClockTimeout)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, waitCap := withRunDeadline(tc.spec, now)
			if waitCap != tc.want || waitCap != agentboxWaitCap(tc.spec) {
				t.Errorf("wait cap = %s, want %s", waitCap, tc.want)
			}
			got := runDeadlines(spec.env)
			want := strconv.FormatInt(now.Add(waitCap).Unix(), 10)
			if len(got) != 1 || got[0] != want {
				t.Errorf("RUN_DEADLINE = %v, want exactly [%s]", got, want)
			}
		})
	}
}

// An environment that already holds a RUN_DEADLINE ends up with exactly one:
// the new spawn's. The caller's slice is left alone.
func TestRunDeadlineReplacesAnInheritedOne(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	env := []string{"A=1", runDeadlineEnvVar + "=42", "B=2", runDeadlineEnvVar + "=43"}
	spec, waitCap := withRunDeadline(agentboxSpawnSpec{env: env, waitTimeout: 20 * time.Minute}, now)
	if waitCap != 20*time.Minute {
		t.Errorf("wait cap = %s, want 20m", waitCap)
	}
	if got, want := runDeadlines(spec.env), strconv.FormatInt(now.Add(waitCap).Unix(), 10); len(got) != 1 || got[0] != want {
		t.Errorf("RUN_DEADLINE = %v, want exactly [%s]", got, want)
	}
	if envValue(spec.env, "A") != "1" || envValue(spec.env, "B") != "2" {
		t.Errorf("other keys lost: %v", spec.env)
	}
	if len(runDeadlines(env)) != 2 {
		t.Errorf("caller's env was modified: %v", env)
	}
	// A cap above the default is clamped to it.
	if _, c := withRunDeadline(agentboxSpawnSpec{waitTimeout: 10 * time.Hour}, now); c != defaultWallClockTimeout {
		t.Errorf("cap above default = %s, want %s", c, defaultWallClockTimeout)
	}
}

// A review round's environment is built from the implement run's; it must carry
// its OWN deadline, never the implement run's four-hour one.
func TestAReviewRoundCarriesItsOwnRunDeadline(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	implement, _ := withRunDeadline(implementSpawnSpec("img", t.TempDir(), "cache", []string{"STEP_PROMPT=build it"}, implementPreviewTools{}), start)
	implementDeadline := runDeadlines(implement.env)[0]

	env := applyReviewEnv(implement.env, reviewEnvInputs{passes: reviewPasses, baseCommits: `{"0-a/b":"abc"}`, round: 1})
	roundStart := start.Add(time.Hour)
	review, waitCap := withRunDeadline((&reviewStage{}).reviewSpawnSpec("img", t.TempDir(), env, nil), roundStart)
	if waitCap != reviewRunTimeout {
		t.Errorf("review wait cap = %s, want %s", waitCap, reviewRunTimeout)
	}
	got := runDeadlines(review.env)
	want := strconv.FormatInt(roundStart.Add(reviewRunTimeout).Unix(), 10)
	if len(got) != 1 || got[0] != want || got[0] == implementDeadline {
		t.Errorf("review RUN_DEADLINE = %v, want exactly [%s] (implement's was %s)", got, want, implementDeadline)
	}
}

// The reviewer is told whether each passing command's recheck ran and passed,
// but never its output.
func TestTheReviewerIsToldTheRecheckButNotItsTail(t *testing.T) {
	parameters := map[string]interface{}{}
	if err := mergeAgentResultIntoJobOutput(parameters, agentResult{Status: "success", VerifyResult: &verifyResult{
		Ran: true, Passed: true, Command: "go test ./...",
		Steps: []verifyStep{{
			Repo: "0-acme/api", Command: "go test ./...", Passed: true,
			RecheckRan: true, RecheckPassed: true, RecheckTail: "ok  	acme/api	0.4s",
		}},
	}}); err != nil {
		t.Fatalf("mergeAgentResultIntoJobOutput: %s", err)
	}
	payload := (&reviewStage{parameters: parameters, logsWriter: io.Discard}).verifyResultEnvValue()
	if strings.Contains(payload, "recheck_tail") || strings.Contains(payload, "acme/api	0.4s") {
		t.Errorf("REVIEW_VERIFY_RESULT carries the recheck tail:\n%s", payload)
	}
	var decoded struct {
		Steps []map[string]interface{} `json:"steps"`
	}
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("REVIEW_VERIFY_RESULT is not JSON (%s): %s", err, payload)
	}
	if len(decoded.Steps) != 1 || decoded.Steps[0]["recheck_ran"] != true || decoded.Steps[0]["recheck_passed"] != true {
		t.Errorf("steps = %v, want recheck_ran and recheck_passed", decoded.Steps)
	}
}

// An older agentbox sends no recheck fields: the payload decodes with them
// zero, and the gate decides exactly as before.
func TestAVerifyResultWithoutRecheckFieldsGatesAsBefore(t *testing.T) {
	var vr verifyResult
	payload := `{"ran":true,"passed":true,"command":"go test ./...","steps":[{"repo":"0-acme/api","command":"go test ./...","passed":true}]}`
	if err := json.Unmarshal([]byte(payload), &vr); err != nil {
		t.Fatal(err)
	}
	if s := vr.Steps[0]; s.RecheckRan || s.RecheckPassed || s.RecheckTail != "" {
		t.Errorf("decoded %+v, want no recheck", s)
	}
	withRecheck := vr
	withRecheck.Steps = []verifyStep{vr.Steps[0]}
	withRecheck.Steps[0].RecheckRan = true // ran, and FAILED
	if decideVerifyGate(&vr) != decideVerifyGate(&withRecheck) {
		t.Error("a failed recheck changed the verify gate")
	}
}
