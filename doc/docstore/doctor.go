package docstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/docindex"
	"github.com/p3bot/x/doc/internal/access"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// CheckLevel is how much a problem stops.
type CheckLevel string

// The levels of a check result.
const (
	// LevelError is a problem that blocks reading, editing, or saving.
	LevelError   CheckLevel = "error"
	LevelWarning CheckLevel = "warning"
)

// The codes of check results that no command fails with. A result can also have
// the code of an error, such as STORE_UNREADABLE.
const (
	// CheckStoreUnwritable: this user cannot write where a store's repository, or
	// its checkout records, are kept.
	CheckStoreUnwritable = "STORE_UNWRITABLE"
	// CheckBadDirectoryName: a directory has a name that docstore would refuse.
	CheckBadDirectoryName = "BAD_DIRECTORY_NAME"
	// CheckOwnerlessFile: a file is not a document and belongs to none in its store.
	CheckOwnerlessFile = "OWNERLESS_FILE"
	// CheckOwnerlessRow: a metadata row is of no document in its store.
	CheckOwnerlessRow = "OWNERLESS_ROW"
	// CheckNotRegularFile: an entry of a store is a symlink or a submodule, which
	// every read ignores. One in a dot-directory that the store does not use is
	// not reported.
	CheckNotRegularFile = "NOT_REGULAR_FILE"
	// CheckDuplicateID: several documents of one store have one id.
	CheckDuplicateID = "DUPLICATE_ID"
	// CheckInterruptedMove: documents of several stores have one id.
	CheckInterruptedMove = "INTERRUPTED_MOVE"
	// CheckMisplacedAttachment: an attachment is not beside its document.
	CheckMisplacedAttachment = "MISPLACED_ATTACHMENT"
	// CheckMisplacedRow: a metadata row of a document is not where its id puts
	// it, so nothing reads it.
	CheckMisplacedRow = "MISPLACED_ROW"
	// CheckRowMissing: a document with an id has no metadata row.
	CheckRowMissing = "ROW_MISSING"
	// CheckUndeclaredField: a document's metadata holds a value whose field the
	// store's schema does not declare.
	CheckUndeclaredField = "UNDECLARED_FIELD"
	// CheckEqualOrderKeys: documents of one directory share an order key.
	CheckEqualOrderKeys = "EQUAL_ORDER_KEYS"
	// CheckDanglingRelation: a relation names no document of a registered store.
	CheckDanglingRelation = "DANGLING_RELATION"
	// CheckDuplicateAlias: an alias names several documents, or is another
	// document's id.
	CheckDuplicateAlias = "DUPLICATE_ALIAS"
	// CheckOldLock: a lock that no checkout on this machine holds is past
	// Settings.LockAgeWarning.
	CheckOldLock = "OLD_LOCK"
	// CheckOldCheckout: a checkout on this machine is past Settings.LockAgeWarning.
	CheckOldCheckout = "OLD_CHECKOUT"
	// CheckStaleCheckout: a checkout on this machine lost its lock or its claim.
	CheckStaleCheckout = "STALE_CHECKOUT"
	// CheckMissingCheckout: a checkout on this machine has lost its document file,
	// or its config.cue, and still blocks others.
	CheckMissingCheckout = "MISSING_CHECKOUT"
	// CheckIndexCorrupt: the index file is damaged.
	CheckIndexCorrupt = "INDEX_CORRUPT"
	// CheckIndexFilesystem: the index is on a filesystem that it cannot be used on.
	CheckIndexFilesystem = "INDEX_FILESYSTEM"
	// CheckIncomplete: a check could not run, so what it looks for is not known.
	CheckIncomplete = "CHECK_INCOMPLETE"
	// CheckBranchProtected: the host's rules stop a direct push to a hosted
	// store's default branch, which every write makes.
	CheckBranchProtected = "BRANCH_PROTECTED"
	// CheckPublicLocks: anyone can read the locks of a public store whose policy
	// takes them.
	CheckPublicLocks = "PUBLIC_LOCKS"
	// CheckGitSettingIgnored: the global git config sets a proxy or CA that the
	// stores' git and the host's client ignore.
	CheckGitSettingIgnored = "GIT_SETTING_IGNORED"
	// CheckLeftoverClone: a register that did not finish left the directory it
	// cloned into.
	CheckLeftoverClone = "LEFTOVER_CLONE"
	// CheckUnregisteredStore: a repository is kept with the stores', but no
	// registry entry names it.
	CheckUnregisteredStore = "UNREGISTERED_STORE"
	// CheckRepoMoved: the host has a hosted store's repository under another
	// address than the store's entry, as after a rename or a transfer.
	CheckRepoMoved = "REPO_MOVED"
)

