package docstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/p3bot/x/clikit/duration"
	"github.com/p3bot/x/git/gitcli"
)

// StoreSettings is what this machine keeps for one store, in its registry entry.
// It overrides what each tool sets for the whole machine, for every tool alike. A
// nil or empty field is not set, and keeps the machine's setting.
type StoreSettings struct {
	// ReadOnly, when true, refuses every write to the store on this machine.
	ReadOnly *bool
	// SyncTTL is in whole seconds.
	SyncTTL  *time.Duration
	Identity gitcli.Identity
}

func (s StoreSettings) readOnly() bool { return s.ReadOnly != nil && *s.ReadOnly }

// clone returns a copy that shares nothing with s.
func (s StoreSettings) clone() StoreSettings {
	if s.ReadOnly != nil {
		s.ReadOnly = new(*s.ReadOnly)
	}
	if s.SyncTTL != nil {
		s.SyncTTL = new(*s.SyncTTL)
	}
	return s
}

func (s StoreSettings) equal(o StoreSettings) bool {
	return same(s.ReadOnly, o.ReadOnly) && same(s.SyncTTL, o.SyncTTL) && s.Identity == o.Identity
}

// same reports whether a and b are both nil, or point to equal values.
func same[T comparable](a, b *T) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

func (s StoreSettings) validate() error {
	if ttl := s.SyncTTL; ttl != nil && (*ttl < 0 || *ttl%time.Second != 0) {
		return fmt.Errorf("the sync age %s is not a whole number of seconds from 0", *ttl)
	}
	for _, author := range []struct{ field, value string }{{"name", s.Identity.Name}, {"email", s.Identity.Email}} {
		if author.value == "" {
			continue
		}
		// The rule for both is the same, so the value stands in for the other.
		err := gitcli.Signature{Name: author.value, Email: author.value}.Validate()
		switch {
		case strings.TrimSpace(author.value) == "":
			err = errors.New("it is blank")
		case !utf8.ValidString(author.value):
			err = errors.New("it is not valid UTF-8")
		}
		if err != nil {
			return fmt.Errorf("the author %s %q cannot be used: %w", author.field, author.value, err)
		}
	}
	return nil
}

func encodeSettings(s StoreSettings) registrySettings {
	out := registrySettings{ReadOnly: s.ReadOnly, AuthorName: s.Identity.Name, AuthorEmail: s.Identity.Email}
	if s.SyncTTL != nil {
		out.SyncTTL = duration.Format(*s.SyncTTL)
	}
	return out
}

func decodeSettings(s registrySettings) (StoreSettings, error) {
	out := StoreSettings{ReadOnly: s.ReadOnly, Identity: gitcli.Identity{Name: s.AuthorName, Email: s.AuthorEmail}}
	if s.SyncTTL != "" {
		ttl, err := duration.Parse(s.SyncTTL)
		if err != nil {
			return StoreSettings{}, fmt.Errorf("the sync age: %w", err)
		}
		out.SyncTTL = &ttl
	}
	return out, out.validate()
}

// ReadSettings returns what this machine keeps for a store, which store names by its
// name or alias. A store of any kind has settings, also one whose kind cannot be
// read. One that is not registered is NOT_FOUND.
func (s *Stores) ReadSettings(ctx context.Context, store string) (StoreSettings, error) {
	reg, err := s.loadRegistry(ctx)
	if err != nil {
		return StoreSettings{}, err
	}
	st, err := s.findStore(reg, store)
	if err != nil {
		return StoreSettings{}, err
	}
	return reg.settings(st.Key).clone(), nil
}

// ChangedSettings is the result of ChangeSettings.
type ChangedSettings struct {
	Store Store
	// Before and After are the store's settings around the change. They are equal
	// when there was nothing to change.
	Before, After StoreSettings
}

// ChangeSettings saves the settings of a store as change leaves them, for every
// tool on this machine: change sets a field to set it, and clears it to unset it.
// It is given what is saved, and runs under a lock, so it must not call Stores. A
// value that cannot be used is INVALID_ARGUMENT, and saves nothing.
//
// A store that is read-only on this machine takes a change too, as does one of any
// kind, and one that is not registered is NOT_FOUND. The settings stay with the
// store when its alias changes, and go when it is forgotten. An error after the
// change carries the ChangedSettings with fault.WithResult.
func (s *Stores) ChangeSettings(ctx context.Context, store string, change func(*StoreSettings)) (ChangedSettings, error) {
	var out ChangedSettings
	st, err := s.changeStore(ctx, store, "the settings", func(_ registry, _ Store, e *storeEntry) error {
		next := e.settings.clone()
		change(&next)
		if err := next.validate(); err != nil {
			return invalidArgument("the setting is not valid: "+err.Error(), "give a value that the message allows").WithCause(err)
		}
		next = next.clone()
		out.Before, out.After = e.settings.clone(), next.clone()
		if next.equal(e.settings) {
			return errKeepRegistry
		}
		e.settings = next
		return nil
	})
	if st == (Store{}) {
		return ChangedSettings{}, err
	}
	out.Store = st
	return withResult(out, err)
}
