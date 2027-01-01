package xet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/hangar-hub/hangar/internal/blob"
	"github.com/hangar-hub/hangar/internal/db"
	"github.com/hangar-hub/hangar/internal/jobs"
	"github.com/hangar-hub/hangar/internal/repo"
)

// IndexJobKey is the dedupe and schedule key of the xet.index Job.
const IndexJobKey = "xet-index"

// IndexSchedule returns the recurring xet.index Job: every minute it
// indexes the large LFS objects stored since the last run, so a new
// object downloads through Xet soon after it is stored. A run with nothing
// to index is one query.
func IndexSchedule() jobs.Schedule {
	return jobs.Schedule{Kind: jobs.KindXetIndex, Key: IndexJobKey, Cron: "* * * * *", Enabled: true}
}

// IndexResult is what a xet.index run did.
type IndexResult struct {
	// Indexed counts the objects that got a read index.
	Indexed int64 `json:"indexed"`
	// Bytes is their total size.
	Bytes int64 `json:"bytes"`
	// Failed counts objects that could not be indexed; a later run tries
	// them again (indexRetry).
	Failed int64 `json:"failed"`
}

// indexRetry returns how long the xet.index Job waits before it tries an
// object again after its nth failure: one hour, doubled for each further
// failure, at most a week. A failing object is read in full on each try.
func indexRetry(n int) time.Duration {
	d := time.Hour
	for i := 1; i < n && d < 168*time.Hour; i++ {
		d *= 2
	}
	return min(d, 168*time.Hour)
}

// reportEvery is how often the xet.index Job reports progress while it
// reads an object. Each report renews the Job's lease.
const reportEvery = 5 * time.Second

