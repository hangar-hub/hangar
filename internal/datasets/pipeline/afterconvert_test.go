package pipeline_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/blob/blobtest"
	"github.com/hangar-hub/hangar/internal/datasets/datasetstest"
	"github.com/hangar-hub/hangar/internal/datasets/pipeline"
	"github.com/hangar-hub/hangar/internal/db"
	"github.com/hangar-hub/hangar/internal/db/dbtest"
	"github.com/hangar-hub/hangar/internal/jobs"
	"github.com/hangar-hub/hangar/internal/jobs/jobstest"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
	"github.com/hangar-hub/hangar/internal/repo/repotest"
)

// TestAfterConvertRunsOncePerExport checks the AfterConvert hook: it runs
// after a new export is stored, not when the export already exists (so
// an index that queues a conversion again cannot loop), and a failing hook
// leaves the export done.
func TestAfterConvertRunsOncePerExport(t *testing.T) {
	d := dbtest.SQLite(t)
	ctx := context.Background()
	reg := jobs.NewRegistry()
	q := jobstest.NewFake(reg)
	repos := repotest.NewFake(t)
	var calls []model.CommitSHA
	var hookErr error
	var log bytes.Buffer
	p, err := pipeline.New(pipeline.Deps{DB: d, Blobs: blobtest.NewFake(), Repos: repos, LFS: repos.LFS, Jobs: q, TempDir: t.TempDir(),
		Log: slog.New(slog.NewTextHandler(&log, nil)),
		AfterConvert: func(_ context.Context, r *repo.Repo, commit model.CommitSHA) error {
			require.Equal(t, model.RepoTypeDataset, r.ID.Type)
			calls = append(calls, commit)
			return hookErr
		}})
	require.NoError(t, err)
	require.NoError(t, p.Register(reg))
	run := func(r *repo.Repo, sha model.CommitSHA) {
		t.Helper()
		_, err := p.EnqueueConvert(ctx, r.UUID, sha)
		require.NoError(t, err)
		for q.RunPending(ctx) > 0 {
		}
	}

	id := model.RepoID{Type: model.RepoTypeDataset, Namespace: "ns", Name: "after"}
	sha := datasetstest.CreateDataset(t, repos, id, map[string][]byte{"data/train.csv": []byte("a,b\n1,2\n")})
	r, err := repos.Get(ctx, id)
	require.NoError(t, err)
	datasetstest.InsertRepoRow(t, d, r)
	run(r, sha)
	require.Equal(t, []model.CommitSHA{sha}, calls)
	run(r, sha)
	require.Len(t, calls, 1, "an export that exists does not run the hook again")

	hookErr = errors.New("the queue is full")
	other := model.RepoID{Type: model.RepoTypeDataset, Namespace: "ns", Name: "failing"}
	sha2 := datasetstest.CreateDataset(t, repos, other, map[string][]byte{"data/train.csv": []byte("a\n1\n")})
	r2, err := repos.Get(ctx, other)
	require.NoError(t, err)
	datasetstest.InsertRepoRow(t, d, r2)
	run(r2, sha2)
	require.Len(t, calls, 2)
	splits, err := p.Store().Splits(ctx, r2.UUID, sha2)
	require.NoError(t, err)
	require.NotEmpty(t, splits, "the export is kept when the hook fails")
	require.Contains(t, log.String(), "the queue is full")
}

// statsFailer is a Queue that can refuse dataset.stats Jobs.
type statsFailer struct {
	*jobstest.Fake
	fail  bool
	stats int
}

func (q *statsFailer) Enqueue(ctx context.Context, nj jobs.NewJob) (jobs.JobID, error) {
	if nj.Kind == jobs.KindDatasetStats {
		if q.fail {
			return jobs.JobID{}, errors.New("the queue is down")
		}
		q.stats++
	}
	return q.Fake.Enqueue(ctx, nj)
}