// CheckResult is one problem that a check found.
type CheckResult struct {
	Level CheckLevel
	Code  string
	// Subject is the address of the document with the problem. Without one it is
	// the store's address name, alone or with a path or an id after a colon, and
	// it is empty for a problem of the machine.
	Subject string
	Problem string
	// Fix says what to do, and never names a command that the tool lacks.
	Fix string
}

// StoreHealth is the problems of one store.
type StoreHealth struct {
	Store Store
	// Kind is the store's kind, or the zero kind when it could not be read. A fix in
	// a store of another kind than the tool's names no command of the tool on its
	// documents, and points to the tool for the kind.
	Kind    docformat.StoreKind
	Results []CheckResult
}

// Health is what Doctor found. With no results at all, every check ran and found
// nothing.
type Health struct {
	// Machine is the problems of this machine, and those of several stores
	// together.
	Machine []CheckResult
	// Stores is every registered store, by name.
	Stores []StoreHealth
}

// Results returns every result, those of the machine first.
func (h Health) Results() []CheckResult {
	out := append([]CheckResult(nil), h.Machine...)
	for _, st := range h.Stores {
		out = append(out, st.Results...)
	}
	return out
}

// FoldChecks returns UNHEALTHY when any result is an error, and otherwise nil. A
// caller with checks of its own folds them together with Doctor's.
func FoldChecks(results []CheckResult) error {
	failed := 0
	for _, r := range results {
		if r.Level == LevelError {
			failed++
		}
	}
	if failed == 0 {
		return nil
	}
	found := "1 check result is an error"
	if failed > 1 {
		found = fmt.Sprintf("%d check results are errors", failed)
	}
	return CodeUnhealthy.New(found, "follow the fix of each error, then run the checks again")
}

// Doctor checks this machine's state and every registered store, and reports what
// it finds as data. Its only error is the end of ctx.
//
// It only reads: it takes no lock and migrates nothing, so what other commands do
// meanwhile can show in a result. For a hosted store, it fetches the git objects
// of the host's current head by id, with no lock and no ref update. On the host
// it writes only the write probe's unreferenced blob, once for each hosted
// repository with a store that is not read-only on this machine. A store forgotten while it runs is left out.
func (s *Stores) Doctor(ctx context.Context) (Health, error) {
	d := &doctor{stores: s, vocab: s.settings.Vocabulary, unwritable: map[string]bool{}, unreached: map[string]error{}}
	health := d.run(ctx)
	// What a check found once ctx had ended may only be that it had.
	if err := ctx.Err(); err != nil {
		return Health{}, fmt.Errorf("docstore: check health: %w", err)
	}
	return health, nil
}

// doctor is one run of the checks.
type doctor struct {
	stores *Stores
	vocab  Vocabulary
	// ctx is the run's context, so a fix can read the row a checkout staged from.
	ctx context.Context
	// noGit reports that git is unavailable, which is then a result of its own.
	noGit bool
	// exams is the registered stores as they were read, by name.
	exams []*exam
	// docs is the documents of every store that could be read and is not partial,
	// by id. Only these are judged.
	docs map[string][]located
	// unjudgedIDs is the ids of the documents of partial stores, which a relation
	// can name.
	unjudgedIDs map[string]bool
	// unreached is why each host could not be reached or limited the rate, by
	// name. The run asks it nothing more.
	unreached map[string]error
	// unwritable is the paths that already have a result for it.
	unwritable map[string]bool
}

