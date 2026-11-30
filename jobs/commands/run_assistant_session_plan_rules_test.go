package commands

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/deployment-io/deployment-runner-kit/sessions"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
)

func TestAskPromptHasNoPlanRules(t *testing.T) {
	if askPrompt != askRole+"\n\n"+sessionRules {
		t.Error("askPrompt must be askRole + blank line + sessionRules")
	}
	if strings.Contains(askPrompt, "task-plan") {
		t.Error("askPrompt must not mention task-plan")
	}
}

// dependentSpecRule is the end of the sentence telling a dependent Task's spec
// that the start-up bump has already moved it to the library's merged commit.
const dependentSpecRule = "tells its agent not to edit the manifest or lock file, or a vendored copy by hand, and tells it to stop and say so if the names it needs from the library aren't there."

// vendoredCopyRule follows dependentSpecRule: a vendored copy can lack a new
// part of the library, and the dependent's agent has the command that adds it.
const vendoredCopyRule = "A vendored copy can lack a part of the library that the dependent doesn't use yet, such as a new package. The dependent's agent is given the command that adds it, under \"[Committed copies of dependencies]\" in its prompt: put new library code where it fits the library best, whatever its dependents vendor, and when a dependent needs such a part, its spec tells its agent to add it with that command before deciding that a name is missing."

func TestPlanRulesText(t *testing.T) {
	n := strconv.Itoa(sessions.MaxPlanTasks)
	for _, want := range []string{
		"```task-plan",
		"A plan has 2 to " + n + " Tasks.",
		"plan the first " + n + " and list the rest in out_of_scope",
		`"when" is always "merge"`,
		"Only these kinds of library are rebuilt this way; for any other, keep one Task:\n  - Go modules: a repository's go.mod names its module and the modules it requires\n- Keep one Task",
		"Keep one Task with several repositories for an API and the page or client that reads it",
		dependentSpecRule + " " + vendoredCopyRule + " Only these kinds of library are rebuilt this way",
		"A message carries a task-spec block or a task-plan block, never both.",
	} {
		if !strings.Contains(planRules, want) {
			t.Errorf("planRules missing %q", want)
		}
	}
}

// planRulesExample returns the JSON line inside planRules' task-plan fence.
func planRulesExample(t *testing.T) string {
	t.Helper()
	_, after, ok := strings.Cut(planRules, "```task-plan\n")
	if !ok {
		t.Fatal("planRules has no task-plan fence")
	}
	body, _, ok := strings.Cut(after, "\n```")
	if !ok {
		t.Fatal("planRules' task-plan fence is not closed")
	}
	return body
}

// jsonTags returns the JSON tags of the fields of a struct type.
func jsonTags(typ reflect.Type) []string {
	var tags []string
	for i := 0; i < typ.NumField(); i++ {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		tags = append(tags, name)
	}
	return tags
}

func TestPlanRulesExampleMatchesPlanFile(t *testing.T) {
	example := planRulesExample(t)
	dec := json.NewDecoder(strings.NewReader(example))
	dec.DisallowUnknownFields()
	var p planFile
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("the task-plan example does not decode into planFile: %v", err)
	}
	if len(p.Tasks) != 1 || len(p.Edges) != 1 {
		t.Fatalf("the example must have one task and one edge, got %d and %d", len(p.Tasks), len(p.Edges))
	}

	var raw struct {
		Tasks []map[string]json.RawMessage `json:"tasks"`
		Edges []map[string]json.RawMessage `json:"edges"`
	}
	if err := json.Unmarshal([]byte(example), &raw); err != nil {
		t.Fatal(err)
	}
	typ := reflect.TypeOf(planFile{})
	tasksField, _ := typ.FieldByName("Tasks")
	edgesField, _ := typ.FieldByName("Edges")
	for _, c := range []struct {
		name string
		typ  reflect.Type
		got  map[string]json.RawMessage
	}{
		{"tasks", tasksField.Type.Elem(), raw.Tasks[0]},
		{"edges", edgesField.Type.Elem(), raw.Edges[0]},
	} {
		tags := jsonTags(c.typ)
		for _, tag := range tags {
			if _, ok := c.got[tag]; !ok {
				t.Errorf("the example's %s element lacks %q", c.name, tag)
			}
		}
		if len(c.got) != len(tags) {
			t.Errorf("the example's %s element has %d keys, planFile has %d", c.name, len(c.got), len(tags))
		}
	}
}

// hintEcosystem is an Ecosystem with only Release and PlanHint, for
// buildPlanRules.
type hintEcosystem struct {
	dependencies.Ecosystem
	release, hint string
}

func (h hintEcosystem) Release() string  { return h.release }
func (h hintEcosystem) PlanHint() string { return h.hint }

// The ecosystem list comes from the registry: each ecosystem released by
// commit is listed by its PlanHint, in order; one released by registry isn't
// (no start-up bump rebuilds its dependents); with none, there are no plan
// rules and the planning prompt is the earlier one.
func TestBuildPlanRules(t *testing.T) {
	got := buildPlanRules([]dependencies.Ecosystem{
		hintEcosystem{release: tasks.DependencyReleaseCommit, hint: "Alpha packages: alpha.toml"},
		hintEcosystem{release: tasks.DependencyReleaseRegistry, hint: "Registry packages: reg.json"},
		hintEcosystem{release: tasks.DependencyReleaseCommit, hint: "Beta packages: beta.lock"},
	})
	if !strings.Contains(got, "keep one Task:\n  - Alpha packages: alpha.toml\n  - Beta packages: beta.lock\n- Keep one Task") {
		t.Errorf("the commit-released ecosystems aren't listed in order:\n%s", got)
	}
	if !strings.Contains(got, dependentSpecRule) {
		t.Errorf("the dependent's spec rule isn't in the text built for other ecosystems:\n%s", got)
	}
	if !strings.Contains(got, dependentSpecRule+" "+vendoredCopyRule+" Only these kinds") {
		t.Errorf("the vendored copy rule doesn't follow the dependent's spec rule:\n%s", got)
	}
	if strings.Contains(got, "Registry packages") {
		t.Error("an ecosystem released by registry must not be listed")
	}
	if strings.Contains(got, "Go module") || strings.Contains(got, "go.mod") {
		t.Error("planRules must name no ecosystem of its own")
	}
	if got := buildPlanRules(nil); got != "" {
		t.Errorf("with no ecosystem, planRules = %q, want empty", got)
	}
	if got := withPlanRules("prompt", ""); got != "prompt" {
		t.Errorf("withPlanRules with no rules = %q", got)
	}
	if planRules != buildPlanRules(dependencies.Registered()) {
		t.Error("planRules must be built from the registered ecosystems")
	}
}
