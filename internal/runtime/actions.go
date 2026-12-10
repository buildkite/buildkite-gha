package runtime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	actionintegration "github.com/buildkite/buildkite-gha/internal/action/integration"
	"github.com/buildkite/buildkite-gha/internal/action/metadata"
	"github.com/buildkite/buildkite-gha/internal/action/source"
	"github.com/buildkite/buildkite-gha/internal/git"
	"github.com/buildkite/buildkite-gha/internal/plan"
	executionprogram "github.com/buildkite/buildkite-gha/internal/program"
)

// ActionMaterializer materializes an already resolved, immutable action source.
type ActionMaterializer interface {
	Materialize(context.Context, source.Resolved) (source.Materialized, error)
}

var _ ActionMaterializer = (*source.Store)(nil)

type actionLockEntry struct {
	lock      plan.ActionLock
	duplicate bool
	mu        sync.Mutex
	material  *source.Materialized
	inflight  *actionMaterialization
}

type actionMaterialization struct {
	done     chan struct{}
	material source.Materialized
	err      error
}

// actionLockResolver is scoped to one job. Materialization is shared per lock,
// while verification is deliberately performed on every resolution.
type actionLockResolver struct {
	job          plan.Job
	workspace    string
	materializer ActionMaterializer
	locks        map[string]*actionLockEntry
}

// resolvedAction binds verified source to its admitted integration and executable
// program. Only native adapters may omit the program. Do not cache this value:
// source integrity must be checked again for each resolution.
type resolvedAction struct {
	metadata    metadata.Metadata
	lock        plan.ActionLock
	program     *executionprogram.Action
	integration actionintegration.Descriptor
}

type prebuiltDockerBackend struct {
	docker string
	config string
	env    map[string]string
	images map[string]string
}

func (r *jobRun) preparePrebuiltDockerActions(ctx context.Context, processor *commandOutputProcessor, actions *actionLockResolver) (_ *prebuiltDockerBackend, err error) {
	images := map[string]string{}
	for _, lock := range actions.job.Actions {
		if lock.DockerImage != "" {
			images[lock.DockerImage] = ""
		}
	}
	if len(images) == 0 {
		return nil, nil
	}
	docker, config, env, err := privateDocker(r.Runner)
	if err != nil {
		return nil, err
	}
	backend := &prebuiltDockerBackend{docker: docker, config: config, env: env, images: images}
	defer func() {
		if err != nil {
			err = errors.Join(err, backend.cleanup())
		}
	}()
	ordered := make([]string, 0, len(images))
	for image := range images {
		ordered = append(ordered, image)
	}
	sort.Strings(ordered)
	for _, image := range ordered {
		if pullErr := r.pullContainerImage(ctx, processor, env, docker, image); pullErr != nil {
			return nil, fmt.Errorf("pull prebuilt Docker action image %q: %w", image, pullErr)
		}
		imageID, inspectErr := inspectDockerImageID(ctx, env, docker, image)
		if inspectErr != nil {
			return nil, fmt.Errorf("inspect prebuilt Docker action image %q: %w", image, inspectErr)
		}
		images[image] = imageID
	}
	return backend, nil
}

func inspectDockerImageID(ctx context.Context, env map[string]string, docker, image string) (string, error) {
	output, err := boundedDockerOutput(ctx, env, docker, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(output)
	digest, ok := strings.CutPrefix(id, "sha256:")
	if !ok || len(digest) != 64 {
		return "", fmt.Errorf("docker returned invalid image ID %q", id)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", fmt.Errorf("docker returned invalid image ID %q", id)
	}
	return id, nil
}

func (b *prebuiltDockerBackend) cleanup() error {
	if b == nil || b.config == "" {
		return nil
	}
	return removeDockerConfig(b.config)
}

func newActionLockResolver(job plan.Job, workspace string, materializer ActionMaterializer) *actionLockResolver {
	r := &actionLockResolver{job: job, workspace: workspace, materializer: materializer, locks: make(map[string]*actionLockEntry, len(job.Actions))}
	for _, lock := range job.Actions {
		if entry, ok := r.locks[lock.ID]; ok {
			entry.duplicate = true
			continue
		}
		r.locks[lock.ID] = &actionLockEntry{lock: lock}
	}
	return r
}

func usesCheckoutAdapter(lock plan.ActionLock) bool {
	descriptor, _ := actionintegration.Lookup(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path})
	return descriptor.Adapter == actionintegration.AdapterCheckoutExactEventSHA
}

