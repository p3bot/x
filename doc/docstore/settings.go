package docstore

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/git/gitcli"
	"github.com/p3bot/x/git/gitlock"
)

// DefaultSyncTTL is how old a hosted store's clone may be before a read syncs
// it, when Settings sets no other age.
const DefaultSyncTTL = 5 * time.Minute

// DefaultLockAgeWarning is the age past which Doctor reports a lock or a
// checkout, when Settings sets no other: longer than a day's editing, and short
// enough to show an abandoned one the next day.
const DefaultLockAgeWarning = 24 * time.Hour

// Settings is what a consumer's own configuration decides.
type Settings struct {
	// SyncTTL replaces DefaultSyncTTL. Zero syncs before every read.
	SyncTTL *time.Duration
	// Identity is the author of every commit. An empty field is read from the
	// user's global git config.
	Identity gitcli.Identity
	// LockAgeWarning replaces DefaultLockAgeWarning. Zero reports no lock or
	// checkout for its age.
	LockAgeWarning *time.Duration
	// CommitPrefix starts every commit message, verbatim, such as "kb: ".
	CommitPrefix string
	Vocabulary   Vocabulary
	// Stores overrides these settings for one store, by its name or its alias.
	Stores map[string]StoreSettings
}

// StoreSettings overrides Settings for one store. A field left unset keeps the
// machine's setting.
type StoreSettings struct {
	SyncTTL  *time.Duration
	Identity gitcli.Identity
	// ReadOnly refuses every write to the store on this machine, its creation
	// included.
	ReadOnly bool
}

// store returns the settings of st. A key under its alias takes precedence over
// one under its name, and either can make it read-only. A name that two stores
// share belongs to the one it addresses, and to both when it addresses neither.
func (s Settings) store(reg registry, st Store) StoreSettings {
	var out StoreSettings
	if st.Alias != "" {
		out = s.Stores[st.Alias]
	}
	if other, err := reg.find(st.Name); err == nil && other.Key != st.Key {
		return out
	}
	byName := s.Stores[st.Name]
	out.SyncTTL = cmp.Or(out.SyncTTL, byName.SyncTTL)
	out.Identity.Name = cmp.Or(out.Identity.Name, byName.Identity.Name)
	out.Identity.Email = cmp.Or(out.Identity.Email, byName.Identity.Email)
	out.ReadOnly = out.ReadOnly || byName.ReadOnly
	return out
}

func (s Settings) syncTTL(st StoreSettings) time.Duration {
	if ttl := cmp.Or(st.SyncTTL, s.SyncTTL); ttl != nil {
		return *ttl
	}
	return DefaultSyncTTL
}

func (s Settings) lockAgeWarning() time.Duration {
	if s.LockAgeWarning != nil {
		return *s.LockAgeWarning
	}
	return DefaultLockAgeWarning
}

// identity resolves the author of a commit to st, the name and the email each
// on its own. Only an operation that creates a commit calls it, before it
// creates anything.
func (s *Stores) identity(ctx context.Context, reg registry, st Store) (gitcli.Signature, error) {
	return s.resolveIdentity(ctx, s.settings.store(reg, st).Identity, st.AddressName)
}

// resolveIdentity is identity for the store with the identity own. An empty store
// is none, whose fix then names no store's settings.
func (s *Stores) resolveIdentity(ctx context.Context, own gitcli.Identity, store string) (gitcli.Signature, error) {
	id := gitcli.Identity{
		Name:  cmp.Or(own.Name, s.settings.Identity.Name),
		Email: cmp.Or(own.Email, s.settings.Identity.Email),
	}
	if id.Name == "" || id.Email == "" {
		global, err := s.git.GlobalIdentity(ctx)
		if err != nil {
			return gitcli.Signature{}, err
		}
		id.Name = cmp.Or(id.Name, global.Name)
		id.Email = cmp.Or(id.Email, global.Email)
	}
	var missing []string
	if id.Name == "" {
		missing = append(missing, "name")
	}
	if id.Email == "" {
		missing = append(missing, "email")
	}
	if len(missing) > 0 {
		return gitcli.Signature{}, fault.CodeConfigInvalid.New(
			"no commit identity: the author "+strings.Join(missing, " and ")+" is not set",
			s.settings.Vocabulary.identityFix(store, missing))
	}
	sig := gitcli.Signature{Name: id.Name, Email: id.Email}
	if err := sig.Validate(); err != nil {
		return gitcli.Signature{}, fault.CodeConfigInvalid.New(
			"the commit identity is not valid: "+err.Error(),
			s.settings.Vocabulary.identityFix(store, []string{"name", "email"})).WithCause(err)
	}
	return sig, nil
}

