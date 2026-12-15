package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/api"
	"github.com/hangar-hub/hangar/internal/api/gen"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
)

func entryOf(t *testing.T, l gen.TreeListing, p string) gen.TreeEntry {
	t.Helper()
	for _, e := range l.Items {
		if e.Path == p {
			return e
		}
	}
	t.Fatalf("%s is not in the listing", p)
	return gen.TreeEntry{}
}

func sizeOf(t *testing.T, l gen.TreeListing, p string) int64 {
	t.Helper()
	return entryOf(t, l, p).Size
}

// TestTreeFolderSizes checks that a folder in the native tree listing has
// the total size of the files below it, at every depth.
func TestTreeFolderSizes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	alice := f.user("alice")
	id := model.RepoID{Type: model.RepoTypeModel, Namespace: "alice", Name: "sizes"}
	_, err := f.real.Create(f.ctx, repo.CreateParams{ID: id, Actor: alice, Visibility: model.VisibilityPublic})
	require.NoError(t, err)
	add := func(p string, n int) repo.Operation {
		return repo.Operation{Kind: repo.OpAdd, Path: p, Content: strings.NewReader(strings.Repeat("x", n))}
	}
	_, err = f.real.Commit(f.ctx, repo.CommitParams{Repo: id, Revision: "main", Summary: "Add files", Actor: alice, Operations: []repo.Operation{
		add("README.md", 7), add("q4/a.gguf", 10), add("q4/deep/b.gguf", 5), add("q8/c.gguf", 3),
	}})
	require.NoError(t, err)

	var root gen.TreeListing
	f.expect(http.StatusOK, http.MethodGet, "alice", "/repos/models/alice/sizes/tree/main", nil).json(t, &root)
	require.Equal(t, int64(15), sizeOf(t, root, "q4"))
	require.Equal(t, int64(3), sizeOf(t, root, "q8"))
	require.Equal(t, int64(7), sizeOf(t, root, "README.md"))
	require.NotNil(t, entryOf(t, root, "q4").HeldSize)
	require.Equal(t, int64(15), *entryOf(t, root, "q4").HeldSize, "regular files are always held")
	require.Nil(t, entryOf(t, root, "README.md").HeldSize, "files have no held_size")

	var q4 gen.TreeListing
	f.expect(http.StatusOK, http.MethodGet, "alice", "/repos/models/alice/sizes/tree/main/q4", nil).json(t, &q4)
	require.Equal(t, int64(5), sizeOf(t, q4, "q4/deep"))
	require.Equal(t, int64(10), sizeOf(t, q4, "q4/a.gguf"))
}

// TestTreeFolderSizesOverTheCap lists a directory with more files below it
// than the cap: its folders have no held_size, so the UI shows Unknown, and
// size 0.
func TestTreeFolderSizesOverTheCap(t *testing.T) {
	api.SetMaxDirSizeEntries(t, 2)
	f := newFixture(t)
	alice := f.user("alice")
	id := model.RepoID{Type: model.RepoTypeModel, Namespace: "alice", Name: "big"}
	_, err := f.real.Create(f.ctx, repo.CreateParams{ID: id, Actor: alice, Visibility: model.VisibilityPublic})
	require.NoError(t, err)
	var ops []repo.Operation
	for _, p := range []string{"d/a", "d/b", "d/c"} {
		ops = append(ops, repo.Operation{Kind: repo.OpAdd, Path: p, Content: strings.NewReader("data")})
	}
	_, err = f.real.Commit(f.ctx, repo.CommitParams{Repo: id, Revision: "main", Summary: "Add files", Actor: alice, Operations: ops})
	require.NoError(t, err)

	var root gen.TreeListing
	f.expect(http.StatusOK, http.MethodGet, "alice", "/repos/models/alice/big/tree/main", nil).json(t, &root)
	require.Nil(t, entryOf(t, root, "d").HeldSize)
	require.Zero(t, entryOf(t, root, "d").Size)
}
