package docstore

import (
	"cmp"
	"context"
	"fmt"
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

// Settings is what a consumer's own configuration decides for the whole machine.
// What this machine keeps for one store is its StoreSettings.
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
}

// syncTTL is how old the clone of st may be before a read syncs it. The age that
// the tool gave for all of this Stores' operations comes first.
func (s *Stores) syncTTL(reg registry, st Store) time.Duration {
	if s.overrideTTL != nil {
		return *s.overrideTTL
	}
	return s.savedTTL(reg, st)
}

// savedTTL is syncTTL without what the tool gave for this Stores alone.
func (s *Stores) savedTTL(reg registry, st Store) time.Duration {
	if ttl := cmp.Or(reg.settings(st.Key).SyncTTL, s.settings.SyncTTL); ttl != nil {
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
	name := ""
	if reg.has(st.Key) {
		name = st.AddressName
	}
	return s.resolveIdentity(ctx, reg.settings(st.Key).Identity, name)
}

// resolveIdentity is identity for the registered store with the identity own. An
// empty store is none, such as one still being created, which can have no
// settings: the fix then names those of the machine alone.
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
	// List takes a ListRequest.Filter, or no label for the top of every store.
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
	// the repository as host/owner/repo, then the store's directory.
	StoreInitHosted gitlock.Template
	// StoreRegister registers every store of a repository, which it takes as
	// host/owner/repo.
	StoreRegister gitlock.Template
	// StoreForget takes a store.
	StoreForget gitlock.Template
	// StoreAlias takes a store and its new alias.
	StoreAlias gitlock.Template
	// StoreList takes no label.
	StoreList gitlock.Template
	// Sync brings a hosted store's clone to its host's head, and takes a store.
	Sync gitlock.Template
	// ReplaceClone replaces a hosted store's clone with a new one, and takes a
	// store. The tool runs it with Stores.ReplaceClone.
	ReplaceClone gitlock.Template
	// Reindex rebuilds the index of every store, and takes no label.
	Reindex gitlock.Template
	// ConfigSet takes a setting's key and value. The keys of the commit
	// identity are author.name and author.email, and the same under
	// stores.<name>. for one store, as is stores.<name>.readonly. The tool saves
	// a store's with ChangeSettings.
	ConfigSet gitlock.Template
	// KindTools is the command of the tool that works with each other kind, by the
	// kind's name, such as "tk" for "ticket". A fix that belongs to another tool
	// names it, and names the kind alone where there is none here.
	KindTools map[string]string
	// AliasFlag is the flag by which StoreInitHosted and StoreRegister take an
	// alias, such as "--alias". It takes the alias alone for StoreInitHosted, which
	// makes one store, and <store>=<alias> for StoreRegister.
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

// listFix lists a directory, whose label ends in "/", or the top of a store.
func (v Vocabulary) listFix(label string) string {
	return command(v.List, "list "+label, arg(label)) + " to find the right path"
}

// anywhereFix looks for text in every name.
func (v Vocabulary) anywhereFix(text string) string {
	return command(v.List, fmt.Sprintf("list the names that contain %q", text), arg(text)) + " to look for the name in every store, at any depth"
}

func (v Vocabulary) contentFix() string {
	return command(v.Search, "search for the document", choice("<terms>")) + " to find a document by its content"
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

// aliasInitFix is the fix of a store to create in a hosted repository whose name is
// taken on this machine.
func (v Vocabulary) aliasInitFix(st Store) string {
	if v.AliasFlag == "" {
		return "give the new store an alias for this machine"
	}
	return "give the new store an alias for this machine: " +
		command(v.StoreInitHosted, "repeat the command with "+v.AliasFlag+" <alias>", append(initArgs(st), arg(v.AliasFlag), choice("<alias>"))...)
}

func initArgs(st Store) []gitlock.Arg {
	return []gitlock.Arg{arg(st.Name), arg(st.Repo.String()), arg(st.Directory)}
}

// aliasRegisterFix registers a repository with an alias for its store called name.
func (v Vocabulary) aliasRegisterFix(repo Repo, name string) string {
	if v.AliasFlag == "" {
		return v.registerFix(repo) + " with an alias for store " + name + " on this machine that no store uses"
	}
	alias := gitlock.Pair(arg(name), choice("<alias>"))
	return "give store " + name + " an alias for this machine that no store uses: " +
		command(v.StoreRegister, "register "+repo.String()+" with "+v.AliasFlag+" "+name+"=<alias>", arg(repo.String()), arg(v.AliasFlag), alias)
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
// only copy, so its fix never offers to replace or forget it.
func (v Vocabulary) repairFix(st Store, dir string) string {
	if st.Backend == BackendLocal {
		return "ask the user to check the repository at " + dir + ", and to restore it from a backup if it is damaged; " +
			"until then, name another store in the command to avoid this one"
	}
	return "replace the clone: " + v.recloneFix(st)
}

// recloneFix takes a new clone of a hosted store's repository.
func (v Vocabulary) recloneFix(st Store) string {
	return command(v.ReplaceClone, "clone "+st.Repo.String()+" again in its place", arg(st.AddressName)) +
		", which keeps the settings, aliases, and checkouts of its stores on this machine"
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
	return v.aliasRegisterFix(st.Repo, st.Name)
}

// addFix adds the stores of a repository that are not registered here, if the user
// wants them.
func (v Vocabulary) addFix(repo Repo) string {
	return "ask the user whether to add the store to this machine, since it may have been left out on purpose; only if they want it, " +
		v.registerFix(repo) + ", which adds every store of the repository that is not registered here"
}

func (v Vocabulary) noStoreFix(repo Repo) string {
	return "ask the user whether to initialise a store there, since that pushes a commit to the default branch, " +
		"what to name it, since the name never changes, and which new directory at the root of the repository to keep it in; only then " +
		command(v.StoreInitHosted, "initialise a store in "+repo.String(), choice("<name>"), arg(repo.String()), choice("<directory>"))
}

func (v Vocabulary) aliasOtherFix(store string) string {
	return "change the alias of the other store: " + command(v.StoreAlias, "set another alias for "+store, arg(store), choice("<alias>"))
}

func (v Vocabulary) configInvalidFix(store string) string {
	return command(v.ConfigCheckout, "check out the store's config.cue", arg(store)) + ", correct the copy, then " +
		command(v.Checkin, "check it in", choice("<path of the copy>"))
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
