# p3bot/x

Open source Go library packages shared by the [p3bot](https://github.com/p3bot) command-line tools. This repository is library only: it ships no binaries.

## Packages

The repository is one Go module, `github.com/p3bot/x`, versioned as a whole. Its packages fall in four groups:

| Group | Import path | Purpose |
| --- | --- | --- |
| clikit | `github.com/p3bot/x/clikit/...` | The tool-agnostic parts of the p3bot CLI design: exit codes and error payloads, runtime modes, output, signals, durations, versions, user directories, and atomic file writes and locks |
| skill | `github.com/p3bot/x/skill/...` | Agent skill install, list, and uninstall for a CLI, on top of the agent catalog and installed-agent detection |
| doc | `github.com/p3bot/x/doc/...` | The document store for kb and tk, whose stores each hold text documents of one declared kind, such as documents, tickets, or scripts: names, addresses, order keys, the format of a store, which is a directory of any name at the root of a repository, its search index, and the stores on a machine, whose documents can be found, read, edited through a checkout, and changed in one commit without one: metadata, order, move, and delete |
| git | `github.com/p3bot/x/git/...` | The document store's git layer: running git, a host's refs as an atomic compare-and-swap store, and locks over it, so far |

clikit packages:

| Package | What it provides |
| --- | --- |
| `clikit/fault` | Exit code constants, the error and warning payloads with their details, `ErrorPayload.Warning` to report an error as a warning, the canonical error-code table, the coded-error interfaces, `fault.Ambiguous` for an input that matches more than one item, `fault.Rollup` to roll a multi-item command's failures into one error, `fault.WithResult` to carry a partial result on an error, and `fault.ExitCode(err)` for `main` |
| `clikit/mode` | Detection of interactive, decorated, animated, and debug modes from flags and the environment, and the colour switch for `fatih/color` |
| `clikit/output` | An `Output` value per invocation that writes results, errors, warnings, notices, hints, and progress in text or JSON, and an error together with the result it carries; a `Record` result can carry response flags such as `existing: true` or `dry_run: true`, which are never fields, stay out of the `--fields` selection, and go to stderr when fields are named |
| `clikit/interrupt` | `interrupt.Run` for `main`: a context cancelled by SIGINT or SIGTERM, a second signal that kills, and the 128+signum exit code; `interrupt.Outcome` so an interrupted run reports `INTERRUPTED` |
| `clikit/duration` | Parse and format the duration grammar (`30s`, `1h30m`, `7d`, `0`), and a flag value for cobra/pflag |
| `clikit/version` | The reported version from a CLI's ldflags value or the module build info, plus the VCS revision and time for diagnostics |
| `clikit/xdg` | Per-user config, data, state, and cache directories with macOS defaults, and system config lookup across `$XDG_CONFIG_DIRS` |
| `clikit/atomicfile` | Replace a file through a temp file and rename, or create one only where none exists, so readers never see a partial write; `atomicfile.ErrNotDurable` marks a failure after the new file was in place |
| `clikit/filelock` | An exclusive cross-process lock on a named file, with a context-aware blocking acquire and a non-blocking try, on flock(2) or Windows `LockFileEx` |
| `clikit/namematch` | Case-insensitive matching of a fragment against candidates with several match keys, grouped into exact, prefix, and substring tiers |

skill packages:

| Package | What it provides |
| --- | --- |
| `skill` | A CLI's agent skill built from its embedded `SKILL.md`: install into, list, and uninstall from agent skills roots, touching only copies the CLI owns, with coded errors (`AGENT_UNKNOWN`, `NO_SKILLS_CONCEPT`, `NO_SKILLS_ROOT`, `NO_AGENTS`, `CONFLICT`, `PERMISSION_DENIED`) |
| `skill/catalog` | The known AI coding agents (binary, config directories, skills roots, providers) from an embedded `agents.json`, and detection of which are installed with their paths resolved |

The catalog is `skill/catalog/agents.json`, edited by hand and validated by the package tests. It needs no network, no CUE, and no first-run fetch. While start still reads the agentdex registry catalog, `agents.json` is frozen: it must stay equivalent to agentdex's `catalog/agents.cue`, and neither file is edited.

doc packages:

| Package | What it provides |
| --- | --- |
| `doc/docaddress` | The store's grammars with no I/O: content, directory, store, and attachment names, attachment name normalisation and check, the id alphabet and id and ckid shape tests, the `store:path` and `store@rev:path` address, built only through its grammar check, with a coded `INVALID_ARGUMENT` for user input and text encoding, and classification of an argument as a filesystem path, address, id, or path |
| `doc/orderkey` | Fractional order keys whose byte order is rank order, a port of rocicorp fractional indexing and a frozen format |
| `doc/docformat` | The format of a store with no I/O: id and ckid minting from a caller-supplied random source, document and attachment filenames and the classification of any store path by the extension of the store's kind, the path of a row file, rows as CUE data with deterministic encoding that keeps undeclared fields and validation against a schema returned as data, and a closed `config.cue` decoder (the `docstore` format, store name, the store's kind as a name, an extension or none, and a syntax of `markdown` or `plain`, driver, size cap, lock policies, row schema) with policy resolution, and its deterministic encoder, with a decoder of the kind alone, and one of the identity (whether the file is a store's, and which one's), for a config that is invalid elsewhere; it declares no error codes |
| `doc/docindex` | The store's read model, one SQLite FTS5 file partitioned by store, in which each store's own kind decides what is a document and whether it has a title: full and incremental builds from a caller-supplied source of changes and blobs (it never runs git), paged search and directory listings with cursors bound to the query and the built commits (a search cursor also to the order of its matches), lookups by id, alias, id prefix, and address, back-links across stores, a read-only check of the file, and a reset for a corrupt one; its one coded error is `CURSOR_INVALID` |
| `doc/docstore` | The stores on one machine, of every kind: a tool gives the `Kind` it works with, reads and changes the documents of that kind alone, and manages stores and follows links across kinds; one versioned state `Layout`, named `docstore`, that every tool shares, with a registry of repositories and the stores in each, so that a repository has one clone, lock file, and sync record, and a store its own machine-local alias and settings (read-only, sync age, and commit author), read and changed through `ReadSettings` and `ChangeSettings` and obeyed by every tool, creating a local store, registering every store that a GitHub repository holds, over one blobless clone, with an outcome for each, and again to add the new ones and to follow one that was moved to another directory, where a store is found by content as a directory at the root whose `config.cue` has the `docstore` format, creating a store there in a directory of the caller's choice, also beside others, forgetting a store, with its clone once no other store uses it, replacing a damaged clone while its stores keep their settings, aliases, and checkouts, store details and config, an index kept at each store's head and rebuilt when damaged, resolution of an address, id, alias, or fragment, reads (get, attachments, list, search, id prefix), where a store that cannot be read does not keep a list, a search, or a lookup that names no store from answering for the others, with a notice of it wherever its documents may be missing, and checkouts: checkout, create, checkin, discard, diff, attach, and a listing, under the exclusive, optimistic, and readonly policies, with every checkin one compare-and-swap commit fenced by its lock and a refused one rebased onto the head, and the same for `config.cue`; metadata reads and writes, ordering, aliases, move and rename, and delete, each staged in the document's live checkout where it can be and otherwise one commit under a command lock, with rows merged field by field; for a store in a GitHub repository, all of these work through its clone: a read syncs a clone as old as the least sync TTL of the stores it covers there, or as `Options.OverrideSyncTTL` says for all the operations of one `Stores`, and, when the host cannot be reached, serves the clone or the commit its index was built at with a notice, and every write builds on the host's current head; a hosted store is known by its host's repository id, so a renamed or transferred repository is followed and reported, and another repository at its address is refused; a store that its recorded directory no longer holds is refused, so that no other store's files are served under its name; a sync names the stores of its repositories that are not registered here; lock listing, reads, and force-release, each of one store's own locks; health checks of the machine and every store, returned as data with the fold that yields `UNHEALTHY`; results and notices are data, and fixes name commands from a caller-supplied vocabulary; domain codes `NO_STORE`, `CHECKED_OUT`, `UPGRADE_REQUIRED`, `STATE_UNWRITABLE`, `AGENT_ROOT_UNWRITABLE`, `WRONG_KIND`, whose cause gives each document found, its kind, and its store, `KIND_MISMATCH`, `STORE_UNREADABLE`, `STORE_CONFIG_MISSING`, `STORE_CONFIG_INVALID`, `CONFIG_REJECTED`, `READONLY`, `NAME_TAKEN`, `DELETED_AT_HEAD`, `SCHEMA_INVALID`, `REBASED`, `CONFLICTED`, `CONTENDED`, `DOCUMENT_MISSING`, `DOCUMENT_EMPTY`, `INVALID_FILENAME`, `CONFLICT_MARKERS`, `TOO_LARGE`, `INVALID_VALUE`, `ROW_CONFLICT`, `UNREGISTERED`, `REPO_REPLACED`, and `UNHEALTHY` |

