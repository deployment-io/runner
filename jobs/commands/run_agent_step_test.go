package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/deployment-io/deployment-runner-kit/enums/llm_provider_enums"
	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
)

// Without the subscription marker (the default — org is on AnthropicDirect),
// the injected API key must survive untouched.
func TestSubscriptionAuth_DisabledByDefault(t *testing.T) {
	env := map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api-xyz", "AGENT_TYPE": "claude-code"}
	maybeApplyClaudeSubscriptionAuth(env, llm_provider_enums.AnthropicDirect, "", io.Discard)
	if env["ANTHROPIC_API_KEY"] != "sk-ant-api-xyz" {
		t.Errorf("API key was modified while subscription auth disabled: %q", env["ANTHROPIC_API_KEY"])
	}
	if _, ok := env["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		t.Error("OAuth token set while subscription auth disabled")
	}
}

// Even in subscription mode, non-Claude-Code agents (codex/opencode) must be
// left on their injected API key — the function returns before any Secrets
// Manager lookup, so this test makes no AWS calls.
func TestSubscriptionAuth_ClaudeCodeOnly(t *testing.T) {
	env := map[string]string{
		"OPENAI_API_KEY": "sk-openai",
		"AGENT_TYPE":     "codex",
	}
	maybeApplyClaudeSubscriptionAuth(env, llm_provider_enums.AnthropicSubscription, "", io.Discard)
	if env["OPENAI_API_KEY"] != "sk-openai" {
		t.Errorf("codex key was modified: %q", env["OPENAI_API_KEY"])
	}
	if _, ok := env["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		t.Error("OAuth token set for codex agent (Claude Code only)")
	}
}

// TestReadAgentResult_TokenUsageObjectShape regression-tests the runner's
// ability to parse agentbox's /result.json. Agentbox has emitted
// token_usage as an object (not an int) since v1.1.0; the runner's
// earlier int64 typing failed at first-ever Tasks Step result-read with
// "cannot unmarshal object into Go struct field agentResult.token_usage
// of type int64". This test pins the object-shape contract so the shape
// can't silently drift back.
func TestReadAgentResult_TokenUsageObjectShape(t *testing.T) {
	workDir := t.TempDir()
	resultDir := filepath.Join(workDir, agentboxResultDirRel)
	if err := os.MkdirAll(resultDir, 0o755); err != nil {
		t.Fatalf("mkdir result dir: %v", err)
	}
	// Matches the on-the-wire shape from agentbox v1.1.0+
	// (internal/result/result.go::Outcome + TokenUsage).
	payload := `{
		"schema_version": 1,
		"status": "success",
		"exit_code": 0,
		"agent_type": "claude-code",
		"agent_version": "2.1.141",
		"changes_summary": "edited 1 file",
		"turns": 3,
		"token_usage": {
			"input_tokens": 1234,
			"output_tokens": 567,
			"cache_read_tokens": 89
		},
		"denied_hosts": ["evil.example.com"]
	}`
	resultPath := filepath.Join(resultDir, agentboxResultFile)
	if err := os.WriteFile(resultPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write result.json: %v", err)
	}
	got, err := readAgentResult(workDir)
	if err != nil {
		t.Fatalf("readAgentResult returned error: %v", err)
	}
	if got.Status != "success" {
		t.Errorf("status = %q, want %q", got.Status, "success")
	}
	if got.Turns != 3 {
		t.Errorf("Turns = %d, want 3", got.Turns)
	}
	if got.TokenUsage.InputTokens != 1234 {
		t.Errorf("InputTokens = %d, want 1234", got.TokenUsage.InputTokens)
	}
	if got.TokenUsage.OutputTokens != 567 {
		t.Errorf("OutputTokens = %d, want 567", got.TokenUsage.OutputTokens)
	}
	if got.TokenUsage.CacheReadTokens != 89 {
		t.Errorf("CacheReadTokens = %d, want 89", got.TokenUsage.CacheReadTokens)
	}
	if len(got.DeniedHosts) != 1 || got.DeniedHosts[0] != "evil.example.com" {
		t.Errorf("DeniedHosts = %v, want [evil.example.com]", got.DeniedHosts)
	}
}

