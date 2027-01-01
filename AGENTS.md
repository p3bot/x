# p3bot/x

Go module `github.com/p3bot/x`: library packages imported by the p3bot CLIs. Library only: no binaries, no `cmd/`.

## Layout

| Path | Contents |
| --- | --- |
| `go.mod` | The single module, `go 1.27`. Never add a `go.mod` below the root |
| `clikit/` | Packages `fault`, `mode`, `output`, `interrupt`, `duration`, `version`, `xdg`, `atomicfile`, `filelock`, `namematch` |
| `skill/` | Package `skill` (install, list, and uninstall of a CLI's agent skill, with coded errors) and package `skill/catalog` (agent catalog and detection) |
| `git/gitcli` | Isolated git runs, the version check (git 2.31 or later, else `GIT_UNAVAILABLE`), and reads of the user's global config: commit identity, and the http proxy and CA settings that runs ignore |
| `git/githost` | Driver contract; in-memory, local, and GitHub API drivers; read-back, retry, cost record, repository id and current address, branch push rule, blobless clone, fetch by id; `Env` for token, proxy, and CA bundle; code `CLONE_UNWRITABLE`, for a clone or fetch that git could not write on this machine |
| `git/gitlock` | The lock record protocol, over refs `refs/locks/<namespace>/<id>`: acquire, resume, release, force-release, read, list, takeover, and the fenced transaction; codes `LOCKED`, `LOCK_BUSY`, `FENCED` |
| `doc/orderkey` | Fractional order keys lifted from tk |
| `doc/docaddress` | Name, id, and address grammars |
| `doc/docformat` | Ids, filenames, rows, and `config.cue` with the store's kind and identity, in CUE |
| `doc/docindex` | The SQLite FTS5 read model |
| `doc/docstore` | The stores on one machine: `Layout` and state version, registry, local and GitHub stores, sync, index upkeep, resolution, reads, checkouts, one-shot writes, locks, each store's settings on this machine, and `Doctor`, the health checks |
| `doc/internal/access` | Whether this user can write a path, asked without writing |
| `internal/gittest` | Test support for `git/` and `doc/`: hermetic git environment, bare-repo fixtures, a local githost driver fixture, the githost driver contract suite, and the fake GitHub host, which a test can rename, transfer, or give another id |
| `.golangci.yml` | golangci-lint v2 config |

`go.work` is gitignored; never commit one.

`README.md` describes each public package and its domain codes. Update it when a change makes that description wrong.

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

The live GitHub contract run is opt-in and never part of `go test ./...`: `GITHOST_LIVE_REPO=owner/repo go test ./git/githost -run TestGitHubLive`. It needs a token that can write the repository, from `GITHUB_TOKEN` or `gh`, and a default branch whose tree lacks the paths the suite reads as missing. It writes only refs named for the run under `refs/heads/` and `refs/locks/`, and removes them. `TestGitHubLiveCloneAndFetch` and `TestGitHubLiveBranchRule` write nothing, so a read-only token is enough for them.

`TestGitHubLiveRename` runs only when `GITHOST_LIVE_RENAME_REPO=owner/repo` names a repository, whether or not `GITHOST_LIVE_REPO` is set. It renames that repository to a run-named name, checks that `RepoInfo` at the old address gives the same id and the new name, and renames it back; a failed rename back fails the run, naming both names. Everyone who uses the repository sees the rename, so name a throwaway one. It needs a token with admin on the repository.

## Coded-error contract

`clikit/fault` defines one-method optional interfaces: `Code() string`, `Fix() string`, `ValidValues() []string`, `RetryAfter() string`, `ExitCode() int`, `Details() [][2]string`.

- Frozen from `v0.1.0`, v0 included. Never rename, retype, or merge a method. A new payload property is a new one-method interface
- Signatures use predeclared types only, so packages outside fault implement them without importing it
- Payload derivation reads every field from the first error in the chain that implements `Code()`, never from errors further down. Do not change this rule

Implementers satisfy the interfaces structurally, so breaking the contract compiles everywhere and silently turns their errors into `UNKNOWN`.

## Agent catalog

`skill/catalog/agents.json` is the agent catalog and its only source. Edit it by hand; there is no CUE and no generator. It was exported once from agentdex `catalog/agents.cue` with `cue export`. The `catalog` tests enforce the rules agentdex's `schema.cue` enforced, so a bad edit fails `go test`.

WARNING: catalog freeze. Until start reads `skill/catalog` instead of the agentdex registry module, do not edit `agents.json` or agentdex `catalog/agents.cue`. They must stay equivalent on every field the schema names, because start reads the registry copy while the skill-shipping CLIs read the embedded one, and the freeze keeps both agreeing on every agent's roots.

## Releases

A release is an annotated `vX.Y.Z` tag at the repository root, pushed to origin. The `v` is required. Tag only when the user asks.

1. Commit and push the work, so that the tree is clean and `main` is level with `origin/main`
2. List what is unreleased, after `git fetch --tags origin`: `git log --oneline "$(git describe --tags --abbrev=0)"..HEAD`
3. Run every check in Commands. `go mod tidy` must leave no diff
4. Choose the version: minor for a breaking change or new API, patch for fixes only. The module stays on v0 until three CLIs have migrated; from v2 the module path gains `/v2`
5. Write the message to a file: `vX.Y.Z: <summary>`, a blank line, then what changes for importers, each paragraph starting `Breaking:`, `New:`, or `Changed:` where one applies. Give the steps an upgrade needs, and any change to the state, index, or store format. Check each claim against the diff
6. Tag and push that tag alone: `git tag -a vX.Y.Z -F <file>`, then `git push origin vX.Y.Z`
7. Verify with `git ls-remote --tags origin 'vX.Y.Z*'`: the `^{}` line is the released commit

A CLI takes the release in its own repository, with `go get github.com/p3bot/x@vX.Y.Z` and `go mod tidy`.

Never move, replace, or delete a published tag: clones do not pick up the change, and the Go module proxy may hold the original. Fix a bad release with a new version. Tags up to `v0.4.0` are lightweight; leave them.

## Dependencies

The depguard rules in `.golangci.yml` are the allowlist, and `golangci-lint run` enforces it:

- `clikit/...` imports the standard library, `golang.org/x/term`, `github.com/fatih/color`, and other `clikit` packages; never `skill`
- `clikit/filelock` imports only the standard library and `golang.org/x/sys/windows` (its tests also import the package itself); it has its own rule, and the `clikit` rule excludes it
- `skill/...` imports the standard library, `github.com/goccy/go-yaml`, `clikit/atomicfile`, and other `skill` packages; its tests may also import `clikit/fault`
- `git/...` imports the standard library, `clikit/fault`, and other `git` packages, and `git/gitcli`, `git/githost`, and `git/gitlock` also `clikit/duration`; `git/gitlock` never imports `git/gitcli`, so it has its own rules
- `doc/...` imports the standard library, `clikit/fault`, and other `doc` packages, except four packages with their own rules:
  - `doc/orderkey` imports only the standard library, so tk can take it without CUE or SQLite; its tests too
  - `doc/docformat` imports the standard library, `cuelang.org/go`, `doc/docaddress`, `doc/orderkey`, and itself; no `clikit/fault`, since it declares no codes
  - `doc/docindex` imports the standard library, `modernc.org/sqlite`, `clikit/fault`, and other `doc` packages
  - `doc/docstore` imports the standard library, `doc` and `git` packages, and `clikit/namematch`, `clikit/fault`, `clikit/filelock`, `clikit/atomicfile`, `clikit/duration`, and `clikit/xdg`
- `doc/internal/access` imports only the standard library, by the `other` rule, so `docindex` and `docstore` can both take it
- `internal/gittest` imports the standard library and `git` packages
- Tests in `git/` and `doc/` may also import `internal/gittest` and `clikit/fault`, except `doc/orderkey` tests
- The rules name each `git/` and `doc/` package directory, because a pattern for all of `git/` or `doc/` also matches a checkout under a folder of that name. A new package there needs its directory added to its rule and to the `other` exclusions, or `other` holds it to the standard library

Only `doc/docstore/registryfile.go` in `doc/docstore` may import `cuelang.org/go`, and it has its own rule: the standard library and `cuelang.org/go`. It imports CUE's parser and formatter, never `cuecontext`, which adds eight indirect modules.

Any other directory, including every other `internal/` directory, is held to the standard library by the `other` rule until it gets its own rule. No package imports cobra, pflag, agentdex, or any CLI repository. Widening a rule needs owner approval.

## Conventions

- Pure Go, no cgo. Must compile for linux, darwin, and windows. Consider Windows in design and implementation, but it is not tested: `GOOS=windows go vet` is the only Windows check
- Injected process state (`mode.Env`, `xdg.Env`, `catalog.Env`, `gitcli.Env`) has a hermetic zero value; `ProcessEnv()` returns the running process
- A clock time in an error or a `Doctor` result is the machine's local time with its offset, never UTC, so a person can compare it with a clock
- Text output, error rendering, and field selection get the design and test effort; keep the JSON envelope minimal
- Design documents are in the design store at `p3doc:designs/x/`, read and written with `kb`. A design whose behaviour a CLI owns goes in that repository's directory, such as `p3doc:designs/kb/`
- MPL-2.0. Scoped Commits messages. No `Co-Authored-By` trailers

### Tests

- Every test in `doc/docstore` and `doc/docindex` starts with `t.Parallel()`, or `doc/docstore` alone takes about 19 minutes under `-race` instead of about 1, past the 10-minute limit of `go test`. `gittest.Main` in the `doc/docstore` `TestMain` makes the git environment hermetic for the whole process, which allows it
- Only a test that changes process state (`t.Setenv`, `gittest.LocalZone`) stays serial, so inject the state instead where the code takes it
- `git/githost` tests stay serial, since many check elapsed time against tight limits
- Most of the test time is git processes. Give a slow table its `t.Parallel()` in each subtest, but only where each subtest makes its own stores: subtests that share one hosted `backend` share its repositories by owner, so they stay serial
- `onEachBackend` runs a `doc/docstore` test on local stores and on hosted ones. Use it for every test of an operation that hosted stores support: reads, checkouts, writes, and `Doctor`'s checks of a store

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

### git

- On unix `gitcli` starts each git in its own session, so git and ssh cannot prompt, and kills the whole process group when a run is cancelled or fails. On Windows only git itself is killed
- `githost` reads git's stderr to code a failure; callers never do. `gitcli` sets `LC_ALL=C` so that text is English
- In a partial clone, a git lookup of an object it lacks runs a hidden fetch. `githost` checks for such an id only with `rev-list --missing=print --ignore-missing --no-walk --stdin`, and never relies on `GIT_NO_LAZY_FETCH`, which git before 2.45 ignores
- A fetch of objects by id sets `fetch.negotiationAlgorithm=noop`: told what the clone holds, a host with bitmaps leaves out the blobs asked for
- The GitHub API driver sends the tree of each commit in one request: `base_tree` is the tree of its first parent, and the entries are the paths that differ, a delete with a null id. `diff-tree` gives them, which reads no blob, so a moved or deleted file is never fetched. The host's id for the root tree is checked against git's before the commit is sent
- The GitHub API driver sends a submodule entry, but no path that is not valid UTF-8: a commit that adds, changes, or deletes one is refused before the first upload. A name that a write leaves as it is is not sent, so it stops nothing, and `Doctor` has no check for it
- `githost.OnRateLimitWait`, and `Options.RateLimitWait` in `doc/docstore`, report a wait for a rate limit as it starts, and only one that is slept through. It is not a `Trace` event, as a `Trace` receives finished requests and a CLI may install one only for debugging

## Document Store Rules

These rules are for `doc/docstore` unless they name another package. A hosted store is one in a GitHub repository, held here as a blobless clone; a local store's repository is its own host. A store is a repository and a directory at its root. "The repository's lock" is the lock file of the repository that holds the store.

### Kinds

- A store holds text documents of one kind: a name, a filename extension or none, and a syntax, `markdown` or `plain`. Its `config.cue` declares it with `format: "docstore"`, and neither has a default
- Every rule about a document's file, title, or index follows from the store's own kind, never from the running tool's. `docformat.Extension` has the filename rules as methods, so that none is asked without an extension. Take it from the config at the commit read, or with `extOf` from a path already known to be a document, such as a checkout record's. An attachment and an id are told without it: `isAttachment`, `idOf`
- `Options.Kind` is the tool's own kind. Its scaffold and its executable copies are never saved in a store. x has no table of kinds and names no other tool: `Vocabulary.KindTools`, from the caller, does
- An operation on documents covers stores of the tool's kind. Links, `Doctor`, and the management of stores and their `config.cue` cover every kind. The `kindRule` of a `coverage` says which for a read, `documentConfig` holds a write to it at the host's head, and `holdKind` holds a checkout to it
- A named document or store of another kind is `WRONG_KIND`, never `NOT_FOUND`, with a `*WrongKindError` as its cause. An exact match of the tool's own kind comes first, then an exact match of another kind, and only then a fragment
- A kind with the tool's name and another definition is `KIND_MISMATCH`. Only the user can say which is wrong, so its fix never names a config checkout
- A store whose kind cannot be read serves no document, and its error is that of its config. A config that is invalid elsewhere still has its kind: read it with `decodeKind`, not `decodeConfig`. A discard works in either case, so that no edit or lock is stranded
- A config checkin never changes a kind that can be read
- A fix that `Doctor` words with a command on a document goes through `onDocuments`, which sends it to the tool for another kind, or first has a mismatch settled. A lock or a checkout of another kind is ended in its own tool
- `Doctor` has no view of a store whose kind cannot be read, so its documents are unknown, never absent

### Repositories and stores

- There is one default Layout, `docstore`, that every tool shares. No error or fix may assume that the running tool is the only one that uses the state
- What is kept on a machine belongs to one of two things, and is recorded once. A repository (`repoKey`) has its backend, address, and host id, the clone, the lock file, and the sync record with this machine's last write. A store (`Store.Key`) has its name, alias, directory, and settings, its checkouts, its files copied out for reading, and its partition of the index. The two keys have different types, so that a path or a lock of one is never made from the key of the other
- The registry holds repositories, each with its stores inside. A local repository has one store, and there is at most one entry for a hosted repository. `Store.Backend` and `Store.Repo` are copies made by `newRegistry`, so change them only with `relocated`
- A hosted repository can hold several stores. Two of them never have one name, which no alias allows, since their locks would mix: registration, `InitHosted`, and `registryOf` each refuse it
- `onEachBackend` runs each test a third time with a store of another kind in the same repository, which must be unchanged at the end. `twoKinds` then puts its two stores in one
- `Forget` removes what belongs to the store. The repository's entry, clone, and sync record go only with its last registered store.
- `ReplaceClone` is the repair of a hosted clone that is damaged or gone, and no fix has a store forgotten for that. It keeps the registry entries, settings, aliases, and checkouts, and swaps the new clone in under the repository's lock only once it holds what every checkout there was made from: its commits, files, and rows, which a checkin reads without asking `lacking`. Where the host no longer holds one, it refuses with `CHECKED_OUT` and changes nothing. A discard must therefore work with no readable clone
- A store's settings on this machine are in its registry entry and hold for every tool. They come before `Settings`, which are one tool's for the whole machine, and `Options.OverrideSyncTTL` comes before both and is never saved. Read them with `registry.settings`, which gives none for a store that is not registered
- A lock on the host is `refs/locks/<store>/<id>`, with the store's own name and never its alias. `gitlock` takes that name as its `Namespace`, and shows a store no lock but its own. Only a config checkin that changes the driver looks at the locks of the whole repository, with `Locks.Count`, and its fix never says to release one

### Finding and holding stores

- `findConfigs` is the one search for stores: each regular `config.cue` in a directory at the root of a commit, and nothing deeper. It fetches those files and no other blob. A registration, an init, and a sync that a caller asks for use it
- A `config.cue` with the format is a store, or a broken one when the rest is not valid. One that parses without the format is another program's, and is never mentioned. One that does not parse may be a broken store
- A directory holds a registered store when its `config.cue` declares the store's name, or no name that can be read. `Stores.config` checks that, so every operation on content reads the config of its commit first. Otherwise the store is `STORE_CONFIG_MISSING` (`notHeld`), and nothing there is served, changed, or judged as its own. A discard, a release of a lock by id, a forget, and the alias and settings still work
- The fix of a hosted store that is not held is to register the repository again. That of a local store is to restore it with git, and never names a registration or a forget. When a registration finds the store in no directory, its fix has the user say whether it was removed, and names no registration
- A lookup by id, alias, or fragment, and a list or search that names no store, set a store with a fault of its own (`ownFault`) apart, and answer from the others. A list, a search, and a match by fragment then have a `Notice` with `LeftOut` for it, unless it is gone from its directory and was last indexed as another kind. When no other store has the document, or none is left to list or search, the error is that of the store set apart, never `NOT_FOUND`. An operation that must know every store, such as adding a document alias, fails instead
- `Register` gives each store its own outcome, and fails only for what stopped them all. It changes the registry once, through `enter` for a repository with an entry, which holds the Layout lock and then the repository's: only the head that the clone is at is judged, so that a registration that read an older head never undoes a correction
- A registration corrects a directory only when the recorded one does not hold the store and exactly one other has its name. It never moves an entry to a copy
- `Sync` names the stores that are not registered, and registers none. A read says nothing of them

### State and locks

- A store has one directory in its registry entry, and no constant names one. What remembers a commit of a store remembers the directory there too, as a `point`: a checkout record for its base, its row base, and the head of a pending rebase, and the index for the commit it was built at. Only a head of the branch is read by the entry, with `Store.at`. Every read of a commit takes a `point`, so that a commit without its directory does not compile
- State has one format version, the number of steps in `stateMigrations` plus one. No version file is version 1. A change to the registry, a state record, or docindex's `SchemaVersion` adds a step in the same release; a test pins the state and schema versions together. A step names the fields it changes itself, and keeps those it does not know. `Doctor` migrates nothing, so it must read the state of an older version too, as it does with `formerDirs`
- Take locks in the order Layout, then repository: code holding a repository's lock releases it before taking the Layout lock, and neither is held across a host round trip
- One lock guards a repository's clone and sync record and the state of every store in it, so code holding it for one store never takes it for another: the second wait would never end. `lockStore` fails once the store is forgotten, and `withRepo` only once the whole repository is
- On Linux and macOS, never open an index file outside SQLite, not even to probe it: closing any handle drops the locks SQLite holds for the whole process

### Checkouts and checkins

- A claim, a checkout record, or a checkout's files change only under the repository's lock. A record holds the fencing token as soon as the lock is taken and the base commit last, and is removed last, so a process that dies at any step leaves a checkout that `Discard` ends
- A checkin ends its checkout only when the files are still those it read, compared and removed in one hold of the repository's lock. Otherwise it keeps the checkout, without its lock, for another checkin
- What a checkout record has staged is one `stagedState`: the row base, the staged row, and the names of its fields, always copied and saved whole. Results name the fields from the record and never recompute them, since that reads a row that a checkout that died while starting, or a hosted clone, can lack
- A staged row is compared with the row at its `RowBase` only. Whatever moves `RowBase` merges the staged row onto the new one in the same save of the record, or a later checkin would revert the head
- A rebase stages its results and records them before it changes a checkout file; the next checkin, diff, or attach finishes one left pending

### Writes

- Every content write after a local store's first commit goes through `branchWriter`, which owns the retry loop and settles the lock with the write
- A write with no checkout is a `oneShot`: its plan runs at each head, and once before any lock, so a refusal there costs no lock. Once its commit lands the result says so whatever then fails: it has the `Commit`, and a move its new address and a delete its back-links, beside an error that the clone or the index could not follow
- Every write reads its head from the host: each checkout, each checkin attempt, each read of a write staged into a checkout, and each plan of a one-shot write, the one before any lock included, builds on the head of the host's default branch, as `RepoInfo` names it now, brought into the clone by `bringHead` first. For a local store that only reads the branch
- The policy, the schema, and every check of a write come from that head, never from the clone's older one
- A read or write of a document's metadata first asks `rowInPlace` of the head, before it compares anything: a row at another path than `docformat.RowPath` would read as no metadata, and a write would start a second row. Never ask it of a checkout's `RowBase`, which can be older than the move that corrects the row
- A hosted store's write sends its commit from the clone and then settles the clone's branch with `settleWrite`; a local store's commit is already in its host, so its write only moves the branch. No write syncs after it lands
- Besides `ReplaceClone`, which puts another clone in its place, only `syncClone` and `settleWrite` move a hosted clone's branch, each by compare-and-swap under the repository's lock from what it read before its first request to the host; a fetch never moves it. A sync that loses the swap leaves the branch and the sync time
- `InitHosted` refuses all it can before its push: a directory or a file at the root with the store's directory name, in any case, and the name of another store there. A failure after the push says that the store exists, and its fix is to register the repository, never to run the init again
- `InitHosted` in a repository with registered stores works in their clone, under the repository's lock where it reads or writes it, and never deletes that clone. It registers the new store alone

### Host requests and notices

- An operation reaches a repository through one `githost.Host`, which its `reading` holds by address, so that the node id a head read gave serves the lock and the ref update too
- A write makes one `reading` and passes it to every lookup it makes and to whatever writes after a head read; a `nil` reading makes a new one, whose first ref update reads the repository again. A host the reading found unreachable is asked nothing more: a write to that host's store refuses at once, and another store is served from its clone. The result carries the reading's notices, as a read's does
- A discard, and a lock release whose search synced nothing, read no head, so they look the node id up once
- A metadata change reads the head once more than a move does: it prepares its edit at one head and plans it at the next, or a request overtaken by another writer would be dropped as already done
- A sync is of a repository, so an operation asks its host once however many of its stores it covers. A read syncs each hosted repository whose last sync is as old as the least TTL of the stores it covers there, or whose clone's branch lacks this machine's own write, waiting at most `githost.RequestTimeout` for the host's head, and asks a host that could not be reached (`UPSTREAM_ERROR`) nothing more in that read. When that sync, or the fetch of the head's content, fails, it serves the clone, or the commit each store's index was built at, with a `Notice` for each store in its result, which rides on its error with `fault.WithResult` too
- This machine's own write stays in the repository's sync record until a sync that started after it finds the host without it, or the index of every registered store of the repository is built at a commit that holds it, since each store's reads fall back to the commit of its own index. A store never indexed has no such commit, and is not waited for
- A lookup that finds no document, no attachment of one, or no directory to list, builds its fix through `orSync`, which gives the age of the last sync and the sync command of each hosted store it looked in that the read served from its clone because no sync was due. A listing of a path that names a document has no such hint, since its fix is to read the document. A lookup never syncs on a miss: the TTL alone bounds how stale a read may be

### Blobs a clone lacks

- WARNING: give no git command an object that a hosted clone may lack, not even to ask whether it is there: git then fetches it, with no credential, and the tests do not show that. Ask with `lacking` or `heldCommits`, and build a commit with `write-tree --missing-ok`, so that a move or a delete fetches none of the files it moves or removes
- A hosted clone always holds, for each store registered in it, the `config.cue` at its branch in the store's directory, whichever store that names. Whatever moves the branch, or adds a store or corrects its directory, first asks `lackingConfigs`, in the same hold of the repository's lock. A create with metadata, and `kindNow`, read it without asking `lacking`, so they depend on this
- Any other read of content first gives `lacking` the files it will read, under the repository's lock: an index build all that it indexes, and each read after it its own, since a clone can lose what the index was built from
- When a hosted store's clone lacks some, the read returns them to `fetching`, which fetches them in one batch with no lock held and runs the read again. That starts from the head, which can have moved, but for the schema of a back-link, which is read at the commit of the link
- `Doctor` instead asks `repo.lacking` with no lock, `config.cue` at the host's head included, because it reads one fixed commit and only adds objects
- `blob`, `blobSizes`, `objects`, and `source.Blobs` never fetch, so a read that skips the `lacking` step is `STORE_UNREADABLE` in the tests
- A blob that the host does not hold either is `STORE_UNREADABLE` with its own fix: sync the store, which follows a branch rewritten on the host; where the branch still names the blob, have the user restore it there; and only when neither helps, replace the clone with `ReplaceClone`

### Repository identity

- A hosted repository's identity is its host's id of it (`githost.RepoInfo.ID`, GitHub's numeric `id`, never `node_id`), recorded in its registry entry; its address is only where it was last found. The registry holds at most one entry per id and per address, and `byRepo` matches an entry by id, else by address. An entry with no id takes the id of the next `RepoInfo` reply for it
- Another id at a repository's address is `REPO_REPLACED`, from `hostHead`, before any ref is read. A sync then fetches nothing and moves no branch, a read serves the clone or the index's commit with a `Notice` whose cause has that code, and every write, checkout, and checkin refuses with it. Its fix is to ask the user where the repository is now and register that address
- The same id under another owner or name is a move, and the operation goes on. `adoptRepo` moves the entry's address under the Layout lock once the host has replied, then `followEntry` sets the clone's `remote.origin.url` under the repository's lock, and every sync sets it again when it differs from the entry
- A move is recorded once, for every store of the repository. It is reported as a `Notice` with `MovedFrom`, for the store whose sync found it, or in the `SyncOutcome.MovedFrom` of each store named, by reads, syncs, one-shot writes, and a checkout or checkin that succeeds, and in `Registration.MovedFrom` by a `Register`. An attach, and a checkout that fails, record it without reporting it
- No sync or write fetches through GitHub's redirect from the old address, though a write that finds the move sends the rest of its requests there and reports the store as it found it. `Doctor`, which changes nothing, fetches a moved repository through the clone's old origin and that redirect
- `Register` and `InitHosted` always ask the host which repository is at the address. An entry with that id is moved there first, with no new clone, and `Registration.MovedFrom` has the address it had
- `Doctor` reports `REPO_MOVED` and `REPO_REPLACED` and records neither

### Errors and fixes

- An error of `doc/docstore` or a package below it gains a detail through `amend`, and another fix through `withFix`, which copy the coded error. Wrapping it would lose them. Only a coded error has details, so `kept` first gives a failure with no code `UNKNOWN`
- A command in a fix comes from a template of the caller's `Vocabulary`, flags included, and its arguments are `gitlock.Literal` or `gitlock.Placeholder`. Anything that is not constant text of this module is a `Literal`, which quotes it for a POSIX shell, since names in a store are committed by others
- `UPGRADE_REQUIRED` has the running tool upgraded, and says that another tool may have written the state
- A failure to take a lock, record the state version, or open, reset, or write the index goes through `stateErr`, by way of `indexErr` for the index. It is `STATE_UNWRITABLE` by the judgement of the path that `Doctor` uses, or when the failure is itself a refusal by the operating system (permission, or a read-only filesystem), since a sandbox can refuse a write to a path that is judged writable. The text or the SQLite code of the failure never decides it
- A failure to read the state version goes through `judgedStateErr`, the judgement alone, since a version file that alone is refused needs to be made readable
- A failure to write under the agent root goes through `agentErr`, which makes it `AGENT_ROOT_UNWRITABLE` as `stateErr` does for the state directory, with the fix that `Doctor` gives. `orOtherRoot` adds setting another agent root to that fix, only where no checkout exists yet, since another root would not hold it
- An error after a write that is saved goes through `landed`, which gives a failure with no code a fix that never says to repeat the write. A coded one keeps its own fix, so a coded error that can follow a saved write needs a fix that is right there too
- A checkin that could not end its checkout ends its fix with a discard only when the checkout was found to match the commit. Otherwise it may hold a later change, so the fix is another checkin, or, where the commit ended its lock, to copy the change out before the discard and apply it to a new checkout
- The advice for a misnamed file in a checkout never gives it the name of a document that is still there, since the rename would overwrite it. With no document file there, the only file with the store's extension that is not named as an attachment is taken as the document under another name. With several, the advice lists them and leaves the choice to the holder, since a guess would commit another file as the document

### Doctor

- `Doctor` only reads: it takes no lock, migrates nothing, and opens the index only through `docindex.Check`. It judges content from each store's head, never from the index
- For a hosted store that head is the host's current head, and the one thing doctor adds is the git objects for that commit, fetched by id with no ref update and no lock, since objects are addressed by content. On the host it writes only the write probe's unreferenced blob, once for each hosted repository with a store that is not read-only on this machine
- A host that cannot be reached or limits the rate is asked nothing more in the run, and each repository it stops has one result for it. A check that cannot run is a `CHECK_INCOMPLETE` result unless its cause is already a result, so a run with no results means healthy
- It judges each store by its own directory, and says nothing of the rest of the repository. Whether the clone lacks content is told for each store
- It reads and checks a repository once for all its stores: its clone, its paths, and its host. A problem of the repository is one result, given with the first store it concerns, by `repoExam.first`
- It reports a directory in the repositories directory that no registry entry names, unless the registry cannot be read. It lists the directory before it reads the registry again, since an init adds the repository first. The directory may be the only copy of a local store, so its fix leaves deleting it to the user
- A fix names a command only when it would work: what the store refuses the write for comes first in the fix, from `obstacles`. For a store that is read-only on this machine, whose write checks do not run, the fix has the checks run again before the command
- A code that no command fails with is a `Check...` string constant, not a `fault` code
- `undeclared` decides which fields of a row the schema does not declare, both for `MetaUnset`, which clears them, and for `Doctor`, whose `UNDECLARED_FIELD` names that command
- Committed text in a result goes through `shown`, so that every result is valid UTF-8