// IndexObject builds the read index of a stored LFS object, stores it under
// xet/index/<oid> and records its file hash, so the object can be
// downloaded through Xet. It computes the SHA-256 of the bytes it reads and
// refuses an object that does not match its OID, so a damaged object does
// not get a file hash. It stops reading when ctx ends. progress, which may
// be nil, gets the bytes read.
func (s *Service) IndexObject(ctx context.Context, oid string, progress func(done int64)) (Hash, error) {
	obj, err := s.lfs.Stat(ctx, oid)
	if err != nil {
		return Hash{}, fmt.Errorf("xet: index %s: %w", oid, err)
	}
	if !obj.Verified {
		return Hash{}, fmt.Errorf("xet: index %s: the object is not verified", oid)
	}
	rc, _, err := s.lfs.Open(ctx, oid, nil)
	if err != nil {
		return Hash{}, fmt.Errorf("xet: index %s: %w", oid, err)
	}
	sum := sha256.New()
	// A file from the filesystem Blob store does not stop at the end of ctx,
	// and a large object takes longer to read than a shutdown may last.
	idx, sizes, err := BuildIndex(io.TeeReader(blob.ContextReader(ctx, rc), sum), obj.Size, progress)
	_ = rc.Close()
	if err != nil {
		return Hash{}, fmt.Errorf("xet: index %s: %w", oid, err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != oid {
		return Hash{}, fmt.Errorf("xet: index %s: the stored object has SHA-256 %s", oid, got)
	}
	b := MarshalIndex(idx, sizes)
	if err := s.blobs.Put(ctx, IndexKey(oid), bytes.NewReader(b), int64(len(b))); err != nil {
		return Hash{}, fmt.Errorf("xet: store the index of %s: %w", oid, err)
	}
	now := s.clock()
	row := &db.XetIndex{OID: oid, XetHash: idx.FileHash.String(), Size: obj.Size,
		Timestamps: db.Timestamps{CreatedAt: now, UpdatedAt: now}}
	if _, err := s.db.NewInsert().Model(row).On("CONFLICT (oid) DO UPDATE").
		Set("xet_hash = EXCLUDED.xet_hash").Set("size = EXCLUDED.size").Set("updated_at = EXCLUDED.updated_at").
		Exec(ctx); err != nil {
		return Hash{}, fmt.Errorf("xet: record the index of %s: %w", oid, err)
	}
	s.readIndexes.forget(oid)
	if _, err := s.db.NewDelete().Model((*db.XetIndexFailure)(nil)).Where("oid = ?", oid).Exec(ctx); err != nil {
		return Hash{}, fmt.Errorf("xet: record the index of %s: %w", oid, err)
	}
	return idx.FileHash, nil
}

// recordIndexFailure notes that oid could not be indexed and when to try
// again.
func (s *Service) recordIndexFailure(ctx context.Context, oid string, cause error) error {
	var prev db.XetIndexFailure
	err := s.db.NewSelect().Model(&prev).Where("oid = ?", oid).Scan(ctx)
	if err != nil && !db.IsNotFound(err) {
		return fmt.Errorf("xet: record an index failure: %w", err)
	}
	now := s.clock()
	row := &db.XetIndexFailure{OID: oid, Failures: prev.Failures + 1, LastError: cause.Error(),
		RetryAfter: now.Add(indexRetry(prev.Failures + 1)), Timestamps: db.Timestamps{CreatedAt: now, UpdatedAt: now}}
	if _, err := s.db.NewInsert().Model(row).On("CONFLICT (oid) DO UPDATE").
		Set("failures = EXCLUDED.failures").Set("last_error = EXCLUDED.last_error").
		Set("retry_after = EXCLUDED.retry_after").Set("updated_at = EXCLUDED.updated_at").
		Exec(ctx); err != nil {
		return fmt.Errorf("xet: record an index failure: %w", err)
	}
	return nil
}

// IndexMissing indexes every verified LFS object of at least
// xet.download_min_size that has no read index, one after another. It
// skips an object that failed until its retry time.
// report, which may be nil, is called after each object and during long
// ones. It does nothing when downloads through Xet are off.
func (s *Service) IndexMissing(ctx context.Context, report func(IndexResult, string)) (IndexResult, error) {
	var res IndexResult
	if s.downloadMinSize <= 0 {
		return res, nil
	}
	after := ""
	for {
		var rows []db.LFSObject
		if err := s.db.NewSelect().Model(&rows).Column("oid", "size").
			Where("oid > ?", after).
			Where("size >= ?", s.downloadMinSize).
			Where("verified_at IS NOT NULL").
			Where("NOT EXISTS (SELECT 1 FROM xet_indexes x WHERE x.oid = ?TableAlias.oid)").
			Where("NOT EXISTS (SELECT 1 FROM xet_index_failures f WHERE f.oid = ?TableAlias.oid AND f.retry_after > ?)", s.clock()).
			OrderExpr("oid ASC").Limit(gcBatch).Scan(ctx); err != nil {
			return res, fmt.Errorf("xet: list objects to index: %w", err)
		}
		if len(rows) == 0 {
			return res, nil
		}
		for _, r := range rows {
			after = r.OID
			start := s.now()
			_, err := s.IndexObject(ctx, r.OID, func(done int64) {
				if report != nil {
					report(res, fmt.Sprintf("Indexing %s: %d of %d bytes", r.OID[:12], done, r.Size))
				}
			})
			switch {
			case err == nil:
				res.Indexed++
				res.Bytes += r.Size
				s.log.InfoContext(ctx, "indexed an LFS object for Xet downloads", "oid", r.OID, "size", r.Size,
					"duration", s.now().Sub(start).Round(time.Second).String())
			case ctx.Err() != nil:
				return res, ctx.Err()
			case errors.Is(err, repo.ErrNotFound):
				// GC removed it since the query.
			default:
				res.Failed++
				s.log.WarnContext(ctx, "could not index an LFS object for Xet downloads", "oid", r.OID, "error", err.Error())
				if err := s.recordIndexFailure(ctx, r.OID, err); err != nil {
					return res, err
				}
			}
			if report != nil {
				report(res, "")
			}
		}
	}
}

// HandleIndex is the jobs.Handler for xet.index. It is idempotent. It
// reports progress at least every reportEvery while data arrives, which
// renews its lease on slow storage too.
func (s *Service) HandleIndex(ctx context.Context, _ *jobs.Job, progress jobs.Progress) error {
	var last time.Time
	res, err := s.IndexMissing(ctx, func(r IndexResult, msg string) {
		if msg == "" {
			msg = fmt.Sprintf("Indexed %d objects", r.Indexed)
		} else if s.now().Sub(last) < reportEvery {
			return
		}
		last = s.now()
		_ = progress.Report(ctx, jobs.ProgressUpdate{Message: msg})
	})
	if err != nil {
		return err
	}
	return progress.SetResult(ctx, res)
}

// pruneIndexes deletes the read indexes of LFS objects that GC has removed:
// the row, then the index blob. Rows written after the run started are
// left alone.
func (s *Service) pruneIndexes(ctx context.Context, runStart time.Time, res *GCResult) error {
	after := ""
	for {
		var rows []db.XetIndex
		if err := s.db.NewSelect().Model(&rows).Column("oid").
			Where("oid > ?", after).OrderExpr("oid ASC").Limit(gcBatch).Scan(ctx); err != nil {
			return fmt.Errorf("xet: list read indexes: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		oids := make([]string, len(rows))
		for i, r := range rows {
			oids[i] = r.OID
		}
		present, err := s.lfs.StatMany(ctx, oids)
		if err != nil {
			return fmt.Errorf("xet: look up LFS objects: %w", err)
		}
		for _, oid := range oids {
			if _, ok := present[oid]; ok {
				continue
			}
			if _, err := s.db.NewDelete().Model((*db.XetIndexFailure)(nil)).Where("oid = ?", oid).Exec(ctx); err != nil {
				return fmt.Errorf("xet: prune index failure: %w", err)
			}
			n, err := s.db.NewDelete().Model((*db.XetIndex)(nil)).
				Where("oid = ?", oid).Where("updated_at < ?", runStart).Exec(ctx)
			if err != nil {
				return fmt.Errorf("xet: prune read index: %w", err)
			}
			if c, _ := n.RowsAffected(); c == 1 {
				if err := s.blobs.Delete(ctx, IndexKey(oid)); err != nil && !errors.Is(err, blob.ErrNotFound) {
					return fmt.Errorf("xet: delete read index: %w", err)
				}
				s.readIndexes.forget(oid)
				res.IndexesPruned++
			}
		}
		after = oids[len(oids)-1]
		if len(rows) < gcBatch {
			return nil
		}
	}
}
