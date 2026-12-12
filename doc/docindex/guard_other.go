//go:build !linux && !darwin

package docindex

// classifyNonLocal is a no-op, on Windows included: a network share is not
// detected there.
func classifyNonLocal(string) string { return "" }
