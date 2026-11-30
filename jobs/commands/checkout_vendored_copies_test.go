package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner-kit/tasks"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
)

// vendoredBlock is the block appended to the StepPrompt for lines.
func vendoredBlock(lines ...string) string {
	return vendoredCopiesPromptHeader + "\n" + vendoredCopiesPromptRules + "\n" + strings.Join(lines, "\n") + "\n"
}

// commitCopy commits copy.txt on entry idx's Task branch, so the fake
// ecosystem gives it a hint; run then adds Step 0's commit on top.
func (h *startUpHarness) commitCopy(idx int) {
	h.t.Helper()
	h.host.Commit(strings.TrimPrefix(h.entries[idx].CloneURL, h.host.URL+"/"), bumpBranch, map[string]string{"copy.txt": "copy\n"})
}

const appVendorLine = "- /work/0-acme/app: run fake-vendor."

// After a bump, the block follows the library bumps block.
func TestVendoredCopiesAfterABump(t *testing.T) {
	h := newStartUpHarness(t)
	h.commitCopy(0)
	if err := h.run([]tasks.StartUpBumpSourceV1{h.kitSource()}); err != nil {
		t.Fatalf("err = %v", err)
	}
	want := startUpStepPrompt + "\n\n" + startUpBumpPromptHeader + "\n" + h.bumpedLine("acme/app") + "\n\n\n" + vendoredBlock(appVendorLine)
	if got := h.prompt(); got != want {
		t.Errorf("StepPrompt =\n%s\nwant\n%s", got, want)
	}
}

// Without start-up bump sources, the block still follows the description.
func TestVendoredCopiesWithoutStartUpBumps(t *testing.T) {
	h := newStartUpHarness(t)
	h.commitCopy(0)
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got, want := h.prompt(), startUpStepPrompt+"\n\n"+vendoredBlock(appVendorLine); got != want {
		t.Errorf("StepPrompt =\n%s\nwant\n%s", got, want)
	}
}

// A failed bump still leaves the block.
func TestVendoredCopiesAfterAFailedBump(t *testing.T) {
	h := newStartUpHarness(t)
	h.commitCopy(0)
	h.docker.run = func(src string, cmd []string) (int, string) {
		if cmd[0] == "fake-bump" {
			return 2, "can't reach the module\n"
		}
		return 0, ""
	}
	if err := h.run([]tasks.StartUpBumpSourceV1{h.kitSource()}); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got := h.prompt(); !strings.HasSuffix(got, "\n\n"+vendoredBlock(appVendorLine)) || !strings.Contains(got, startUpBumpPromptHeader) {
		t.Errorf("StepPrompt =\n%s", got)
	}
}

// Only the repository with a copy has a line.
func TestVendoredCopiesTwoRepositories(t *testing.T) {
	h := newStartUpHarness(t)
	h.host.AddRepo("acme/web")
	h.host.Commit("acme/web", "main", map[string]string{"deps.txt": "requires " + h.name("kit") + " v0.8.0\n"})
	h.entries = append(h.entries, h.entry("web"))
	h.commitCopy(1)
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v", err)
	}
	if got, want := h.prompt(), startUpStepPrompt+"\n\n"+vendoredBlock("- /work/1-acme/web: run fake-vendor."); got != want {
		t.Errorf("StepPrompt =\n%s\nwant\n%s", got, want)
	}
}

// Without a copy, the prompt has no block.
func TestVendoredCopiesWithoutACopy(t *testing.T) {
	h := newStartUpHarness(t)
	if err := h.run(nil); err != nil {
		t.Fatalf("err = %v", err)
	}
	h.wantPrompt()
}

// vendorEcosystem is a made-up ecosystem with a fixed VendorHint.
type vendorEcosystem struct {
	dependencies.Ecosystem
	hint string
}

func (v vendorEcosystem) VendorHint(string) string { return v.hint }

func TestVendorHintLines(t *testing.T) {
	repoDir := t.TempDir()
	restore := dependencies.SetRegistryForTest([]dependencies.Ecosystem{vendorEcosystem{hint: "run a."}, vendorEcosystem{hint: "run b."}})
	got := vendorHintLines(filepath.Join("0-acme", "app"), repoDir)
	restore()
	want := []string{"- /work/0-acme/app: run a.", "- /work/0-acme/app: run b."}
	if !equalStrings(got, want) {
		t.Errorf("lines %q, want %q", got, want)
	}
	restore = dependencies.SetRegistryForTest([]dependencies.Ecosystem{vendorEcosystem{hint: ""}, vendorEcosystem{hint: "run b."}})
	defer restore()
	if got := vendorHintLines("0-acme/app", repoDir); !equalStrings(got, want[1:]) {
		t.Errorf("lines %q, want %q", got, want[1:])
	}
}

func TestAppendVendoredCopiesPrompt(t *testing.T) {
	params := map[string]interface{}{}
	_ = jobs.SetParameterValue(params, parameters_enums.StepPrompt, "")
	appendVendoredCopiesPrompt(params, []string{"- /work/0-acme/app: run a."})
	if got, _ := jobs.GetParameterValue[string](params, parameters_enums.StepPrompt); got != vendoredBlock("- /work/0-acme/app: run a.") {
		t.Errorf("StepPrompt = %q", got)
	}
	params = map[string]interface{}{}
	_ = jobs.SetParameterValue(params, parameters_enums.StepPrompt, "Do it.")
	appendVendoredCopiesPrompt(params, nil)
	if got, _ := jobs.GetParameterValue[string](params, parameters_enums.StepPrompt); got != "Do it." {
		t.Errorf("StepPrompt = %q", got)
	}
}

// The block names no language: each ecosystem's hint does.
func TestVendoredCopiesPromptNamesNoLanguage(t *testing.T) {
	for _, text := range []string{vendoredCopiesPromptHeader, vendoredCopiesPromptRules} {
		for _, word := range []string{"go mod", "go.mod", "Go ", "vendor/"} {
			if strings.Contains(text, word) {
				t.Errorf("%q names %q", text, word)
			}
		}
	}
	data, err := os.ReadFile("checkout_vendored_copies.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"go mod", "go.mod", "Go ", "vendor/"} {
		if strings.Contains(string(data), word) {
			t.Errorf("checkout_vendored_copies.go names %q", word)
		}
	}
}
