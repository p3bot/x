// Package docformat is the format of a store with no I/O: id and ckid
// minting, document and attachment filenames and the classification of any
// path in a store, the path of a row file, rows as CUE data with their
// validation against a schema, and decoding of config.cue with the store's
// kind and policy resolution.
//
// A store is a directory at the root of a repository, of any name. Every path
// this package builds or classifies is relative to that directory, and its
// config.cue is what tells a store from any other directory.
//
// A store holds text documents of one kind, which its config.cue declares: a
// name, the extension of every document's file, and the syntax of the text. The
// rules about filenames follow from that extension.
//
// It declares no error codes. Decode failures, filename refusals, and row
// violations come back as typed errors and data, so the caller chooses the
// code.
package docformat

import (
	"errors"
	"fmt"
	"io"
	"path"

	"github.com/p3bot/x/doc/docaddress"
)

const (
	// ConfigFile is the store config's path.
	ConfigFile = "config.cue"
	// MetaDir is the directory holding the row files.
	MetaDir = ".meta"
)

// ErrInvalidID is the error a filename or row path builder returns for an id
// that fails docaddress.IsID.
var ErrInvalidID = errors.New("not a document id")

// MintID draws a document id from r: docaddress.IDLength characters, each
// uniform over docaddress.IDAlphabet except the first, uniform over
// docaddress.IDLetters. r is crypto/rand.Reader in production.
func MintID(r io.Reader) (string, error) {
	return mint(r, docaddress.IDLength)
}

// MintCkid draws a checkout id from r as MintID draws a document id, at
// docaddress.CkidLength characters.
func MintCkid(r io.Reader) (string, error) {
	return mint(r, docaddress.CkidLength)
}

func mint(r io.Reader, n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		alphabet := docaddress.IDAlphabet
		if i == 0 {
			alphabet = docaddress.IDLetters
		}
		c, err := draw(r, alphabet)
		if err != nil {
			return "", fmt.Errorf("mint id: %w", err)
		}
		out[i] = c
	}
	return string(out), nil
}

// draw picks a uniform byte of alphabet, rejecting random bytes at or above
// the largest multiple of len(alphabet) so no character is favoured.
func draw(r io.Reader, alphabet string) (byte, error) {
	n := len(alphabet)
	limit := 256 - 256%n
	var buf [1]byte
	for {
		if _, err := io.ReadFull(r, buf[:]); err != nil {
			return 0, err
		}
		if int(buf[0]) < limit {
			return alphabet[int(buf[0])%n], nil
		}
	}
}

// RowPath returns the path of id's row file, .meta/<dir>/<id>.cue, where dir is
// the first two characters of id: ids are random, so they spread the rows. An
// id that fails docaddress.IsID is ErrInvalidID.
func RowPath(id string) (string, error) {
	if !docaddress.IsID(id) {
		return "", fmt.Errorf("row path: %w: %q", ErrInvalidID, id)
	}
	return path.Join(MetaDir, id[:2], id+".cue"), nil
}
