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

// Settings is what a consumer's own configuration decides.
type Settings struct {
	// SyncTTL replaces DefaultSyncTTL. Zero syncs before every read.
	SyncTTL *time.Duration
	// Identity is the author of every commit. An empty field is read from the
	// user's global git config.
	Identity gitcli.Identity
	// LockAgeWarning is the age past which a lock or checkout is reported.
	// Zero reports none.
	LockAgeWarning time.Duration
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
	// ReadOnly refuses every write to the store on this machine.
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
	List   gitlock.Template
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
	// MetaRemove takes a document, a field, and a value.
	MetaRemove gitlock.Template
	Order      gitlock.Template
	// Move takes a document and its new address.
	Move gitlock.Template
	// Delete takes a document.
	Delete gitlock.Template
	// ConfigCheckout checks out a store's config.cue.
	ConfigCheckout gitlock.Template
	// StoreInit creates a local store, and takes its name.
	StoreInit     gitlock.Template
	StoreRegister gitlock.Template
	// StoreAlias takes a store and its new alias.
	StoreAlias gitlock.Template
	// StoreList takes no label.
	StoreList gitlock.Template
	Sync      gitlock.Template
	// Reindex rebuilds the index of every store, and takes no label.
	Reindex gitlock.Template
	// ConfigSet takes a setting's key and value. The keys of the commit
	// identity are author.name and author.email, and the same under
	// stores.<name>. for one store.
	ConfigSet gitlock.Template
	// AliasFlag is the flag by which StoreInit and StoreRegister take an
	// alias, such as "--alias".
	AliasFlag string
	// AttachNameFlag is the flag by which the tool's attach command takes the
	// attachment's name, such as "--name".
	AttachNameFlag string
}

// command returns "run " and the command for label, or neutral when the tool
// lacks it.
func command(t gitlock.Template, label, neutral string) string {
	if t.IsZero() {
		return neutral
	}
	return "run " + t.Expand(label)
}

func (v Vocabulary) identityFix(store string, fields []string) string {
	if v.ConfigSet.IsZero() {
		return "set the author " + strings.Join(fields, " and ") + " in this tool's settings, or user." +
			strings.Join(fields, " and user.") + " in the global git config"
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		parts[i] = v.ConfigSet.Expand("author." + f + " <" + f + ">")
	}
	fix := "run " + strings.Join(parts, " and ")
	if store == "" {
		return fix
	}
	return fix + ", or the same with stores." + store + ".author keys for that store alone"
}

func (v Vocabulary) findFix() string {
	return command(v.Search, "<terms>", "search for the document") + ", or " +
		command(v.List, "", "list the stores' directories") + ", to find its address"
}

func (v Vocabulary) storeFix() string {
	return command(v.StoreList, "", "list the registered stores") + " for the names this machine knows"
}

func (v Vocabulary) filesystemFix() string {
	return "give a document address such as store:path; to finish a checkout by its path, " +
		command(v.Checkin, "<path>", "check it in") + " or " + command(v.Discard, "<path>", "discard it")
}

func (v Vocabulary) checkedOutFix() string {
	return "if this session holds the checkout, " + command(v.Checkin, "<path>", "check it in") + " or " +
		command(v.Discard, "<path>", "discard it") +
		"; otherwise another session may be editing it, so report the path and age to the user (" +
		command(v.Checkouts, "", "list the checkouts") + ")"
}

func (v Vocabulary) aliasNewFix(name string) string {
	if v.AliasFlag == "" {
		return "give the new store an alias for this machine"
	}
	return "give the new store an alias for this machine: " +
		command(v.StoreInit, name+" "+v.AliasFlag+" <alias>", "repeat the command with "+v.AliasFlag+" <alias>")
}

func (v Vocabulary) aliasOtherFix(store string) string {
	return "change the alias of the other store: " + command(v.StoreAlias, store+" <alias>", "set another alias for "+store)
}

func (v Vocabulary) configInvalidFix(store string) string {
	return command(v.ConfigCheckout, store, "check out the store's config.cue") + ", correct the copy, then " +
		command(v.Checkin, "<path>", "check it in")
}

func (v Vocabulary) discardFix() string { return command(v.Discard, "<path>", "discard the checkout") }

func (v Vocabulary) againFix() string {
	return command(v.Checkin, "<path>", "check in") + " again"
}

// rowConflictFix tells the holder of a checkout how to settle staged metadata
// that the head changed too.
func (v Vocabulary) rowConflictFix(label string) string {
	return command(v.MetaGet, label, "read the metadata of "+label) + " and change any staged value that should not replace the head's (" +
		command(v.MetaSet, label+" <field> <value>", "set the field again") + ", or " + command(v.Order, label, "order the document again") + ")"
}

// getFirst starts the fix of an error that an earlier, interrupted checkin can
// have caused by saving this edit.
func (v Vocabulary) getFirst(label string) string {
	return command(v.Get, label, "read "+label) +
		" first, because an interrupted command may already have saved this edit"
}

func (v Vocabulary) readOnlyMachineFix(store string) string {
	key := "stores." + store + ".readonly"
	if v.ConfigSet.IsZero() {
		return "ask the user whether this machine should write to the store; its read-only setting for the store refuses it"
	}
	return "ask the user whether this machine should write to the store; only then run " + v.ConfigSet.Expand(key+" false")
}

func (v Vocabulary) reviewFix(path string) string {
	return "review the merged copy (" + command(v.Diff, path, "compare it with the head") + "), then " +
		command(v.Checkin, path, "check it in") + " again"
}
