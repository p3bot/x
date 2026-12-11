package githost

import (
	"slices"
	"testing"
)

func TestResolve(t *testing.T) {
	const (
		head  = "1111111111111111111111111111111111111111"
		next  = "2222222222222222222222222222222222222222"
		lock  = "3333333333333333333333333333333333333333"
		other = "4444444444444444444444444444444444444444"
	)
	branch := RefUpdate{Name: "refs/heads/main", Old: At(head), New: At(next)}
	release := RefUpdate{Name: "refs/locks/a", Old: At(lock), New: Absent()}
	create := RefUpdate{Name: "refs/locks/b", Old: Absent(), New: At(lock)}
	updates := []RefUpdate{branch, release}

	tests := map[string]struct {
		updates   []RefUpdate
		observed  map[string]RefValue
		want      Outcome
		unchanged bool
		refs      []RefOutcome
	}{
		"read-back incomplete is unresolved": {
			updates: updates, observed: nil,
			want: Unresolved, refs: []RefOutcome{RefUnknown, RefUnknown},
		},
		"every ref at its end state is applied": {
			updates:  updates,
			observed: map[string]RefValue{branch.Name: At(next), release.Name: Absent()},
			want:     Applied, refs: []RefOutcome{RefApplied, RefApplied},
		},
		"a delete alone read absent is applied": {
			updates:  []RefUpdate{release},
			observed: map[string]RefValue{release.Name: Absent()},
			want:     Applied, refs: []RefOutcome{RefApplied},
		},
		"every delete read absent is applied": {
			updates:  []RefUpdate{release, {Name: "refs/locks/c", Old: At(other), New: Absent()}},
			observed: map[string]RefValue{release.Name: Absent(), "refs/locks/c": Absent()},
			want:     Applied, refs: []RefOutcome{RefApplied, RefApplied},
		},
		"one ref at its new value beside one at its old is unresolved": {
			updates:  updates,
			observed: map[string]RefValue{branch.Name: At(next), release.Name: At(lock)},
			want:     Unresolved, refs: []RefOutcome{RefApplied, RefUnchanged},
		},
		"one ref at its new value beside a third value is unresolved": {
			updates:  updates,
			observed: map[string]RefValue{branch.Name: At(next), release.Name: At(other)},
			want:     Unresolved, refs: []RefOutcome{RefApplied, RefLost},
		},
		"a new value beside an old and a delete read absent is unresolved": {
			updates: []RefUpdate{branch, create, release},
			observed: map[string]RefValue{
				branch.Name: At(next), create.Name: Absent(), release.Name: Absent(),
			},
			want: Unresolved, refs: []RefOutcome{RefApplied, RefUnchanged, RefUnknown},
		},
		"a delete read absent beside an old value is lost": {
			updates:  updates,
			observed: map[string]RefValue{branch.Name: At(head), release.Name: Absent()},
			want:     Lost, refs: []RefOutcome{RefUnchanged, RefLost},
		},
		"a third value is lost": {
			updates:  updates,
			observed: map[string]RefValue{branch.Name: At(other), release.Name: At(lock)},
			want:     Lost, refs: []RefOutcome{RefLost, RefUnchanged},
		},
		"a create read at another value is lost": {
			updates:  []RefUpdate{create},
			observed: map[string]RefValue{create.Name: At(other)},
			want:     Lost, refs: []RefOutcome{RefLost},
		},
		"every ref at its old value is unchanged": {
			updates:   []RefUpdate{branch, release, create},
			observed:  map[string]RefValue{branch.Name: At(head), release.Name: At(lock), create.Name: Absent()},
			unchanged: true, refs: []RefOutcome{RefUnchanged, RefUnchanged, RefUnchanged},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := resolve(tt.updates, tt.observed)
			if got.outcome != tt.want || got.unchanged != tt.unchanged {
				t.Errorf("outcome %s, unchanged %t; want %s, %t", got.outcome, got.unchanged, tt.want, tt.unchanged)
			}
			outcomes := make([]RefOutcome, len(got.refs))
			for i, r := range got.refs {
				outcomes[i] = r.Outcome
				if r.Observed != tt.observed[r.Name] {
					t.Errorf("ref %s observed %s, want %s", r.Name, r.Observed, tt.observed[r.Name])
				}
			}
			if !slices.Equal(outcomes, tt.refs) {
				t.Errorf("ref outcomes %v, want %v", outcomes, tt.refs)
			}
		})
	}
}

func TestTransactionValidate(t *testing.T) {
	const id = "1111111111111111111111111111111111111111"
	ok := RefUpdate{Name: "refs/heads/main", Old: Absent(), New: At(id)}
	tests := map[string]Transaction{
		"no updates":           {},
		"ref twice":            {Updates: []RefUpdate{ok, ok}},
		"unknown old":          {Updates: []RefUpdate{{Name: ok.Name, New: At(id)}}},
		"same old and new":     {Updates: []RefUpdate{{Name: ok.Name, Old: At(id), New: At(id)}}},
		"all-zero id":          {Updates: []RefUpdate{{Name: ok.Name, Old: Absent(), New: At("0000000000000000000000000000000000000000")}}},
		"short id":             {Updates: []RefUpdate{{Name: ok.Name, Old: Absent(), New: At("abc")}}},
		"uppercase id":         {Updates: []RefUpdate{{Name: ok.Name, Old: Absent(), New: At("ABCDEF1111111111111111111111111111111111")}}},
		"name outside refs/":   {Updates: []RefUpdate{{Name: "HEAD", Old: Absent(), New: At(id)}}},
		"name with ..":         {Updates: []RefUpdate{{Name: "refs/heads/a..b", Old: Absent(), New: At(id)}}},
		"name ending .lock":    {Updates: []RefUpdate{{Name: "refs/heads/a.lock", Old: Absent(), New: At(id)}}},
		"name with space":      {Updates: []RefUpdate{{Name: "refs/heads/a b", Old: Absent(), New: At(id)}}},
		"name with empty part": {Updates: []RefUpdate{{Name: "refs//a", Old: Absent(), New: At(id)}}},
		"relative send":        {Send: &Send{From: "clone", Commit: id}, Updates: []RefUpdate{ok}},
	}
	for name, tx := range tests {
		t.Run(name, func(t *testing.T) {
			if err := tx.validate(); err == nil {
				t.Error("validate accepted it")
			}
		})
	}
	sha256 := "1111111111111111111111111111111111111111111111111111111111111111"
	if err := (Transaction{Updates: []RefUpdate{ok, {Name: "refs/locks/x", Old: At(sha256), New: Absent()}}}).validate(); err != nil {
		t.Errorf("validate refused a valid transaction: %v", err)
	}
}