git packages:

| Package | What it provides |
| --- | --- |
| `git/gitcli` | Runs the git CLI isolated from the user's git config, inherited git, proxy, and certificate variables, and on unix `~/.netrc`, with config entries delivered through the environment so credentials never reach the command line, caller-supplied network values, per-run config, commit identity, and index file, typed failures carrying stderr in English, a process group killed whole on unix when a run is cancelled or fails, a redacting trace hook, git 2.31 or later enforced as `GIT_UNAVAILABLE` (exit 78), one read of the user's global `user.name` and `user.email`, and a parser for `cat-file --batch` output |
| `git/githost` | A repository as an atomic compare-and-swap ref store: the `Driver` contract every host implements, and `Host`, which wraps any driver with per-ref read-back of failed writes (applied, lost, or unresolved), the transient retry loop ending in `UPSTREAM_ERROR` or `RATE_LIMITED` with a retry-after, a per-write cost record, a blobless clone and fetches of commits or objects by id with coded failures, and a trace hook; ships the in-memory driver with injectable faults, clock, and latency, the local bare-repository driver, and the GitHub driver over the REST and GraphQL APIs, with git for clones, fetches, and the first push; `Env` gives a driver its token (`GITHUB_TOKEN`, else `gh`; `GITLAB_TOKEN`, else `glab`), proxy (`HTTPS_PROXY` and `NO_PROXY`), and CA bundle (`SSL_CERT_FILE`) |
| `git/gitlock` | The lock record protocol over any githost host: a lock is `refs/locks/<namespace>/<id>`, where a namespace is one user of the repository's locks, such as a document store, and sees only its own; each acquisition's commit id is its fencing token; acquire, resume, release, force-release, read, list, a count of the locks of every namespace, and takeover of expired command locks (waited for within the recorded limit by the host's clock), a check that a hold still has its lock or that a lock is free, and the fenced transaction, which only a hold can build; domain codes `LOCKED`, `LOCK_BUSY`, and `FENCED`, with fix wording from a caller-supplied command vocabulary |

## Using the module

Require the module; `@latest` resolves to the newest tagged version:

```bash
go get github.com/p3bot/x@latest
```

A coded error needs no import of clikit. Any error type that implements `Code() string` becomes an error payload; a code that is not UPPER_SNAKE_CASE reads as `UNKNOWN`. It may add any of `Fix() string`, `ValidValues() []string`, `RetryAfter() string`, `ExitCode() int`, and `Details() [][2]string`:

```go
type lockedError struct {
	branch  string
	holder  string
	expires time.Time
}

func (e lockedError) Error() string { return e.branch + " is locked" }
func (e lockedError) Code() string  { return "BRANCH_LOCKED" }
func (e lockedError) Fix() string   { return "mycli unlock " + e.branch }
func (e lockedError) ExitCode() int { return 5 }
```

Details are the facts an agent needs to act on the error, as ordered snake_case key-value pairs. Text output renders each as a labelled line before `Fix`, and JSON as an object under `details`:

```go
func (e lockedError) Details() [][2]string {
	return [][2]string{{"holder", e.holder}, {"expires", e.expires.Format(time.RFC3339)}}
}
```

A domain code is declared once, by the package that raises it, with `fault.MustDomain`. The declaration binds the exit code and fails at start for a name that is not UPPER_SNAKE_CASE, a canonical name, or an exit code outside the taxonomy. A `fault.Error` is built only by `New` on a `fault.Code`, canonical or declared, so a misspelled or undeclared code does not compile: `fault.CodeNotFound.New(message, fix)`. A hand-written error type can still return any exit code. `ErrorPayload.Exit` turns one outside the taxonomy into 1. `fault` does not detect a name declared twice: single ownership is a rule each author keeps, and a repeat with a different exit code is not reported. A CLI returns a shared module's coded errors unchanged and never declares their codes again:

```go
var codeBranchLocked = fault.MustDomain("BRANCH_LOCKED", fault.ExitConflict)

func errLocked(branch string) error {
	return codeBranchLocked.New(branch+" is locked", "mycli unlock "+branch)
}
```

An input that matches more than one item is `fault.Ambiguous`, which lists up to `fault.MaxCandidates` candidates as valid values and reports a larger set as a count, so every CLI reports ambiguity the same way.

A CLI's `main` hands the signal-aware run to `fault.ExitCode`, which decides the exit code for errors and signals alike. The CLI prints its errors through its `Output` and turns off cobra's own error printing (`SilenceErrors`), so each error is printed once; `main` prints any error that still reaches it unprinted, as plain text on stderr, so none is lost. An exit code fixed earlier, such as 128+signum, survives that print:

```go
func main() {
	err := interrupt.Run(cli.Execute)
	err = output.New(os.Stdout, os.Stderr, mode.Modes{}).Err(err)
	os.Exit(fault.ExitCode(err))
}
```

Work usually returns the cancellation error it saw when a signal arrives. The error boundary passes its error through `interrupt.Outcome`, so an interrupted run reports the `INTERRUPTED` code, owned by `clikit/interrupt`, rather than an `UNKNOWN` cancellation. A failure other than the cancellation, such as a failed cleanup, is wrapped and shown after it. The process still exits 128+signum:

```go
return out.Err(interrupt.Outcome(ctx, err))
```

A command that acts on several items and fails part-way still reports what it did. It returns its error wrapped by `fault.WithResult` with the result and warnings it would have passed to `Output.Data`, and `fault.Result` reads them back. `Output.Err` then writes one reply: with `--json`, one envelope with `status` `error`, `error`, `data`, and `warnings`; in text mode, the result on stdout, then the warnings and the error on stderr. The code and exit code are the wrapped error's, and an interrupted run keeps the result.

`fault.Rollup` decides that error from each failed item's name and error, so every CLI reports the same failures with the same code. With one item requested and one failed, it is that item's error. Otherwise it is the first that applies: the code every failure shares when all are transient, exit 75; `UPSTREAM_ERROR` when all are transient; the caller's `Rules`, in order; else the canonical `PARTIAL_FAILURE` (`fault.CodePartialFailure`), exit 1. The message is `<n> of <total> <Summary>: a (CODE), b (CODE)`. The fix is `Retry` over the failed items for a transient result, the non-empty fix every failure shares, or a pointer to each item's own fix. A transient result carries the longest `retry_after` among its failures, and `errors.Is` and `errors.As` reach every failure:

```go
rollup := fault.Rollup{Summary: "stores not synced", Retry: func(items []string) string {
	return "kb sync " + strings.Join(items, " ")
}}
if err := rollup.Err(len(stores), failures); err != nil {
	return fault.WithResult(err, report, warnings...)
}
return out.Data(report, warnings...)
```

A rule uses a code every failure shares when one action fixes them all. It returns `ok` false to decline, the zero `fault.Code` to keep the code every failure shares with its own exit code (`PARTIAL_FAILURE` when they share none), or a declared `fault.Code` to use that code. The first rule that does not decline decides:

```go
func pathRule(failures []fault.ErrorPayload) (fault.Code, bool) {
	shared := failures[0].Code
	if !slices.ContainsFunc(failures, func(p fault.ErrorPayload) bool {
		return p.Code != shared
	}) {
		return fault.Code{}, true
	}
	pathCode := func(p fault.ErrorPayload) bool {
		return p.Code == codeShadowed.String() || p.Code == codeNotOnPath.String()
	}
	if !slices.ContainsFunc(failures, func(p fault.ErrorPayload) bool {
		return !pathCode(p)
	}) {
		return codeShadowed, true
	}
	return fault.Code{}, false
}
```

A CLI's skill commands are thin calls into `skill`. Its errors already carry their code and fix, so the CLI's error boundary passes them through.

`catalog.ProcessEnv` leaves a home or working directory it cannot read empty and records the reason in `HomeErr` or `WorkingDirErr`. `Install`, `List`, and `Uninstall` return `NO_SKILLS_ROOT` when the directory their location needs is missing: the home directory for `skill.Global`, the working directory for `skill.Local`. The other directory may be missing.

With no agents named, `Install` targets the installed agents. `List` and `Uninstall` also cover every other catalog agent's roots, because a copy outlives its agent's binary and an agent can be installed but not on `PATH`. A `Copy` with no `Agents` is one that no installed agent claims; print it with an empty agents column.

`List` and `Uninstall` carry on past a skills directory they cannot read or change, and return what they found or did together with the error, or several errors joined. Print the results before you return the error, as the `Install` example below does.

A refused permission is `PERMISSION_DENIED`, except where `Install` cannot read or write a skills directory, which is `NO_SKILLS_ROOT`. `Install` returns `PERMISSION_DENIED` only for a `SKILL.md` it cannot read, and then writes nothing.

```go
//go:embed skill.md
var skillText string

func runSkillInstall(cmd *cobra.Command, args []string) error {
	s, err := skill.New("mycli", skillText)
	if err != nil {
		return err
	}
	written, err := s.Install(catalog.ProcessEnv(), skill.Global, args)
	for _, path := range written {
		fmt.Fprintln(cmd.OutOrStdout(), path)
	}
	return err
}
```

## Versions and tags

Releases are tagged `vX.Y.Z` at the repository root, starting at `v0.1.0`. The `v` is required. From v2 the import paths gain the major version suffix (`github.com/p3bot/x/v2/clikit/fault`).

The module stays on v0 while the first CLIs migrate to it, so its APIs may still change between minor versions. The coded-error interfaces in `clikit/fault` are the exception: they are frozen from `v0.1.0`.

## Developing

The module requires Go 1.27. Run commands from the repository root:

```bash
go test ./...
golangci-lint run ./...
```

To work on x and a consumer together, create a `go.work` in a parent directory. `go.work` is ignored by git. Before committing, test against the versions `go.mod` requires by running with `GOWORK=off`; [AGENTS.md](AGENTS.md) lists the full set of checks.

## License

[MPL-2.0](LICENSE)