// TestFormatAgentFailure_IncludesError pins the requirement that the
// runner surfaces agentbox's result.Error message in the failure
// returned upstream. Pre-v0.1.24 the runner only printed status +
// exit_code, which made debugging Claude API auth failures (and
// every other agentbox-classified failure) impossible without SSHing
// into the runner and reading result.json by hand.
func TestFormatAgentFailure_IncludesError(t *testing.T) {
	got := formatAgentFailure(agentResult{
		Status: "failure",
		Error:  "claude exited with error: API key invalid",
	}).Error()
	if !strings.Contains(got, `status=failure`) {
		t.Errorf("error %q missing status field", got)
	}
	if !strings.Contains(got, `error="claude exited with error: API key invalid"`) {
		t.Errorf("error %q missing agentbox-side error detail", got)
	}
}

// TestFormatAgentFailure_EmptyErrorStillReadable covers the edge case
// where agentbox writes an empty Error (shouldn't happen on the failure
// path, but the format must not panic or produce a confusing message).
func TestFormatAgentFailure_EmptyErrorStillReadable(t *testing.T) {
	got := formatAgentFailure(agentResult{Status: "failure"}).Error()
	if !strings.Contains(got, `status=failure`) {
		t.Errorf("error %q missing status field", got)
	}
	if !strings.Contains(got, `error=""`) {
		t.Errorf("error %q should include empty-error sentinel for diagnosability, got: %s", got, got)
	}
}

// TestReadAgentResult_ZeroValueTokenUsage ensures the zero-value
// agentbox emits on early-exit paths (where no tokens were consumed)
// also parses cleanly — was the path the v1.1.0 → runner-int64 bug
// originally tripped on.
func TestReadAgentResult_ZeroValueTokenUsage(t *testing.T) {
	workDir := t.TempDir()
	resultDir := filepath.Join(workDir, agentboxResultDirRel)
	if err := os.MkdirAll(resultDir, 0o755); err != nil {
		t.Fatalf("mkdir result dir: %v", err)
	}
	payload := `{
		"schema_version": 1,
		"status": "failure",
		"exit_code": 243,
		"error": "agent install failed",
		"token_usage": {"input_tokens": 0, "output_tokens": 0, "cache_read_tokens": 0}
	}`
	resultPath := filepath.Join(resultDir, agentboxResultFile)
	if err := os.WriteFile(resultPath, []byte(payload), 0o644); err != nil {
		t.Fatalf("write result.json: %v", err)
	}
	got, err := readAgentResult(workDir)
	if err != nil {
		t.Fatalf("readAgentResult returned error: %v", err)
	}
	if got.ExitCode != 243 {
		t.Errorf("ExitCode = %d, want 243", got.ExitCode)
	}
	if got.TokenUsage != (tokenUsage{}) {
		t.Errorf("TokenUsage = %+v, want zero value", got.TokenUsage)
	}
}

// TestMergeAgentResultIntoJobOutput_TurnsCarryThrough pins that the
// turn count read from agentbox's result.json lands on the JobOutput
// envelope's agent block. Earlier the field existed on agentResult
// but was dropped on the merge — the dashboard then rendered "Turn 0"
// for completed runs that finished too fast for the LiveProgress
// heartbeat to land. Mirrors the carry-through assertion the
// app-server side relies on in extractAgentTurns.
func TestMergeAgentResultIntoJobOutput_TurnsCarryThrough(t *testing.T) {
	params := map[string]interface{}{}
	err := mergeAgentResultIntoJobOutput(params, agentResult{
		Status:         "success",
		ChangesSummary: "edited 1 file",
		Turns:          7,
		TokenUsage:     tokenUsage{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 25},
	})
	if err != nil {
		t.Fatalf("mergeAgentResultIntoJobOutput: %v", err)
	}
	raw, err := jobs.GetParameterValue[string](params, parameters_enums.JobOutput)
	if err != nil {
		t.Fatalf("GetParameterValue: %v", err)
	}
	var got jobOutputData
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if got.Agent == nil {
		t.Fatal("agent block missing")
	}
	if got.Agent.Turns != 7 {
		t.Errorf("agent.turns = %d, want 7", got.Agent.Turns)
	}
	if got.Agent.TokenUsage.InputTokens != 100 {
		t.Errorf("agent.token_usage.input_tokens = %d, want 100", got.Agent.TokenUsage.InputTokens)
	}
}

