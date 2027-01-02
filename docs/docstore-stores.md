# Docstore: kinds, registry, and finding stores

Rules for what a store is, what this machine records of it, and how it is found. Read them before changing kinds, the registry, registration, init, forget, settings, or lookup.

These rules, and those in the other `docs/docstore-*.md` files, are for `doc/docstore` unless they name another package. They use these terms:

- A store is a repository and a directory at its root
- A hosted store is one in a GitHub repository, held here as a blobless clone; a local store's repository is its own host
- "The repository's lock" is the lock file of the repository that holds the store

## Kinds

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

## Repositories and stores

- There is one default Layout, `docstore`, that every tool shares. No error or fix may assume that the running tool is the only one that uses the state
- What is kept on a machine belongs to one of two things, and is recorded once. A repository (`repoKey`) has its backend, address, and host id, the clone, the lock file, and the sync record with this machine's last write. A store (`Store.Key`) has its name, alias, directory, and settings, its checkouts, its files copied out for reading, and its partition of the index. The two keys have different types, so that a path or a lock of one is never made from the key of the other
- The registry holds repositories, each with its stores inside. A local repository has one store, and there is at most one entry for a hosted repository. `Store.Backend` and `Store.Repo` are copies made by `newRegistry`, so change them only with `relocated`
- A hosted repository can hold several stores. Two of them never have one name, which no alias allows, since their locks would mix: registration, `InitHosted`, and `registryOf` each refuse it
- `Forget` removes what belongs to the store. The repository's entry, clone, and sync record go only with its last registered store
- `ReplaceClone` is the repair of a hosted clone that is damaged or gone, and no fix has a store forgotten for that. It keeps the registry entries, settings, aliases, and checkouts, and swaps the new clone in under the repository's lock only once it holds what every checkout there was made from: its commits, files, and rows, which a checkin reads without asking `lacking`. Where the host no longer holds one, it refuses with `CHECKED_OUT` and changes nothing. A discard must therefore work with no readable clone
- A store's settings on this machine are in its registry entry and hold for every tool. They come before `Settings`, which are one tool's for the whole machine, and `Options.OverrideSyncTTL` comes before both and is never saved. Read them with `registry.settings`, which gives none for a store that is not registered
- A lock on the host is `refs/locks/<store>/<id>`, with the store's own name and never its alias. `gitlock` takes that name as its `Namespace`, and shows a store no lock but its own. Only a config checkin that changes the driver looks at the locks of the whole repository, with `Locks.Count`, and its fix never says to release one

## Finding and holding stores

- `findConfigs` is the one search for stores: each regular `config.cue` in a directory at the root of a commit, and nothing deeper. It fetches those files and no other blob. A registration, an init, and a sync that a caller asks for use it
- A `config.cue` with the format is a store, or a broken one when the rest is not valid. One that parses without the format is another program's, and is never mentioned. One that does not parse may be a broken store
- A directory holds a registered store when its `config.cue` declares the store's name, or no name that can be read. `Stores.config` checks that, so every operation on content reads the config of its commit first. Otherwise the store is `STORE_CONFIG_MISSING` (`notHeld`), and nothing there is served, changed, or judged as its own. A discard, a release of a lock by id, a forget, and the alias and settings still work
- The fix of a hosted store that is not held is to register the repository again. That of a local store is to restore it with git, and never names a registration or a forget. When a registration finds the store in no directory, its fix has the user say whether it was removed, and names no registration
- A list takes one filter. With a colon it is an address whose last name can be partial, in the one store named. With the shape of an id it is looked up as one in the stores of every kind, as `Get` does but for aliases, and only when nothing has the id is it text. Text is matched in the names, aliases, and paths of stores of the tool's kind alone, whatever the lookup of an id covered
- `docindex` matches, orders, and pages a list, since a single match, the total, and the cursor depend on every result. `docstore` chooses the stores, and gives it the names it lacks, which a cursor is bound to
- A filter that matches nothing is `NOT_FOUND`, from `docindex.ErrNoMatch`. A list with no entries is only one of stores that hold no document, so an empty page is never read as no match
- A lookup by id, alias, or fragment, and a list or search that names no store, set a store with a fault of its own (`ownFault`) apart, and answer from the others. A list, a search, and a match by fragment then have a `Notice` with `LeftOut` for it, unless it is gone from its directory and was last indexed as another kind. When no other store has the document or a match for the filter, or none is left to list or search, the error is that of the store set apart, never `NOT_FOUND`. An operation that must know every store, such as adding a document alias, fails instead
- A lookup or a list that reads the index more than once answers through `session.still`, which runs it again when any store it covered moved, one that it found nothing in too: an id that is new there comes before a name found elsewhere
- `Register` gives each store its own outcome, and fails only for what stopped them all. It changes the registry once, through `enter` for a repository with an entry, which holds the Layout lock and then the repository's: only the head that the clone is at is judged, so that a registration that read an older head never undoes a correction
- A registration corrects a directory only when the recorded one does not hold the store and exactly one other has its name. It never moves an entry to a copy
- `Sync` names the stores that are not registered, and registers none. A read says nothing of them
