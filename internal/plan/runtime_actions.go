package plan

import (
	"fmt"
	"slices"
	"strings"

	"github.com/buildkite/buildkite-gha/internal/action/source"
	"github.com/buildkite/buildkite-gha/internal/git"
	"github.com/buildkite/buildkite-gha/internal/program"
)

// ActionSource pins a repository-root invocation to an immutable commit.
type ActionSource struct {
	Repository string  `json:"repository"`
	Ref        string  `json:"ref"`
	Path       *string `json:"path"`
	Commit     string  `json:"commit"`
}

func (job Job) validateRuntimePublicActions() error {
	if len(job.ActionSources) == 0 || len(job.ActionSources) > maxRuntimePublicActionSources {
		return fmt.Errorf("action_sources requires 1–%d distinct pins", maxRuntimePublicActionSources)
	}
	if len(job.Actions) != 0 || len(job.Program.Actions) != 0 {
		return fmt.Errorf("action_sources cannot include pre-resolved actions")
	}
	if job.Event.Provider != "github" || EventServerURL(job.Event.Provider, job.Event.ServerURL) != "https://github.com" ||
		job.Event.Name != "push" || job.Event.PayloadSource != "buildkite-webhook" ||
		!validGitHubRepository(job.Event.Repository) || !git.ValidObjectID(job.Event.SHA) || !strings.HasPrefix(job.Event.Ref, "refs/") {
		return fmt.Errorf("action_sources requires a GitHub.com webhook push")
	}
	if !slices.Equal(job.RequiredCapabilities, []string{"network"}) ||
		len(job.RequiredSecrets) != 0 || len(job.SecretMappings) != 0 || job.GitHubToken != nil || job.IDTokenPermission != "" || job.OIDC != nil {
		return fmt.Errorf("action_sources has unsupported runtime requirements or credential authority")
	}
	if job.Workflow.Remote != nil || job.Workflow.SelfRepository != nil || job.Workflow.RunPath != "" ||
		len(job.Inputs) != 0 || len(job.DeferredInputs) != 0 || len(job.CallGuards) != 0 ||
		len(job.Matrix) != 0 || len(job.Strategy) != 0 || job.Container != nil || len(job.Services) != 0 || job.ServicesExpression != "" {
		return fmt.Errorf("action_sources does not support this job shape")
	}
	if err := job.Program.VisitSites(func(site program.Site) error {
		if strings.Contains(site.Source, "${{") {
			return fmt.Errorf("action_sources requires literal workflow fields")
		}
		return nil
	}); err != nil {
		return err
	}
	execution := job.ExecutionJob()
	if execution.Condition.Source != "" || execution.ContinueOnError.Expression != nil ||
		execution.Defaults.Shell.Source != "" && execution.Defaults.Shell.Source != "bash" {
		return fmt.Errorf("action_sources requires default job conditions and Bash")
	}
	pins := make(map[string]bool, len(job.ActionSources))
	for _, pin := range job.ActionSources {
		ref, err := source.Parse(pin.Repository + "@" + pin.Ref)
		if err != nil || ref.Owner+"/"+ref.Repository != pin.Repository || ref.Path != "" ||
			pin.Path == nil || *pin.Path != "" || !git.ValidObjectID(pin.Commit) ||
			git.ValidObjectID(pin.Ref) && pin.Ref != pin.Commit {
			return fmt.Errorf("invalid repository-root action source pin")
		}
		key := strings.ToLower(pin.Repository) + "@" + pin.Ref
		if _, exists := pins[key]; exists {
			return fmt.Errorf("duplicate action source pin for %s", key)
		}
		pins[key] = false
	}
	for _, step := range execution.Steps {
		if step.Condition.Source != "" || step.Background || step.TimeoutMinutes.Expression != nil || step.ContinueOnError.Expression != nil {
			return fmt.Errorf("action_sources requires foreground steps with default conditions and literal controls")
		}
		switch step.Kind {
		case "run":
			if shell := step.Run.Shell.Source; shell != "" && shell != "bash" {
				return fmt.Errorf("action_sources only supports Bash run steps")
			}
		case "uses":
			ref, err := source.Parse(step.Invocation.Uses.Source)
			if err != nil || ref.Path != "" || step.Invocation.Lock != "" {
				return fmt.Errorf("action_sources requires an unlocked repository-root action")
			}
			key := strings.ToLower(ref.Owner+"/"+ref.Repository) + "@" + ref.Ref
			if _, exists := pins[key]; !exists {
				return fmt.Errorf("missing action source pin for %s", key)
			}
			pins[key] = true
		default:
			return fmt.Errorf("action_sources only supports run and uses steps")
		}
	}
	for _, used := range pins {
		if !used {
			return fmt.Errorf("action_sources includes an unused pin")
		}
	}
	return nil
}
