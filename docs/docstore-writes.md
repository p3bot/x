# Docstore: state, locks, checkouts, and writes

The terms used here are defined at the top of [docstore-stores.md](docstore-stores.md).

Read these rules before changing locks, the format of the registry or a state record, how the index file is opened, checkouts, checkins, or any write to a store.

## State and locks

- A store has one directory in its registry entry, and no constant names one. What remembers a commit of a store remembers the directory there too, as a `point`: a checkout record for its base, its row base, and the head of a pending rebase, and the index for the commit it was built at. Only a head of the branch is read by the entry, with `Store.at`. Every read of a commit takes a `point`, so that a commit without its directory does not compile
- State has one format version, the number of steps in `stateMigrations` plus one. No version file is version 1. A change to the registry, a state record, or docindex's `SchemaVersion` adds a step in the same release; a test pins the state and schema versions together. A step names the fields it changes itself, and keeps those it does not know. `Doctor` migrates nothing, so it must read the state of an older version too, as it does with `formerDirs`
- Take locks in the order Layout, then repository: code holding a repository's lock releases it before taking the Layout lock, and neither is held across a host round trip
- One lock guards a repository's clone and sync record and the state of every store in it, so code holding it for one store never takes it for another: the second wait would never end. `lockStore` fails once the store is forgotten, and `withRepo` only once the whole repository is
- On Linux and macOS, never open an index file outside SQLite, not even to probe it: closing any handle drops the locks SQLite holds for the whole process

## Checkouts and checkins

- A claim, a checkout record, or a checkout's files change only under the repository's lock. A record holds the fencing token as soon as the lock is taken and the base commit last, and is removed last, so a process that dies at any step leaves a checkout that `Discard` ends
- A checkin ends its checkout only when the files are still those it read, compared and removed in one hold of the repository's lock. Otherwise it keeps the checkout, without its lock, for another checkin
- What a checkout record has staged is one `stagedState`: the row base, the staged row, and the names of its fields, always copied and saved whole. Results name the fields from the record and never recompute them, since that reads a row that a checkout that died while starting, or a hosted clone, can lack
- A staged row is compared with the row at its `RowBase` only. Whatever moves `RowBase` merges the staged row onto the new one in the same save of the record, or a later checkin would revert the head
- A rebase stages its results and records them before it changes a checkout file; the next checkin, diff, or attach finishes one left pending

## Writes

- Every content write after a local store's first commit goes through `branchWriter`, which owns the retry loop and settles the lock with the write
- A write with no checkout is a `oneShot`: its plan runs at each head, and once before any lock, so a refusal there costs no lock. Once its commit lands the result says so whatever then fails: it has the `Commit`, and a move its new address and a delete its back-links, beside an error that the clone or the index could not follow
- Every write reads its head from the host: each checkout, each checkin attempt, each read of a write staged into a checkout, and each plan of a one-shot write, the one before any lock included, builds on the head of the host's default branch, as `RepoInfo` names it now, brought into the clone by `bringHead` first. For a local store that only reads the branch
- The policy, the schema, and every check of a write come from that head, never from the clone's older one
- A read or write of a document's metadata first asks `rowInPlace` of the head, before it compares anything: a row at another path than `docformat.RowPath` would read as no metadata, and a write would start a second row. Never ask it of a checkout's `RowBase`, which can be older than the move that corrects the row
- A hosted store's write sends its commit from the clone and then settles the clone's branch with `settleWrite`; a local store's commit is already in its host, so its write only moves the branch. No write syncs after it lands
- Besides `ReplaceClone`, which puts another clone in its place, only `syncClone` and `settleWrite` move a hosted clone's branch, each by compare-and-swap under the repository's lock from what it read before its first request to the host; a fetch never moves it. A sync that loses the swap leaves the branch and the sync time
- `InitHosted` refuses all it can before its push: a directory or a file at the root with the store's directory name, in any case, and the name of another store there. A failure after the push says that the store exists, and its fix is to register the repository, never to run the init again
- `InitHosted` in a repository with registered stores works in their clone, under the repository's lock where it reads or writes it, and never deletes that clone. It registers the new store alone