// Vocabulary is the commands a consumer's tool has, for the fix of an error.
// A zero Template is a command the tool lacks, and its fix then says what to do
// without naming one.
type Vocabulary struct {
	Get    gitlock.Template
	Search gitlock.Template
	// List takes a directory, or no label for the top of every store.
	List gitlock.Template
	// Checkouts lists this machine's checkouts, and takes no label.
	Checkouts   gitlock.Template
	Checkout    gitlock.Template
	Checkin     gitlock.Template
	Discard     gitlock.Template
	Diff        gitlock.Template
	LockRelease gitlock.Template
	MetaGet     gitlock.Template
	// MetaSet takes a document, a field, and a value.
	MetaSet gitlock.Template
	// MetaUnset takes a document and a field.
	MetaUnset gitlock.Template
	// MetaRemove takes a document, a field, and a value.
	MetaRemove gitlock.Template
	// Order takes a document, and its position is the reader's to choose, so the
	// template shows that choice, such as with the flags "<position>".
	Order gitlock.Template
	// OrderLast lists a document last in its directory.
	OrderLast gitlock.Template
	// OrderAfter lists a document just after another. It takes the other, then the
	// document, such as tool order --after <other> <document>.
	OrderAfter gitlock.Template
	// Move takes a document and its new address.
	Move gitlock.Template
	// Delete takes a document.
	Delete gitlock.Template
	// ConfigCheckout checks out a store's config.cue.
	ConfigCheckout gitlock.Template
	// StoreInit creates a local store, and takes its name.
	StoreInit gitlock.Template
	// StoreInitHosted creates a store in a hosted repository, and takes its name,
	// then the repository as host/owner/repo.
	StoreInitHosted gitlock.Template
	// StoreRegister takes a repository as host/owner/repo.
	StoreRegister gitlock.Template
	// StoreForget takes a store.
	StoreForget gitlock.Template
	// StoreAlias takes a store and its new alias.
	StoreAlias gitlock.Template
	// StoreList takes no label.
	StoreList gitlock.Template
	// Sync brings a hosted store's clone to its host's head, and takes a store.
	Sync gitlock.Template
	// Reindex rebuilds the index of every store, and takes no label.
	Reindex gitlock.Template
	// ConfigSet takes a setting's key and value. The keys of the commit
	// identity are author.name and author.email, and the same under
	// stores.<name>. for one store.
	ConfigSet gitlock.Template
	// KindTools is the command of the tool that works with each other kind, by the
	// kind's name, such as "tk" for "ticket". A fix that belongs to another tool
	// names it, and names the kind alone where there is none here.
	KindTools map[string]string
	// AliasFlag is the flag by which StoreInitHosted and StoreRegister take an
	// alias, such as "--alias".
	AliasFlag string
	// AttachNameFlag is the flag by which the tool's attach command takes the
	// attachment's name, such as "--name".
	AttachNameFlag string
}

// command returns "run " and the command with args, or neutral when the tool
// lacks it.
func command(t gitlock.Template, neutral string, args ...gitlock.Arg) string {
	if t.IsZero() {
		return neutral
	}
	return "run " + t.Expand(args...)
}

func arg(text string) gitlock.Arg { return gitlock.Literal(text) }

func choice(text string) gitlock.Arg { return gitlock.Placeholder(text) }

func (v Vocabulary) identityFix(store string, fields []string) string {
	if v.ConfigSet.IsZero() {
		return "set the author " + strings.Join(fields, " and ") + " in this tool's settings, or user." +
			strings.Join(fields, " and user.") + " in the global git config"
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = v.ConfigSet.Expand(arg("author."+f), choice("<"+f+">"))
	}
	fix := "run " + strings.Join(parts, " and ")
	if store == "" {
		return fix
	}
	return fix + ", or the same with stores." + store + ".author keys for that store alone"
}