func (d *doctor) run(ctx context.Context) Health {
	d.ctx = ctx
	s := d.stores
	var h Health
	if _, err := s.git.CheckVersion(ctx); err != nil {
		d.noGit = true
		h.Machine = append(h.Machine, fromError("", err))
	}
	version, err := s.stateVersion(ctx)
	if err != nil {
		h.Machine = append(h.Machine, badFile(s.layout.versionFile(), err))
		return h
	}
	reg, regErr := s.readRegistry()
	if regErr != nil {
		h.Machine = append(h.Machine, badFile(s.layout.registryFile(), regErr))
	}
	if version < s.supportedVersion() {
		// A record from before the step that adds directories to it.
		former := *s
		former.formerDirs = map[string]string{}
		for _, st := range reg.stores {
			former.formerDirs[st.Key] = st.Directory
		}
		d.stores = &former
	}
	d.examine(ctx, reg)

	h.Machine = append(h.Machine, d.checkState()...)
	h.Machine = append(h.Machine, d.checkAgentRoot()...)
	if regErr == nil && len(d.exams) == 0 {
		h.Machine = append(h.Machine, d.checkIdentity(ctx, gitcli.Identity{}, "")...)
	}
	h.Machine = append(h.Machine, d.checkIndex(ctx)...)
	h.Machine = append(h.Machine, d.checkGitNetwork(ctx)...)
	h.Machine = append(h.Machine, d.checkRepoDirs(regErr == nil)...)
	h.Machine = append(h.Machine, d.checkMoves()...)
	aliases, storeAliases := d.checkAliases()
	h.Machine = append(h.Machine, aliases...)
	unjudged := 0
	for _, e := range d.exams {
		shared, dirs := d.checkStoreDirs(e)
		h.Machine = append(h.Machine, shared...)
		results, skipped := d.checkStore(ctx, e)
		unjudged += skipped
		results = append(dirs, results...)
		results = append(results, storeAliases[e.st.Key]...)
		h.Stores = append(h.Stores, StoreHealth{Store: e.st, Kind: e.kind, Results: results})
	}
	h.Machine = append(h.Machine, d.unjudgedRelations(unjudged)...)
	return h
}

// fromError is the result, an error, of a check that failed with a coded error.
func fromError(subject string, err error) CheckResult {
	p := fault.Payload(err)
	return CheckResult{Level: LevelError, Code: p.Code, Subject: subject, Problem: p.Message, Fix: p.Fix}
}

// badFile is the result of a state file that cannot be read, or whose content is
// refused by a coded error.
func badFile(file string, err error) CheckResult {
	if _, coded := errors.AsType[codedError](err); coded {
		return fromError("", err)
	}
	return CheckResult{
		Level: LevelError, Code: fault.CodeConfigInvalid.String(),
		Problem: fmt.Sprintf("%s cannot be read: %v", file, err),
		Fix:     "ask the user to make the file at " + file + " readable",
	}
}

// incomplete is the result of a check of what that err stopped, or none when the
// cause is that git is unavailable, which has its own result.
func (d *doctor) incomplete(subject, what string, err error) []CheckResult {
	if d.noGit && hasCode(err, gitcli.CodeGitUnavailable) {
		return nil
	}
	return []CheckResult{{
		Level: LevelWarning, Code: CheckIncomplete, Subject: subject,
		Problem: fmt.Sprintf("%s could not be checked: %v", what, err),
		Fix:     "correct the cause that the problem names, then run the checks again",
	}}
}