func (r *jobRun) prepareCheckout(job plan.Job) error {
	usesCheckout, err := validateJobCheckoutAdapters(job)
	if err != nil {
		return fmt.Errorf("provider-token-read checkout preflight: %w", err)
	}
	if !usesCheckout {
		return fmt.Errorf("provider-token-read capability is restricted to the verified checkout adapter")
	}
	if job.HasCapability("provider-token-read") && r.RepositoryCredentials != nil {
		credentials, err := resolveAgentRepositoryCredentialsBeforeWorkflow(r.RepositoryCredentials)
		if err != nil {
			return err
		}
		r.RepositoryCredentials = credentials
	}
	git, err := resolveHostExecutableBeforeWorkflow(r.Git, "git", "native checkout Git")
	if err != nil {
		return err
	}
	r.Git = git
	r.GitLFS, _ = resolveHostExecutableBeforeWorkflow(r.GitLFS, "git-lfs", "native checkout Git LFS")
	return nil
}

func validateJobCheckoutAdapters(job plan.Job) (bool, error) {
	locks := make(map[string]plan.ActionLock, len(job.Actions))
	for _, lock := range job.Actions {
		if usesCheckoutAdapter(lock) {
			if _, _, err := actionintegration.Admit(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path}, lock.Commit); err != nil {
				return false, err
			}
		}
		locks[lock.ID] = lock
	}
	found := false
	for _, step := range job.ExecutionJob().Steps {
		if step.Invocation == nil || step.Invocation.Lock == "" {
			continue
		}
		if lock, ok := locks[step.Invocation.Lock]; ok && usesCheckoutAdapter(lock) {
			found = true
		}
	}
	return found, nil
}

func usesUploadArtifactAdapter(lock plan.ActionLock) bool {
	descriptor, _ := actionintegration.Lookup(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path})
	return descriptor.Adapter == actionintegration.AdapterUploadArtifactBuildkite
}

func usesDownloadArtifactAdapter(lock plan.ActionLock) bool {
	descriptor, _ := actionintegration.Lookup(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path})
	return descriptor.Adapter == actionintegration.AdapterDownloadArtifactBuildkite
}

func usesNativeAdapter(lock plan.ActionLock) bool {
	_, admitted, err := actionintegration.AdmitNativeAdapter(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path}, lock.Commit)
	return err == nil && admitted
}

func usesCacheService(lock plan.ActionLock) bool {
	descriptor, _ := actionintegration.Lookup(actionintegration.Identity{Source: lock.Source, ServerURL: lock.ServerURL, Repository: lock.Repository, Path: lock.Path})
	return descriptor.Service == actionintegration.ServiceCache
}

func (r *actionLockResolver) entry(selector plan.ActionSelector) (*actionLockEntry, error) {
	if r == nil || selector.Lock == "" {
		return nil, fmt.Errorf("resolve action lock: selector is missing")
	}
	entry, ok := r.locks[selector.Lock]
	if !ok || entry == nil {
		return nil, fmt.Errorf("resolve action lock %q: lock is missing", selector.Lock)
	}
	if entry.duplicate || entry.lock.ID != selector.Lock {
		return nil, fmt.Errorf("resolve action lock %q: lock identity is ambiguous", selector.Lock)
	}
	return entry, nil
}

func (r *actionLockResolver) source(selector plan.ActionSelector) (string, error) {
	entry, err := r.entry(selector)
	if err != nil {
		return "", markHardJobFailure(err)
	}
	return entry.lock.Source, nil
}

func (r *actionLockResolver) program(selector plan.ActionSelector) *executionprogram.Action {
	if r == nil {
		return nil
	}
	action, ok := r.job.Program.Actions[selector.Lock]
	if !ok {
		return nil
	}
	return &action
}

