package commands

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/deployment-io/deployment-runner-kit/enums/parameters_enums"
	"github.com/deployment-io/deployment-runner-kit/jobs"
	"github.com/deployment-io/deployment-runner/jobs/commands/dependencies"
)

// Committed copies of dependencies: a repository that commits a copy of its
// dependencies can lack a part of one that nothing in it uses yet. The
// checkout tells the agent, per repository, the command that adds such a
// part (each ecosystem's VendorHint), in a block appended to the StepPrompt
// after the start-up bump's. Review and QA fix runs start from the same
// StepPrompt. Nothing here can fail the checkout.

// vendoredCopiesPromptHeader opens the block appended to the StepPrompt. The
// planning rules name it too.
const vendoredCopiesPromptHeader = "[Committed copies of dependencies]"

// vendoredCopiesPromptRules follows the header, before the repositories' lines.
const vendoredCopiesPromptRules = "Each repository below commits a copy of its dependencies, and the copy can lack a part of a dependency that nothing in the repository uses yet. When your change needs such a part, run that repository's command, below, in its directory. Never edit the copy by hand. If the task says not to edit the copy, that means by hand: this command is still allowed, unless the task rules it out too. If the missing part comes from another repository of this task, don't run the command: the copy is updated after that repository's change merges. If the command fails, leave the copy as it was and give the error in your summary."

// vendorHintLines is one line per registered ecosystem, in registry order,
// with a hint for the repository at repoDir, which the container sees at
// /work/<dir>.
func vendorHintLines(dir, repoDir string) []string {
	var lines []string
	for _, eco := range dependencies.Registered() {
		if hint := eco.VendorHint(repoDir); hint != "" {
			lines = append(lines, "- "+path.Join(agentboxWorkDirInContainer, filepath.ToSlash(dir))+": "+hint)
		}
	}
	return lines
}

// appendVendoredCopiesPrompt appends the block to the StepPrompt; without
// lines it changes nothing.
func appendVendoredCopiesPrompt(parameters map[string]interface{}, lines []string) {
	if len(lines) == 0 {
		return
	}
	prompt, _ := jobs.GetParameterValue[string](parameters, parameters_enums.StepPrompt)
	if len(prompt) > 0 {
		prompt += "\n\n"
	}
	block := strings.Join(append([]string{vendoredCopiesPromptHeader, vendoredCopiesPromptRules}, lines...), "\n") + "\n"
	jobs.SetParameterValue[string](parameters, parameters_enums.StepPrompt, prompt+block)
}
