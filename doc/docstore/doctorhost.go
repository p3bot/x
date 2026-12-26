package docstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
	"github.com/p3bot/x/doc/internal/access"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/githost"
)

// leftoverCloneAge is the age past which a directory that Register cloned into
// is no longer one that a register still running may be using.
const leftoverCloneAge = 24 * time.Hour

// hostedHead returns the commit whose content Doctor judges in a hosted store:
// the head of its host's default branch, or the clone's head when the host
// fails or the clone cannot take the head's content. Doctor adds only objects
// to the clone, by id, with no lock: it reads one fixed commit, and objects are
// addressed by content.
func (d *doctor) hostedHead(ctx context.Context, e *exam) (string, error) {
	head, missed, err := d.reachHead(ctx, e)
	if err != nil || !missed {
		return head, err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	st, r := e.st, d.stores.repo(e.st)
	if head, err = r.head(ctx); err != nil {
		return "", fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	files, err := judgedFiles(ctx, r, head)
	if err != nil {
		return "", fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	lacked, err := r.lacking(ctx, files)
	if err != nil {
		return "", fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	if slices.ContainsFunc(lacked, func(f treeFile) bool { return f.path == docformat.ConfigFile }) {
		return "", fmt.Errorf("store %s: its clone lacks config.cue at its head %s", st.AddressName, head)
	}
	e.partial = len(lacked) > 0
	return head, nil
}

// hostStep is what a hosted store's exam stopped at, when its content was
// judged at its clone's head.
type hostStep int

const (
	// stepHead: the host could not give its head.
	stepHead hostStep = iota
	// stepFetch: the head's content could not be fetched into the clone.
	stepFetch
	// stepSkipped: the host was not asked, as it failed earlier in the run.
	stepSkipped
)

// reachHead reads the head of a hosted store's default branch from its host, and
// gives the clone the commit, its config.cue, and its rows, in one fetch each.
// missed reports that it did not, and records why: e.hostErr when the host
// could not give the head or its content, or e.cloneErr when the clone could not
// take that content. err is a failure to read the clone.
func (d *doctor) reachHead(ctx context.Context, e *exam) (head string, missed bool, err error) {
	s, st := d.stores, e.st
	r := s.repo(st)
	if cause, ok := d.unreached[st.Repo.Host]; ok {
		e.failedAt, e.hostErr = stepSkipped, cause
		return "", true, nil
	}
	host, err := s.hostedRepo(ctx, st)
	if err != nil {
		e.failedAt, e.hostErr = stepHead, err
		return "", true, nil
	}
	at, err := s.hostHead(ctx, st, host, s.headWait)
	if err != nil {
		d.markHost(st, err)
		e.failedAt, e.hostErr = stepHead, err
		return "", true, nil
	}
	// The checks that follow ask the host about the repository where it is now.
	if at.moved(st) {
		e.movedTo = at.repo
		if host, err = s.gitHubRepo(ctx, at.repo); err != nil {
			e.failedAt, e.hostErr = stepHead, err
			return "", true, nil
		}
	}
	fetchFailed := func(err error) {
		if hasCode(err, githost.CodeCloneUnwritable) {
			// The host answered, so its own checks still run.
			e.cloneErr, e.host, e.atHost = err, host, at
			return
		}
		d.markHost(st, err)
		e.failedAt, e.hostErr = stepFetch, err
	}
	held, err := r.heldCommits(ctx, at.head)
	if err != nil {
		return "", false, fmt.Errorf("store %s: %w", st.AddressName, err)
	}
	if !held[at.head] {
		if err := host.FetchCommits(ctx, r.dir, []string{at.head}); err != nil {
			fetchFailed(s.hostError(st, err))
			return "", true, nil
		}
	}
	err = s.fetching(ctx, nil, func() (lack, error) {
		files, err := judgedFiles(ctx, r, at.head)
		if err == nil {
			files, err = r.lacking(ctx, files)
		}
		return lack{st: st, files: files}, err
	})
	if failed, ok := errors.AsType[*fetchError](err); ok {
		fetchFailed(failed.err)
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	e.host, e.atHost = host, at
	return at.head, false, nil
}

// judgedFiles returns the files at head whose content Doctor reads: config.cue,
// and the row of each document.
func judgedFiles(ctx context.Context, r repo, head string) ([]treeFile, error) {
	t, err := r.tree(ctx, head)
	if err != nil {
		return nil, err
	}
	rows, err := rowFiles(t)
	if err != nil {
		return nil, err
	}
	var files []treeFile
	if config, held := t[docformat.ConfigFile]; held {
		files = append(files, config)
	}
	for _, f := range rows {
		files = append(files, f)
	}
	return files, nil
}

// hostIncomplete reports whether err from a host stops a check without being a
// problem of the store: the host could not be reached, it limited the rate, or
// the cause is not known.
func hostIncomplete(err error) bool {
	switch fault.Payload(err).Code {
	case fault.CodeUpstreamError.String(), fault.CodeRateLimited.String(), fault.CodeUnknown.String():
		return true
	}
	return false
}

// unreachable reports whether err says that a host cannot answer any request
// for a while: it cannot be reached, or it limited the rate.
func unreachable(err error) bool {
	return hasCode(err, fault.CodeUpstreamError) || hasCode(err, fault.CodeRateLimited)
}

// markHost records the host of a hosted store as unreached when err says so.
// The first cause stays.
func (d *doctor) markHost(st Store, err error) {
	if _, ok := d.unreached[st.Repo.Host]; !ok && st.hosted() && unreachable(err) {
		d.unreached[st.Repo.Host] = err
	}
}

// lose reports whether err stops every later check that asks a hosted store's
// host, and records it as the store's one cause when it does.
func (d *doctor) lose(e *exam, err error) bool {
	if !e.st.hosted() || !unreachable(err) {
		return false
	}
	d.markHost(e.st, err)
	if e.hostLost == nil {
		e.hostLost = err
	}
	return true
}

// lost reports whether a hosted store's host is asked nothing more in this run.
func (d *doctor) lost(e *exam) bool {
	if cause, ok := d.unreached[e.st.Repo.Host]; ok && e.st.hosted() && e.hostLost == nil {
		e.hostLost = cause
	}
	return e.hostLost != nil
}

// checkHost checks what a hosted store's host allows: that the token can write,
// that branch rules allow a direct push, and that a public store's locks show
// nothing, and reports a repository that moved. A host that failed is one
// result, which stops the rest.
func (d *doctor) checkHost(ctx context.Context, e *exam) []CheckResult {
	out := d.checkMoved(e)
	if e.hostErr != nil {
		return append(out, d.hostFailed(e))
	}
	if e.host == nil {
		return out
	}
	if !e.settings.ReadOnly && !d.lost(e) {
		out = append(out, d.checkWrites(ctx, e)...)
	}
	return append(out, d.checkPublic(e)...)
}

// checkMoved reports a hosted store whose repository the host has under another
// address than its entry's. Doctor changes nothing, so the entry keeps the old
// one until a sync.
func (d *doctor) checkMoved(e *exam) []CheckResult {
	if e.movedTo == (Repo{}) {
		return nil
	}
	name := e.st.AddressName
	return []CheckResult{{
		Level: LevelWarning, Code: CheckRepoMoved, Subject: name,
		Problem: fmt.Sprintf("the repository of store %s was renamed or transferred from %s to %s, which the store's entry does not record yet",
			name, e.st.Repo, e.movedTo),
		Fix: "nothing is needed: the store's next sync records the new address, and to record it now, " +
			d.stores.settings.Vocabulary.syncFix(e.st),
	}}
}

// hostFailed is the result of a head that the host could not give, or whose
// content it could not give. The store's content was then judged at its clone's
// head.
func (d *doctor) hostFailed(e *exam) CheckResult {
	name := e.st.AddressName
	if !hostIncomplete(e.hostErr) {
		return fromError(name, e.hostErr)
	}
	judged := e.judgedAtClone()
	synced := "the clone has never been synced"
	if !e.synced.IsZero() {
		synced = "the clone last synced at " + e.synced.Local().Format(time.RFC3339)
	}
	repo := e.st.Repo.String()
	var failed string
	switch e.failedAt {
	case stepHead:
		failed = repo + " could not give the head of its default branch"
	case stepFetch:
		failed = "the content of the head of " + repo + " could not be fetched into the clone"
	case stepSkipped:
		failed = e.st.Repo.Host + " was not asked for the head of " + repo + ", as it could not be reached earlier in this run"
	}
	return CheckResult{
		Level: LevelWarning, Code: CheckIncomplete, Subject: name,
		Problem: fmt.Sprintf("%s, %s, and %s: %v", failed, judged, synced, e.hostErr),
		Fix:     "correct the cause that the problem names, then run the checks again",
	}
}

// checkWrites checks that the host takes a write to the store's branch: the
// token can write, and no branch rule stops a direct push.
func (d *doctor) checkWrites(ctx context.Context, e *exam) []CheckResult {
	s, st, name := d.stores, e.st, e.st.AddressName
	if _, err := e.host.ProbeWrite(ctx); err != nil {
		if err = s.hostError(st, err); d.lose(e, err) {
			return nil
		}
		return d.writeRefused(e, err)
	}
	branch := strings.TrimPrefix(e.atHost.ref, "refs/heads/")
	what := "whether the branch rules of " + st.Repo.String() + " allow a direct push to " + branch
	rule, err := e.host.PushRule(ctx, e.atHost.ref)
	switch {
	case err != nil:
		if err = s.hostError(st, err); d.lose(e, err) {
			return nil
		}
		if hostIncomplete(err) {
			return d.incomplete(name, what, err)
		}
		return []CheckResult{fromError(name, err)}
	case rule.Verdict() == githost.VerdictBlocked:
		return []CheckResult{{
			Level: LevelError, Code: CheckBranchProtected, Subject: name,
			Problem: fmt.Sprintf("the default branch %s of %s takes no direct push, which every write to the store makes: %s",
				shown(branch), st.Repo, shown(rule.Reason())),
			Fix: "ask the user to allow a direct push to the branch " + shown(branch) + " of " + st.Repo.String(),
		}}
	case rule.Verdict() == githost.VerdictUnknown:
		return d.incomplete(name, what, errors.New(shown(rule.Reason())))
	}
	return nil
}

// writeRefused is the result of a write probe that failed.
func (d *doctor) writeRefused(e *exam, err error) []CheckResult {
	name, repo := e.st.AddressName, e.st.Repo.String()
	switch {
	case hostIncomplete(err):
		return d.incomplete(name, "whether the token can write to "+repo, err)
	case hasCode(err, fault.CodePermissionDenied):
		return []CheckResult{{
			Level: LevelError, Code: fault.CodePermissionDenied.String(), Subject: name,
			Problem: fmt.Sprintf("the token cannot write to %s, which every write to the store needs: %s", repo, fault.Payload(err).Message),
			Fix: "ask the user for a token that can write to " + repo + ", or, if the user only reads the store, " +
				d.vocab.readOnlyHereFix(name),
		}}
	}
	return []CheckResult{fromError(name, err)}
}

// checkTreeNames reports each name that the store's driver cannot send in a tree
// that a write uploads: the root and .docstore/ for every write, and a directory
// below it for a write there. A store that is read-only on this machine takes no
// write from it, so none is reported.
func (d *doctor) checkTreeNames(e *exam) []CheckResult {
	if e.view == nil || e.settings.ReadOnly {
		return nil
	}
	out := make([]CheckResult, 0, len(e.view.unsendable))
	for _, p := range e.view.unsendable {
		stops, writes := "every write to the store", "writes to the store"
		if dir := path.Dir(p); dir != "." && dir != docformat.StoreDir {
			stops = "every write under " + shown(dir+"/")
			writes = "writes under " + shown(dir+"/")
		}
		out = append(out, CheckResult{
			Level: LevelError, Code: CheckTreeUnsendable, Subject: e.subject(p),
			Problem: fmt.Sprintf("the name of %s is not valid UTF-8, which the GitHub API cannot carry, so %s fails", shown(p), stops),
			Fix: writes + " cannot be made through the GitHub API driver while the entry has that name: ask the user to rename it with git, " +
				"or to wait for a version of this tool with the git transport driver, which can carry it",
		})
	}
	return out
}

// unsendable reports whether a commit of the written paths uploads a tree that
// holds a name the store's driver cannot send.
func (e *exam) unsendable(written []string) bool {
	if e.view == nil {
		return false
	}
	return slices.ContainsFunc(e.view.unsendable, func(p string) bool {
		return slices.ContainsFunc(written, func(w string) bool {
			dir := path.Dir(p)
			return dir == "." || strings.HasPrefix(docformat.StoreDir+"/"+w, dir+"/")
		})
	})
}

// writtenRow is the row that a write to the document with id commits. A document
// with none yet gets one whose place below the rows' directory is not known.
func writtenRow(id string) string {
	if row, err := docformat.RowPath(id); err == nil {
		return row
	}
	return docformat.MetaDir + "/<id>.cue"
}

// headPath is where a checkin of the checkout writes its document: where the head
// has it, as tree.document finds it, or the checkout's own path when the head has
// none with its id or was not read.
func (e *exam) headPath(rec record) string {
	if e.view == nil {
		return rec.Path
	}
	docs := e.view.byID(rec.ID)
	if len(docs) == 0 || slices.ContainsFunc(docs, func(f viewFile) bool { return f.path == rec.Path }) {
		return rec.Path
	}
	return docs[0].path
}

// checkinWrites is what a checkin of the checkout may commit.
func (e *exam) checkinWrites(rec record) []string {
	out := []string{e.headPath(rec)}
	if rec.StagedRow != "" || rec.Kind == kindNew || rec.Kind == kindUnregistered {
		out = append(out, writtenRow(rec.ID))
	}
	return out
}

// heldWrites is what a checkin of the live checkout that holds the document f may
// commit, or nothing when there is none that finished starting.
func (e *exam) heldWrites(f viewFile) []string {
	if c := e.holder(f.ID, f.path); c != nil && c.rec.Base != "" {
		return e.checkinWrites(c.rec)
	}
	return nil
}

// metaWrites is what a metadata change of the document f may commit. In a
// checkout the change is only staged, and its checkin commits the text too.
func (e *exam) metaWrites(f viewFile) []string {
	return append([]string{writtenRow(f.ID)}, e.heldWrites(f)...)
}

// allWrites is what a move or a delete of the document f may commit.
func (e *exam) allWrites(f viewFile) []string {
	out := []string{f.path, writtenRow(f.ID)}
	for _, o := range e.view.files {
		if o.Class == docformat.ClassAttachment && o.ID == f.ID {
			out = append(out, o.path)
		}
	}
	return out
}

// checkPublic warns of a public store whose policy takes locks, whose refs
// anyone can read.
func (d *doctor) checkPublic(e *exam) []CheckResult {
	if e.atHost.info.Visibility != githost.VisibilityPublic || e.view == nil || e.view.cfg == nil || !exclusiveAnywhere(e.view.cfg.Policies) {
		return nil
	}
	return []CheckResult{warning(CheckPublicLocks, e.st.AddressName,
		fmt.Sprintf("%s is public, and the store's policy makes documents exclusive, so anyone can read its locks, which name the holder's host and the document being edited", e.st.Repo),
		steps(append(d.obstacles(e, "", docformat.ConfigFile), d.vocab.optimisticFix(e.st.AddressName))...))}
}

// exclusiveAnywhere reports whether the policies resolve any directory to
// exclusive. A directory that no path names has the default.
func exclusiveAnywhere(p docformat.Policies) bool {
	if p.Default == "" || p.Default == docformat.PolicyExclusive {
		return true
	}
	for _, policy := range p.Paths {
		if policy == docformat.PolicyExclusive {
			return true
		}
	}
	return false
}

// checkGitNetwork warns of each proxy or CA setting that the user's global git
// config applies to a URL a hosted store reaches, where git would then differ
// from the stores' git and the host's client, which ignore that config.
func (d *doctor) checkGitNetwork(ctx context.Context) []CheckResult {
	const what = "the proxy and CA settings of the global git config"
	var urls []string
	for _, e := range d.exams {
		if e.st.Backend != BackendGitHub {
			continue
		}
		reached, err := d.stores.gitHub.URLs(e.st.Repo.Owner, e.st.Repo.Name)
		if err != nil {
			return d.incomplete("", what, err)
		}
		urls = append(urls, reached...)
	}
	slices.Sort(urls)
	urls = slices.Compact(urls)
	var found []*ignored
	for _, raw := range urls {
		target, err := url.Parse(raw)
		if err != nil {
			return d.incomplete("", what, err)
		}
		entries, err := d.stores.git.GlobalHTTPSettings(ctx, raw)
		if err != nil {
			return d.incomplete("", what, err)
		}
		for _, entry := range entries {
			kind, ok := differs(entry, target, d.stores.gitHub.Env)
			if !ok {
				continue
			}
			i := slices.IndexFunc(found, func(g *ignored) bool { return g.entry == entry && g.kind == kind })
			if i < 0 {
				found = append(found, &ignored{entry: entry, kind: kind})
				i = len(found) - 1
			}
			if host := target.Hostname(); !slices.Contains(found[i].hosts, host) {
				found[i].hosts = append(found[i].hosts, host)
			}
		}
	}
	out := make([]CheckResult, 0, len(found))
	for _, g := range found {
		out = append(out, g.result())
	}
	return out
}

// ignoredKind is how a git setting differs from what the stores use.
type ignoredKind int

const (
	// ignoredProxy: git uses a proxy that the stores do not.
	ignoredProxy ignoredKind = iota
	// ignoredDirect: git uses no proxy where the stores use HTTPS_PROXY.
	ignoredDirect
	// ignoredCA: git verifies hosts against a CA bundle the stores do not.
	ignoredCA
	// ignoredCAPath: git verifies hosts against a CA directory, which the
	// stores cannot.
	ignoredCAPath
)

// ignored is one git setting that differs from what the stores use, and the
// hosts it applies to.
type ignored struct {
	entry gitcli.ConfigEntry
	kind  ignoredKind
	hosts []string
}

// differs reports how git, given entry for a request to target, would differ
// from the stores' git and the host's client, which env alone configures.
func differs(entry gitcli.ConfigEntry, target *url.URL, env githost.Env) (ignoredKind, bool) {
	switch entry.Key {
	case "http.proxy":
		// An HTTPS_PROXY that does not parse fails every hosted store's host,
		// which is that store's result.
		proxy, err := env.ProxyFor(target)
		switch {
		case err != nil:
			return 0, false
		case entry.Value == "":
			return ignoredDirect, proxy != ""
		}
		return ignoredProxy, !sameProxy(entry.Value, proxy)
	case "http.sslcainfo", "http.proxysslcainfo":
		bundle := env.GitNetwork().SSLCAInfo
		return ignoredCA, entry.Value != "" && (bundle == "" || filepath.Clean(entry.Value) != filepath.Clean(bundle))
	case "http.sslcapath":
		return ignoredCAPath, entry.Value != ""
	}
	return 0, false
}

// sameProxy reports whether two proxy settings name one proxy. A proxy without a
// scheme is http, as git and HTTPS_PROXY read it.
func sameProxy(a, b string) bool {
	parse := func(raw string) *url.URL {
		if raw == "" {
			return nil
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		u, err := url.Parse(raw)
		if err != nil {
			return nil
		}
		return u
	}
	ua, ub := parse(a), parse(b)
	return ua != nil && ub != nil && strings.EqualFold(ua.Scheme, ub.Scheme) &&
		strings.EqualFold(ua.Host, ub.Host) && ua.User.String() == ub.User.String()
}

// result is the warning of the setting, with what to set instead. It never
// shows a proxy, whose URL can hold a password.
func (g *ignored) result() CheckResult {
	shownHosts := make([]string, len(g.hosts))
	for i, h := range g.hosts {
		shownHosts[i] = shown(h)
	}
	hosts := strings.Join(shownHosts, " and ")
	key := shown(g.entry.Key)
	const ignore = ", which the stores' git and the host's client ignore"
	var problem, fix string
	switch g.kind {
	case ignoredProxy:
		problem = "sets " + key + " for " + hosts + " to a proxy" + ignore
		fix = "ask the user to set the environment variable HTTPS_PROXY to that proxy, with " + hosts + " not in NO_PROXY, instead"
	case ignoredDirect:
		problem = "sets " + key + " empty for " + hosts + ", so that git uses no proxy there, while the stores' git and " +
			"the host's client ignore that config and use the proxy that HTTPS_PROXY names"
		fix = "ask the user to add " + hosts + " to the environment variable NO_PROXY instead"
	case ignoredCA:
		problem = "sets " + key + " for " + hosts + " to the CA bundle " + shown(g.entry.Value) + ignore
		fix = "ask the user to set the environment variable SSL_CERT_FILE to that file instead"
	case ignoredCAPath:
		problem = "sets " + key + " for " + hosts + " to the CA directory " + shown(g.entry.Value) + ignore
		fix = "ask the user to set the environment variable SSL_CERT_FILE to one bundle file that holds the certificates of that directory instead"
	}
	return warning(CheckGitSettingIgnored, "", "the global git config "+problem, fix)
}

// checkRepoDirs warns of each directory kept with the stores' repositories that
// belongs to no store. Nothing is deleted. Without a readable registry, which has
// its own result, only the leftover clones are known to belong to none.
func (d *doctor) checkRepoDirs(readable bool) []CheckResult {
	dir := d.stores.layout.reposDir()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return d.incomplete("", "what "+dir+" holds", err)
	}
	var out []CheckResult
	var repos []string
	for _, entry := range entries {
		switch {
		case strings.HasPrefix(entry.Name(), cloneDirPrefix):
			out = append(out, d.checkLeftoverClone(dir, entry)...)
		// A user may keep a repository elsewhere, behind a symlink.
		case entry.IsDir(), entry.Type()&fs.ModeSymlink != 0:
			repos = append(repos, entry.Name())
		}
	}
	if !readable {
		return out
	}
	// Read after the directory, so that a store registered since the run started
	// is not taken for an unregistered one.
	reg, err := d.stores.readRegistry()
	if err != nil {
		return append(out, d.incomplete("", "whether a registry entry names each repository in "+dir, err)...)
	}
	for _, key := range repos {
		if !reg.has(key) {
			out = append(out, d.unregisteredStore(key))
		}
	}
	return out
}

// checkLeftoverClone warns of a directory that a register cloned into and did
// not finish with. One that is newer may be a register still running.
func (d *doctor) checkLeftoverClone(dir string, entry fs.DirEntry) []CheckResult {
	if !entry.IsDir() {
		return nil
	}
	p := filepath.Join(dir, entry.Name())
	info, err := entry.Info()
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return d.incomplete("", "the age of "+shown(p), err)
	case d.stores.now().Sub(info.ModTime()) > leftoverCloneAge:
		return []CheckResult{warning(CheckLeftoverClone, "",
			shown(p)+" was left by a register of a store that did not finish",
			"ask the user to delete the directory "+shown(p))}
	}
	return nil
}

// unregisteredStore is the result of a repository that no registry entry names. An
// init or a forget that is running, or was killed, leaves one too, and nothing in
// the directory tells these from a lost entry.
func (d *doctor) unregisteredStore(key string) CheckResult {
	return warning(CheckUnregisteredStore, "",
		"no registry entry names the repository "+shown(filepath.Join(d.stores.layout.reposDir(), key))+
			", so no command reads it; it may be the only copy of a local store",
		"run the checks again, as a store that is being created or forgotten looks the same; if this is still reported, "+
			"ask the user to restore the store's entry in "+d.stores.layout.registryFile()+" from a backup; without one, "+
			"a store on a host can be registered again ("+command(d.vocab.StoreRegister, "register its repository", choice("<repo>"))+
			"), and otherwise keep the directory, unless the user says that nothing in it is needed")
}

// checkCloneFetch is the result of a fetch of the host's head that git could not
// write into a hosted store's clone, unless the check of the clone's directories
// already reported objects/pack, the directory such a fetch writes.
func (d *doctor) checkCloneFetch(e *exam) []CheckResult {
	if e.cloneErr == nil {
		return nil
	}
	pack := filepath.Join(d.stores.layout.repoDir(e.st.Key), "objects", "pack")
	if d.unwritable[access.Existing(pack)] {
		return nil
	}
	r := fromError(e.st.AddressName, e.cloneErr)
	r.Problem += "; " + e.judgedAtClone()
	return []CheckResult{r}
}

// judgedAtClone says what was judged of a hosted store whose clone was not
// brought to its host's head.
func (e *exam) judgedAtClone() string {
	if e.partial {
		return "and the store's documents were not judged, as its clone lacks some of their content"
	}
	return "so the store was judged at its clone's head"
}
