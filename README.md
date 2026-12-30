# StateRipple v0.1.2

[日本語](README.ja.md)

*Deterministic ripple-effect propagation of state over any graph.*

StateRipple is an offline, game-of-life-style harness. It reads a directed graph and seeds, updates every node (cell) synchronously, generation by generation, and reports the resulting risk, the propagation trace, and a canonical hash of the input. Nodes and edges can describe services, databases, jobs, suppliers, packages, or anything else. Their kinds are free-form labels: no vocabulary is enforced and propagation never depends on them. The one exception in v0.1.0 is a report convention for the label `test`, described under the propagation rule. It runs locally without an LLM, network service, database, Git, Go toolchain, or third-party Go dependency.

Git and Go analysis is an optional adapter (`analyze`) that builds a snapshot from a Go repository. It is not required by the core.

StateRipple was previously developed under the working name RiskLife (`github.com/cottondesu/risklife`). That repository has been deleted; the module path is now `github.com/cottondesu/stateripple`.

Risk is a propagated priority, not a probability. Risk 0 does not prove safety. A `complete` report means the computation over the given input completed, not that the input describes the real world completely or that any system is correct.

## Build and run

Build from a local checkout with Go 1.26 or later (1.26 and 1.27 are the supported series; Go 1.23–1.25 no longer build StateRipple v0.1.1 or later):

```sh
go build -o stateripple ./cmd/stateripple
./stateripple version
./stateripple simulate --input testdata/generic-supply-chain.json --format text
./stateripple simulate --input testdata/generic-supply-chain.json --format json
./stateripple simulate --input testdata/example.json --format json --out /tmp/stateripple-report.json
```

`simulate` needs only a snapshot file and the compiled binary. It works outside any repository, in a directory without `.git`, in a freshly initialized repository without HEAD, and with neither `git` nor `go` on `PATH`. `help` and `version` have the same property. See [the schema](docs/SCHEMA.md) for the snapshot and report formats.

A snapshot is one JSON file:

```json
{
  "schema_version": 1,
  "ruleset": "risk-propagation-v1",
  "max_generations": 16,
  "nodes": [{"id": "mine", "kind": "supplier"}, {"id": "smelter", "kind": "facility"}],
  "edges": [{"from": "mine", "to": "smelter", "kind": "ships_to", "attenuation": 0}],
  "seeds": [{"id": "mine", "risk": 3, "reason": "flood"}]
}
```

| Exit | Meaning |
|---|---|
| 0 | Complete result (`status: complete`) |
| 1 | Invalid input, usage, configuration, execution, or output error. Exit 1 does not guarantee the absence of output: a partial report may remain on stdout, or a completed `--out` file may remain after a post-publication cleanup failure |
| 2 | Incomplete result (`status: incomplete`): generation limit reached without a confirmed fixed point, or adapter evidence incomplete |

## Propagation rule: RiskPropagationV1

Each node holds risk `R(v)` in `{0,1,2,3}`. Each edge `u → v` means "u's state affects v" and carries an explicit attenuation `a` in `{0,1,2,3}`. Every update reads only the previous generation:

```text
R_next(v) = max(R(v), Seed(v), max over u→v of max(0, R(u) − a(u,v)))
```

| Attenuation | Contribution of a risk-3 source |
|---|---|
| 0 | 3 |
| 1 | 2 |
| 2 | 1 |
| 3 | 0 |

Attenuation 4 or more, negative attenuation, non-integer values and out-of-range numbers are rejected (exit 1). Because risk never exceeds 3, larger attenuations would carry no extra meaning; a different risk range would be a new rule, not a change to this one. Edge kinds are labels only: StateRipple never infers attenuation from a kind name.

| Risk | Name | Interpretation |
|---|---|---|
| 0 | Dormant | Inactive in this run |
| 1 | Watch | Indirect impact candidate |
| 2 | Active | High-priority candidate |
| 3 | Critical | Direct seed or strong propagation support |

Generation 0 applies seeds. The default limit is 16 updates (configurable 1..1024 with `max_generations`), including the final unchanged update that confirms the fixed point. Risk only increases, so every finite graph reaches a fixed point within `max(1, |V|)` updates; cycles and self-loops are safe. Attenuation 0 passes risk unchanged, so a zero-attenuation chain of n nodes needs n updates: with the maximum limit of 1024, a 1024-node chain completes and a 1025-node chain is reported `incomplete` (exit 2), never `complete`.

