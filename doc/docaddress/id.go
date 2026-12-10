package docaddress

import "strings"

const (
	// IDLetters is the 23-letter subset of IDAlphabet that starts every id and
	// ckid: a to z without i, l, and o.
	IDLetters = "abcdefghjkmnpqrstuvwxyz"
	// IDAlphabet is the 31 characters ids and ckids are drawn from: IDLetters,
	// then 2 to 9.
	IDAlphabet = IDLetters + "23456789"
	// IDLength is the length of a document id.
	IDLength = 10
	// CkidLength is the length of a checkout id.
	CkidLength = 4
)

// IsID reports whether s has the shape of a document id: IDLength characters
// from IDAlphabet, the first from IDLetters. Case is significant.
func IsID(s string) bool { return idShaped(s, IDLength) }

// IsCkid reports whether s has the shape of a checkout id: CkidLength
// characters from IDAlphabet, the first from IDLetters. Case is significant.
func IsCkid(s string) bool { return idShaped(s, CkidLength) }

func idShaped(s string, n int) bool {
	if len(s) != n || strings.IndexByte(IDLetters, s[0]) < 0 {
		return false
	}
	for i := 1; i < len(s); i++ {
		if strings.IndexByte(IDAlphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}
