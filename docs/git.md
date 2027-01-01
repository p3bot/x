# Git packages

Rules for `git/gitcli` and `git/githost`, and for `doc/docstore` where it uses them. Read them before changing how git is run, a clone or fetch, or the GitHub driver.

- On unix `gitcli` starts each git in its own session, so git and ssh cannot prompt, and kills the whole process group when a run is cancelled or fails. On Windows only git itself is killed
- `githost` reads git's stderr to code a failure; callers never do. `gitcli` sets `LC_ALL=C` so that text is English
- In a partial clone, a git lookup of an object it lacks runs a hidden fetch. `githost` checks for such an id only with `rev-list --missing=print --ignore-missing --no-walk --stdin`, and never relies on `GIT_NO_LAZY_FETCH`, which git before 2.45 ignores
- A fetch of objects by id sets `fetch.negotiationAlgorithm=noop`: told what the clone holds, a host with bitmaps leaves out the blobs asked for
- The GitHub API driver sends the tree of each commit in one request: `base_tree` is the tree of its first parent, and the entries are the paths that differ, a delete with a null id. `diff-tree` gives them, which reads no blob, so a moved or deleted file is never fetched. The host's id for the root tree is checked against git's before the commit is sent
- The GitHub API driver sends a submodule entry, but no path that is not valid UTF-8: a commit that adds, changes, or deletes one is refused before the first upload. A name that a write leaves as it is is not sent, so it stops nothing, and `Doctor` has no check for it
- `githost.OnRateLimitWait`, and `Options.RateLimitWait` in `doc/docstore`, report a wait for a rate limit as it starts, and only one that is slept through. It is not a `Trace` event, as a `Trace` receives finished requests and a CLI may install one only for debugging
