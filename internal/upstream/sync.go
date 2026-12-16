package upstream

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"

	"github.com/hangar-hub/hangar/internal/auth"
	"github.com/hangar-hub/hangar/internal/index"
	"github.com/hangar-hub/hangar/internal/jobs"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
)

// syncPayload is the payload of mirror.sync Jobs and schedules.
type syncPayload struct {
	RepoUUID uuid.UUID `json:"repo_uuid"`
}

// defaultSchedule spreads tracked Mirrors over the hour.
func defaultSchedule(repoUUID uuid.UUID) string {
	h := fnv.New32a()
	_, _ = h.Write(repoUUID[:])
	return fmt.Sprintf(DefaultTrackSchedule, h.Sum32()%60)
}

// ValidateSchedule checks a 5-field cron expression.
func ValidateSchedule(expr string) error {
	if _, err := cron.ParseStandard(expr); err != nil || strings.HasPrefix(strings.TrimSpace(expr), "@") {
		return fmt.Errorf("%w: schedule %q is not a 5-field cron expression", ErrInvalidSelection, expr)
	}
	return nil
}

// scheduleSync creates or removes the Mirror's mirror.sync schedule to
// match its tracking setting.
func (s *Service) scheduleSync(ctx context.Context, r *repo.Repo) error {
	m, err := s.mirrors.get(ctx, r.UUID, r.ID.Type)
	if err != nil {
		return err
	}
	if !m.Track || m.DetachedAt != nil {
		return s.opts.Queue.DeleteSchedule(ctx, jobs.KindMirrorSync, r.UUID.String())
	}
	expr := m.Schedule
	if expr == "" {
		expr = defaultSchedule(r.UUID)
	}
	return s.opts.Queue.SetSchedule(ctx, jobs.Schedule{Kind: jobs.KindMirrorSync, Key: r.UUID.String(), Cron: expr,
		Payload: syncPayload{RepoUUID: r.UUID}, Enabled: true})
}

// runSync is the mirror.sync handler (PULL-9): it queues a Pull of the
// tracked branch with the Mirror's selection. The Pull fetches new
// Commits, applies upstream force-pushes (keeping replaced tips under
// refs/hangar/previous/) and pulls new objects of the selected files.
func (s *Service) runSync(ctx context.Context, j *jobs.Job, _ jobs.Progress) error {
	var p syncPayload
	if err := j.DecodePayload(&p); err != nil {
		return jobs.Permanent(err)
	}
	r, err := s.opts.Repos.GetByUUID(ctx, p.RepoUUID)
	if errors.Is(err, repo.ErrNotFound) || (err == nil && r.DeletedAt != nil) {
		return s.opts.Queue.DeleteSchedule(ctx, jobs.KindMirrorSync, p.RepoUUID.String())
	}
	if err != nil {
		return err
	}
	_, err = s.syncNow(ctx, r)
	if errors.Is(err, ErrNotMirror) || errors.Is(err, errNotTracking) {
		return s.opts.Queue.DeleteSchedule(ctx, jobs.KindMirrorSync, p.RepoUUID.String())
	}
	return err
}

var errNotTracking = errors.New("mirror does not track its upstream")

// syncNow queues a sync Pull of a Mirror.
func (s *Service) syncNow(ctx context.Context, r *repo.Repo) (jobs.JobID, error) {
	m, err := s.mirrors.active(ctx, r.UUID, r.ID.Type)
	if err != nil {
		return uuid.Nil, err
	}
	up, err := s.opts.Registry.Get(ctx, m.UpstreamID)
	if err != nil {
		return uuid.Nil, err
	}
	if !up.Enabled {
		return uuid.Nil, fmt.Errorf("%w: %s", ErrUpstreamDisabled, up.Name)
	}
	p := pullPayload{UpstreamID: up.ID, Upstream: up.Name, UpstreamRepo: m.UpstreamRepo.String(), Type: r.ID.Type, Repo: r.ID.String(),
		Revision: m.TrackRef, Selection: m.Selection, RequestedBy: m.TrackUser, Sync: true}
	return s.enqueuePull(ctx, p, uuid.Nil, jobs.PriorityNormal)
}