// TestPartialMirrorDoesNotLoop checks a Partial mirror whose Parquet export
// was only partly pulled. Its missing Splits make every conversion look
// again, and AfterConvert's index Job queues a conversion, so the hook must
// run only when the conversion changed something, while dataset.stats still
// recovers if its enqueue fails.
func TestPartialMirrorDoesNotLoop(t *testing.T) {
	dbtest.ForEachDriver(t, func(t *testing.T, d *db.DB) {
		ctx := context.Background()
		reg := jobs.NewRegistry()
		q := &statsFailer{Fake: jobstest.NewFake(reg)}
		repos := repotest.NewFake(t)
		var p *pipeline.Pipeline
		calls := 0
		p, err := pipeline.New(pipeline.Deps{DB: d, Blobs: blobtest.NewFake(), Repos: repos, LFS: repos.LFS, Jobs: q, TempDir: t.TempDir(),
			AfterConvert: func(ctx context.Context, r *repo.Repo, commit model.CommitSHA) error {
				calls++
				if calls > 5 {
					return errors.New("the conversion loops")
				}
				_, err := q.Enqueue(ctx, jobs.NewJob{Kind: jobs.KindIndex, Payload: pipeline.Payload{Repo: r.UUID, Commit: commit}, Repo: r.UUID})
				return err
			}})
		require.NoError(t, err)
		require.NoError(t, p.Register(reg))
		// The index Job of a default-branch head queues a conversion.
		require.NoError(t, reg.Register(jobs.KindIndex, func(ctx context.Context, j *jobs.Job, _ jobs.Progress) error {
			var pl pipeline.Payload
			if err := j.DecodePayload(&pl); err != nil {
				return err
			}
			_, err := p.EnqueueConvert(ctx, pl.Repo, pl.Commit)
			return err
		}, jobs.HandlerOptions{MaxAttempts: 1}))
		run := func(r *repo.Repo, sha model.CommitSHA) {
			t.Helper()
			_, err := p.EnqueueConvert(ctx, r.UUID, sha)
			require.NoError(t, err)
			for q.RunPending(ctx) > 0 {
			}
		}

		id := model.RepoID{Type: model.RepoTypeDataset, Namespace: "ns", Name: "partial"}
		sha := datasetstest.CreateDataset(t, repos, id, map[string][]byte{"data/train.csv": []byte("a\n1\n"), "data/test.csv": []byte("a\n2\n")})
		r, err := repos.Get(ctx, id)
		require.NoError(t, err)
		datasetstest.InsertRepoRow(t, d, r)
		run(r, sha)

		// Make it a Partial mirror that lacks the export of the test Split,
		// with no stored statistics yet.
		require.NoError(t, repos.SetMirror(id, true))
		info, err := p.Store().Info(ctx, r.UUID, sha, "default")
		require.NoError(t, err)
		var missing repo.LFSRef
		for _, s := range info.Splits {
			if s.Name == "test" {
				missing = repo.LFSRef{OID: s.Shards[0].OID, Size: s.Shards[0].Size}
			}
		}
		require.NotEmpty(t, missing.OID)
		require.NoError(t, repos.SetLFSPresence(ctx, id, []repo.LFSRef{missing}))
		resetPartial := func() {
			t.Helper()
			_, err := d.NewDelete().Model((*db.DatasetStat)(nil)).Where("repo_id = ?", r.UUID).Exec(ctx)
			require.NoError(t, err)
			require.NoError(t, p.Store().ReplaceSplits(ctx, r.UUID, sha, []pipeline.SplitRow{
				{Config: "default", Split: "train", Status: pipeline.StatusPending},
				{Config: "default", Split: "test", Status: pipeline.StatusPending},
			}))
		}

		// The first conversion adopts train, marks test as not pulled, runs
		// AfterConvert once, and stops looping when index queues it again.
		resetPartial()
		calls, q.stats = 0, 0
		run(r, sha)
		require.Equal(t, 1, calls, "only the first conversion changed something")
		require.GreaterOrEqual(t, q.stats, 1, "dataset.stats is queued for the ready Split")
		rows, err := p.Store().Splits(ctx, r.UUID, sha)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		for _, row := range rows {
			if row.Split == "test" {
				require.Equal(t, pipeline.FailureNotPulled, row.Error)
			} else {
				require.Equal(t, pipeline.StatusReady, row.Status)
			}
		}

		// A stray conversion on the Partial mirror changes nothing and does not
		// call AfterConvert again.
		run(r, sha)
		require.Equal(t, 1, calls)

		// A run whose dataset.stats Job cannot be queued while a Split is still
		// not pulled fails, and its retry queues dataset.stats without running
		// AfterConvert again.
		j := convertJob(t, r, sha, jobs.KindDatasetConvert)
		q.stats, q.fail = 0, true
		require.ErrorContains(t, p.HandleConvert(ctx, j, nil), "the queue is down")
		q.fail = false
		require.NoError(t, p.HandleConvert(ctx, j, nil))
		require.Equal(t, 1, q.stats)
		require.Equal(t, 1, calls)

		// Pulling the missing Split changes the stored Splits, so AfterConvert
		// runs again.
		missing.Present = true
		require.NoError(t, repos.SetLFSPresence(ctx, id, []repo.LFSRef{missing}))
		run(r, sha)
		require.Equal(t, 2, calls)
	})
}
