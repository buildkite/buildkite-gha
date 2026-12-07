# Expression authority architecture

## Status

The compiler and runtime use a shared expression engine and a normalized
execution program. Job plan schema v2 requires this program. The runtime
rejects plans without it.

This document records why the architecture exists, its security invariants,
the implemented boundary, and remaining design work. Track delivery and
ownership in Linear.

## Problem

Expression evaluation originally had no single owner. The compiler inventoried
workflow fields, inspected action metadata, and reconstructed enough lifecycle
behavior to decide whether a job could receive credentials. The runtime loaded
the same metadata and independently evaluated input defaults, lifecycle
conditions, composite steps, and outputs.

Changing one expression-bearing field required updates across parsing,
validation, authority planning, and runtime execution. Each implementation had
to agree on:

- the available contexts and functions
- result types and coercion
- lazy operators and function arguments
- ordered input resolution
- action preparation, main, and post ordering
- workflow-authored and action-authored authority

[PR #339](https://github.com/buildkite/buildkite-gha/pull/339) exposed the
cost. Supporting `github.token` in composite metadata required separate
reachability logic for inputs, conditions, pure functions, nested actions, and
preparation. Review found paths where planning and execution reached different
branches or fields.

This disagreement is a security problem. Authority planning must remain
conservative without granting credentials to known-unreachable paths:

- A known-false or provider-inapplicable branch must not grant token authority.
- A branch that depends on an unknown runtime value may grant token authority.
- Runtime skips planning-proven-unreachable steps before evaluating their
  environment, which may reference a token that planning did not authorize.
- Action metadata cannot grant ordinary secret authority.
- Composite shell `env`, `run`, and `working-directory` templates can require
  the job-authorized token; other composite metadata cannot add token authority.
- Workflow-authored `toJSON(github)` and direct `github.token` access retain
  distinct provenance from action-authored access.

## Design

The architecture separates source parsing, expression policy, normalized
execution, and adapters:

| Layer | Owner | Responsibility |
| --- | --- | --- |
| Source model | `internal/workflow`, `internal/action/metadata` | Parse authored workflow and action metadata. |
| Expression engine | `internal/expression` | Validate, reduce, analyze, and evaluate expressions using closed profiles. |
| Execution program | `internal/program` | Own every runtime expression site, its position, and the resolved action graph. |
| Compiler adapter | `internal/compiler` | Lower source models, analyze authority, and write the immutable plan. |
| Runtime adapter | `internal/runtime` | Verify immutable source and execute the normalized program with concrete values. |

The data flow is:

```text
workflow and action metadata
        |
        v
compiler lowering + expression profiles
        |
        v
digest-bound normalized execution program
        |                         |
        v                         v
abstract authority analysis   concrete runtime evaluation
```

### Expression profiles

An expression site selects a closed semantic profile. The profile owns:

- whether the source is an expression or template
- available contexts and functions
- token access policy
- expected result type
- workflow or action provenance
- authority purpose

The same engine validates and evaluates a profile. Adding a context or function
to one field does not implicitly add it to another field.

Event-derived GitHub identity IDs share extraction between compilation and
runtime. Authority planning receives only validated IDs; residual reads retain
payload effects even when a known ID prunes a token branch. Missing IDs remain
unknown to planning and unavailable at execution. See the
[identity contract](compatibility-contract.md#github-identity-ids).

Workflow concurrency has its own compile-time profile. The hosted adapter
supplies the owning build ID separately from the shared GitHub context, so
evaluating a group cannot make run identity available to other graph-time
positions. Offline callers leave that identity unavailable.

`github.run_attempt` stays unknown during compilation and authority planning.
Job, reusable-call, workflow-step, and composite-step conditions read the same
retry-derived runtime identity as templates. Missing identity is an error, not
a first attempt or a retry. This does not admit run identity in graph-time
fields or action lifecycle conditions.

`github.event_path` remains unknown during compilation and authority planning.
Runtime supplies it after creating the job's event file, before job environment
evaluation. Graph-time fields and pre-setup job/call conditions cannot read it.
The expression does not grant payload provenance or credential authority; see
the [event-file contract](compatibility-contract.md#event-file-paths).

`runner.tool_cache` is also unknown during compilation and authority planning.
Runtime selects its directory before action defaults and steps run. It does
not become available to graph construction, job environment, or pre-setup
job/call conditions. See the [tool-cache contract](compatibility-contract.md#runner-tool-cache-paths).

Program sites serialize source text and diagnostic location. Their position in
the program derives profile, result type, provenance, and purpose after decode.
This prevents a plan from claiming broader semantics in serialized profile
fields.

Validation is exhaustive. Unsupported syntax and prohibited authority fail
even when concrete or abstract evaluation would skip the branch.

### Abstract evaluation

Authority planning uses the same expression traversal as concrete evaluation
with an abstract value domain:

```go
type AbstractValue struct {
	Known  bool
	Value  any
	Truthy *bool
}

type Analysis struct {
	Value   AbstractValue
	Effects Effects
}
```

Known values preserve normal evaluation. Unknown runtime values join effects
from every reachable branch. Unknown means a valid runtime dependency, not an
evaluation or validation failure.

An unknown value can have known truthiness. For example, `unknown && false`
is always falsy, even though it can return different falsy values. Logical
operators and `case()` preserve that fact without inventing a concrete value.

The abstract domain must satisfy:

```text
concrete effects ⊆ abstract effects
fully known abstract effects = concrete effects
effects(refined context) ⊆ effects(less-known context)
```

The first property prevents missed authority. The other properties prevent an
implementation that always requests every credential from appearing sound
while violating known-false and provider guard boundaries.

Ordinary secrets intentionally use exhaustive static inventory for
compatibility. This includes the existing exception for a secret used only by
a declared optional action input. Changing ordinary secrets to reachable-only
authority requires a separate compatibility and security decision.

### Normalized execution program

The compiler lowers each expanded job and resolved action graph into an
immutable program before authority planning. The parsed workflow remains a
source-oriented compiler input; it is not the runtime execution model.

Within one bundle compilation, validation and plan construction reuse completed
action graphs for identical ordered references, workspace, and workflow source
identity. Failed graphs are not retained. Authority analysis still runs
for each invocation's inputs and provider, deriving positional site semantics on
private copies without mutating the graph. Bundle compilation remains sequential,
and plans receive independent copies of mutable graph data. Graphs are not shared
between compilations.

The program owns:

- reusable-workflow call guards and the job condition
- job environment, defaults, container, services, and outputs
- step conditions, controls, environment, names, commands, and invocations
- ordered action inputs and defaults
- JavaScript and Docker lifecycle fields
- composite steps, child lock selectors, outputs, and post behavior

Resolved action programs are keyed by immutable action lock ID. Source locks
continue to bind repository, commit, path, and tree digest. Plan validation
requires action programs and child invocations to reference valid locks.

The runtime verifies source trees and executable entrypoints. It uses the
normalized action program for semantics and does not parse action metadata into
a second execution model. Workspace actions created by checkout remain lazy;
container preparation classifies them from their normalized program rather
than resolving their source before checkout.

Composite shell execution receives the verified action's `SourceRoot` for
working-directory containment. Relative directories still resolve from the job
workspace. Only that invocation can use its source root; workflow steps don't
inherit it, and `workspacePath` retains its single-root contract. Container paths
map back to host paths before containment checks.

Reusable workflows flatten before program construction. Direct and called
jobs therefore use the same lowering and authority paths.

Runtime job and step expressions retain reusable-workflow input references.
Evaluation and authority analysis read each job's typed `Job.Inputs`; action
bodies use invocation inputs instead. Call guards and deferred input templates
read the caller inputs captured with them, never the callee's. Compilation
folds each guard with its caller inputs, so a known-false call gets no token.
Authority analysis does not read guard inputs; a guard that stays unknown after
folding keeps its input reads and grants authority conservatively. Unknown deferred values keep authority
conservative. Planning distinguishes known individual input properties from a
complete input object. With deferred inputs, named known reads can still prune
branches, but computed and whole-object reads remain unknown.
Known absent action inputs stay separate from the object. Analysis uses the
runtime access path's missing value: named reads use empty string in action
templates and defaults, while conditions and default bracket reads use null.
Default bracket access follows concrete object evaluation and stays unknown
when the input object is incomplete. Whole-object serialization still omits
absent properties.

Event reduction preserves input reads, including mixed event/input expressions.
Shell checks and native action adapters evaluate a separate literal view without
rewriting program source. Secret inventory needs static names, so flattening
rewrites input-selected secret names, such as `secrets[inputs.name]`, to
literals. It rejects selectors that deferred inputs could change. Service
credentials reject input-selected secret names, so a reusable workflow cannot
choose which secret a credential reads. Evaluator
diagnostics must not quote input-derived values. Graph fields, such as labels, matrices,
`runs-on`, and concurrency, evaluate against the workflow frame's own inputs.
So do service templates, which compile to literals or `needs`-only residuals.
Job `timeout-minutes` resolves to a number per expanded instance using the job
control profile and compile-known values. `strategy.max-parallel` resolves before
matrix expansion using its own profile, which excludes `matrix` and `strategy`.
Both use the declaring workflow's typed inputs without source substitution;
unresolved controls fail rather than entering the runtime program. Their
`vars` reads use import-time repository/organization values, not environment
values supplied after graph construction.
The separate needs-derived `max-parallel` path and dynamic service maps read
only `needs` outputs.
Service credentials keep their input reads, which the runtime evaluates against
`Job.Inputs`. A needs-derived concurrency group reads the frame's static inputs
when its continuation resolves the group. Credentials and scheduling groups reject
input reads that are unknown at compile time, including deferred inputs.
Step `uses` must be a literal action reference, because GitHub resolves
actions before the job starts.

GitHub treats input values as data, including values containing `${{`
([evidence](compatibility-contract.md#expression-and-composite-source-evidence)).
No input value is pasted into expression source, except an input-selected
secret name, which becomes a quoted string literal. A secret name no secret
can have reads as empty, whether it is an input value such as
`${{ 'TOKEN' }}`, inherited, or mapped by a `workflow_call` from
`secrets.MY-SECRET`. Service and job container images still reject a folded
value that would introduce `${{`, because the runtime evaluates their partially
folded result again. Exact forwarding of a deferred input keeps its original caller capture
and producer bindings; compound forwarding of deferred parent inputs is
unsupported. Input defaults keep the `github` and `vars` restriction.

Deferred runner selection supplies verified job outputs only to the `runs-on`
expression profiles. It does not resolve job conditions or reusable inputs in
the execution program. Those inputs retain their producer bindings, so
credential authority still analyzes runtime-dependent branches conservatively.

## Security invariants

The following boundaries are deliberate:

- The plan authorizes credentials before runtime starts.
- Runtime-only token retrieval cannot replace plan authority, capability, or
  permission decisions.
- Commands and workflow-command mutations produce unknown planning values.
  Later token authority joins conservatively.
- Action metadata cannot introduce ordinary secret authority.
- Composite shell token reads retain the workflow's existing permission policy;
  they do not enable pipeline token issuance or expand scopes.
- Whole-context `github` serialization is allowed only by profiles that admit
  it and retains its author provenance.
- Validation inspects unreachable branches for unsupported or prohibited
  expressions.
- Source digest and entrypoint verification remain independent of normalized
  expression semantics.
- The normalized program and any compiler-lowered action graph remain covered
  by the job-plan digest.
- A matrix taken from a job output does not add an expression position.
  The deferred step turns the verified output into ordinary `matrix` values
  and runs the same compiler, so authority analysis, admission, and plan
  digests for the expanded jobs are those of a static matrix with the same
  rows.

This architecture does not broaden expression syntax, allow dynamic secret
access, make private actions available, or weaken immutable source
verification.

### Runtime-resolved public actions

Runtime-resolved public actions retain authored `uses` and literal `with`
values instead of action locks and programs. The runtime resolves and
materializes the sources before workflow steps and lowers their metadata with
the same program code as the compiler. It checks discovered authority for each
invocation against the existing envelope, even when invocations share a source.
The prepared locks and programs exist only in memory. The v2 reader selects
native overrides from the authorized source, not from extra plan metadata.
That decision does not give public actions access to checkout credentials or
the cache service.
See the [source contract](compatibility-contract.md#runtime-resolved-public-actions).

### Composite tokens

Action input defaults have a separate profile: an effective default that reaches
`github.token` can retain token authority, including on a composite action.
Reachable composite shell `env`, `run`, and `working-directory` templates also
retain direct token authority. Analysis uses ordered defaults, caller-scoped
supplied inputs, and the job's matrix. Sibling supplied values never overwrite
their caller's input scope. Known-false invocation and shell guards prune shell
authority; unknown runtime guards retain it. Nested input defaults remain
conservative because preparation can evaluate them before main-step guards.

Composite outputs and whole-context serialization do not independently request
a token. Child-action `with` expressions that would grant token authority still
fail compilation. Those uses can receive a token through a workflow-authorized
input. JavaScript and Docker lifecycle boundaries are unchanged.

Missing-token diagnostics retain the explicit input remedy, including for older
tokenless plans. Issuance failures own settings guidance; see the
[security documentation](https://buildkite.com/docs/pipelines/migration/run-github-actions-workflows/security).

## Implemented outcome

The rebuild delivered:

- one profile-driven expression engine for validation, reduction, abstract
  analysis, and concrete evaluation
- normalized workflow and resolved-action programs in plan schema v2
- positional derivation of non-serialized site semantics
- compiler authority inventory over normalized sites
- runtime evaluation of normalized sites without production projection
  fallbacks
- immutable source verification independent from action semantics
- test-only legacy and hosted differential oracles
- fuzz coverage for known abstract values, runtime templates, action defaults,
  and event-dependent authority effects

Production code has no legacy expression or metadata-reconstruction fallback.
Runtime metadata lowering requires the explicit plan mode above.
Test-only entry points remain comparison oracles and fixture adapters.

## Further design work

These items preserve or complete the architecture. They are not compatibility
commitments.

| Item | Current boundary | Desired outcome |
| --- | --- | --- |
| Share lifecycle interpretation | Normalized sites are shared, but workflow authority analysis, action authority analysis, and runtime orchestration still model parts of guards, composite traversal, and lifecycle ordering separately. | Define lifecycle control flow once and expose abstract and concrete adapters without moving runtime side effects into the compiler. |
| Generalize abstract-domain law tests | Fuzz tests cover important profiles and value shapes, but do not exhaustively exercise refinement monotonicity across every profile and program position. | Generate profile-valid expressions and contexts, then verify soundness, known-value equality, and monotonic narrowing systematically. |
| Retrieve authorized tokens on demand | Plans authorize token access before execution, and runtime may prepare an authorized token for a path that is skipped later. | Avoid minting an unused token while retaining plan-level authorization and redaction guarantees. |
| Keep field ownership exhaustive | Positional walkers define current program sites. A new program field still requires validation that compiler lowering, authority inventory, and runtime use the same position. | Add structural coverage that fails when an expression-bearing program field is not visited exactly once. |

Any lifecycle unification must retain phase-specific behavior. Planning treats
command outputs, environment mutation, action state, and runtime results as
unknown. Runtime performs those effects and preserves preparation, main, post
registration, and reverse post execution.

## Verification

Expression changes require tests for:

- concrete effects being a subset of abstract effects
- exact abstract and concrete equality for fully known contexts
- monotonic effect narrowing as unknown values become known
- known, unknown, and unavailable context values
- lazy `&&`, `||`, `case()`, and pure-function arguments
- direct token and whole-context provenance
- exhaustive validation of unreachable prohibited references

Program changes require tests for:

- every supported workflow expression position
- GitHub and Origin provider guards
- ordered defaults and forwarded inputs
- nested composite preparation, main, output, and post behavior
- reusable-workflow expansion and deferred inputs
- tokenless and authorized-but-skipped token paths
- plan encoding, validation, and action source verification
- checkout-created lazy workspace actions in job containers

Run `mise run check` for every change. Run the hosted expression differential
oracle when expression semantics change. See
[Development](development.md#verify-runtime-behavior) for the commands.

The architectural acceptance test remains: adding an expression-bearing
operation defines its profile and execution position once. Authority planning
and runtime inherit that definition without another field-specific expression
scanner.