func (r *actionLockResolver) resolve(ctx context.Context, selector plan.ActionSelector) (_ resolvedAction, err error) {
	defer func() {
		if ctxErr := ctx.Err(); ctxErr == nil || !errors.Is(err, ctxErr) {
			err = markHardJobFailure(err)
		}
	}()
	entry, err := r.entry(selector)
	if err != nil {
		return resolvedAction{}, err
	}
	descriptor, _, err := actionintegration.Admit(actionintegration.Identity{Source: entry.lock.Source, ServerURL: entry.lock.ServerURL, Repository: entry.lock.Repository, Path: entry.lock.Path}, entry.lock.Commit)
	if err != nil {
		return resolvedAction{}, err
	}

	var m metadata.Metadata
	switch entry.lock.Source {
	case "docker":
		// Image-only actions have no source tree. Their image and normalized
		// program are bound by the validated job plan.
	case "workspace":
		m, err = r.verifyWorkspace(entry.lock)
	case "github":
		m, err = r.verifyGitHub(ctx, entry, descriptor.Adapter != "")
	default:
		err = fmt.Errorf("unsupported action lock source %q", entry.lock.Source)
	}
	if err != nil {
		return resolvedAction{}, fmt.Errorf("resolve action lock %q: %w", selector.Lock, err)
	}
	planned := r.program(selector)
	if planned == nil && descriptor.Adapter == "" {
		return resolvedAction{}, fmt.Errorf("resolve action lock %q: action program is missing", selector.Lock)
	}
	if planned != nil {
		m = planned.Metadata(m.Path, m.SourceRoot)
	}
	return resolvedAction{metadata: m, lock: entry.lock, program: planned, integration: descriptor}, nil
}

func (r *actionLockResolver) verifyWorkspace(lock plan.ActionLock) (metadata.Metadata, error) {
	if r.workspace == "" {
		return metadata.Metadata{}, fmt.Errorf("workspace is missing")
	}
	if err := verifyWorkflow(r.job, r.workspace); err != nil {
		return metadata.Metadata{}, fmt.Errorf("workspace action workflow verification failed: %w", err)
	}
	actionPath, err := verifiedActionPath(r.workspace, lock.Path)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("resolve workspace action: %w", err)
	}
	digest, err := digestActionTree(actionPath, lock.ExecutablePaths)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("digest workspace action tree before metadata load: %w", err)
	}
	if digest != lock.SourceDigest {
		return metadata.Metadata{}, fmt.Errorf("workspace action digest mismatch: lock binds %s, tree has %s", lock.SourceDigest, digest)
	}
	return metadata.Metadata{Path: actionPath, SourceRoot: actionPath}, nil
}

