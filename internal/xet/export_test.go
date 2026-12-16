package xet

import "testing"

// SetIndexXorbBytes makes virtual xorbs at most n bytes for one test, so a
// small object spans several.
func SetIndexXorbBytes(t *testing.T, n int) {
	t.Helper()
	old := indexXorbBytes
	indexXorbBytes = n
	t.Cleanup(func() { indexXorbBytes = old })
}

// ParseByteRange exposes parseByteRange to tests.
var ParseByteRange = parseByteRange
