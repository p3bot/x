package docformat_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/p3bot/x/doc/docformat"
)

func TestDecodeSyntaxErrorPositions(t *testing.T) {
	decoders := map[string]func([]byte) error{
		"config.cue": func(src []byte) error { _, err := docformat.DecodeConfig(src); return err },
		"row":        func(src []byte) error { _, err := docformat.DecodeRow(src); return err },
	}
	tests := []struct {
		name string
		src  string
		want []string
	}{
		{"one", "name: \"kb\"\nfields: {a: {}", []string{"2:15: expected '}', found 'EOF'"}},
		{"several", "name: \"kb\"\n\x00", nil},
	}
	for file, decode := range decoders {
		for _, tt := range tests {
			t.Run(file+"/"+tt.name, func(t *testing.T) {
				err := decode([]byte(tt.src))
				de, ok := errors.AsType[*docformat.DecodeError](err)
				if !ok {
					t.Fatalf("err = %v, want a *DecodeError", err)
				}
				var got []string
				for _, p := range de.Problems {
					if p.Path != "" {
						t.Errorf("Path = %q, want empty", p.Path)
					}
					got = append(got, p.Message)
				}
				if tt.want != nil {
					if !slices.Equal(got, tt.want) {
						t.Errorf("messages = %q, want %q", got, tt.want)
					}
					return
				}
				if len(got) != 2 || got[0][:4] != "2:1:" || got[1][:4] != "2:1:" {
					t.Errorf("messages = %q, want two at 2:1", got)
				}
			})
		}
	}
}
