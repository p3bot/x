package docformat_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/p3bot/x/doc/docaddress"
	"github.com/p3bot/x/doc/docformat"
)

func TestMintShape(t *testing.T) {
	for range 1000 {
		id, err := docformat.MintID(rand.Reader)
		if err != nil {
			t.Fatalf("MintID: %v", err)
		}
		if !docaddress.IsID(id) {
			t.Fatalf("MintID = %q, not id-shaped", id)
		}
		ckid, err := docformat.MintCkid(rand.Reader)
		if err != nil {
			t.Fatalf("MintCkid: %v", err)
		}
		if !docaddress.IsCkid(ckid) {
			t.Fatalf("MintCkid = %q, not ckid-shaped", ckid)
		}
	}
}

func TestMintDeterministic(t *testing.T) {
	// Byte n below the rejection limit selects character n of the alphabet.
	src := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}
	id, err := docformat.MintID(bytes.NewReader(src))
	if err != nil {
		t.Fatalf("MintID: %v", err)
	}
	if want := "abcdefghjk"; id != want {
		t.Fatalf("MintID = %q, want %q", id, want)
	}
}

func TestMintRejectsBias(t *testing.T) {
	// 253 is the largest multiple of 23 at or below 256, and 248 of 31:
	// bytes at or above are redrawn, never folded onto the low characters.
	src := []byte{253, 255, 22, 248, 255, 30, 0, 0, 0, 0, 0, 0, 0, 0}
	id, err := docformat.MintID(bytes.NewReader(src))
	if err != nil {
		t.Fatalf("MintID: %v", err)
	}
	if want := "z9aaaaaaaa"; id != want {
		t.Fatalf("MintID = %q, want %q", id, want)
	}
}

func TestMintUniform(t *testing.T) {
	const ids = 35000
	counts := make(map[byte]int)
	for range ids {
		id, err := docformat.MintID(rand.Reader)
		if err != nil {
			t.Fatalf("MintID: %v", err)
		}
		for i := 1; i < len(id); i++ {
			counts[id[i]]++
		}
	}
	if len(counts) != len(docaddress.IDAlphabet) {
		t.Fatalf("drew %d distinct characters after the first, want %d", len(counts), len(docaddress.IDAlphabet))
	}
	// About 10,000 draws per character gives a 1% standard deviation, so a
	// 5% band never flakes yet catches a modulo fold without rejection,
	// which draws the 8 low characters 9/256 of the time: 9% over fair.
	expected := float64(ids*(docaddress.IDLength-1)) / float64(len(docaddress.IDAlphabet))
	for c, n := range counts {
		if dev := float64(n)/expected - 1; dev > 0.05 || dev < -0.05 {
			t.Errorf("character %q drawn %d times, expected about %.0f", c, n, expected)
		}
	}
}

func TestMintReadError(t *testing.T) {
	_, err := docformat.MintID(strings.NewReader("abc"))
	if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		t.Fatalf("MintID on a short reader: err = %v, want EOF", err)
	}
}

func TestShardAndRowPath(t *testing.T) {
	// printf %s <id> | sha256sum
	tests := []struct{ id, shard string }{
		{"sv9qk2m7xp", "64"},
		{"hm4tq8wz3k", "82"},
		{"kd7wm3pq2x", "da"},
	}
	for _, tt := range tests {
		if got := docformat.Shard(tt.id); got != tt.shard {
			t.Errorf("Shard(%q) = %q, want %q", tt.id, got, tt.shard)
		}
		got, err := docformat.RowPath(tt.id)
		if err != nil {
			t.Fatalf("RowPath(%q): %v", tt.id, err)
		}
		if want := ".meta/" + tt.shard + "/" + tt.id + ".cue"; got != want {
			t.Errorf("RowPath(%q) = %q, want %q", tt.id, got, want)
		}
	}
	for _, bad := range []string{"", "../escape1", "SV9QK2M7XP", "sv9qk2m7x", "9v9qk2m7xp"} {
		if _, err := docformat.RowPath(bad); !errors.Is(err, docformat.ErrInvalidID) {
			t.Errorf("RowPath(%q) err = %v, want ErrInvalidID", bad, err)
		}
	}
}

func TestShardKnownValue(t *testing.T) {
	// printf %s abc | sha256sum starts ba7816bf.
	if got := docformat.Shard("abc"); got != "ba" {
		t.Fatalf("Shard(abc) = %q, want ba", got)
	}
}