// checkState checks the paths that every read writes. Only the lock files that a
// read takes are judged, so one that a forgotten store left is not.
func (d *doctor) checkState() []CheckResult {
	l := d.stores.layout
	files := []string{l.layoutLock()}
	for _, e := range d.exams {
		if file := l.repoLock(e.st.repoKey); !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	files = append(files, l.indexFiles()...)
	var out []CheckResult
	judge := func(p string, err error) {
		if err != nil && !d.unwritable[p] {
			d.unwritable[p] = true
			out = append(out, fromError("", l.errStateUnwritable(p, p, err)))
		}
	}
	for _, file := range files {
		judge(judgeStateFile(file))
	}
	judge(judgeStateDir(l.State))
	return out
}

func (d *doctor) checkAgentRoot() []CheckResult {
	var out []CheckResult
	judged := map[string]bool{}
	for _, dir := range []string{d.stores.layout.copiesRoot(), d.stores.layout.readsRoot()} {
		at := access.Existing(dir)
		err := access.Dir(at)
		if err == nil || judged[at] {
			continue
		}
		judged[at], d.unwritable[at] = true, true
		out = append(out, fromError("", orOtherRoot(d.stores.layout.errAgentRootUnwritable(at, at, err))))
	}
	return out
}

// checkIdentity checks that a commit to store, or to any store when it is empty,
// would have an author.
func (d *doctor) checkIdentity(ctx context.Context, own gitcli.Identity, store string) []CheckResult {
	_, err := d.stores.resolveIdentity(ctx, own, store)
	switch {
	case err == nil:
		return nil
	case hasCode(err, fault.CodeConfigInvalid):
		return []CheckResult{fromError(store, err)}
	}
	return d.incomplete(store, "the commit identity", err)
}

func (d *doctor) checkIndex(ctx context.Context) []CheckResult {
	err := d.stores.checkIndex(ctx, d.stores.layout.indexFile())
	switch {
	case err == nil, errors.Is(err, docindex.ErrUnwritable):
		// checkState reports what cannot be written.
		return nil
	case errors.Is(err, docindex.ErrNewerSchema):
		return []CheckResult{fromError("", errUpgradeIndex(err))}
	case errors.Is(err, docindex.ErrCorrupt):
		return []CheckResult{{
			Level: LevelWarning, Code: CheckIndexCorrupt, Problem: err.Error(),
			Fix: command(d.vocab.Reindex, "rebuild the index of every store"),
		}}
	case errors.Is(err, docindex.ErrFilesystem):
		return []CheckResult{{
			Level: LevelError, Code: CheckIndexFilesystem, Problem: err.Error(),
			Fix: "ask the user to put the state directory " + d.stores.layout.State + " on a local disk",
		}}
	}
	return d.incomplete("", "the document index", err)
}

// examine reads every repository of reg with its stores, and then leaves out the
// stores that were forgotten meanwhile.
func (d *doctor) examine(ctx context.Context, reg registry) {
	repos := map[repoKey]*repoExam{}
	for _, st := range reg.stores {
		r := repos[st.repoKey]
		if r == nil {
			r = &repoExam{reported: map[string]bool{}}
			repos[st.repoKey] = r
		}
		e := &exam{repoExam: r, st: st, settings: reg.settings(st.Key)}
		r.exams, d.exams = append(r.exams, e), append(d.exams, e)
	}
	failed := false
	for _, e := range d.exams {
		if e == e.exams[0] {
			d.read(ctx, e.repoExam)
		}
		failed = failed || e.failed()
	}
	if failed {
		if now, err := d.stores.readRegistry(); err == nil {
			kept := d.exams[:0]
			for _, e := range d.exams {
				if now.has(e.st.Key) {
					kept = append(kept, e)
				}
			}
			d.exams = kept
		}
	}
	d.docs, d.unjudgedIDs = map[string][]located{}, map[string]bool{}
	for _, e := range d.exams {
		if e.view == nil {
			continue
		}
		for _, f := range e.view.docs {
			switch {
			case f.ID == "":
			case e.partial:
				d.unjudgedIDs[f.ID] = true
			default:
				d.docs[f.ID] = append(d.docs[f.ID], located{e, f})
			}
		}
	}
}

// repoExam is one repository as it was read, for every store in it.
type repoExam struct {
	// exams is the registered stores of the repository, by name.
	exams []*exam
	// reported is the results of the repository that a store already has. A problem
	// of the repository is reported once, with the first store it concerns.
	reported map[string]bool
	// headErr is why no commit of the repository could be judged.
	headErr error
	// syncErr is why a hosted repository's sync record could not be read, which
	// fails every read of its stores.
	syncErr error
	// synced is when a hosted repository's clone last synced, or zero for never.
	synced time.Time
	// host is a hosted repository's host, when its head was read there, and atHost
	// what it read.
	host   *githost.Host
	atHost hostState
	// movedTo is the address the host has a hosted repository under, when that is
	// not its entry's, or the zero Repo.
	movedTo Repo
	// hostErr is why the content was judged at the clone's head when the host
	// failed, and failedAt the step that stopped.
	hostErr  error
	failedAt hostStep
	// cloneErr is CLONE_UNWRITABLE when the host's head was read but the clone
	// could not take the head's content, which was then judged at the clone's
	// head.
	cloneErr error
	// hostLost is why the host stopped answering after it gave the head, which
	// stops every later check that asks it.
	hostLost error
}

// first reports whether no store has the result named what of the repository yet,
// and takes it for the caller's.
func (r *repoExam) first(what string) bool {
	taken := r.reported[what]
	r.reported[what] = true
	return !taken
}

// exam is one registered store as it was read.
type exam struct {
	*repoExam
	st       Store
	settings StoreSettings
	// kind is the store's kind, or the zero kind when it was not read.
	kind docformat.StoreKind
	// partial reports that the clone lacks some of the store's content at the head
	// judged, so that its documents are not judged.
	partial bool
	// lostConfig is why nothing of the store can be read at that head, or nil.
	lostConfig error
	// view is nil when the store's documents were not read, or cannot be told apart
	// because its kind cannot be read.
	view *view
	// irregular is the entries that are not regular files, which are in no other
	// part of the view, and need no kind to be told.
	irregular []treeFile
	// unread is why the content was not read, which is headErr when that is why, or
	// nil when git is unavailable or the kind is why.
	unread error
	// configErr is STORE_CONFIG_MISSING or STORE_CONFIG_INVALID, or nil.
	configErr error
	checkouts []foundCheckout
	// records is why checkout records, or claims, could not be read.
	records []error
	// locks is the store's locks, when they were listed.
	locks    []lockInfo
	locksErr error
}

func (e *exam) failed() bool {
	return e.unread != nil || e.hostErr != nil || e.cloneErr != nil || e.locksErr != nil || len(e.records) > 0
}

// read reads a repository and each of its stores once. The checkouts come before
// the locks, so that a checkout that starts meanwhile is never one that has no
// lock.
func (d *doctor) read(ctx context.Context, r *repoExam) {
	s, lead := d.stores, r.exams[0]
	recs := make([][]record, len(r.exams))
	for i, e := range r.exams {
		recs[i], e.records = s.readRecords(e.st.Key)
	}
	if lead.st.hosted() {
		var rec syncRecord
		rec, r.syncErr = s.readSync(lead.st.repoKey)
		r.synced = rec.Synced
	}
	var head string
	if !d.noGit {
		head, r.headErr = d.head(ctx, lead)
	}
	for i, e := range r.exams {
		listed := false
		if e.unread = cmp.Or(r.headErr, e.lostConfig); r.headErr == nil && !d.noGit {
			if e.unread == nil {
				e.unread = d.readView(ctx, e, e.st.at(head))
			}
			// Without a head, git may have found another repository in the
			// directories above, whose locks say nothing of this store's.
			listed = d.readLocks(ctx, e, recs[i])
		}
		for _, rec := range recs[i] {
			e.judge(s, rec, listed)
		}
	}
}

// head returns the commit whose content is judged in the repository of e.
func (d *doctor) head(ctx context.Context, e *exam) (string, error) {
	if e.st.hosted() {
		return d.hostedHead(ctx, e)
	}
	head, err := d.stores.repo(e.st).head(ctx)
	if err != nil {
		return "", fmt.Errorf("store %s: %w", e.st.AddressName, err)
	}
	return head, nil
}

// checkStore returns the results of one store, and how many of its relations
// could not be judged.
func (d *doctor) checkStore(ctx context.Context, e *exam) (out []CheckResult, unjudged int) {
	name := e.st.AddressName
	if !e.settings.readOnly() {
		out = append(out, d.checkIdentity(ctx, e.settings.Identity, name)...)
	}
	out = append(out, d.checkHost(ctx, e)...)
	out = append(out, d.checkCloneFetch(e)...)
	if e.hostLost != nil && e.first("lost") {
		out = append(out, CheckResult{
			Level: LevelWarning, Code: CheckIncomplete, Subject: name,
			Problem: fmt.Sprintf("the checks that ask the store's host after its head was read could not all run: %v", e.hostLost),
			Fix:     "correct the cause that the problem names, then run the checks again",
		})
	}
	switch {
	case e.headErr != nil && !e.first("unread"):
	case hasCode(e.unread, CodeStoreUnreadable):
		out = append(out, fromError(name, e.unread))
	case e.unread != nil:
		out = append(out, d.incomplete(name, "the store's documents", e.unread)...)
	}
	if e.configErr != nil {
		out = append(out, d.badConfig(e))
	}
	if e.kind.Name != "" {
		if err := d.stores.refuseMismatch(e.st, e.kind); err != nil {
			out = append(out, fromError(name, err))
		}
	}
	if !e.partial {
		out = append(out, d.checkIrregular(e)...)
	}
	if e.view != nil {
		// It judges paths alone, so a clone that lacks content does not stop it.
		out = append(out, d.checkMisplacedRows(e)...)
	}
	if e.view != nil && !e.partial {
		out = append(out, d.checkFiles(e)...)
		out = append(out, d.checkOwnerlessRows(e)...)
		out = append(out, d.checkNames(e)...)
		out = append(out, d.checkRows(e)...)
		out = append(out, d.checkUndeclared(e)...)
		out = append(out, d.checkOrder(e)...)
		dangling, skipped := d.checkRelations(e)
		out, unjudged = append(out, dangling...), skipped
	}
	if e.syncErr != nil && e.first("sync record") {
		r := badFile(d.stores.layout.syncFile(e.st.repoKey), e.syncErr)
		r.Subject = name
		out = append(out, r)
	}
	for _, err := range e.records {
		out = append(out, d.incomplete(name, "a checkout on this machine", err)...)
	}
	// A store that cannot be read is already a result.
	if e.locksErr != nil && e.unread == nil {
		out = append(out, d.incomplete(name, "the store's locks", e.locksErr)...)
	}
	out = append(out, d.checkLocks(e)...)
	out = append(out, d.checkCheckouts(e)...)
	return out, unjudged
}

func (d *doctor) badConfig(e *exam) CheckResult {
	r := fromError(e.st.AddressName, e.configErr)
	// Only the fix of an invalid config is a checkin, which a config checkout here or
	// a refused write stops.
	invalid := hasCode(e.configErr, CodeStoreConfigInvalid)
	if c := e.holder("", docformat.ConfigFile); c != nil && invalid {
		file := d.checkoutFile(e, c.rec)
		todo := []string{"correct that copy", command(d.vocab.Checkin, "check it in", arg(file))}
		if c.rec.Base == "" {
			todo = []string{command(d.vocab.Discard, "discard it", arg(file)), r.Fix}
		}
		r.Fix = ifHeld(e.subject(docformat.ConfigFile), file, steps(todo...))
	}
	if e.settings.readOnly() {
		r.Level = LevelWarning
	}
	if invalid {
		r.Fix = steps(append(d.obstacles(e, ""), r.Fix)...)
	}
	return r
}

// obstacles returns what must change before a command can write the document at
// file, or the store itself when file is empty.
func (d *doctor) obstacles(e *exam, file string) []string {
	var out []string
	if e.settings.readOnly() {
		// The checks of whether a write can work did not run, so what else stops
		// the command is not known.
		out = append(out, d.vocab.readOnlyMachineFix(e.st.AddressName),
			"run the checks again and settle what stops a write, which they do not look for while the store is read-only here")
	}
	switch {
	case file == "":
	case e.configErr != nil:
		out = append(out, "correct the store's config.cue, as its own result says")
	case e.view != nil:
		if _, err := d.stores.writable(*e.view.cfg, file, file); hasCode(err, CodeReadOnly) {
			out = append(out, "ask the user to change the store's policy, which makes "+e.subject(file)+" read-only")
		}
	}
	return out
}

// foreign reports a store known to be of another kind than the tool's own, which
// one whose kind cannot be read is not.
func (d *doctor) foreign(e *exam) bool { return e.kind.Name != "" && d.stores.foreign(e.kind) }

// onDocuments is fix, which names commands of the running tool on the documents of
// a store, as it is for a store whose documents the tool may not serve. The checks
// of the tool for another kind have the commands of that tool.
func (d *doctor) onDocuments(e *exam, fix string) string {
	switch {
	case d.foreign(e):
		return "run the checks of " + d.vocab.toolFor(e.kind.Name) + ", which give the exact commands"
	case d.stores.refuseMismatch(e.st, e.kind) != nil:
		return steps(d.stores.mismatchFix(e.st), fix)
	}
	return fix
}

// steps joins what to do, in order.
func steps(parts ...string) string { return strings.Join(parts, ", then ") }
