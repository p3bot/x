package docstore

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/p3bot/x/doc/docformat"
)

// documentCommand is a command of the running tool on a document, a lock, or a
// checkout.
var documentCommand = regexp.MustCompile(`\bkb (get|search|list|checkout|checkin|discard|diff|lock|meta|order|move|delete)\b`)

// flawed gives the store tools a flaw for each result whose fix names a command
// on a document: loose files, a missing row, bad values, equal order keys, copies,
// a dangling relation, and shared names.
func flawed(t *testing.T, s *Stores, tools Store) {
	t.Helper()
	const copied, twin, third = "dddddddddd", "eeeeeeeeee", "ffffffffff"
	commitDocs(t, s, tools, map[string]string{
		"loose":                  "x",
		"bin/" + copied + "-one": "x", "lib/" + copied + "-one": "x",
		"bin/" + twin + "-same": "x", "bin/" + third + "-same": "x",
		rowPath(t, idC):    "order: \"a0\"\nstatus: \"lost\"\nodd: \"x\"\nrelated: [\"gggggggggg\"]\n",
		rowPath(t, copied): "order: \"a0\"\n",
		rowPath(t, twin):   "order: \"!\"\n",
	})
}

var flawedCodes = []string{
	"UNREGISTERED", CheckRowMissing, "SCHEMA_INVALID", CheckUndeclaredField, CheckEqualOrderKeys,
	CheckDuplicateID, CheckDanglingRelation, "NAME_TAKEN",
}

func TestDoctorNamesNoCommandOnAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		flawed(t, oi, tools)
		for _, named := range []bool{true, false} {
			if !named {
				kb.settings.Vocabulary.KindTools = nil
			}
			found := map[string]bool{}
			for _, r := range doctorOf(t, kb).Results() {
				found[r.Code] = true
				if got := documentCommand.FindString(r.Fix); got != "" {
					t.Errorf("%s: fix names %s: %s", r.Code, got, r.Fix)
				}
				wantHolds(t, r.Code, r.Fix, "the tool for stores of kind script")
				if strings.Contains(r.Fix, "oi, the tool") != named {
					t.Errorf("%s: fix = %q, with the tool named: %v", r.Code, r.Fix, named)
				}
			}
			for _, code := range flawedCodes {
				if !found[code] {
					t.Errorf("no result has code %s", code)
				}
			}
		}
		// A fix by git, or by a command on stores, stays as it is.
		wantHolds(t, "fix", resultOf(t, doctorOf(t, kb), CheckDanglingRelation).Fix, "run kb store register <repo>")
	})
}

// eachToolName runs check with a tool that knows the name of the tool for kind
// script, then without, and gives it the words a fix has for that tool.
func eachToolName(s *Stores, check func(tool string)) {
	names := s.settings.Vocabulary.KindTools
	check("oi, the tool for stores of kind script")
	s.settings.Vocabulary.KindTools = nil
	check("the tool for stores of kind script")
	s.settings.Vocabulary.KindTools = names
}

func TestDoctorOfCheckoutsAndLocksOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		kb.settings.LockAgeWarning = new(24 * time.Hour)
		script := checkOut(t, oi, idC)
		config, err := kb.CheckoutConfig(t.Context(), "tools")
		if err != nil {
			t.Fatal(err)
		}
		lockElsewhere(t, oi, tools, "dddddddddd")
		later(kb)
		// want asserts the whole fix of the script's checkout, whose result has code,
		// with <tool> for the other tool. An old config checkout and an old lock are
		// always found too.
		want := func(what, code, fix string) {
			t.Helper()
			eachToolName(kb, func(tool string) {
				t.Helper()
				h := doctorOf(t, kb)
				wantCodes(t, h, code, CheckOldCheckout, CheckOldLock)
				for _, r := range h.Results() {
					switch {
					case strings.Contains(r.Problem, config.Path):
						wantHolds(t, what, r.Fix, "run kb checkin "+config.Path)
						continue
					case r.Code == code:
						if full := strings.ReplaceAll(fix, "<tool>", tool); r.Fix != full {
							t.Errorf("%s: fix = %q, want %q", what, r.Fix, full)
						}
					}
					wantHolds(t, what+" "+r.Code, r.Fix, tool)
					if got := documentCommand.FindString(r.Fix); got != "" {
						t.Errorf("%s: %s: fix names %s: %s", what, r.Code, got, r.Fix)
					}
				}
			})
		}
		want("old", CheckOldCheckout, "report it to the user, since only the user decides whether to check it in or discard it; "+
			"only as the user then decides, act on it in <tool>, whose checks give the exact commands")
		if _, err := oi.MetaSet(t.Context(), Input{Text: idC}, "status", "accepted"); err != nil {
			t.Fatal(err)
		}
		dir, name := filepath.Split(script.Path)
		dir = filepath.Clean(dir)
		held := "tools:bin/sync has a checkout at " + script.Path + ": if this session holds it, "
		const end = "end it in <tool>, whose checks give the exact commands; ending it also drops the metadata staged in it; " +
			"otherwise report it to the user, since another session may be editing it"
		renamed := filepath.Join(dir, "sync-new")
		if err := os.Rename(script.Path, renamed); err != nil {
			t.Fatal(err)
		}
		want("renamed", CheckMissingCheckout, held+"rename the document back to "+name+" if it is one of the files left in "+dir+
			", or restore it, or copy out any file in "+dir+" that is still needed, then "+end)
		for _, left := range []string{renamed, filepath.Join(dir, idC+"-att-lib.sh")} {
			if err := removeFile(left); err != nil {
				t.Fatal(err)
			}
		}
		want("missing", CheckMissingCheckout, held+"restore "+name+", or "+end)
		forceRelease(t, oi, tools, idC)
		const stale = "its edit may exist nowhere else, so do not end it before that is settled: " +
			"for how to keep the edit or end the checkout, run the checks of <tool>"
		want("stale and missing", CheckStaleCheckout, stale)
		if err := os.WriteFile(script.Path, []byte("edited\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		want("stale with its edit", CheckStaleCheckout, stale)
	})
}

func TestDoctorOfOldLocksOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		kb.settings.LockAgeWarning = new(24 * time.Hour)
		later(kb)
		const report = "report it to the user, since only the user decides whether to force-release it"
		released := func(id string) string {
			return report + ", as that ends an edit there; only if the user decides so, have the lock of " + id + " released by <tool>"
		}
		for id, want := range map[string]struct {
			fix        string
			noDocument bool
		}{
			idC:          {released(idC), false},
			"dddddddddd": {released("dddddddddd"), true},
			"odd":        {report + ": no command can name it, so it is removed by deleting the ref " + lockRef(tools, "odd") + " " + kb.byGit(tools), true},
		} {
			lockElsewhere(t, oi, tools, id)
			eachToolName(kb, func(tool string) {
				r := resultOf(t, doctorOf(t, kb), CheckOldLock)
				if full := strings.ReplaceAll(want.fix, "<tool>", tool); r.Fix != full || strings.Contains(r.Problem, "names no document") != want.noDocument {
					t.Errorf("%s: result = %+v, want fix %q", id, r, full)
				}
			})
			forceRelease(t, oi, tools, id)
		}
	})
}

func TestDoctorOfAnUnfinishedCheckoutOfAnotherKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, _, tools := b.twoKinds(t)
		kb.settings.LockAgeWarning = new(24 * time.Hour)
		unfinish(t, oi, tools, checkOut(t, oi, idC))
		later(kb)
		eachToolName(kb, func(tool string) {
			want := "report it to the user, since only the user decides whether to discard it; only as the user then decides, act on it in " +
				tool + ", whose checks give the exact commands"
			if fix := resultOf(t, doctorOf(t, kb), CheckOldCheckout).Fix; fix != want {
				t.Errorf("fix = %q, want %q", fix, want)
			}
		})
	})
}

// An alias, and an id, that documents of two kinds hold.
func TestDoctorResultOfSeveralKinds(t *testing.T) {
	t.Parallel()
	kb, oi, docs, tools := (&backend{}).twoKinds(t)
	commitDocs(t, oi, tools, map[string]string{"bin/" + idB + "-copy": "x", rowPath(t, idB): "order: \"a5\"\n"})
	setRow(t, kb, docs, "order: \"a0\"\naliases: [\"s-1\"]\n")
	for tool, own := range map[*Stores]string{kb: "document", oi: "script"} {
		h := doctorOf(t, tool)
		wantCodes(t, h, CheckDuplicateAlias, CheckInterruptedMove)
		alias := resultOf(t, h, CheckDuplicateAlias).Fix
		wantHolds(t, "fix", alias, "docs:notes/plan in .docstore/"+rowPath(t, idA), "tools:bin/sync in .docstore/"+rowPath(t, idC))
		for _, kind := range []string{"document", "script"} {
			if strings.Contains(alias, "a document of kind "+kind) != (kind != own) {
				t.Errorf("fix for the tool of %s = %q", own, alias)
			}
		}
	}
	move := resultOf(t, doctorOf(t, kb), CheckInterruptedMove).Fix
	wantHolds(t, "fix", move, "for docs:notes/other, run kb delete docs:notes/other", "for tools:bin/copy, run the checks of oi, the tool for stores of kind script")
	if strings.Contains(move, "kb delete tools") {
		t.Errorf("fix = %q", move)
	}
}