// SyncMirror queues a sync of a Mirror now ("Sync now"); the caller needs
// pull_mirror on it.
func (s *Service) SyncMirror(ctx context.Context, p model.Principal, r *repo.Repo) (jobs.JobID, error) {
	if err := s.canPullInto(ctx, p, r); err != nil {
		return uuid.Nil, err
	}
	return s.syncNow(ctx, r)
}

// canPullInto applies StartPull's rule to an existing Mirror.
func (s *Service) canPullInto(ctx context.Context, p model.Principal, r *repo.Repo) error {
	m, up, err := s.Mirror(ctx, r)
	if err != nil {
		return err
	}
	if m.DetachedAt != nil {
		return ErrNotMirror
	}
	return s.authorisePull(ctx, p, up, r.ID, m.UpstreamRepo)
}

// PullMore pulls more files into a Mirror (POST .../mirror/pull) at a
// Revision of the upstream Repo, or at the Mirror's tracked branch when
// revision is empty. hangar import passes the Commit it matched local
// files against, so files that changed upstream since are not fetched
// (issue #28).
func (s *Service) PullMore(ctx context.Context, p model.Principal, r *repo.Repo, sel Selection, revision string, now bool) (jobs.JobID, error) {
	m, up, err := s.Mirror(ctx, r)
	if err != nil {
		return uuid.Nil, err
	}
	if m.DetachedAt != nil {
		return uuid.Nil, ErrNotMirror
	}
	if revision == "" {
		revision = m.TrackRef
	}
	id, _, err := s.StartPull(ctx, PullRequest{Upstream: up.Name, Repo: m.UpstreamRepo, Revision: revision, Selection: sel, Now: now, Actor: p})
	return id, err
}

// MirrorUpdate changes a Mirror's selection, tracking or schedule. Nil
// fields are unchanged.
type MirrorUpdate struct {
	Selection *Selection
	Track     *bool
	TrackRef  *string
	Schedule  *string
}

