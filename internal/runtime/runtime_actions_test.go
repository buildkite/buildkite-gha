//go:build linux && amd64

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/buildkite/buildkite-gha/internal/action/integration"
	"github.com/buildkite/buildkite-gha/internal/action/source"
	"github.com/buildkite/buildkite-gha/internal/plan"
)

func TestRuntimePublicActions(t *testing.T) {
	const alpha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const bravo = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	workspace := t.TempDir()
	orderFile := t.TempDir() + "/order"
	job := publicActionPlan(t, workspace, []runtimeTestStep{
		{ID: "shell", Kind: "run", Shell: "bash", Command: "echo shell >> " + shellTestQuote(orderFile)},
		{ID: "a1", Kind: "uses", Uses: "Example/Alpha@One", With: map[string]string{"label": "one"}},
		{ID: "b", Kind: "uses", Uses: "Example/Bravo@v2"},
		{ID: "a2", Kind: "uses", Uses: "example/alpha@One", With: map[string]string{"label": "two"}},
	}, []plan.ActionSource{
		{Repository: "example/bravo", Ref: "v2", Path: new(string), Commit: bravo},
		{Repository: "example/alpha", Ref: "One", Path: new(string), Commit: alpha},
	})
	job.Dependencies = []string{"gha-producer"}
	job.NeedSources = map[string][]plan.NeedSource{"producer": {{StepKey: "gha-producer", PlanDigest: "sha256:" + strings.Repeat("2", 64)}}}
	encoded, err := plan.Encode(job)
	if err != nil {
		t.Fatal(err)
	}
	job, err = plan.Decode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	job.Needs = map[string]plan.Need{"producer": {Result: "success"}}
	byCommit := make(map[string]source.Materialized)
	for repo, commit := range map[string]string{"alpha": alpha, "bravo": bravo} {
		root := t.TempDir()
		meta := "name: fixture\nruns:\n  using: node24\n  main: main.js\n"
		if repo == "alpha" {
			meta = "name: alpha\ninputs:\n  label:\n    description: label\nruns:\n  using: node20\n  pre: pre.js\n  main: main.js\n  post: post.js\n  post-if: success()\n"
		}
		writeFixtureFile(t, root, "action.yml", meta)
		for _, phase := range []string{"pre", "main", "post"} {
			writeFixtureFile(t, root, phase+".js", fmt.Sprintf(`
for (const name of ['ACTIONS_RUNTIME_TOKEN', 'ACTIONS_RESULTS_URL']) {
  if (process.env[name]) throw new Error(name + ' unexpectedly present');
}
require('node:fs').appendFileSync(%q, %q + (process.env.INPUT_LABEL || '') + '\n')`, orderFile, repo+":"+phase+":"))
		}
		byCommit[commit] = source.Materialized{RepositoryRoot: root, ActionRoot: root, SourceDigest: digestTree(t, root)}
	}
	runner := Runner{
		Node24: requireNode24(t),
		Actions: &fakeActionMaterializer{materialize: func(_ context.Context, resolved source.Resolved) (source.Materialized, error) {
			commit := map[string]string{"alpha": alpha, "bravo": bravo}[resolved.Reference.Repository]
			material, ok := byCommit[commit]
			if !ok || resolved.Commit != commit || resolved.Reference.Ref != commit || resolved.Reference.Path != "" {
				return source.Materialized{}, fmt.Errorf("expected an exact repository-root commit, got %v", resolved)
			}
			return material, nil
		}},
		Cache: cacheCredentialProviderFunc(func(context.Context) (CacheCredentials, error) {
			t.Error("action pins must not activate cache credentials")
			return CacheCredentials{}, nil
		}),
		Redactor: &testRedactor{},
	}
	result, err := runner.RunJob(t.Context(), job, workspace)
	order, readErr := os.ReadFile(orderFile)
	want := "alpha:pre:one\nalpha:pre:two\nshell\nalpha:main:one\nbravo:main:\nalpha:main:two\nalpha:post:two\nalpha:post:one\n"
	if err != nil || result.Conclusion != "success" || readErr != nil || string(order) != want {
		t.Fatalf("want ordered lifecycle %q, got %q (%v); result=%s, %v", want, order, readErr, result.Conclusion, err)
	}
	if after, err := plan.Encode(job); err != nil || !bytes.Equal(encoded, after) {
		t.Fatalf("runtime preparation changed the original plan: %v", err)
	}
}

