package upstream_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/db"
	"github.com/hangar-hub/hangar/internal/jobs"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
	"github.com/hangar-hub/hangar/internal/upstream"
	"github.com/hangar-hub/hangar/internal/upstream/upstreamtest"
)

// TestUncheckingAQuantEvictsItsFiles narrows a Mirror's selection: the
// files of the dropped quant leave the Arsenal, including a file of that
// quant that pull-through added as an explicit path, and the files of the
// kept quant and its projector stay.
func TestUncheckingAQuantEvictsItsFiles(t *testing.T) {
	forEachDB(t, func(t *testing.T, d *db.DB) {
		e := newEnv(t, d, upstreamtest.HarnessOptions{})
		alice := e.User("alice")
		gguf := model.RepoID{Type: model.RepoTypeModel, Namespace: "bartowski", Name: "Tiny-GGUF"}
		commit := e.Seed(gguf, map[string][]byte{"README.md": []byte("# tiny")}, map[string][]byte{
			"Tiny-Q4_K_M.gguf":              []byte("q4 weights"),
			"Tiny-Q8_0-00001-of-00002.gguf": []byte("q8 part one"),
			"Tiny-Q8_0-00002-of-00002.gguf": []byte("q8 part two"),
			"mmproj-Tiny-f16.gguf":          []byte("projector"),
		})
		sel := upstream.Selection{Quants: []string{"Q4_K_M", "Q8_0"}, Paths: []string{"Tiny-Q8_0-00001-of-00002.gguf"}}
		id, _, err := e.Service.StartPull(e.Ctx, upstream.PullRequest{Repo: gguf, Selection: sel, Actor: alice})
		require.NoError(t, err)
		e.Run(10)
		require.Equal(t, jobs.StatusSucceeded, e.Job(id).Status, e.Job(id).Error)
		entries, err := e.Repos.Tree(e.Ctx, gguf, commit, "", repo.TreeOpts{Recursive: true})
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"Tiny-Q4_K_M.gguf": true, "mmproj-Tiny-f16.gguf": true,
			"Tiny-Q8_0-00001-of-00002.gguf": true, "Tiny-Q8_0-00002-of-00002.gguf": true}, lfsIDs(entries))

		r, err := e.Repos.Get(e.Ctx, gguf)
		require.NoError(t, err)
		m, _, err := e.Service.Mirror(e.Ctx, r)
		require.NoError(t, err)
		narrow := m.Selection
		narrow.Quants = []string{"Q4_K_M"}
		m, err = e.Service.UpdateMirror(e.Ctx, alice, r, upstream.MirrorUpdate{Selection: &narrow})
		require.NoError(t, err)
		require.Equal(t, []string{"Q4_K_M"}, m.Selection.Quants)
		require.Empty(t, m.Selection.Paths, "the explicit path of the dropped quant goes with it")

		entries, err = e.Repos.Tree(e.Ctx, gguf, commit, "", repo.TreeOpts{Recursive: true})
		require.NoError(t, err)
		require.Equal(t, map[string]bool{"Tiny-Q4_K_M.gguf": true, "mmproj-Tiny-f16.gguf": true,
			"Tiny-Q8_0-00001-of-00002.gguf": false, "Tiny-Q8_0-00002-of-00002.gguf": false}, lfsIDs(entries))
		_, _, err = e.Repos.OpenFile(e.Ctx, gguf, commit, "Tiny-Q8_0-00002-of-00002.gguf", nil)
		require.ErrorIs(t, err, repo.ErrNotPresent)

		// A sync with the narrowed selection does not pull the quant again.
		e.Run(10)
		entries, err = e.Repos.Tree(e.Ctx, gguf, commit, "", repo.TreeOpts{Recursive: true})
		require.NoError(t, err)
		require.False(t, lfsIDs(entries)["Tiny-Q8_0-00001-of-00002.gguf"])
	})
}

// tinyGGUF seeds a GGUF Repo with two quants and a projector and pulls sel
// into a tracked Mirror.
func tinyGGUF(t *testing.T, e *upstreamtest.Harness, alice model.Principal, sel upstream.Selection) (*repo.Repo, model.CommitSHA) {
	t.Helper()
	gguf := model.RepoID{Type: model.RepoTypeModel, Namespace: "bartowski", Name: "Tiny-GGUF"}
	commit := e.Seed(gguf, map[string][]byte{"README.md": []byte("# tiny")}, tinyGGUFFiles)
	id, _, err := e.Service.StartPull(e.Ctx, upstream.PullRequest{Repo: gguf, Selection: sel, Track: true, Actor: alice})
	require.NoError(t, err)
	e.Run(10)
	require.Equal(t, jobs.StatusSucceeded, e.Job(id).Status, e.Job(id).Error)
	r, err := e.Repos.Get(e.Ctx, gguf)
	require.NoError(t, err)
	return r, commit
}

var tinyGGUFFiles = map[string][]byte{
	"Tiny-Q4_K_M.gguf":              []byte("q4 weights"),
	"Tiny-Q8_0-00001-of-00002.gguf": []byte("q8 part one"),
	"Tiny-Q8_0-00002-of-00002.gguf": []byte("q8 part two"),
	"mmproj-Tiny-f16.gguf":          []byte("projector"),
}

func held(t *testing.T, e *upstreamtest.Harness, r *repo.Repo, commit model.CommitSHA) map[string]bool {
	t.Helper()
	entries, err := e.Repos.Tree(e.Ctx, r.ID, commit, "", repo.TreeOpts{Recursive: true})
	require.NoError(t, err)
	return lfsIDs(entries)
}

