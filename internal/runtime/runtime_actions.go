package runtime

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/buildkite/buildkite-gha/internal/action/integration"
	"github.com/buildkite/buildkite-gha/internal/action/metadata"
	"github.com/buildkite/buildkite-gha/internal/action/source"
	"github.com/buildkite/buildkite-gha/internal/expression"
	"github.com/buildkite/buildkite-gha/internal/plan"
	"github.com/buildkite/buildkite-gha/internal/program"
)

func (r *jobRun) prepareRuntimePublicActions(ctx context.Context, job plan.Job) (plan.Job, error) {
	if r.Actions == nil {
		return job, fmt.Errorf("runtime public actions require an archive store")
	}
	prepared := *job.Program
	prepared.Job.Steps = slices.Clone(job.Program.Job.Steps)
	prepared.Actions = make(map[string]program.Action, len(job.ActionSources))
	job.Actions = make([]plan.ActionLock, 0, len(job.ActionSources))
	locks := make(map[string]plan.ActionLock, len(job.ActionSources))
	for i, pin := range job.ActionSources {
		lockID := fmt.Sprintf("a-%016x", i+1)
		lock, action, err := r.preparePublicActionSource(ctx, lockID, pin)
		if err != nil {
			return job, fmt.Errorf("prepare %s@%s: %w", pin.Repository, pin.Ref, err)
		}
		job.Actions = append(job.Actions, lock)
		if action != nil {
			prepared.Actions[lockID] = *action
		}
		locks[lock.Repository+"@"+pin.Ref] = lock
	}
	for i, step := range prepared.Job.Steps {
		if step.Invocation == nil {
			continue
		}
		invocation := *step.Invocation
		ref, err := source.Parse(invocation.Uses.Source)
		if err != nil {
			return job, err
		}
		lock := locks[strings.ToLower(ref.Owner+"/"+ref.Repository)+"@"+ref.Ref]
		invocation.Lock = lock.ID
		prepared.Job.Steps[i].Invocation = &invocation
		if _, ok := prepared.Actions[invocation.Lock]; !ok {
			if err := r.validateRuntimePublicAdapter(job, prepared.Job.Steps[i], lock); err != nil {
				return job, fmt.Errorf("prepare %s: %w", invocation.Uses.Source, err)
			}
			continue
		}
		authority, err := program.InventoryActionAuthority(prepared.Actions, invocation.Lock, invocation.With, program.ActionAuthorityOptions{ServerURL: "https://github.com"})
		if err != nil {
			return job, err
		}
		if authority.GitHubToken || len(authority.Secrets) != 0 || authority.EventPayload && job.Event.Payload == nil {
			return job, fmt.Errorf("action metadata requires authority outside the admitted job envelope")
		}
	}
	job.ActionSources = nil
	job.Program = &prepared
	needsMise := len(prepared.Actions) != 0
	job.RequiresMise = &needsMise
	return job, job.Validate()
}

func (r *jobRun) preparePublicActionSource(ctx context.Context, lockID string, pin plan.ActionSource) (plan.ActionLock, *program.Action, error) {
	repository := strings.ToLower(pin.Repository)
	descriptor, _, err := integration.Admit(integration.Identity{Source: "github", Repository: repository}, pin.Commit)
	if err != nil {
		return plan.ActionLock{}, nil, err
	}
	if descriptor.Service != "" {
		return plan.ActionLock{}, nil, fmt.Errorf("runtime public actions do not grant access to the %s service", descriptor.Service)
	}
	ref, err := source.Parse(pin.Repository + "@" + pin.Commit)
	if err != nil {
		return plan.ActionLock{}, nil, err
	}
	material, err := r.Actions.Materialize(ctx, source.Resolved{Reference: ref, Commit: pin.Commit})
	if err != nil {
		return plan.ActionLock{}, nil, fmt.Errorf("materialize action source: %w", err)
	}
	defer material.Release()
	lock := plan.ActionLock{ID: lockID, Source: "github", Repository: repository, Commit: pin.Commit, RequestedRef: pin.Ref, SourceDigest: material.SourceDigest}
	if descriptor.Adapter != "" {
		return lock, nil, nil // The admitted native adapter replaces upstream execution.
	}
	m, err := metadata.Load(material.RepositoryRoot, "")
	if err != nil {
		return plan.ActionLock{}, nil, fmt.Errorf("load action metadata: %w", err)
	}
	runtime, err := m.Runtime()
	if err != nil {
		return plan.ActionLock{}, nil, err
	}
	if _, ok := actionNodeMajor(runtime); !ok {
		return plan.ActionLock{}, nil, fmt.Errorf("runtime public actions require JavaScript metadata, got %q", runtime)
	}
	if err := m.ValidateEntrypoints(runtime); err != nil {
		return plan.ActionLock{}, nil, err
	}
	action := program.ActionFromMetadata(m, string(runtime), nil)
	return lock, &action, nil
}

func (r *jobRun) validateRuntimePublicAdapter(job plan.Job, step program.Step, lock plan.ActionLock) error {
	descriptor, _ := integration.Lookup(integration.Identity{Source: "github", Repository: lock.Repository})
	inputs, err := evaluatePlanStepWith(step, expression.Context{}) // This plan shape requires literal inputs.
	if err != nil {
		return err
	}
	switch descriptor.Adapter {
	case integration.AdapterCheckoutExactEventSHA:
		return integration.ValidateCheckoutInputs(lock.Commit, inputs, job.Event.Repository, plan.EventServerURL(job.Event.Provider, job.Event.ServerURL))
	case integration.AdapterUploadArtifactBuildkite:
		if r.Artifacts == nil {
			return fmt.Errorf("upload-artifact requires the Buildkite artifact service")
		}
		return integration.ValidateEvaluatedUploadArtifactInputs(lock.Commit, inputs)
	case integration.AdapterDownloadArtifactBuildkite:
		if r.Artifacts == nil || len(job.NeedSources) == 0 {
			return fmt.Errorf("download-artifact requires the Buildkite artifact service and verified direct needs")
		}
		return integration.ValidateDownloadArtifactRuntimeInputs(lock.Commit, inputs)
	default:
		return fmt.Errorf("unsupported native action adapter %q", descriptor.Adapter)
	}
}