func TestRuntimePublicActionPreparationTimeoutIsCancelled(t *testing.T) {
	workspace := t.TempDir()
	job := publicActionPlan(t, workspace, []runtimeTestStep{
		{ID: "before", Kind: "run", Command: "touch ran"},
		{ID: "action", Kind: "uses", Uses: "example/action@v1"},
	}, []plan.ActionSource{{Repository: "example/action", Ref: "v1", Path: new(string), Commit: strings.Repeat("a", 40)}})
	job.Program.Job.TimeoutMinutes = 0.001
	if err := job.ProjectProgram(); err != nil {
		t.Fatal(err)
	}
	runner := Runner{Actions: &fakeActionMaterializer{materialize: func(ctx context.Context, _ source.Resolved) (source.Materialized, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("action preparation must use the job deadline")
		}
		<-ctx.Done()
		return source.Materialized{}, ctx.Err()
	}}}
	result, err := runner.RunJob(t.Context(), job, workspace)
	if !errors.Is(err, context.DeadlineExceeded) || result.Conclusion != "cancelled" {
		t.Fatalf("want cancelled preparation, got %s (%v)", result.Conclusion, err)
	}
	if _, err := os.Stat(workspace + "/ran"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workflow steps must not run after preparation timeout, marker stat: %v", err)
	}
}

func TestDecodeRuntimePublicActionPins(t *testing.T) {
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct{ name, pins, reject string }{
		{"null", `null`, "must be an array"},
		{"empty", `[]`, "requires 1–32 distinct pins"},
		{"null path", `[{"repository":"example/action","ref":"Tag","path":null,"commit":"` + commit + `"}]`, "invalid repository-root"},
		{"missing path", `[{"repository":"example/action","ref":"Tag","commit":"` + commit + `"}]`, "invalid repository-root"},
		{"nonroot path", `[{"repository":"example/action","ref":"Tag","path":"nested","commit":"` + commit + `"}]`, "invalid repository-root"},
		{"short commit", `[{"repository":"example/action","ref":"Tag","path":"","commit":"abc"}]`, "invalid repository-root"},
		{"missing exact ref", `[{"repository":"example/action","ref":"tag","path":"","commit":"` + commit + `"}]`, "missing action source pin"},
		{"duplicate across repository casing", `[{"repository":"example/action","ref":"Tag","path":"","commit":"` + commit + `"},{"repository":"Example/Action","ref":"Tag","path":"","commit":"` + commit + `"}]`, "duplicate action source pin"},
		{"unused", `[{"repository":"example/action","ref":"Tag","path":"","commit":"` + commit + `"},{"repository":"example/action","ref":"tag","path":"","commit":"` + commit + `"}]`, "unused pin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			job := publicActionPlan(t, workspace, []runtimeTestStep{
				{ID: "before", Kind: "run", Command: "touch ran"},
				{ID: "action", Kind: "uses", Uses: "example/action@Tag"},
			}, []plan.ActionSource{{Repository: "example/action", Ref: "Tag", Path: new(string), Commit: commit}})
			encoded, err := plan.Encode(job)
			if err != nil {
				t.Fatal(err)
			}
			var document map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &document); err != nil {
				t.Fatal(err)
			}
			document["action_sources"] = json.RawMessage(tc.pins)
			encoded, err = json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := plan.Decode(encoded); err == nil || !strings.Contains(err.Error(), tc.reject) {
				t.Fatalf("want %q from plan reader, got %v", tc.reject, err)
			}
		})
	}
}

func TestRuntimePublicActionPinsCannotMixWithCheckoutLock(t *testing.T) {
	const lockID = "a-0000000000000001"
	job := publicActionPlan(t, t.TempDir(), []runtimeTestStep{
		{ID: "checkout", Kind: "uses", Uses: "actions/checkout@v7", Action: &plan.ActionSelector{Lock: lockID}},
		{ID: "action", Kind: "uses", Uses: "example/action@v1"},
	}, []plan.ActionSource{{Repository: "example/action", Ref: "v1", Path: new(string), Commit: strings.Repeat("a", 40)}})
	job.Actions = []plan.ActionLock{{ID: lockID, Source: "github", Repository: "actions/checkout", RequestedRef: "v7", Commit: integration.CheckoutV7Commit, SourceDigest: "sha256:" + strings.Repeat("b", 64)}}
	if _, err := plan.Encode(job); err == nil || !strings.Contains(err.Error(), "cannot include pre-resolved actions") {
		t.Fatalf("expected rejection of a mixed plan, got %v", err)
	}
}

func TestRuntimePublicActionIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, repo, ref, commit, reject string
		with                            map[string]string
		providerRead                    bool
	}{
		{name: "checkout only", repo: "Actions/Checkout", ref: "v7", commit: integration.CheckoutV7Commit},
		{name: "checkout token not authorized", repo: "actions/checkout", ref: "v7", commit: integration.CheckoutV7Commit, with: map[string]string{"token": "fixture-not-a-credential"}, reject: `explicit input "token" value is unsupported`},
		{name: "setup token default not authorized", repo: "actions/setup-go", ref: "v6", commit: "40f1582b2485089dde7abd97c1529aa768e1baff", reject: "outside the admitted job envelope"},
		{name: "repository credentials are not in the plan envelope", repo: "actions/checkout", ref: "v7", commit: integration.CheckoutV7Commit, providerRead: true, reject: "unsupported runtime requirements or credential authority"},
		{name: "cache service not authorized", repo: "actions/cache", ref: "v4", commit: integration.CacheCommit, reject: "do not grant access to the cache service"},
		{name: "withdrawn cache release", repo: "actions/cache", ref: "v4", commit: "58c1e461ab4154b5b12d40cb0e84792b845ab8ba", reject: "does not admit resolved commit"},
		{name: "artifact service unavailable", repo: "actions/upload-artifact", ref: "v7", commit: integration.UploadArtifactV7Commit, reject: "requires the Buildkite artifact service"},
		{name: "composite metadata", repo: "example/composite", ref: "v1", commit: strings.Repeat("a", 40), reject: `require JavaScript metadata, got "composite"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			steps := []runtimeTestStep{{ID: "action", Kind: "uses", Uses: strings.ToLower(tc.repo) + "@" + tc.ref, With: tc.with}}
			if tc.reject != "" {
				steps = append([]runtimeTestStep{{ID: "before", Kind: "run", Command: "touch ran"}}, steps...)
			}
			job := publicActionPlan(t, workspace, steps, []plan.ActionSource{{Repository: tc.repo, Ref: tc.ref, Path: new(string), Commit: tc.commit}})
			if err := os.Remove(workspace + "/workflow.yml"); err != nil {
				t.Fatal(err)
			}
			if tc.providerRead {
				job.RequiredCapabilities = append(job.RequiredCapabilities, "provider-token-read")
			}
			root := t.TempDir()
			meta := "name: fixture\ninputs:\n  token:\n    default: ${{ github.token }}\nruns:\n  using: node20\n  main: main.js\n"
			if tc.repo == "example/composite" {
				meta = "name: child\nruns:\n  using: composite\n  steps:\n    - uses: example/other@v1\n"
			}
			writeFixtureFile(t, root, "action.yml", meta)
			writeFixtureFile(t, root, "main.js", "throw new Error('the native adapter must not run JavaScript')\n")
			git := t.TempDir() + "/git"
			if err := os.WriteFile(git, []byte(`#!/bin/sh
set -eu
for arg in "$@"; do
  case "$arg" in
    init) mkdir -p .git; exit 0 ;;
    checkout)
      printf '%s\n' '`+job.Event.SHA+`' > .git/HEAD
      printf 'name: fixture\n' > workflow.yml
      exit 0 ;;
  esac
done
`), 0o700); err != nil {
				t.Fatal(err)
			}
			runner := Runner{Git: git,
				Actions:     &fakeActionMaterializer{result: source.Materialized{RepositoryRoot: root, ActionRoot: root, SourceDigest: digestTree(t, root)}},
				ResolveMise: func(context.Context) (string, error) { return "", fmt.Errorf("must not initialize Mise") },
			}
			result, err := runner.RunJob(t.Context(), job, workspace)
			if tc.reject != "" {
				_, markerErr := os.Stat(workspace + "/ran")
				if err == nil || !strings.Contains(err.Error(), tc.reject) || result.Conclusion != "failure" || !os.IsNotExist(markerErr) {
					t.Fatalf("want pre-execution denial %q, got %s (%v), marker = %v", tc.reject, result.Conclusion, err, markerErr)
				}
				return
			}
			head, readErr := os.ReadFile(workspace + "/.git/HEAD")
			if err != nil || result.Conclusion != "success" || readErr != nil || strings.TrimSpace(string(head)) != job.Event.SHA {
				t.Fatalf("want native checkout, got %s (%v), HEAD = %q (%v)", result.Conclusion, err, head, readErr)
			}
		})
	}
}

func publicActionPlan(t *testing.T, workspace string, steps []runtimeTestStep, pins []plan.ActionSource) plan.Job {
	t.Helper()
	writeFixtureFile(t, workspace, "workflow.yml", "name: fixture\n")
	job := runtimePlan(t, workspace, "workflow.yml", steps)
	job.ActionSources = pins
	job.Event.PayloadSource, job.Event.Repository, job.Event.SHA, job.Event.Ref = "buildkite-webhook", "example/workflows", strings.Repeat("c", 40), "refs/heads/main"
	job.RequiredCapabilities = []string{"network"}
	job.RequiresMise = new(bool)
	return job
}
