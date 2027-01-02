# Docstore: errors, fixes, and Doctor

The terms used here are defined at the top of [docstore-stores.md](docstore-stores.md).

Read these rules before adding an error, wording a fix, or changing `Doctor`.

## Errors and fixes

- An error of `doc/docstore` or a package below it gains a detail through `amend`, and another fix through `withFix`, which copy the coded error. Wrapping it would lose them. Only a coded error has details, so `kept` first gives a failure with no code `UNKNOWN`
- A command in a fix comes from a template of the caller's `Vocabulary`, flags included, and its arguments are `gitlock.Literal` or `gitlock.Placeholder`. Anything that is not constant text of this module is a `Literal`, which quotes it for a POSIX shell, since names in a store are committed by others
- A directory that a fix has listed ends in `/`, since without it the filter also matches longer names. The `NOT_FOUND` of a filter with a store says the one level that was looked at, and its fix also gives the last name alone as a filter, which looks at any depth, unless that would read as an address, a path, or a flag
- A document that was never checked in is one error, `errNeverCheckedIn`, for every read of content and for a list. Its fix is `checkedOutFix`, since another session may hold the checkout
- `UPGRADE_REQUIRED` has the running tool upgraded, and says that another tool may have written the state
- A failure to take a lock, record the state version, or open, reset, or write the index goes through `stateErr`, by way of `indexErr` for the index. It is `STATE_UNWRITABLE` by the judgement of the path that `Doctor` uses, or when the failure is itself a refusal by the operating system (permission, or a read-only filesystem), since a sandbox can refuse a write to a path that is judged writable. The text or the SQLite code of the failure never decides it
- A failure to read the state version goes through `judgedStateErr`, the judgement alone, since a version file that alone is refused needs to be made readable
- A failure to write under the agent root goes through `agentErr`, which makes it `AGENT_ROOT_UNWRITABLE` as `stateErr` does for the state directory, with the fix that `Doctor` gives. `orOtherRoot` adds setting another agent root to that fix, only where no checkout exists yet, since another root would not hold it
- An error after a write that is saved goes through `landed`, which gives a failure with no code a fix that never says to repeat the write. A coded one keeps its own fix, so a coded error that can follow a saved write needs a fix that is right there too
- A checkin that could not end its checkout ends its fix with a discard only when the checkout was found to match the commit. Otherwise it may hold a later change, so the fix is another checkin, or, where the commit ended its lock, to copy the change out before the discard and apply it to a new checkout
- The advice for a misnamed file in a checkout never gives it the name of a document that is still there, since the rename would overwrite it. With no document file there, the only file with the store's extension that is not named as an attachment is taken as the document under another name. With several, the advice lists them and leaves the choice to the holder, since a guess would commit another file as the document

## Doctor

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

More on `Doctor`: its kinds in [docstore-stores.md](docstore-stores.md#kinds), old state versions in [docstore-writes.md](docstore-writes.md#state-and-locks), and content a clone lacks and moved repositories in [docstore-hosts.md](docstore-hosts.md#blobs-a-clone-lacks).