// UpdateMirror changes a Mirror's settings; the caller needs pull_mirror.
// Turning tracking on makes the caller the user whose upstream token
// syncs use. A new selection replaces the old one: the paths of quants it
// drops go too, and the files that the old selection took and the new one
// does not leave the Arsenal (see evictions).
func (s *Service) UpdateMirror(ctx context.Context, p model.Principal, r *repo.Repo, u MirrorUpdate) (*Mirror, error) {
	if err := s.canPullInto(ctx, p, r); err != nil {
		return nil, err
	}
	var sel Selection
	if u.Selection != nil {
		var err error
		if sel, err = u.Selection.Normalise(); err != nil {
			return nil, err
		}
	}
	if u.Schedule != nil && *u.Schedule != "" {
		if err := ValidateSchedule(*u.Schedule); err != nil {
			return nil, err
		}
	}
	if u.TrackRef != nil && *u.TrackRef != "" {
		if err := model.ValidateRefName(model.BranchRef(*u.TrackRef)); err != nil {
			return nil, fmt.Errorf("%w: track_ref %q is not a branch name", ErrInvalidSelection, *u.TrackRef)
		}
	}
	var (
		m    *Mirror
		gone []repo.LFSRef
		err  error
	)
	// The evictions depend on the selection being replaced. If a Pull
	// changes it in between, the save would drop that Pull's files from the
	// selection, so the update starts again with the new selection.
	for attempt := 0; ; attempt++ {
		var cur *Mirror
		newSel := sel
		if u.Selection != nil {
			if cur, err = s.mirrors.get(ctx, r.UUID, r.ID.Type); err != nil {
				return nil, err
			}
			newSel = narrowed(sel, cur.Selection)
			if gone, err = s.evictions(ctx, r, cur, newSel); err != nil {
				return nil, err
			}
		}
		m, err = s.updateMirror(ctx, p, r, u, cur, newSel)
		if !errors.Is(err, errSelectionChanged) || attempt == 2 {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	var evictErr error
	if len(gone) > 0 {
		// The selection is saved: schedule its sync even if the eviction
		// fails, and report the failure after.
		if evictErr = s.opts.Repos.SetLFSPresence(ctx, r.ID, gone); evictErr != nil {
			evictErr = fmt.Errorf("evict from %s: %w", r.ID.Path(), evictErr)
			s.log.WarnContext(ctx, "could not evict files from a Mirror", "repo", r.ID.Path(), "error", evictErr.Error())
		} else {
			s.log.InfoContext(ctx, "files left the Arsenal of a Mirror", "repo", r.ID.Path(), "objects", len(gone))
		}
	}
	if err := s.scheduleSync(ctx, r); err != nil {
		return nil, errors.Join(err, evictErr)
	}
	if evictErr != nil {
		return nil, evictErr
	}
	return m, nil
}

// errSelectionChanged reports that a Mirror's selection changed while
// UpdateMirror worked out which files to evict.
var errSelectionChanged = errors.New("the Mirror's selection changed during the update")

// updateMirror saves u, with sel as the new selection when u has one. cur
// is the Mirror that sel and its evictions were worked out from; if its
// selection has changed since, nothing is saved.
func (s *Service) updateMirror(ctx context.Context, p model.Principal, r *repo.Repo, u MirrorUpdate, cur *Mirror, sel Selection) (*Mirror, error) {
	return s.mirrors.update(ctx, r.UUID, r.ID.Type, func(m *Mirror) error {
		if m.DetachedAt != nil {
			return ErrNotMirror
		}
		if u.Selection != nil {
			if !reflect.DeepEqual(m.Selection, cur.Selection) {
				return errSelectionChanged
			}
			m.Selection = sel
		}
		if u.Track != nil {
			if *u.Track && !m.Track {
				m.TrackUser = p.UserID
			}
			m.Track = *u.Track
		}
		if u.TrackRef != nil {
			m.TrackRef = *u.TrackRef
		}
		if u.Schedule != nil {
			m.Schedule = *u.Schedule
		}
		return nil
	})
}

// narrowed applies a new selection's dropped quants to old: the explicit
// paths of GGUF files of a quant that old has and sel does not go too
// (Pull-through adds each file it fetches as a path, so without this,
// clearing a quant would keep the files fetched that way). A selection that
// loses its last quant this way takes no files, not every file.
func narrowed(sel, old Selection) Selection {
	dropped := map[string]bool{}
	for _, q := range old.Quants {
		if !slices.Contains(sel.Quants, q) {
			dropped[q] = true
		}
	}
	if len(dropped) == 0 {
		return sel
	}
	sel.Paths = slices.DeleteFunc(slices.Clone(sel.Paths), func(p string) bool {
		return strings.HasSuffix(strings.ToLower(p), ".gguf") && dropped[index.QuantName(p)]
	})
	if len(sel.Paths) == 0 {
		sel.Paths = nil
	}
	if len(sel.Quants) == 0 && sel.All() {
		sel.None = true
	}
	return sel
}

// evictions returns the LFS files that the Mirror's old selection takes and
// sel does not, at its last synced Commit (or its tracked branch before the
// first sync), and that the Mirror holds. An object that a file sel takes
// also uses stays. Files at other Commits, such as a Parquet export, are
// not considered. Garbage collection deletes an evicted object once no Repo
// holds it and the grace period has passed, counted from the eviction.
func (s *Service) evictions(ctx context.Context, r *repo.Repo, m *Mirror, sel Selection) ([]repo.LFSRef, error) {
	if sel.All() || m.Selection.None {
		return nil, nil
	}
	commit := m.LastSyncedCommit
	if commit == "" {
		ref := m.TrackRef
		if ref == "" {
			ref = r.DefaultBranch
		}
		var err error
		if commit, err = s.opts.Repos.Resolve(ctx, r.ID, ref); err != nil {
			// No Commit yet: nothing has been pulled, so nothing to evict.
			return nil, nil //nolint:nilerr // see above
		}
	}
	entries, err := s.opts.Repos.Tree(ctx, r.ID, commit, "", repo.TreeOpts{Recursive: true})
	if err != nil {
		return nil, fmt.Errorf("evict from %s: list files at %s: %w", r.ID.Path(), commit.Short(), err)
	}
	sizes := map[string]int64{}
	for _, e := range entries {
		if e.Type == model.EntryFile {
			sizes[e.Path] = e.Size
		}
	}
	matcherFor := func(sel Selection) (*Matcher, error) {
		// Paths that no longer exist at the Commit select nothing here.
		sel.Paths = slices.DeleteFunc(slices.Clone(sel.Paths), func(p string) bool { _, ok := sizes[p]; return !ok })
		pats, err := DatasetPatterns(ctx, s.opts.Layout, r.ID, commit, sel)
		if err != nil {
			return nil, err
		}
		mt, err := NewMatcher(sel, sizes, pats)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidSelection, err)
		}
		return mt, nil
	}
	before, err := matcherFor(m.Selection)
	if err != nil {
		return nil, err
	}
	after, err := matcherFor(sel)
	if err != nil {
		return nil, err
	}
	kept := map[string]bool{}
	for _, e := range entries {
		if e.Type == model.EntryFile && e.LFS != nil && after.Match(e.Path) {
			kept[e.LFS.OID] = true
		}
	}
	var gone []repo.LFSRef
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Type != model.EntryFile || e.LFS == nil || !e.Present || kept[e.LFS.OID] || seen[e.LFS.OID] || !before.Match(e.Path) {
			continue
		}
		seen[e.LFS.OID] = true
		gone = append(gone, repo.LFSRef{OID: e.LFS.OID, Size: e.LFS.Size, Present: false})
	}
	return gone, nil
}

