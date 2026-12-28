package fs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/blob"
)

// openFilesUnder returns the process's open file descriptors that point at a
// file below dir.
func openFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	var open []string
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, dir+string(filepath.Separator)) {
			open = append(open, target)
		}
	}
	return open
}

// TestCompleteMultipartClosesPartsBeforeRemovingUploadDir checks that no part
// file is open when CompleteMultipart removes the upload directory. A
// filesystem that keeps a removed file's name while a handle is open, such as
// the FUSE user share in #99, fails the removal with "directory not empty".
func TestCompleteMultipartClosesPartsBeforeRemovingUploadDir(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs /proc/self/fd")
	}
	ctx := context.Background()
	s, err := New(filepath.Join(t.TempDir(), "blobs"))
	require.NoError(t, err)
	id, err := s.CreateMultipart(ctx, "lfs/sha256/x")
	require.NoError(t, err)
	etag1, err := s.PutPart(ctx, "lfs/sha256/x", id, 1, strings.NewReader("part one"), 8)
	require.NoError(t, err)
	etag2, err := s.PutPart(ctx, "lfs/sha256/x", id, 2, strings.NewReader("part two"), 8)
	require.NoError(t, err)
	dir := filepath.Join(s.Root(), "uploads", id)

	orig := removeAll
	t.Cleanup(func() { removeAll = orig })
	var openAtRemoval []string
	removeAll = func(path string) error {
		if path == dir {
			openAtRemoval = openFilesUnder(t, path)
		}
		return os.RemoveAll(path)
	}

	parts := []blob.Part{{Number: 1, ETag: etag1}, {Number: 2, ETag: etag2}}
	require.NoError(t, s.CompleteMultipart(ctx, "lfs/sha256/x", id, parts))
	require.Empty(t, openAtRemoval, "part files must be closed before the upload directory is removed")
}
