# Docstore: hosts, clones, and repository identity

The terms used here are defined at the top of [docstore-stores.md](docstore-stores.md).

Read these rules before adding a git command or a read of content, or changing sync, a request to a host, a notice, or how a renamed or replaced repository is handled.

## Host requests and notices

- An operation reaches a repository through one `githost.Host`, which its `reading` holds by address, so that the node id a head read gave serves the lock and the ref update too
- A write makes one `reading` and passes it to every lookup it makes and to whatever writes after a head read; a `nil` reading makes a new one, whose first ref update reads the repository again. A host the reading found unreachable is asked nothing more: a write to that host's store refuses at once, and another store is served from its clone. The result carries the reading's notices, as a read's does
- A discard, and a lock release whose search synced nothing, read no head, so they look the node id up once
- A metadata change reads the head once more than a move does: it prepares its edit at one head and plans it at the next, or a request overtaken by another writer would be dropped as already done
- A sync is of a repository, so an operation asks its host once however many of its stores it covers. A read syncs each hosted repository whose last sync is as old as the least TTL of the stores it covers there, or whose clone's branch lacks this machine's own write, waiting at most `githost.RequestTimeout` for the host's head, and asks a host that could not be reached (`UPSTREAM_ERROR`) nothing more in that read. When that sync, or the fetch of the head's content, fails, it serves the clone, or the commit each store's index was built at, with a `Notice` for each store in its result, which rides on its error with `fault.WithResult` too
- This machine's own write stays in the repository's sync record until a sync that started after it finds the host without it, or the index of every registered store of the repository is built at a commit that holds it, since each store's reads fall back to the commit of its own index. A store never indexed has no such commit, and is not waited for
- A list whose filter has the shape of an id reads, and syncs when due, the stores of every kind. Any other asks nothing of the host of a store of another kind
- A lookup that finds no document, no attachment of one, or no match for the filter of a list, builds its fix through `orSync`, which gives the age of the last sync and the sync command of each hosted store it looked in that the read served from its clone because no sync was due. A list of `<store>:<dir>/` where the directory is a document has no such hint, since its fix is to read the document. A lookup never syncs on a miss: the TTL alone bounds how stale a read may be

## Blobs a clone lacks

- WARNING: give no git command an object that a hosted clone may lack, not even to ask whether it is there: git then fetches it, with no credential, and the tests do not show that. Ask with `lacking` or `heldCommits`, and build a commit with `write-tree --missing-ok`, so that a move or a delete fetches none of the files it moves or removes
- A hosted clone always holds, for each store registered in it, the `config.cue` at its branch in the store's directory, whichever store that names. Whatever moves the branch, or adds a store or corrects its directory, first asks `lackingConfigs`, in the same hold of the repository's lock. A create with metadata, and `kindNow`, read it without asking `lacking`, so they depend on this
- Any other read of content first gives `lacking` the files it will read, under the repository's lock: an index build all that it indexes, and each read after it its own, since a clone can lose what the index was built from
- When a hosted store's clone lacks some, the read returns them to `fetching`, which fetches them in one batch with no lock held and runs the read again. That starts from the head, which can have moved, but for the schema of a back-link, which is read at the commit of the link
- `Doctor` instead asks `repo.lacking` with no lock, `config.cue` at the host's head included, because it reads one fixed commit and only adds objects
- `blob`, `blobSizes`, `objects`, and `source.Blobs` never fetch, so a read that skips the `lacking` step is `STORE_UNREADABLE` in the tests
- A blob that the host does not hold either is `STORE_UNREADABLE` with its own fix: sync the store, which follows a branch rewritten on the host; where the branch still names the blob, have the user restore it there; and only when neither helps, replace the clone with `ReplaceClone`

## Repository identity

- A hosted repository's identity is its host's id of it (`githost.RepoInfo.ID`, GitHub's numeric `id`, never `node_id`), recorded in its registry entry; its address is only where it was last found. The registry holds at most one entry per id and per address, and `byRepo` matches an entry by id, else by address. An entry with no id takes the id of the next `RepoInfo` reply for it
- Another id at a repository's address is `REPO_REPLACED`, from `hostHead`, before any ref is read. A sync then fetches nothing and moves no branch, a read serves the clone or the index's commit with a `Notice` whose cause has that code, and every write, checkout, and checkin refuses with it. Its fix is to ask the user where the repository is now and register that address
- The same id under another owner or name is a move, and the operation goes on. `adoptRepo` moves the entry's address under the Layout lock once the host has replied, then `followEntry` sets the clone's `remote.origin.url` under the repository's lock, and every sync sets it again when it differs from the entry
- A move is recorded once, for every store of the repository. It is reported as a `Notice` with `MovedFrom`, for the store whose sync found it, or in the `SyncOutcome.MovedFrom` of each store named, by reads, syncs, one-shot writes, and a checkout or checkin that succeeds, and in `Registration.MovedFrom` by a `Register`. An attach, and a checkout that fails, record it without reporting it
- No sync or write fetches through GitHub's redirect from the old address, though a write that finds the move sends the rest of its requests there and reports the store as it found it. `Doctor`, which changes nothing, fetches a moved repository through the clone's old origin and that redirect
- `Register` and `InitHosted` always ask the host which repository is at the address. An entry with that id is moved there first, with no new clone, and `Registration.MovedFrom` has the address it had
- `Doctor` reports `REPO_MOVED` and `REPO_REPLACED` and records neither