// Detach turns a Mirror into an ordinary Repo that keeps its history; the
// caller needs admin on the Repo.
func (s *Service) Detach(ctx context.Context, p model.Principal, r *repo.Repo) error {
	if err := s.opts.Authz.Can(ctx, p, auth.ActionAdmin, repoTarget(r)); err != nil {
		return err
	}
	now := s.opts.Now().UTC()
	if _, err := s.mirrors.update(ctx, r.UUID, r.ID.Type, func(m *Mirror) error {
		if m.DetachedAt != nil {
			return ErrNotMirror
		}
		m.DetachedAt, m.Track, m.Status = &now, false, MirrorDetached
		return nil
	}); err != nil {
		return err
	}
	if err := s.opts.Queue.DeleteSchedule(ctx, jobs.KindMirrorSync, r.UUID.String()); err != nil {
		return err
	}
	return s.opts.MirrorState.SetMirrorState(ctx, r.ID, false)
}

// UpdateAvailable reports whether the Upstream's tracked branch has moved
// past the Mirror's last synced Commit. It asks the Upstream, so callers
// use it on single-Repo views only, and bound it with ctx: the Client's
// own request timeout is the only other limit.
func (s *Service) UpdateAvailable(ctx context.Context, p model.Principal, r *repo.Repo) (bool, error) {
	m, up, err := s.Mirror(ctx, r)
	if err != nil || m.DetachedAt != nil || !up.Enabled {
		return false, err
	}
	cred, err := s.credentials(ctx, up, p.UserID)
	if err != nil {
		return false, err
	}
	info, err := s.opts.Client.RepoInfo(ctx, *up, cred, m.UpstreamRepo, m.TrackRef)
	if err != nil {
		return false, err
	}
	return !m.LastSyncedCommit.IsZero() && info.SHA != m.LastSyncedCommit, nil
}