// TestUnrelatedMirrorSaveEvictsNothing saves a Mirror's settings with its
// selection unchanged, as the settings page does when tracking changes.
func TestUnrelatedMirrorSaveEvictsNothing(t *testing.T) {
	forEachDB(t, func(t *testing.T, d *db.DB) {
		e := newEnv(t, d, upstreamtest.HarnessOptions{})
		alice := e.User("alice")
		r, commit := tinyGGUF(t, e, alice, upstream.Selection{Quants: []string{"Q4_K_M", "Q8_0"}})
		before := held(t, e, r, commit)
		m, _, err := e.Service.Mirror(e.Ctx, r)
		require.NoError(t, err)
		same, off := m.Selection, false
		_, err = e.Service.UpdateMirror(e.Ctx, alice, r, upstream.MirrorUpdate{Selection: &same, Track: &off})
		require.NoError(t, err)
		require.Equal(t, before, held(t, e, r, commit))
	})
}

// TestClearingTheLastQuant leaves a Mirror with no quant: it holds no files
// afterwards, and the sync does not pull the whole Repo instead.
func TestClearingTheLastQuant(t *testing.T) {
	forEachDB(t, func(t *testing.T, d *db.DB) {
		e := newEnv(t, d, upstreamtest.HarnessOptions{})
		alice := e.User("alice")
		r, commit := tinyGGUF(t, e, alice, upstream.Selection{Quants: []string{"Q4_K_M"}, Paths: []string{"Tiny-Q4_K_M.gguf"}})
		cdn := e.Server.Requests("cdn")
		empty := upstream.Selection{Paths: []string{"Tiny-Q4_K_M.gguf"}}
		m, err := e.Service.UpdateMirror(e.Ctx, alice, r, upstream.MirrorUpdate{Selection: &empty})
		require.NoError(t, err)
		require.True(t, m.Selection.None, "no quant left means no files, not every file")
		e.Run(10)
		require.Equal(t, cdn, e.Server.Requests("cdn"), "nothing is pulled")
		for path, present := range held(t, e, r, commit) {
			require.False(t, present, path)
		}
	})
}

// TestSyncKeepsEvictedFilesOut syncs a tracked Mirror after the Upstream
// moved on: the files of an evicted quant stay out of the Arsenal, although
// their objects are still stored during the grace period. git does not send
// unchanged pointers again; TestMirrorPackKeepsEvictedFilesOut in
// internal/repo covers a pack that does.
func TestSyncKeepsEvictedFilesOut(t *testing.T) {
	forEachDB(t, func(t *testing.T, d *db.DB) {
		e := newEnv(t, d, upstreamtest.HarnessOptions{})
		alice := e.User("alice")
		r, _ := tinyGGUF(t, e, alice, upstream.Selection{Quants: []string{"Q4_K_M", "Q8_0"}})
		m, _, err := e.Service.Mirror(e.Ctx, r)
		require.NoError(t, err)
		narrow := m.Selection
		narrow.Quants = []string{"Q4_K_M"}
		_, err = e.Service.UpdateMirror(e.Ctx, alice, r, upstream.MirrorUpdate{Selection: &narrow})
		require.NoError(t, err)
		e.Run(10)

		files := maps.Clone(tinyGGUFFiles)
		head := e.Seed(r.ID, map[string][]byte{"README.md": []byte("# tiny, updated")}, files)
		r, err = e.Repos.Get(e.Ctx, r.ID)
		require.NoError(t, err)
		id, err := e.Service.PullMore(e.Ctx, alice, r, upstream.Selection{Quants: []string{"Q4_K_M"}}, "", true)
		require.NoError(t, err)
		e.Run(10)
		require.Equal(t, jobs.StatusSucceeded, e.Job(id).Status, e.Job(id).Error)
		got := held(t, e, r, head)
		require.True(t, got["Tiny-Q4_K_M.gguf"])
		require.False(t, got["Tiny-Q8_0-00001-of-00002.gguf"])
		require.False(t, got["Tiny-Q8_0-00002-of-00002.gguf"])
	})
}

// TestMirrorSaveDoesNotDropAConcurrentPull saves a selection worked out from
// a Mirror whose selection has changed since, as when a Pull finishes in
// between: the save is refused instead of dropping that Pull's files.
func TestMirrorSaveDoesNotDropAConcurrentPull(t *testing.T) {
	forEachDB(t, func(t *testing.T, d *db.DB) {
		e := newEnv(t, d, upstreamtest.HarnessOptions{})
		alice := e.User("alice")
		r, _ := tinyGGUF(t, e, alice, upstream.Selection{Quants: []string{"Q4_K_M"}})
		stale, _, err := e.Service.Mirror(e.Ctx, r)
		require.NoError(t, err)
		id, err := e.Service.PullMore(e.Ctx, alice, r, upstream.Selection{Quants: []string{"Q8_0"}}, "", true)
		require.NoError(t, err)
		e.Run(10)
		require.Equal(t, jobs.StatusSucceeded, e.Job(id).Status, e.Job(id).Error)

		sel := upstream.Selection{Quants: []string{"Q4_K_M"}, Include: []string{"*.md"}}
		_, err = e.Service.SaveMirrorFrom(e.Ctx, alice, r, upstream.MirrorUpdate{Selection: &sel}, stale)
		require.ErrorIs(t, err, upstream.ErrSelectionChanged)
		m, _, err := e.Service.Mirror(e.Ctx, r)
		require.NoError(t, err)
		require.Equal(t, []string{"Q4_K_M", "Q8_0"}, m.Selection.Quants, "the Pull's quant is still selected")
	})
}
