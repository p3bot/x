# p3bot/x

Go module `github.com/p3bot/x`: library packages imported by the p3bot CLIs. Library only: no binaries, no `cmd/`.

## Read before changing doc/ or git/

WARNING: the rules for `doc/docstore` are not in this file, and the tests do not catch every breach. Before you change `doc/docstore`, or a package it uses (`doc/docformat`, `doc/docindex`, `git/...`), read each file that matches the change. Most changes match more than one. Start with the terms at the top of `docs/docstore-stores.md`.

| Read | Before changing |
| --- | --- |
| [docs/docstore-stores.md](docs/docstore-stores.md) | Store kinds, the registry, registration, init, forget, settings, replacing a clone, or how a store or document is found |
| [docs/docstore-writes.md](docs/docstore-writes.md) | Locks, registry or state record formats, docindex's `SchemaVersion` or how the index file is opened, checkouts, checkins, or any write |
| [docs/docstore-hosts.md](docs/docstore-hosts.md) | Any git command or read of content, sync, requests to a host, notices, or renamed and replaced repositories |
| [docs/docstore-errors.md](docs/docstore-errors.md) | An error, the wording of a fix, or `Doctor` |
| [docs/git.md](docs/git.md) | `git/gitcli` or `git/githost`: how git is run, clones, fetches, or the GitHub driver |
| [docs/testing.md](docs/testing.md) | Tests in `git/` or `doc/`. Also read it before running any live GitHub test: they write to a real repository, and one renames it |

## Layout

| Path | Contents |
| --- | --- |
| `clikit/` | Building blocks of a CLI: errors and exit codes, output, modes, signals, directories, files, and locks |
| `skill/` | Install, list, and uninstall of a CLI's agent skill, and in `skill/catalog` the agent catalog and detection |
| `git/` | `gitcli` runs git, `githost` is a host's refs and objects behind one driver contract, `gitlock` is the lock protocol |
| `doc/` | The document store: `docstore`, and the grammars, formats, order keys, and index below it |
| `internal/gittest` | Test support for `git/` and `doc/`: a hermetic git environment, fixtures, the driver contract suite, and a fake GitHub host |
| `docs/` | Documentation. Not `doc/`, which holds Go packages |

- x is one module. Never add a `go.mod` below the root
- `go.work` is gitignored; never commit one
- Package doc comments are the reference for importers, domain codes included: change them in the same edit as the behaviour they describe. `docs/building-a-cli.md` holds only how a CLI fits the packages together, and `README.md` only sells the library

## Commands

There is no hosted CI; run all of these from the repository root before a commit or a tag, with the workspace off so `go.mod` decides versions:

```bash
GOWORK=off CGO_ENABLED=0 go test ./...
GOWORK=off go test -race ./...
GOWORK=off golangci-lint run ./...
GOWORK=off GOOS=windows go vet ./...
GOWORK=off GOOS=darwin go vet ./...
GOWORK=off go mod tidy
```

Every test in `doc/docstore` and `doc/docindex` starts with `t.Parallel()`, or `-race` passes the 10-minute limit of `go test`. Only a test that changes process state stays serial. `git/githost` tests stay serial.

## Coded-error contract

`clikit/fault` defines one-method optional interfaces: `Code() string`, `Fix() string`, `ValidValues() []string`, `RetryAfter() string`, `ExitCode() int`, `Details() [][2]string`.

- Frozen from `v0.1.0`, v0 included. Never rename, retype, or merge a method. A new payload property is a new one-method interface
- Signatures use predeclared types only, so packages outside fault implement them without importing it
- Payload derivation reads every field from the first error in the chain that implements `Code()`, never from errors further down. Do not change this rule

Implementers satisfy the interfaces structurally, so breaking the contract compiles everywhere and silently turns their errors into `UNKNOWN`.

## Agent catalog

WARNING: catalog freeze. Until start reads `skill/catalog` instead of the agentdex registry module, do not edit `skill/catalog/agents.json` or agentdex `catalog/agents.cue`. They must stay equivalent on every field the schema names, because start reads the registry copy while the skill-shipping CLIs read the embedded one, and the freeze keeps both agreeing on every agent's roots.

After the freeze, edit `agents.json` by hand: there is no CUE and no generator, and the `catalog` tests reject a bad edit.

## Dependencies

The depguard rules in `.golangci.yml` are the allowlist, and `golangci-lint run` enforces it. Widening a rule needs owner approval.

- No package imports cobra, pflag, agentdex, or any CLI repository
- A directory with no rule of its own is held to the standard library by the `other` rule. A new package in `git/` or `doc/` needs its directory added to its rule and to the `other` exclusions
- `doc/orderkey` imports only the standard library, its tests too, so tk can take it without CUE or SQLite. `doc/internal/access` does as well, so `docindex` and `docstore` can both take it
- `doc/docformat` does not import `clikit/fault` outside its tests, since it declares no codes
- Only `registryfile.go` in `doc/docstore` may import `cuelang.org/go`. It imports CUE's parser and formatter, never `cuecontext`, which adds eight indirect modules. The linter does not catch a `cuecontext` import

## Conventions

- Pure Go, no cgo. Must compile for linux, darwin, and windows. Consider Windows in design and implementation, but it is not tested: `GOOS=windows go vet` is the only Windows check
- Injected process state (`mode.Env`, `xdg.Env`, `catalog.Env`, `gitcli.Env`) has a hermetic zero value; `ProcessEnv()` returns the running process
- A clock time in an error or a `Doctor` result is the machine's local time with its offset, never UTC, so a person can compare it with a clock
- Text output, error rendering, and field selection get the design and test effort; keep the JSON envelope minimal
- Design documents are in the design store at `p3doc:designs/x/`, read and written with `kb`. A design whose behaviour a CLI owns goes in that repository's directory, such as `p3doc:designs/kb/`
- Scoped Commits messages. No `Co-Authored-By` trailers

### clikit and skill

- No package-level mutable state in `output`. A CLI builds one `Output` per invocation
- `interrupt` holds no mutable package state; `fault.ExitCode` stays the single exit decision `main` makes
- `fault` changes no package state after start, and the `Code` variables are never reassigned
- `ErrorPayload.Exit` holds every payload-derived exit code to the taxonomy, whoever implements `ExitCoder`, and `Payload` reads a code that is not UPPER_SNAKE_CASE as `UNKNOWN`, whoever implements `Coder`. `MustDomain` rejects both earlier, at declaration. `WithFinalExit` pins a decided code, such as 128+signum, unchecked
- `fault.WithResult` carries a result and warnings on an error as a wrapper read by `fault.Result`, not as a payload property. `Output.Err` writes them with the error, and `interrupt` keeps them on an interrupted run
- A domain code belongs to the package that raises it. A future x package that raises domain codes gets a depguard rule allowing `clikit/fault`
- Adding a canonical code breaks any CLI that declared the same name with `MustDomain`: it panics at start. Check the CLIs before adding one, and release it as a breaking change
- `atomicfile` and `filelock` never create directories; the caller (or `xdg.Ensure`) does. `filelock` never deletes its lock file
- `skill` has no code-mapping function: its errors carry codes through fault's interfaces, and its tests assert the payloads through `fault.Payload`

## Releases

Tag only when the user asks, and never move, replace, or delete a published tag. Read [docs/releasing.md](docs/releasing.md) before releasing.
