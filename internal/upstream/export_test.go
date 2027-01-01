package upstream

import (
	"context"
	"testing"
	"time"

	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
)

// SetTestTimeout changes the connection test bound for one test.
func SetTestTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := testTimeout
	testTimeout = d
	t.Cleanup(func() { testTimeout = old })
}

// ErrSelectionChanged is errSelectionChanged, for tests.
var ErrSelectionChanged = errSelectionChanged

// SaveMirrorFrom runs one save of UpdateMirror with cur as the Mirror the
// new selection was worked out from.
func (s *Service) SaveMirrorFrom(ctx context.Context, p model.Principal, r *repo.Repo, u MirrorUpdate, cur *Mirror) (*Mirror, error) {
	return s.updateMirror(ctx, p, r, u, cur, *u.Selection)
}
