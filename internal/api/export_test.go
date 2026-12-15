package api

import "testing"

// SetMaxDirSizeEntries changes the folder size cap for one test.
func SetMaxDirSizeEntries(t *testing.T, n int) {
	t.Helper()
	old := maxDirSizeEntries
	maxDirSizeEntries = n
	t.Cleanup(func() { maxDirSizeEntries = old })
}