// isAccessDenied must fire only on authorization failures. A missing secret is
// the customer not having created it yet — self-granting wouldn't help, and
// treating it as a denial would write IAM on every task of a misconfigured org.
func TestIsAccessDenied(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"access denied", &smithy.GenericAPIError{Code: "AccessDeniedException"}, true},
		{"access denied short form", &smithy.GenericAPIError{Code: "AccessDenied"}, true},
		{"unauthorized operation", &smithy.GenericAPIError{Code: "UnauthorizedOperation"}, true},
		{"secret not found", &smithy.GenericAPIError{Code: "ResourceNotFoundException"}, false},
		{"throttled", &smithy.GenericAPIError{Code: "ThrottlingException"}, false},
		{"wrapped access denied", fmt.Errorf("reading secret: %w",
			&smithy.GenericAPIError{Code: "AccessDeniedException"}), true},
		{"plain error", errors.New("connection refused"), false},
		{"nil", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isAccessDenied(tt.err); got != tt.want {
				t.Errorf("isAccessDenied(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestAgentboxTmpDirIsOffTheTmpfsAndInvisibleToAgentbox pins the two
// properties the TMPDIR redirect depends on, both of which are silent when
// broken.
//
// Off the tmpfs: /tmp in the container is 512 MB of RAM (tmpfsTmpOpts), and a
// `yarn install` of one ordinary repo peaks at ~505 MB of scratch. Pointing
// TMPDIR back at /tmp — or anywhere not under the bind-mounted work dir —
// reinstates an ENOSPC that surfaces as an unrelated-looking tool error.
//
// Invisible to agentbox: the dir sits inside /work, which agentbox scans for
// repos and CommitAndPush iterates. The dot prefix is the only thing keeping
// scratch from being treated as a repo or staged into a Task's commit —
// agentbox's BuildPlan skips dot-prefixed entries at both levels.
func TestAgentboxTmpDirIsOffTheTmpfsAndInvisibleToAgentbox(t *testing.T) {
	if !strings.HasPrefix(agentboxTmpDirInCtr, agentboxWorkDirInContainer+"/") {
		t.Errorf("tmp dir %q must live under the bind-mounted work dir %q — "+
			"anywhere else lands on the 512 MB tmpfs", agentboxTmpDirInCtr, agentboxWorkDirInContainer)
	}
	if !strings.HasPrefix(agentboxTmpDirRel, ".") {
		t.Errorf("tmp dir %q must be dot-prefixed or agentbox's repo discovery "+
			"treats it as an owner dir and CommitAndPush may stage it", agentboxTmpDirRel)
	}
	if strings.HasPrefix(agentboxTmpDirInCtr, "/tmp") {
		t.Errorf("tmp dir %q is on the tmpfs this redirect exists to avoid", agentboxTmpDirInCtr)
	}
	if agentboxTmpDirRel == agentboxResultDirRel {
		t.Error("tmp dir and result dir must be distinct; scratch would collide with result.json")
	}
}

// TestCorepackHomeIsWritableInTheContainer pins the override of the image's
// COREPACK_HOME. /opt/corepack cannot be written under ReadonlyRootfs, and
// corepack needs a scratch dir there for any version it hasn't cached — so
// the home has to sit inside a mount. Failure mode if this regresses is
// EROFS on the first `yarn` call in any repo pinning a packageManager, which
// reads as a repo problem rather than a container one.
func TestCorepackHomeIsWritableInTheContainer(t *testing.T) {
	if !strings.HasPrefix(agentboxCorepackHomeInCtr, agentboxWorkDirInContainer+"/") {
		t.Errorf("COREPACK_HOME %q must live under the bind-mounted work dir; "+
			"everything outside the mounts is read-only", agentboxCorepackHomeInCtr)
	}
	if strings.HasPrefix(agentboxCorepackHomeInCtr, "/opt") {
		t.Errorf("COREPACK_HOME %q is back on the read-only image filesystem", agentboxCorepackHomeInCtr)
	}
	// Nested under the tmp dir so one MkdirAll creates it and one RemoveAll
	// at MarkStepDone reaps it.
	if !strings.HasPrefix(agentboxCorepackHomeRel, agentboxTmpDirRel+"/") {
		t.Errorf("COREPACK_HOME rel %q should nest under %q so it is created and "+
			"cleaned up with it", agentboxCorepackHomeRel, agentboxTmpDirRel)
	}
}

// In subscription mode a token sent with the Job wins over the AWS secret,
// which is then never read; a blank or missing one falls through to the secret.
func TestSubscriptionAuth_TokenSentWithJob(t *testing.T) {
	const sentToken = "sk-ant-oat01-sent-with-job"
	const secretToken = "sk-ant-oat01-from-secrets-manager"
	cases := []struct {
		name       string
		env        map[string]string
		wantRead   bool
		wantToken  string
		wantAPIKey bool
		wantLog    string
	}{
		{
			name:      "sent with an API key next to it",
			env:       map[string]string{"AGENT_TYPE": "claude-code", "ANTHROPIC_API_KEY": "sk-ant-api-xyz", "CLAUDE_CODE_OAUTH_TOKEN": sentToken},
			wantToken: sentToken,
			wantLog:   "sent with the job",
		},
		{
			name:      "sent without an API key",
			env:       map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": sentToken},
			wantToken: sentToken,
			wantLog:   "sent with the job",
		},
		{
			name:      "blank",
			env:       map[string]string{"AGENT_TYPE": "claude-code", "ANTHROPIC_API_KEY": "sk-ant-api-xyz", "CLAUDE_CODE_OAUTH_TOKEN": "  "},
			wantRead:  true,
			wantToken: secretToken,
			wantLog:   "from Secrets Manager",
		},
		{
			name:      "not sent",
			env:       map[string]string{"AGENT_TYPE": "claude-code", "ANTHROPIC_API_KEY": "sk-ant-api-xyz"},
			wantRead:  true,
			wantToken: secretToken,
			wantLog:   "from Secrets Manager",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := readClaudeOAuthToken
			defer func() { readClaudeOAuthToken = orig }()
			read := false
			readClaudeOAuthToken = func(secretName string) (string, error) {
				read = true
				if secretName != claudeOAuthSecretName {
					t.Errorf("read secret %q, want %q", secretName, claudeOAuthSecretName)
				}
				return secretToken, nil
			}
			var logs strings.Builder
			maybeApplyClaudeSubscriptionAuth(tc.env, llm_provider_enums.AnthropicSubscription, "org", &logs)

			if read != tc.wantRead {
				t.Errorf("secret read = %v, want %v", read, tc.wantRead)
			}
			if got := tc.env["CLAUDE_CODE_OAUTH_TOKEN"]; got != tc.wantToken {
				t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q, want %q", got, tc.wantToken)
			}
			if _, ok := tc.env["ANTHROPIC_API_KEY"]; ok {
				t.Error("ANTHROPIC_API_KEY still set next to the OAuth token")
			}
			log := logs.String()
			if !strings.Contains(log, tc.wantLog) {
				t.Errorf("log %q does not contain %q", log, tc.wantLog)
			}
			for _, tok := range []string{sentToken, secretToken, "sk-ant-oat"} {
				if strings.Contains(log, tok) {
					t.Errorf("log contains a token: %q", log)
				}
			}
		})
	}
}
