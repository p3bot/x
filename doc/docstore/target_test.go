package docstore

import (
	"errors"
	"reflect"
	"testing"

	"github.com/p3bot/x/clikit/fault"
	"github.com/p3bot/x/doc/docformat"
)

// An error after the document was found says which document it was.
func TestRefusedWritesCarryTheDocument(t *testing.T) {
	t.Parallel()
	onEachBackend(t, func(t *testing.T, b *backend) {
		ops := map[string]func(*Stores, string) (any, Written, error){
			"set": func(s *Stores, d string) (any, Written, error) {
				out, err := s.MetaSet(t.Context(), Input{Text: d}, "status", "accepted")
				return out, out, err
			},
			"move": func(s *Stores, d string) (any, Written, error) {
				out, err := s.Move(t.Context(), Input{Text: d}, "scratch:live/plan", nil)
				if (out.ID != "") != (out.From.ID != "") || out.From.Address != out.Address {
					t.Errorf("from = %+v, want that of %+v", out.From, out.Written)
				}
				return out, out.Written, err
			},
			"delete": func(s *Stores, d string) (any, Written, error) {
				out, err := s.Delete(t.Context(), Input{Text: d})
				return out, out.Written, err
			},
		}
		for name, spoil := range map[string]func(*testing.T, *Stores, Store){
			"a machine read-only store": func(_ *testing.T, s *Stores, _ Store) {
				s.settings.Stores = map[string]StoreSettings{"scratch": {ReadOnly: true}}
			},
			"an unreadable lock": func(_ *testing.T, s *Stores, _ Store) {
				s.hook(hooks{readLock: func() error { return errors.New("unreachable") }})
			},
			"a damaged checkout record": func(t *testing.T, s *Stores, st Store) {
				recs, err := s.records(st.Key)
				if err != nil || len(recs) != 1 {
					t.Fatalf("records = %v, %v", recs, err)
				}
				writeFile(t, s.layout.recordFile(st.Key, recs[0].name()), "{")
			},
		} {
			for command, op := range ops {
				t.Run(command+" with "+name, func(t *testing.T) {
					s, st := b.metaStore(t, docformat.PolicyExclusive)
					checkOut(t, s, "plan")
					head := headOf(t, s, st)
					spoil(t, s, st)
					out, w, err := op(s, idA)
					if err == nil || w.ID != idA || w.Address.String() != "scratch:notes/plan" || w.Store != st || w.Outcome != "" {
						t.Errorf("out = %+v, %v", w, err)
					}
					if v, _, ok := fault.Result(err); !ok || !reflect.DeepEqual(v, out) {
						t.Errorf("result = %+v, %v", v, ok)
					}
					if headOf(t, s, st) != head {
						t.Error("the branch moved")
					}
				})
			}
		}
		for command, op := range ops {
			s, _ := b.metaStore(t, docformat.PolicyExclusive)
			_, w, err := op(s, "scratch:notes/none")
			wantCode(t, err, "NOT_FOUND", 3)
			if _, _, ok := fault.Result(err); ok || w.ID != "" {
				t.Errorf("%s of no document carries %+v", command, w)
			}
		}
	})
}