A result stopped by the limit is a lower bound of the fixed point: no reported risk exceeds its converged value, but a cell can still be too low or 0, `test_targets` can miss a target or list it at a lower risk, and final causes can be empty or partial. Rerun with a larger `max_generations` for a confirmed result. See [trace semantics](docs/SCHEMA.md#trace-semantics).

Unlike Conway's Game of Life (B3/S23), this rule has no birth/death counting and never decreases state: it is a monotone maximum propagation. "Game-of-life style" refers only to synchronous generation updates of cells.

Reports contain all cells, seed reasons, tied maximum causes, first activation generations, changing waves, warnings, the stop reason, and the input SHA-256. The `test_targets` field projects nodes whose kind is exactly `test` and whose risk is positive; generic graphs normally have none. This is the only kind the core interprets, kept in v0.1.0 so that earlier reports stay byte-identical. It applies to `simulate` too: a non-software graph that uses the label `test` gets those nodes in `test_targets` and the test wording in Text output, so use another label if that is not intended. Text output shows Git and test sections only for `analyze` reports or when test targets exist.

## Optional Git + Go adapter: analyze

Analyze a clean, committed single-module Go repository from its root:

```sh
/path/to/stateripple analyze --base HEAD~1 --format json
/path/to/stateripple analyze --base HEAD~1 --format text
/path/to/stateripple analyze --base HEAD~1 --format json --out /tmp/stateripple-analysis.json
```

`analyze` requires a supported Go toolchain (1.26 or 1.27; other Go versions are unsupported for running StateRipple) and Git **2.45.0+** with the global `--no-lazy-fetch` option. StateRipple probes that option and checks the reported version before repository/Go collection, and only when `analyze` runs. Unsupported or missing Git returns a requirements error (exit 1), with no unsafe fallback. A repository being analyzed may still declare an older Go version in its own `go.mod`; StateRipple does not change analyzed module directives. Apple Git uses its own distribution version; the bundled Apple Git 2.30.1 tested here is unsupported. `simulate`, `help` and `version` need neither Git nor Go.

The default base is HEAD's parent. Analysis compares base with HEAD and excludes uncommitted work. Tracked changes and nonignored untracked files cause an error. Ignored build artifacts do not. Output defaults to stdout; diagnostics go to stderr. No file is created unless `--out` is supplied. Put output outside the analyzed checkout to avoid introducing an untracked file for the next run.

Before and after Go collection, analysis checks tracked regular-file bytes and executable modes against the HEAD tree, independently of `assume-unchanged` and `skip-worktree`. Raw bytes must match: clean/smudge filters or line-ending conversion that changes worktree bytes cause an error. Ignored files actually used by Go, including native build inputs, make the analysis incomplete. Gitlink changes are detected even with `diff.ignoreSubmodules=all` and are incomplete because submodule analysis is unsupported.

Snapshot input must resolve to a regular file; FIFO, socket, device and directory input is rejected. `--out` creates new files only and rejects every existing entry: regular files, hardlinks, symlinks (including dangling links), directories and special files. Existing bytes, ACLs, xattrs, ownership and permissions are unchanged. A same-directory temporary file is fully written with private `0600` permissions, synced and closed, then published with an exclusive hardlink (`os.Link`). Publication cannot replace an entry created concurrently. Unsupported filesystems return an error without a rename fallback. Choose a fresh output path each run; the example path must not already exist. Text escapes control characters; JSON values and canonical encoding are unchanged. Stderr diagnostics are one line each: control characters, Unicode line separators, bidirectional controls and invalid UTF-8 in a path, revision, flag name or tool message are shown as escapes (`\n`, `\x1b`, `\u202e`), so a hostile file name cannot forge a log line or drive the terminal. Names without such characters are shown unchanged.

The adapter builds a Go profile of the generic graph: `package` and `test` nodes; `prod_import` (package → package, attenuation 1), `test_import` (package → test, attenuation 1) and `own_test` (package → test, attenuation 0). If B imports A, the edge points from A to B. Test nodes have no outgoing edges. The adapter validates this profile on every collected graph and fails (exit 1) if it is violated; the generic core does not impose it on `simulate`.

A source change seeds its package at 3. A test-only change seeds its test at 2 and cannot propagate back into production. Changes to `go.mod` or `go.sum` seed every package at 3. Embedded files seed their owners. Clearly unrelated documentation is recorded as excluded; unknown changes make the analysis incomplete.

Active native inputs reported by `go list` (assembly, C/C++/Objective-C/Fortran, headers, SWIG and system objects) seed their owning production package at 3. Inputs excluded by the current build context or without a known owner remain incomplete. Reachable versioned remote replacements are supported from the local cache. Reachable directory replacements and unresolved local/remote dependencies are incomplete. Unused replace directives, including missing directory targets, do not alone affect completeness: analysis covers packages reached by current `./...` dependency/test collection, not every directive. Workspace/nested-module limits apply independently. Changing `go.mod` still seeds every package.

For A → B → C → D with A seeded at 3, final package risks are 3, 2, 1, 0. Their own tests receive the same risks ([example](testdata/example.json)). Test targets are sorted by risk descending then ID ascending. StateRipple does not run tests.

## Reproducibility and limits

Every Git subprocess receives `GIT_NO_LAZY_FETCH=1`, `GIT_TERMINAL_PROMPT=0`, and `GIT_OPTIONAL_LOCKS=0`, overriding inherited values without changing the parent. Direct commands also prepend `--no-lazy-fetch`. Child environments remove `GIT_TRACE*`, including Trace2, so inherited diagnostic tracing cannot change completeness or write trace files. Actual read errors remain in completeness warnings. Git launched by Go for buildvcs inherits this policy. These are Git/Go acquisition controls, not OS network isolation; installed tools, repository-configured helpers, credential helpers and wrappers are trusted.

Base embed analysis enumerates the complete base tree with NUL-separated `ls-tree` records and reads every regular `.go` blob by object ID with `cat-file blob`, one source at a time. It no longer uses `git grep`: grep can exit 0 despite a missing blob when another source matches. A successful existence check alone would not establish content readability. Source read/parse failures are collected and no base embed classifications are trusted unless the entire required source set succeeds. With a useful current graph, missing/unreadable base sources yield incomplete/exit 2; otherwise execution fails with exit 1. Unowned documents remain `unknown` rather than `excluded_document` when base completeness is unavailable. A base-tree symlink ending in `.go` is an unsupported base source and likewise makes base embed analysis incomplete. Normal complete sources retain `former_embed` ownership. Partial clones must already contain every required base Go blob and the trees/commits needed for collection; StateRipple never fills missing objects or implicitly fetches them. Object-store and fetch-blocker tests cover mixed present/missing sources and hostile inherited no-lazy/trace settings.

Base embed matching iterates base embed sources in deterministic sorted path order, checks context cancellation during directory/key setup (including before and after source sorting) and every `2^20` work units during matching, and bounds cumulative matching work at `2^33` units (`8,589,934,592`) with a `2^25`-unit per-call ceiling on `filepath.Rel` and `path.Match` (and `8,192` units per retained owner entry). Exceeding the matching work budget (or the per-call ceiling) discards partial matches, records a completeness warning, keeps unverified documents `unknown`, and exits 2 (`incomplete`) without introducing a separate raw-owner rejection; context cancellation remains fatal (exit 1). Report construction enforces an aggregate pre-allocation budget across wave 0, propagation waves and final cells of at most `250,000` `Cause` entries and `16 MiB` (`16,777,216` bytes) of snapshot-derived string output as emitted (accounting for JSON/Text escaping); exceeding either bound fails with exit 1 before publishing any report or `--out` file (within-budget outputs and hashes are unchanged, and no strict process-RSS ceiling is claimed).

JSON and Text share output-path checks. `--out` rejects existing directories with or without trailing separators, directory/dangling symlinks, and dot-directory paths. Any trailing OS path separator is rejected before normalization, including on a nonexistent path; separators are never stripped to reinterpret the destination. Atomic new-file-only No-Clobber publication remains as described above.

Output resolves the original parent path before normalizing its basename: a missing `nx` in `nx/../report.json` is an error; a directory symlink followed by `..` resolves relative to the symlink target. Existing physical destinations remain protected. Stable trusted directories are still required.

Known P3 limitations and their status in v0.1.2:

| Finding | Current behavior and workaround |
|---|---|
| NF-03 | All tracked symlinks are checked, including unrelated documents. Directory/dangling targets error; regular targets are incomplete. Use a checkout with ordinary files. |
| NF-04 | Added in v0.1.1: a metadata-only candidate preflight runs before any Go command: ordinary-named Go and native-source candidates listed below (no leading `.`/`_`) are inspected by stat, never opened; non-root dot/underscore directories, `testdata`, `vendor`, `.git` and nested module trees are excluded while the root module is always checked; special, dangling or unknown inputs fail closed with exit 1 and no report; the traversal is bounded at 250,000 encountered entries. Each `go` command now has a 300-second deadline and a 2-second pipe WaitDelay, with no public flag or environment knob. On macOS/Linux each `go` command runs under a private supervisor — the StateRipple binary re-executed in a supervisor role (reserved `SR_F03_ROLE`/`SR_F03_NONCE` environment keys; refused with exit 125 unless its protocol descriptors are pipes) in its own process group — which starts the real `go` command in a second dedicated process group as its own direct child. Only the supervisor waits on or signals the worker: it observes exit without reaping (`waitid` `WNOWAIT`), SIGKILLs the owned group only while its signal authority holds, and never signals after the single wait returned, and stops signaling for good once it detects a foreign reap (`ECHILD` at an observation point — detection depends on where observations are placed, not omniscience) — that path is fatal (exit 125) rather than recovered. The supervisor mirrors the collected worker status in its own exit (same code, or the same signal after resetting its disposition), the CLI validates the reported status against it, and an anomalous completion report (cause/`ECHILD`/uncollected/duplicate) is fatal regardless of frame ordering. The CLI itself never signals the `go` process, and its supervisor teardown is sequential on one goroutine — observe without reaping within a 10-second guard, kill only if not yet terminal, then the single `Wait` — which removes the parent-side kill/wait race; other OS keep direct-child cancellation with a stub supervisor role. Cancellation bounds the wait per phase: a run-loop cancel whose supervisor then makes no further progress is bounded by the 30-second progress bound plus the 2-second pipe deadline and the 10-second teardown guard (measured about 42 s with a SIGSTOPped supervisor); a run-loop cancel after which the supervisor still progresses into finalization, and a cancel first observed during finalization/drain, are not bounded by those waits and compose to a measured 66–68 s with a composed maximum of about 70 s. With no cancel, the production path is bounded by the 300-second per-command deadline plus those phases: measured about 342 s with a stopped supervisor, about 370 s at most by composition. These are phase-dependent measurements on kernel-progressing systems, not guarantee limits; a uniform cancel-time contract is pending a maintainer decision (G4). If the CLI is SIGKILLed, the supervisor stops and reaps the worker group on pipe EOF; if the supervisor itself is killed, the worker exits on its own and is not signalled or reaped by StateRipple (Decision 3 residue). The former observer-error PID-safety defect (finding F-03) is addressed by this design; residual risks are conditionally accepted under D3-B (2026-11-09) subject to the conditions of use below. Timeout/cancellation is fatal exit 1: partial Go JSON is discarded and no report and no new `--out` appear; ordinary useful-data dependency failures keep incomplete/exit 2. The preflight does not reproduce all Go discovery — a Go 1.25+ `go.mod` `ignore` directory is still walked conservatively (counted against the 250,000 bound), local `replace` targets outside the repository root are never traversed, and post-preflight replacement remains a race. No cleanup is guaranteed after parent SIGKILL, group escape or unkillable kernel state; killing only the parent's own process group can leave the separated Go child behind (F-01B residual risk, conditionally accepted with the external-containment premise, D3-B 2026-11-09); wrapper/helper isolation and OS network isolation are not provided. Unattended mutable/shared CI should still send TERM first and terminate an isolation boundary containing all descendants, such as a container or cgroup; a macOS equivalent of complete forced recovery is unverified. Process-handling conditions of use and non-guarantees: the supervisor design's safety rests on ordering and ownership plus the OS rule that an unreaped child's ID stays reserved — the tools do not re-query the OS before every signal. Do not attach debuggers or other external reapers to StateRipple's processes, and do not load code that changes child-exit (SIGCHLD) handling; on Linux the strongest identity checking (pidfd) additionally assumes a kernel and sandbox configuration that permit it. Even inside these conditions, narrow windows remain between a child's collection and StateRipple learning of it (the current code is sequential and reviewed at every change — a property, not an unconditional guarantee), and numeric process/group IDs can in principle be reused after a full reap, so safety for arbitrary environments cannot be promised. Verified platform scope: macOS/arm64 and Linux/arm64 only; see Platform support (process-safety scope) below. See the runbook below. |
| NF-05 | Post-publication cleanup failure returns exit 1 with a published-output diagnostic and may leave a temporary hardlink. Check the complete output and remove the residual temporary link after restoring permissions. |
| NF-06 | Long output basenames can exceed NAME_MAX once the temporary suffix is added. Use a shorter basename. |
| NF-07 | Tracked nested `go.mod`, even under Go-excluded `testdata`, causes incomplete. Accept this limit or rename/untrack fixture module files in an analysis checkout. The v0.1.1 preflight skips nested module trees, but this incomplete classification is unchanged. |
| NEW-01 cost | Base embed analysis starts one `git cat-file blob` per base `.go` file. Measured on Apple M1: about 2.2 s / 20.8 s / 182 s for 100 / 1,000 / 10,000 files. Large repositories should allow for this time in CI. Streamed `cat-file --batch` reading remains deferred beyond v0.1.2 and is not implemented. |

CLI `help` and `version` identify v0.1.2; the ordinary Text report keeps its legacy `StateRipple v0.1.0` heading so report bytes stay unchanged. The separate `stateripple-skill` package 0.1.1 pins CLI v0.1.0 exactly and does not automatically accept CLI v0.1.1 or v0.1.2.

The case-sensitive preflight source extensions are `.go`, `.c`, `.h`, `.cc`, `.cpp`, `.cxx`, `.hh`, `.hpp`, `.hxx`, `.m`, `.s`, `.S`, `.sx`, `.f`, `.F`, `.for`, `.f90`, `.swig`, and `.swigcxx`. Both installed Go 1.26.1 and 1.27.1 recognize these types in `go/build`. Regular native files pass. `.syso` is excluded from this build-constraint mitigation; this does not establish that all special-file problems involving `.syso` are absent.

### Operating against Go child processes (runbook)

On macOS and Linux each `go` command runs in its own process group, separate from the StateRipple parent's group. SIGINT/SIGTERM are handled as context cancellation; there is no signal-specific cleanup path beyond it. SIGHUP is not a supported cancellation signal and its cleanup is not guaranteed. StateRipple's own process control ends at its owned group: an external supervisor is responsible for the isolation boundary around the whole job.

**Normal cancellation (preferred):**

1. Send SIGTERM or SIGINT to the StateRipple parent.
2. Wait for exit; the owned Go process group is stopped and the direct child is reaped.
3. Inspect the container/cgroup or supervisor's full descendant-process inventory. A query of only the parent's PGID cannot enumerate the separated Go groups.
4. Save the exit code and diagnostics.

**Forced cancellation (only if normal cancellation does not complete):**

1. Identify the job's isolation boundary, such as a container or cgroup.
2. Confirm the boundary contains all descendants of the job.
3. Confirm it contains no other jobs' or users' processes.
4. Use the container runtime or cgroup manager to terminate the whole isolated job.
5. Verify no processes remain.

Killing only the parent, or only the parent's process group, is not a complete-recovery method: no cleanup runs in the parent on SIGKILL, and the private supervisor's EOF-triggered stop-and-reap covers only the worker group it owns while it stays alive (a wedged or already-dead supervisor leaves the worker to exit on its own — the Decision 3 residue — and a descendant that escapes the worker group is outside every guarantee). This residue is finding F-01B; it is conditionally accepted (D3-B, 2026-11-09) on the premise that an external execution environment provides the isolation boundary. On Linux prefer container/cgroup management; a macOS equivalent of complete forced recovery is unverified and not guaranteed. Deferred hardening candidates for future releases: Linux `Pdeathsig`, cgroup control features, a full process-group redesign, and verified SIGHUP handling. Finding F-03 (signal safety of the Go child after an internal child-observation error) is addressed since v0.1.1 by the private-supervisor design: only the supervisor — the sole owner of the worker wait — signals the worker; its signal authority rests on ordering and ownership plus the OS rule that an unreaped child's ID stays reserved (the OS is not re-queried before every signal — non-reaping observation covers the defined observation points, and foreign-reap detection is placement-dependent, not omniscient); and ownership loss is fatal rather than recovered; residual risks are conditionally accepted under D3-B (2026-11-09).

Measured results, compatibility boundaries and proposed follow-ups are in [VALIDATION.md](docs/VALIDATION.md).

The same normalized snapshot produces the same risks, trace, generation count, SHA-256, and JSON bytes. Collection depends on HEAD, the installed toolchain, cached dependencies, and build context. The engine uses no time, randomness, network, floating-point risk, or concurrent updates.

All Go analysis subprocesses use one environment builder: `GOPROXY=off`, `GONOPROXY=none`, `GOVCS=*:off`, `GOSUMDB=off`, `GOTOOLCHAIN=local`, `GOWORK=off`, `GO111MODULE=on`, `GOENV=off`, `GONOSUMDB=none`, and empty `GOFLAGS`/`GOEXPERIMENT`/`GOPRIVATE`/`GOINSECURE`. List commands use `-mod=readonly`. Inherited private-module rules cannot bypass the disabled proxy; direct VCS and toolchain acquisition are disabled. Saved Go configuration and injected flags are ignored. Nonempty parent GOFLAGS/GOEXPERIMENT still cause an incomplete warning. Explicit GOOS, GOARCH, CGO_ENABLED and cache paths are retained; parent environment and persistent settings are unchanged. Cached modules remain usable; missing dependencies return incomplete or error. This is a Go acquisition policy, not OS network isolation: installed tools, wrappers and external cache helpers are trusted. Snapshot limits and hash encoding are in [SCHEMA.md](docs/SCHEMA.md).

Static imports cannot capture every runtime dependency. Dynamic loading, code generation, alternate build tags, workspaces, nested modules, and local replacement configurations have conservative limits. v0.1.0 analyzes the current target environment and standard build conditions, not every platform. Deleted files and removed test owners are accounted for when ownership is known; unresolved ownership is incomplete. Zero test targets does not mean there is nothing to verify. No comparative quality claim is made.

Use a stable checkout and trusted output directory. Analysis checks are not a filesystem transaction. Unix input opening is nonblocking and validates identity; other platforms retain a pre-check/open race. Output resolves and rechecks parent identity, but malicious parent/temp-name substitution is not fully excluded by portable path APIs. With a stable directory and retained destination entry, concurrent writers publish at most one complete file. Cleanup errors are reported; after publication the error explicitly states that output is already published, and exit 1 does not imply its absence. Cleanup failure or crashes can leave a temporary link. Directory fsync/crash durability is not guaranteed. macOS output and Linux container output on tmpfs/overlay were exercised, including concurrency and metadata preservation. Windows runtime remains unverified. The v0.1.0 record that Go 1.23.12 built and passed the full suite (macOS arm64, Linux arm64 container, GitHub Actions Linux amd64) is historical: v0.1.1 no longer builds on Go 1.23–1.25. Current v0.1.1 toolchain evidence is in [VALIDATION.md](docs/VALIDATION.md).

### Platform support (process-safety scope)

StateRipple builds for several operating systems, but its process-safety verification (the private-supervisor design above) covers **macOS/arm64 and Linux/arm64 only**, verified natively on each (decision D4 and the approved platform boundary #18/#19: the support commitment is limited to this range; running StateRipple elsewhere is outside the safety-guarantee scope and is not prohibited). Linux amd64 has emulation-based test evidence on an older test set and is not native verified; continuous-integration runs on Linux amd64 are not process-safety evidence. On every other operating system the supervisor path is not compiled in: `go` commands use Go's standard context cancellation, which does not provide this protection (on OpenBSD, Solaris and AIX even the Go standard library's own cancel/reap race is structural). Building for a platform is not a safety claim for it. Run production workloads on the verified platforms.

The five-tier classification of the approved platform boundary (build support is never process-safety support; an emulated pass is not a native pass):

| Tier | Platforms | Build evidence | Execution evidence | Process-safety validation | Boundary and known limitations |
|---|---|---|---|---|---|
| Native Verified | darwin/arm64 (Go 1.27.1), linux/arm64 (Go 1.26.1) | native | native; linux/arm64 natively inside the verified container | the private-supervisor contract verified natively on each | the only supported process-safety scope |
| Emulated Verified | linux/386, linux/arm, linux/amd64 | cross-built test binaries (go1.27.1) | emulated only, on an older (stale) test set | none native; native linux/amd64 is NOT RUN | outside the verified scope; CI runs on linux/amd64 are not process-safety evidence |
| Cross-Compile Only | darwin/amd64 | cross-compiles | none | none | compiling proves compilation only, never execution |
| NOT RUN | linux/mips family | not part of the verified set | deliberately not run (sigaction-layout concern kept fail-closed) | none | no execution or safety claims |
| Unsupported for F-03 | windows, freebsd, netbsd, openbsd, dragonfly, illumos, solaris, aix, ios, android, and every other GOOS | may build | CLI-only via the direct `CommandContext` path (the supervisor role refuses, exit 126) | none; the stdlib cancel/reap race (the F-03 defect class) is unmitigated, and on OpenBSD, Solaris and AIX even Go's own cancel/reap race is structural | outside the process-safety contract entirely |

## Development

```sh
gofmt -l .
go test ./...
go test -race ./...
go test -shuffle=on -count=10 -timeout 30m ./...   # adapters alone take about 10 minutes
go vet ./...
go build ./cmd/stateripple
git status --short   # also review untracked files; HEAD may not exist yet
```

### Continuous integration

[`.github/workflows/ci.yml`](.github/workflows/ci.yml) runs on pushes and pull requests to `main` and on manual dispatch. It only verifies: the token is read-only (`contents: read`), nothing is published, and the only actions are the official `actions/checkout` and `actions/setup-go`, pinned to commit SHAs. Commands, timeouts, offline-check scope and the pre-release gates are in [docs/CI.md](docs/CI.md).

- **Go.** 1.26 and 1.27 are the supported toolchains and the whole CI matrix: 1.26 is the minimum (`go 1.26` in `go.mod`), 1.27 the current series; 1.23–1.25 are out of Go's security support and no longer build StateRipple v0.1.1 or later. `check-latest: true` picks the current security-patch release in each series and the actual versions are logged and asserted. All jobs run the real toolchain (`GOTOOLCHAIN=local`).
- **Git.** Anything that runs `analyze`, including the Git-dependent tests, needs Git 2.45 or later. The first CI step fails with a clear message otherwise; the version is compared as numbers and nothing is skipped.
- **Offline.** `GOPROXY=off`, `GIT_NO_LAZY_FETCH=1` and the related variables are acquisition policy, not network isolation. The built binary is additionally run inside an empty Linux network namespace, with no Git or Go reachable from it, for `simulate`, `help`, `version`, the golden hashes and exit codes. A real `analyze` runs in a second namespace.
- **Runtime versus cross compile.** CI runs the full suite on Linux and the non-network-namespace suites on macOS arm64 (`macos-15`). Building for another operating system proves that it compiles, not that it works; Windows and BSD execution is not covered by CI. The macOS job is ordinary regression verification, not an F-03 Runtime certification.
- **Status.** The workflow runs the 1.26/1.27 matrix with `check-latest`, the v0.1.2 version expectation, and the Option 2a, RR-06 and macOS arm64 jobs on pushes and pull requests to `main` and via manual `workflow_dispatch`; a green run recorded for the release commit is required before release. Evidence and the pre-release checklist are in [docs/CI.md](docs/CI.md) and [docs/VALIDATION.md](docs/VALIDATION.md). PR-scoped concurrency cancellation has not been observed (no run has been superseded).

[Architecture](docs/ARCHITECTURE.md), [schema](docs/SCHEMA.md), and [validation evidence](docs/VALIDATION.md) describe implementation and measured checks. Mandala is used only to track declared development requirements. It is not a StateRipple runtime dependency or domain model.

## Roadmap candidates

- Later 0.1.x (reliability and performance): streamed `git cat-file --batch` reading for base embed analysis, directory-indexed base embed matching, fewer Git subprocesses, tracked-symlink and nested-fixture refinements, and `go.mod` `ignore`-aware preflight traversal.
- v0.2.0 (input expansion): stdin snapshots, explicit graph/seed inputs, a Changed Files adapter, separated Git and Go adapters, structured diagnostics, a report v2 with an explicit completeness object, and moving the `test_targets` projection and test wording out of the generic core into an adapter-owned result.
- Later: multiple rules selected by `ruleset`, non-monotone and Conway-style rules with declared completion criteria, multi-state cells, and structured input/output for AI agents.

The roadmap entries above are possible future directions, not implemented capabilities. v0.1.2 has one rule (RiskPropagationV1), one input format (a snapshot file; no stdin), and one adapter (Git + Go). It does not modify code, run tests, contact an AI API, or load dynamic plugins.

## License

[MIT](LICENSE), copyright 2026 cottondesu. MIT was selected as a small permissive OSS license for this initial implementation.