func (v Vocabulary) findFix() string {
	return command(v.Search, "search for the document", choice("<terms>")) + ", or " +
		command(v.List, "list the stores' directories") + ", to find its address"
}

func (v Vocabulary) readFix(label string) string {
	return command(v.Get, "read "+label, arg(label)) + " to see what it holds"
}

func (v Vocabulary) listFix(label string) string {
	return command(v.List, "list "+label, arg(label)) + " to find the right path"
}

func (v Vocabulary) storeFix() string {
	return command(v.StoreList, "list the registered stores") + " for the names this machine knows"
}

func (v Vocabulary) filesystemFix() string {
	return "give a document address such as store:path; to finish a checkout by its path, " +
		command(v.Checkin, "check it in", choice("<path>")) + " or " + command(v.Discard, "discard it", choice("<path>"))
}

func (v Vocabulary) checkedOutFix() string {
	return "if this session holds the checkout, " + command(v.Checkin, "check it in", choice("<path>")) + " or " +
		command(v.Discard, "discard it", choice("<path>")) +
		"; otherwise another session may be editing it, so report the path and age to the user (" +
		command(v.Checkouts, "list the checkouts") + ")"
}

// aliasNewFix is the fix of a new hosted store whose name is taken. t is the command
// that adds the store, and args what it takes.
func (v Vocabulary) aliasNewFix(t gitlock.Template, args ...gitlock.Arg) string {
	if v.AliasFlag == "" {
		return "give the new store an alias for this machine"
	}
	return "give the new store an alias for this machine: " +
		command(t, "repeat the command with "+v.AliasFlag+" <alias>", append(args, arg(v.AliasFlag), choice("<alias>"))...)
}

// localNameFix is the fix of a new local store whose name is taken. It offers no
// alias: the clash is most often a repeated init, where an alias would add a
// second, unwanted store.
func (v Vocabulary) localNameFix() string {
	return "if the registered store is the one wanted, use it (" +
		command(v.StoreList, "list the registered stores") + " for the name that addresses it); otherwise choose another name and " +
		command(v.StoreInit, "create the store", choice("<name>"))
}

func (v Vocabulary) registerFix(repo Repo) string {
	return command(v.StoreRegister, "register "+repo.String(), arg(repo.String()))
}

// repairFix is the fix of a store whose repository in dir git cannot read. A
// hosted store's is a clone, which a new one replaces. A local store's is its
// only copy, so its fix never offers to forget the store.
func (v Vocabulary) repairFix(st Store, dir string) string {
	if st.Backend == BackendLocal {
		return "ask the user to check the repository at " + dir + ", and to restore it from a backup if it is damaged; " +
			"until then, name another store in the command to avoid this one"
	}
	// A broken clone cannot take a checkin, and a store with a checkout cannot be
	// forgotten. Only the session that holds a checkout may end it, so another
	// session's is ruled out before this one discards its own for nothing.
	return "replace the clone: " + command(v.Checkouts, "list the checkouts") + " to find the store's open checkouts; " +
		"if another session may hold one, report it to the user and stop; " +
		"for each that this session holds, first copy its files elsewhere, " +
		"note any metadata staged in it, which the discard drops, and " +
		command(v.Discard, "discard it", choice("<path>")) +
		", or where that is refused as WRONG_KIND, do the same in the tool that the error names" +
		"; once the store has no checkout, " + v.reregisterFix(st)
}

// reregisterFix replaces a hosted store's clone with a new one, keeping its
// alias.
func (v Vocabulary) reregisterFix(st Store) string {
	register := v.registerFix(st.Repo)
	switch {
	case st.Alias == "":
	case v.AliasFlag == "":
		register += " with the alias " + st.Alias
	default:
		register = command(v.StoreRegister, "register "+st.Repo.String()+" with "+v.AliasFlag+" "+st.Alias,
			arg(st.Repo.String()), arg(v.AliasFlag), arg(st.Alias))
	}
	return command(v.StoreForget, "forget store "+st.AddressName+" on this machine", arg(st.AddressName)) + ", and " + register
}