func (r *actionLockResolver) verifyGitHub(ctx context.Context, entry *actionLockEntry, nativeAdapter bool) (metadata.Metadata, error) {
	lock := entry.lock
	if !r.job.HasCapability("network") {
		return metadata.Metadata{}, fmt.Errorf("GitHub action materialization requires the plan's network capability")
	}
	if r.materializer == nil {
		return metadata.Metadata{}, fmt.Errorf("GitHub action materializer is missing")
	}
	raw := lock.Repository
	if lock.Path != "" {
		raw += "/" + lock.Path
	}
	raw += "@" + lock.Commit
	ref, err := source.Parse(raw)
	if err != nil || ref.Owner+"/"+ref.Repository != lock.Repository || ref.Path != lock.Path || ref.Ref != lock.Commit {
		return metadata.Metadata{}, fmt.Errorf("malformed canonical GitHub repository or exact commit")
	}
	if err := source.ValidateServerURL(lock.ServerURL); err != nil {
		return metadata.Metadata{}, err
	}
	ref.ServerURL = lock.ServerURL
	// Parsing also enforces commit-like reference syntax only structurally, so
	// insist on a lower-case full SHA independently of RequestedRef.
	if !git.ValidObjectID(lock.Commit) {
		return metadata.Metadata{}, fmt.Errorf("GitHub action commit is not an exact lower-case SHA")
	}
	resolved := source.Resolved{Reference: ref, Commit: lock.Commit, SourceDigest: lock.SourceDigest}
	if runtime.GOOS == "windows" {
		resolved.ExecutablePaths = lock.ExecutablePaths
	}
	materialized, err := entry.materialize(ctx, r.materializer, resolved)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("materialize GitHub action: %w", err)
	}
	if materialized.SourceDigest != lock.SourceDigest {
		return metadata.Metadata{}, fmt.Errorf("materialized source digest mismatch: lock binds %s, materializer returned %s", lock.SourceDigest, materialized.SourceDigest)
	}
	repositoryRoot, err := filepath.Abs(materialized.RepositoryRoot)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("resolve materialized repository root: %w", err)
	}
	logicalInfo, err := os.Lstat(repositoryRoot)
	if err != nil || !logicalInfo.IsDir() || logicalInfo.Mode()&os.ModeSymlink != 0 {
		return metadata.Metadata{}, fmt.Errorf("materialized repository root is not a non-symlink directory")
	}
	repositoryRoot, err = filepath.EvalSymlinks(repositoryRoot)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("canonicalize materialized repository root: %w", err)
	}
	canonicalInfo, err := os.Stat(repositoryRoot)
	if err != nil || !os.SameFile(logicalInfo, canonicalInfo) {
		return metadata.Metadata{}, fmt.Errorf("materialized repository root changed while canonicalizing")
	}
	digest, err := digestActionTree(repositoryRoot, lock.ExecutablePaths)
	if err != nil {
		return metadata.Metadata{}, fmt.Errorf("digest materialized repository tree: %w", err)
	}
	if digest != lock.SourceDigest {
		return metadata.Metadata{}, fmt.Errorf("materialized repository tree digest mismatch: lock binds %s, tree has %s", lock.SourceDigest, digest)
	}
	actionPath, err := verifiedActionPath(repositoryRoot, lock.Path)
	if err != nil {
		if nativeAdapter {
			return metadata.Metadata{SourceRoot: repositoryRoot}, nil
		}
		return metadata.Metadata{}, fmt.Errorf("resolve materialized action path: %w", err)
	}
	return metadata.Metadata{Path: actionPath, SourceRoot: repositoryRoot}, nil
}

func digestActionTree(root string, executablePaths []string) (string, error) {
	if runtime.GOOS == "windows" {
		return source.DigestTreeWithExecutablePaths(root, executablePaths)
	}
	return source.DigestTree(root)
}

func verifiedActionPath(root, relative string) (string, error) {
	canonicalRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	canonicalRoot, err = filepath.EvalSymlinks(canonicalRoot)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(canonicalRoot, filepath.FromSlash(relative))
	logical, err := os.Lstat(candidate)
	if err != nil || !logical.IsDir() {
		return "", fmt.Errorf("action path is not a directory")
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(canonicalRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("action path escapes verified source root")
	}
	return resolved, nil
}

func (entry *actionLockEntry) materialize(ctx context.Context, materializer ActionMaterializer, resolved source.Resolved) (source.Materialized, error) {
	for {
		entry.mu.Lock()
		if entry.material != nil {
			materialized := *entry.material
			entry.mu.Unlock()
			return materialized, nil
		}
		if call := entry.inflight; call != nil {
			entry.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil && ctx.Err() == nil && (errors.Is(call.err, context.Canceled) || errors.Is(call.err, context.DeadlineExceeded)) {
					continue
				}
				return call.material, call.err
			case <-ctx.Done():
				return source.Materialized{}, ctx.Err()
			}
		}
		call := &actionMaterialization{done: make(chan struct{})}
		entry.inflight = call
		entry.mu.Unlock()

		call.material, call.err = materializer.Materialize(ctx, resolved)
		entry.mu.Lock()
		if call.err == nil {
			materialized := call.material
			entry.material = &materialized
		}
		entry.inflight = nil
		close(call.done)
		entry.mu.Unlock()
		return call.material, call.err
	}
}
