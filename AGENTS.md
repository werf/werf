# AGENTS

All rules in this document are requirements — not suggestions. ALWAYS follow them.

werf is a CNCF Sandbox CLI tool to implement full-cycle CI/CD to Kubernetes. werf integrates into your CI system and leverages familiar and reliable technologies, such as Git, Dockerfile, Helm, and Buildah. werf uses [werf/nelm](https://github.com/werf/nelm) as its deployment engine.

## Repository map

- `cmd/werf` — CLI commands and flags. Deploy commands call nelm directly.
- `pkg/build`, `pkg/dockerfile`, `pkg/stapel`, `pkg/container_backend`, `pkg/buildah` — image build: stage assembly, Dockerfile and Stapel builders, Docker and Buildah backends. Buildah code is split into `*_linux.go` and `*_others.go`.
- `pkg/storage`, `pkg/image`, `pkg/docker_registry` — stage storage, image metadata, container registry clients.
- `pkg/cleaning`, `pkg/host_cleaning` — registry cleanup and local cache cleanup.
- `pkg/deploy` — bundles and Helm chart extenders; the deployment itself is driven by nelm.
- `pkg/config`, `pkg/giterminism_manager`, `pkg/git_repo`, `pkg/true_git` — `werf.yaml` parsing, giterminism, git access.
- `test/e2e` — e2e suites, `test/legacy_e2e` — what `task test:integration` runs, `test/pkg` — shared test helpers.
- `.agents/skills` — mandatory agent skills: branch and commit conventions, PR format, code review, test verification. `.claude/skills` is a symlink to it.

## Highest-priority rule (MANDATORY)

- NEVER add comments unless they document a non-obvious public API or explain genuinely non-obvious logic. NEVER add comments that restate what the code does, repeat the field/function name, describe obvious error handling, or act as section separators. When in doubt, don't comment.
- ALWAYS use `task` commands for build/test/lint/format — NEVER raw `go build`, `go test`, `go vet`, `go fmt`, or `golangci-lint` directly.
- ALWAYS read the matching skill in `.agents/skills/` BEFORE the action it governs and follow it verbatim (resolve that path from `git rev-parse --show-toplevel`, not from the working directory — a session started outside a checkout reads nothing and silently skips the rule): `git-conventions/SKILL.md` before naming a branch or writing a commit message, `pull-request/SKILL.md` before creating or updating a PR (title, description, draft by default), `review/SKILL.md` before reviewing code, `test-the-tests/SKILL.md` before considering a new or changed test done, `challenge-review/SKILL.md` in addition to `review/SKILL.md` when the diff is non-trivial or high-risk, or touches tests or verification infrastructure, `session-retro/SKILL.md` when wrapping up a session or asked to reflect on it. These files are the source of truth and are NOT duplicated here.
- ALWAYS verify, don't assume — check the actual state before making changes. Before concluding that a check cannot run here, establish it: whether a runtime is actually missing, and whether a remote host is available.
- ALWAYS start with the simplest possible solution. If it works, stop. Add complexity only when justified by a concrete, current requirement — NEVER for hypothetical future needs.
- NEVER leave TODOs, stubs, or partial implementations.
- ALWAYS stay within the scope of what was asked. When asked to update a plan — only update the plan, don't change code. When asked to brainstorm/discuss — only discuss, don't write code. When asked to do X — do X and nothing else. NEVER make unsolicited changes.
- NEVER modify CHANGELOG.md, release notes, or other generated/workflow-managed files unless the user explicitly requests it.
- When deleting a block from structured data files (YAML, JSON, TOML), ALWAYS read surrounding lines to verify adjacent content (anchors, references, unrelated entries) is preserved.
- When removing content, ALWAYS clean up orphaned structural elements (comment separators, section headers, blank-line groups) that no longer serve a purpose.
- When renaming a type, function, or constant, ALWAYS rename all related local variables, parameters, and error messages that reference the old name. A rename is not complete until grep for the old name returns zero hits in affected packages.
- When removing a feature that has documentation in multiple languages (e.g. `pages_en/`, `pages_ru/`), ALWAYS apply the same removal to ALL language versions. NEVER assume English-only cleanup is sufficient.
- NEVER trust LSP/gopls diagnostics from unrelated files as proof of build failure. The ONLY source of truth for compilation is `task build`. LSP often reports false errors due to stale cache or incomplete workspace indexing.
- NEVER cite a count or a command's success as evidence unless a failure would have looked different — validate the check against a known-positive case first. A mis-typed `grep -c` pattern and a genuinely absent condition both yield `0`, and `… | grep x || echo clean` always prints `clean`, because a pipeline reports only its last command's status. A broken check reads exactly like a passing one.
- If you encounter errors in files OUTSIDE your task scope — STOP and report to the orchestrator. NEVER fix them yourself. Unsolicited fixes to unrelated files cause scope creep and may introduce regressions.
- If a package has a doc.go, ALWAYS read it before changing that package or the on-disk data it owns — invariants and compatibility contracts live there (e.g. pkg/git_repo/gitdata owns the shared $WERF_HOME/local_cache).

## Code style (MANDATORY)

[CODESTYLE.md](CODESTYLE.md) is the source of truth for design and conventions — it is short, read it before writing Go. Rules that get broken most often:

- Public functions and methods MUST take `context.Context` first, and all their arguments are required — passing nil is not allowed.
- Optional arguments go into a `<FunctionName>Options` struct passed last. NEVER use the functional options pattern.
- Every interface implementation MUST have a compile-time check: `var _ Animal = (*Dog)(nil)`.
- ALWAYS wrap errors with what was being done: `fmt.Errorf("read config: %w", err)`, not `"cannot read config"`.
- Avoid `iota`; prefix enum constants with the type name: `LogLevelDebug LogLevel = "debug"`.
- Use guard clauses and early returns to keep the happy path unindented.
- Use `samber/lo` helpers (`lo.Filter`, `lo.Map`, `lo.Ternary`, `lo.ToPtr`, …) when the standard library has no equivalent.

Follow [Effective Go](https://go.dev/doc/effective_go) and [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments). Violated here most often: NEVER use `this`/`self` as a receiver name, NEVER discard errors with `_`, NEVER use dot imports, NEVER use named or naked returns.

## Code navigation (MANDATORY)

- ALWAYS use LSP (`goToDefinition`, `findReferences`, `documentSymbol`, `hover`, `goToImplementation`, call hierarchy) to find definitions, usages, implementations, and callers. `grep` matches strings blindly: it hits comments and unrelated identifiers, and misses interface dispatch and aliased imports.
- Use `grep` ONLY for literal text — config keys, error message strings, annotation names.
- ALWAYS use your harness's file-read and search tools instead of `cat`, `sed -n`, `head` or `grep` inside `bash`. They cap what enters the context — byte and match limits, offset windows, long-line truncation — where a shell command dumps the whole file or every hit. Reading an entire file to look at one function is the most expensive habit there is.
- If your harness has a semantic code-search tool, prefer it over `grep` for intent-based questions ("how does X work"). If it does not, read the code: NEVER substitute keyword grepping for understanding.
- LSP indexes the worktree, so it answers about whatever is checked out. When the code you are reading lives in a commit that is NOT checked out — reviewing an unfetched PR head, for instance — LSP and a bare `grep` both silently describe the base instead. Read the blob (`git show <ref>:<path>`) or add a worktree at that commit; a plain worktree grep that finds nothing there proves nothing.

## Commands (MANDATORY)

ALWAYS use these `task` commands. NEVER use raw `go build`, `go test`, `go fmt`, `go vet`, or `golangci-lint` directly.

**`--` separator rule**: Pass `KEY=VALUE` variable assignments BEFORE `--` (they become task variables). Use `--` ONLY for flags to forward to the underlying command (ginkgo/go test). NEVER place `KEY=VALUE` after `--` — it pollutes `CLI_ARGS`, causing ginkgo to compile ALL tests instead of targeted ones.

Correct: `task test:e2e paths="./test/e2e/sbom/..." labelFilter="sbom"`
Correct: `task test:unit paths="./pkg/sbom/..." -- -focus=MyTest`

- NEVER `go build` → ALWAYS `task build`. Builds binary to `./bin/`. Accepts `pkg=...`.
- NEVER `go test` → ALWAYS `task test:unit`. Accepts `paths="./pkg/..."`.
- NEVER `go test` (e2e) → ALWAYS `task test:e2e` with `paths="./test/e2e/..."` and `labelFilter="..."` (Ginkgo label filter).
- NEVER `go test` (integration) → ALWAYS `task test:integration`. Legacy e2e tests.
- NEVER `go vet` → ALWAYS `task lint:golangci-lint`. golangci-lint includes vet checks. Accepts `golangciPaths="./pkg/..."`.
- NEVER `go fmt`/`gofmt` → ALWAYS `task format`. Accepts `paths="pkg/foo"` — plain directories only; the `./pkg/foo/...` wildcard the test and lint tasks take makes the formatters fail.
- NEVER `golangci-lint` → ALWAYS `task lint:golangci-lint`. Accepts `golangciPaths="./pkg/..."`.
- `task lint` — run all linters in parallel.
- `task enum:generate` — run enum generators.
- `task mock:generate` — run mock generators.
- `task mock:check` — verify generated mocks are up to date (runs `go generate -run mockgen` and diffs).
- `task doc:gen` — regenerate CLI reference docs. ALWAYS run after changing command descriptions, flags, or help text in Go source. It renders each flag's default from the CURRENT environment, so run it with the `WERF_*` variables unset and review the diff for flags you never touched — one exported `WERF_*` rewrites that flag's documented default across every command page.

Releases are built inside the image pinned in `trdl.yaml`, built from `scripts/werf-builder/Dockerfile`. The image sets `GOTOOLCHAIN=local`: a release build never downloads a toolchain, it fails on a newer `go` directive and silently uses the image's Go when only the `toolchain` directive is raised. Changing the toolchain `go.mod` asks for (its `toolchain` directive, or `go` when there is none or it is `toolchain default`) therefore means rebuilding that image and repinning `trdl.yaml` with the new tag and digest. `task verify:builder:go-version` checks that `go.mod`, the `golang:` tags the Dockerfile stages are based on and the Go version of the image pinned in `trdl.yaml` agree, and runs as part of `task lint`. That image is `linux/amd64` only and its warm-up step builds werf for five platforms: it needs roughly 20 GB of free disk and does not build on a Mac under emulation.

## Verifying changes (MANDATORY)

After changing Go code, run these in order — `task format` mutates files, so it goes first:

1. `task format`
2. `task build`
3. `task lint`
4. `task test:unit`

NEVER assume a change compiles. While iterating, scope the slow steps (`task lint:golangci-lint golangciPaths="./pkg/foo/..."`, `task test:unit paths="./pkg/foo/..."`), then run them unscoped before handing the work over.

One owner runs the full final checks for each runtime-affecting candidate and relevant environment; independent reviewers may reuse inspectable evidence under `.agents/skills/review/SKILL.md` instead of each rerunning the full suite. Record the candidate revision, commands, environment, exit statuses and log paths. This does not waive the checks above or approval of the current candidate.

A failure in a package the diff does not touch is usually a host-environment flake, not your change: re-run that suite alone before investigating it.

Wait for PR checks with a single blocking `gh pr checks <number> --watch`, never a `sleep`-and-poll loop: a run takes tens of minutes and every poll is another turn that re-reads the whole context.

A green `task test:unit` does NOT prove a command runs. No unit test constructs the storage manager, so a command that dereferences a flag group it never registered dies with a SIGSEGV before doing any work while the whole unit suite stays green. After adding or changing a command, execute it once — via `task test:integration`, or the binary in `./bin/` — before calling it done.

`git diff --check` cannot be a whole-repo gate. The CLI reference generator emits column-aligned help text, so the generated pages under `docs/_includes/reference/cli` and `docs/pages_en/reference/cli` carry trailing whitespace on every branch. Scope the check to authored files.

On macOS `task build` produces a **non-CGO** binary and skips every `//go:build linux` file, so a Buildah change compiles there without ever being typechecked — `task build:dev:linux:amd64:go` is what typechecks it. `task build:dev:linux:amd64:cgo` does not run on macOS at all (`runtime/cgo`: `setresgid`/`setresuid` undeclared), so the CGO Buildah binary cannot be produced locally and Buildah runtime behavior cannot be exercised there.

No local check sees a `//go:build linux` **test** file: `task build`, `task lint` and `task test:unit` all stay green while one does not compile, and `task build:dev:linux:amd64:go` does not build tests either. Typecheck them with `GOOS=linux GOARCH=amd64 task test:unit paths="./pkg/foo/..."` — it compiles the linux test binary, then fails with `exec format error`, which means compilation passed. To also execute them, run `go test` with the `goTags` from `Taskfile.dist.yaml` inside a linux container, mounting the repo and `$HOME/go/pkg/mod`.

Unit tests otherwise run anywhere. e2e and integration suites need Docker plus a reachable registry in `WERF_TEST_K8S_DOCKER_REGISTRY` — set it even for entries that need no registry, or the suite refuses to start — and run best one at a time (`task test:e2e paths="./test/e2e/build" labelFilter="..." parallel=1`); `task test:setup:environment` provisions kind and that registry and writes `.env`, but any local registry works — the docker-backend specs run on macOS, only the Buildah-mode entries need Linux. Anything exercising registry deletion additionally needs `REGISTRY_STORAGE_DELETE_ENABLED=true` on that registry: stock `registry:2` answers every DELETE with `UNSUPPORTED: The operation is unsupported`, which reads like a werf bug.

Before expensive Linux/CGO or container checks, verify free disk space, runtime health and fixture dependencies in the intended environment. Finish checkout before recording source identity; build from that fixed tree, verify the binary revision/checksum, then run e2e. Existing scenario runners must enforce this order and fail on identity mismatches rather than race checkout against result collection. Keep candidate outputs separate and clean only resources owned by the task; preserve shared warm caches.

## Testing (MANDATORY)

- ALWAYS use Ginkgo and Gomega when writing new tests. Prefer table-driven tests with `DescribeTable`.
- ALWAYS place tests alongside source files, not in a separate directory.
- Test helpers go in `helpers_test.go`.
- Test fixtures go in `testdata/` subdirectory next to the tests.
- Shared test helpers are in `test/pkg/`.

## PR review guidelines (MANDATORY)

- NEVER add new external dependencies without flagging to the user first.
- NEVER introduce breaking user-facing changes (not API changes) unless they are hidden behind a feature flag. Flag to the user first.
- NEVER introduce changes that may compromise security. Flag to the user first.

## Self-improvement

When a mistake was caused by a rule missing from AGENTS.md or CODESTYLE.md, propose that concrete rule to the user instead of silently swallowing the lesson.

## Related repositories

- [werf/nelm](https://github.com/werf/nelm) — Deployment engine used by werf. Go-based Kubernetes deployment tool that manages Helm charts.
- [werf/kubedog](https://github.com/werf/kubedog) — Kubernetes resource tracking library.
- [werf/common-go](https://github.com/werf/common-go) — Shared Go libraries (secrets, CLI utilities, locking).

`nelm`, `kubedog`, and `common-go` are ordinary versioned dependencies: fixing something inside them means a PR in that repository plus a version bump here — NEVER a local patch.

`go.mod` also has a `replace` block pointing several dependencies at forks: `spf13/cobra` → `werf/3p-cobra`, `docker/buildx` → `werf/3p-buildx`, plus a downgrade pin for `mattn/go-sqlite3`. Buildah is NOT among them: it comes straight from `go.podman.io/buildah`, the path the project moved to in v1.44. ALWAYS check that block before trusting upstream documentation for these libraries.