// syncFix syncs a hosted store.
func (v Vocabulary) syncFix(st Store) string {
	return command(v.Sync, "sync store "+st.AddressName, arg(st.AddressName))
}

// clashAfterPushFix is the fix of a clash found once the store exists in its
// repository, so that only a register is left to do.
func (v Vocabulary) clashAfterPushFix(reg registry, st Store) string {
	if other, ok := reg.aliasOwner(st.Name); ok {
		return v.aliasOtherFix(other.Alias) + ", then " + v.registerFix(st.Repo)
	}
	if v.AliasFlag == "" {
		return v.registerFix(st.Repo) + " with an alias for this machine that no store uses"
	}
	return "give the store an alias for this machine that no store uses: " +
		command(v.StoreRegister, "register "+st.Repo.String()+" with "+v.AliasFlag+" <alias>", arg(st.Repo.String()), arg(v.AliasFlag), choice("<alias>"))
}

func (v Vocabulary) noStoreFix(repo Repo) string {
	return "ask the user whether to initialise a store there, since that pushes a commit to the default branch, " +
		"and what to name it, since the name never changes; only then " +
		command(v.StoreInitHosted, "initialise a store in "+repo.String(), choice("<name>"), arg(repo.String()))
}

func (v Vocabulary) aliasOtherFix(store string) string {
	return "change the alias of the other store: " + command(v.StoreAlias, "set another alias for "+store, arg(store), choice("<alias>"))
}

func (v Vocabulary) configInvalidFix(store string) string {
	return command(v.ConfigCheckout, "check out the store's config.cue", arg(store)) + ", correct the copy, then " +
		command(v.Checkin, "check it in", choice("<path>"))
}

func (v Vocabulary) discardFix() string {
	return command(v.Discard, "discard the checkout", choice("<path>"))
}

func (v Vocabulary) againFix() string {
	return command(v.Checkin, "check in", choice("<path>")) + " again"
}

// rowConflictFix tells the holder of a checkout how to settle staged metadata
// that the head changed too.
func (v Vocabulary) rowConflictFix(label string) string {
	return command(v.MetaGet, "read the metadata of "+label, arg(label)) + " and change any staged value that should not replace the head's (" +
		command(v.MetaSet, "set the field again", arg(label), choice("<field>"), choice("<value>")) + ", or " + command(v.Order, "order the document again", arg(label)) + ")"
}

// getFirst starts the fix of an error that an earlier, interrupted checkin can
// have caused by saving this edit.
func (v Vocabulary) getFirst(label string) string {
	return command(v.Get, "read "+label, arg(label)) +
		" first, because an interrupted command may already have saved this edit"
}

func (v Vocabulary) readOnlyMachineFix(store string) string {
	key := "stores." + store + ".readonly"
	if v.ConfigSet.IsZero() {
		return "ask the user whether this machine should write to the store; its read-only setting for the store refuses it"
	}
	return "ask the user whether this machine should write to the store; only then run " + v.ConfigSet.Expand(arg(key), arg("false"))
}

// readOnlyHereFix makes a store read-only on this machine.
func (v Vocabulary) readOnlyHereFix(store string) string {
	if v.ConfigSet.IsZero() {
		return "set this machine's read-only setting for the store"
	}
	return "run " + v.ConfigSet.Expand(arg("stores."+store+".readonly"), arg("true"))
}

// optimisticFix makes every policy of a store that takes locks optimistic.
func (v Vocabulary) optimisticFix(store string) string {
	return command(v.ConfigCheckout, "check out the store's config.cue", arg(store)) +
		", make the default policy, and each path policy that is exclusive, optimistic in the copy, then " +
		command(v.Checkin, "check it in", choice("<path>"))
}

func (v Vocabulary) reviewFix(path string) string {
	return "review the merged copy (" + command(v.Diff, "compare it with the head", arg(path)) + "), then " +
		command(v.Checkin, "check it in", arg(path)) + " again"
}