func TestDoctorSettlesAMismatchFirst(t *testing.T) {
	t.Parallel()
	kb, oi, _, tools := (&backend{}).twoKinds(t)
	flawed(t, oi, tools)
	stale := checkOut(t, oi, idC)
	forceRelease(t, oi, tools, idC)
	other := as(kb, Kind{StoreKind: docformat.StoreKind{Name: "script", Syntax: docformat.SyntaxMarkdown}})
	h := doctorOf(t, other)
	resultOf(t, h, "KIND_MISMATCH")
	resultOf(t, h, CheckStaleCheckout)
	commands := 0
	for _, r := range h.Results() {
		at := documentCommand.FindStringIndex(r.Fix)
		if at == nil {
			continue
		}
		commands++
		settle := strings.Index(r.Fix, "ask the user which definition is right")
		if settle < 0 || settle > at[0] {
			t.Errorf("%s: fix does not settle the mismatch before its command: %s", r.Code, r.Fix)
		}
	}
	if commands < len(flawedCodes) {
		t.Errorf("%d fixes name a command, want one for each of %v", commands, flawedCodes)
	}
	if _, err := other.Discard(t.Context(), stale.Path); err != nil {
		t.Error(err)
	}
}

func TestDoctorOfAStoreWithNoReadableKind(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		kb, oi, docs, tools := b.twoKinds(t)
		kb.settings.LockAgeWarning = new(24 * time.Hour)
		flawed(t, oi, tools)
		setRow(t, kb, docs, "order: \"a0\"\nrelated: [\""+idC+"\", \"gggggggggg\"]\n")
		script, second := checkOut(t, oi, idC), checkOut(t, oi, "eeeeeeeeee")
		lockElsewhere(t, oi, tools, "hhhhhhhhhh")
		commitDocs(t, oi, tools, map[string]string{"config.cue": "name: \"tools\"\nfields: {}\n"})
		later(kb)
		check := func(want ...string) {
			t.Helper()
			h := doctorOf(t, kb)
			wantCodes(t, h, append(want, "STORE_CONFIG_INVALID", CheckIncomplete, CheckOldLock)...)
			if h.Stores[1].Kind != (docformat.StoreKind{}) {
				t.Errorf("health of kind %s", h.Stores[1].Kind)
			}
			wantHolds(t, "fix", resultOf(t, h, "STORE_CONFIG_INVALID").Fix, "run kb store config checkout tools")
			wantHolds(t, "problem", resultOf(t, h, CheckIncomplete).Problem, "2 found", "tools")
			if lock := resultOf(t, h, CheckOldLock); strings.Contains(lock.Problem, "names no document") || documentCommand.MatchString(lock.Fix) {
				t.Errorf("result = %+v", lock)
			}
			for _, r := range h.Stores[1].Results {
				if r.Code == "STORE_CONFIG_INVALID" {
					continue
				}
				// Any command but a discard comes after the config is corrected.
				before, _, _ := strings.Cut(r.Fix, "correct the store's config.cue")
				for _, cmd := range documentCommand.FindAllString(before, -1) {
					if cmd != "kb discard" {
						t.Errorf("%s: fix names %s first: %s", r.Code, cmd, r.Fix)
					}
				}
			}
		}
		check(CheckOldCheckout, CheckOldCheckout)
		forceRelease(t, oi, tools, idC)
		if err := removeFile(second.Path); err != nil {
			t.Fatal(err)
		}
		check(CheckStaleCheckout, CheckMissingCheckout)
		for _, co := range []Checkout{script, second} {
			if _, err := kb.Discard(t.Context(), filepath.Dir(co.Path)); err != nil {
				t.Error(err)
			}
		}
	})
}
