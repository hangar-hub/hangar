package xet_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/blob"
	"github.com/hangar-hub/hangar/internal/db"
	"github.com/hangar-hub/hangar/internal/db/dbtest"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/xet"
)

// readEnv is an env with one random object stored and held by a Repo.
type readEnv struct {
	*env
	data   []byte
	oid    string
	repoID uuid.UUID
}

func newReadEnv(t *testing.T, size int) *readEnv {
	t.Helper()
	xet.SetIndexXorbBytes(t, 1<<20)
	e := &readEnv{env: newEnv(t, dbtest.SQLite(t), func(o *xet.Options) { o.DownloadMinSize = 1 })}
	rng := rand.New(rand.NewPCG(7, 8))
	e.data = make([]byte, size)
	for i := range e.data {
		e.data[i] = byte(rng.Uint32())
	}
	sum := sha256.Sum256(e.data)
	e.oid = hex.EncodeToString(sum[:])
	ctx := context.Background()
	_, err := e.lfs.Ingest(ctx, e.oid, int64(size), bytes.NewReader(e.data))
	require.NoError(t, err)
	ns := &db.Namespace{ID: db.NewID(), Name: "alice", Kind: "org"}
	_, err = e.db.NewInsert().Model(ns).Exec(ctx)
	require.NoError(t, err)
	r := &db.Repo{ID: db.NewID(), NamespaceID: ns.ID, Name: "tiny", Type: "model", Visibility: "public",
		DefaultBranch: "main", HeadRef: "refs/heads/main", Tags: []string{}, Settings: map[string]any{}, Gating: map[string]any{}}
	_, err = e.db.NewInsert().Model(r).Exec(ctx)
	require.NoError(t, err)
	_, err = e.db.NewInsert().Model(&db.RepoLFS{RepoID: r.ID, OID: e.oid, Size: int64(size), Present: true}).Exec(ctx)
	require.NoError(t, err)
	e.repoID = r.ID
	return e
}

// readClaims returns a verified read token for the Repo.
func (e *readEnv) readClaims(t *testing.T, repoUUID uuid.UUID) *xet.Claims {
	t.Helper()
	tok, err := e.svc.IssueReadToken(context.Background(), xet.TokenRequest{Principal: alice(), Repo: aliceRepo, RepoUUID: repoUUID, Revision: "main"})
	require.NoError(t, err)
	c, err := e.svc.VerifyToken(context.Background(), tok.AccessToken)
	require.NoError(t, err)
	require.Equal(t, xet.ScopeRead, c.Scope)
	return c
}

// fetch downloads rng of a xorb through its signed URL.
func (e *readEnv) fetch(t *testing.T, rawURL string, rng *blob.Range) []byte {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	segs := strings.Split(strings.TrimPrefix(u.Path, "/xet-cas/v1/xorb-data/"), "/")
	require.Len(t, segs, 2)
	n, err := strconv.Atoi(segs[1])
	require.NoError(t, err)
	exp, err := strconv.ParseInt(u.Query().Get("e"), 10, 64)
	require.NoError(t, err)
	rc, _, _, err := e.svc.OpenXorbData(context.Background(), xet.XorbRef{OID: segs[0], Xorb: n, Expires: exp, Sig: u.Query().Get("s")}, rng)
	require.NoError(t, err)
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return b
}

// rebuild follows a reconstruction as hf_xet does: it fetches each term's
// xorb, parses it strictly, checks the xorb hash against the term, and
// joins the chunks, skipping offset_into_first_range bytes.
func (e *readEnv) rebuild(t *testing.T, rec *xet.Reconstruction) []byte {
	t.Helper()
	var out bytes.Buffer
	for _, term := range rec.Terms {
		fi := rec.FetchInfo[term.Hash]
		require.Len(t, fi, 1)
		b := e.fetch(t, fi[0].URL, &blob.Range{Start: int64(fi[0].URLRange.Start), End: int64(fi[0].URLRange.End)})
		var raw bytes.Buffer
		idx, err := xet.ParseXorb(bytes.NewReader(b), &raw)
		require.NoError(t, err)
		require.Equal(t, term.Hash, idx.Hash().String(), "the virtual xorb has the hash the term names")
		require.EqualValues(t, term.UnpackedLength, idx.RawSize())
		// Scheme None: the chunk data is the chunks' bytes behind 8-byte headers.
		for _, c := range idx.Chunks {
			out.Write(b[c.Offset+8 : c.Offset+8+c.Size])
		}
	}
	return out.Bytes()[rec.OffsetIntoFirstRange:]
}

// TestXetReadPath indexes an object, then downloads it through Xet: whole,
// and a range in the middle that starts and ends inside xorbs.
func TestXetReadPath(t *testing.T) {
	e := newReadEnv(t, 6<<20+12345)
	ctx := context.Background()

	var chunks []xet.Chunk
	require.NoError(t, xet.SplitChunks(bytes.NewReader(e.data), func(c []byte) error {
		chunks = append(chunks, xet.Chunk{Hash: xet.ChunkHash(c), Size: uint64(len(c))})
		return nil
	}))
	hash, err := e.svc.IndexObject(ctx, e.oid, nil)
	require.NoError(t, err)
	require.Equal(t, xet.FileHash(chunks), hash, "the index names the Xet file hash of the object")
	hashes, err := e.svc.FileHashes(ctx, []string{e.oid, strings.Repeat("0", 64)})
	require.NoError(t, err)
	require.Equal(t, map[string]string{e.oid: hash.String()}, hashes)

	c := e.readClaims(t, e.repoID)
	rec, err := e.svc.Reconstruct(ctx, c, hash.String(), nil)
	require.NoError(t, err)
	require.Greater(t, len(rec.Terms), 3, "the object spans several virtual xorbs")
	require.Equal(t, e.data, e.rebuild(t, rec))

	start, end := int64(1<<20+777), int64(4<<20+3)
	rec, err = e.svc.Reconstruct(ctx, c, hash.String(), &blob.Range{Start: start, End: end})
	require.NoError(t, err)
	got := e.rebuild(t, rec)
	require.GreaterOrEqual(t, int64(len(got)), end-start+1)
	require.Equal(t, e.data[start:end+1], got[:end-start+1], "a range rebuilds from offset_into_first_range")

	_, err = e.svc.Reconstruct(ctx, c, hash.String(), &blob.Range{Start: int64(len(e.data)), End: -1})
	require.ErrorIs(t, err, xet.ErrRangeNotSatisfiable)
}

// TestXorbDataRanges reads parts of a virtual xorb and checks them against
// the whole.
func TestXorbDataRanges(t *testing.T) {
	e := newReadEnv(t, 3<<20)
	ctx := context.Background()
	hash, err := e.svc.IndexObject(ctx, e.oid, nil)
	require.NoError(t, err)
	rec, err := e.svc.Reconstruct(ctx, e.readClaims(t, e.repoID), hash.String(), nil)
	require.NoError(t, err)
	u := rec.FetchInfo[rec.Terms[1].Hash][0].URL
	whole := e.fetch(t, u, nil)
	for _, r := range [][2]int64{{0, 7}, {5, 20}, {8, 100000}, {int64(len(whole)) - 9, int64(len(whole)) - 1}, {70000, -1}} {
		want := whole[r[0]:]
		if r[1] >= 0 {
			want = whole[r[0] : r[1]+1]
		}
		require.Equal(t, want, e.fetch(t, u, &blob.Range{Start: r[0], End: r[1]}), "range %v", r)
	}
	require.Equal(t, whole[len(whole)-10:], e.fetch(t, u, &blob.Range{Start: -10, End: -1}), "a suffix range")
	require.Equal(t, whole, e.fetch(t, u, &blob.Range{Start: -int64(len(whole)) - 5, End: -1}), "a suffix longer than the xorb")

	// A suffix range of the file.
	c := e.readClaims(t, e.repoID)
	rec, err = e.svc.Reconstruct(ctx, c, hash.String(), &blob.Range{Start: -100, End: -1})
	require.NoError(t, err)
	last := rec.Terms[len(rec.Terms)-1]
	require.Len(t, rec.Terms, 1)
	require.Equal(t, uint64(last.UnpackedLength)-100, rec.OffsetIntoFirstRange)
}

// TestParseByteRange checks the Range headers the CAS accepts. A header it
// cannot use is ignored (nil), so the whole body is sent.
func TestParseByteRange(t *testing.T) {
	for v, want := range map[string]*blob.Range{
		"":               nil,
		"bytes=0-9":      {Start: 0, End: 9},
		"bytes=5-":       {Start: 5, End: -1},
		"bytes=-20":      {Start: -20, End: -1},
		" bytes= 3 - 4 ": {Start: 3, End: 4},
		"bytes=9-3":      nil,
		"bytes=0-1,4-5":  nil,
		"items=0-9":      nil,
		"bytes=x-9":      nil,
		"bytes=-x":       nil,
		"bytes=-":        nil,
		"bytes=-1-2":     nil,
	} {
		require.Equal(t, want, xet.ParseByteRange(v), "%q", v)
	}
	r := xet.ParseByteRange("bytes=-0")
	require.NotNil(t, r)
	require.Positive(t, r.Start, "bytes=-0 is not satisfiable")
}

// TestIndexFailureBackoff checks that an object that cannot be indexed,
// here one whose stored bytes no longer match its SHA-256, gets no file
// hash and is tried again only after a back-off that doubles.
func TestIndexFailureBackoff(t *testing.T) {
	e := newReadEnv(t, 2<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	_, err := e.db.NewInsert().Model(&db.LFSObject{OID: e.oid, Size: int64(len(e.data)), StorageKey: "lfs/" + e.oid, VerifiedAt: &now, LastReferencedAt: now}).Exec(ctx)
	require.NoError(t, err)
	damaged := bytes.Clone(e.data)
	damaged[12345] ^= 1
	require.NoError(t, e.blobs.Put(ctx, model.LFSObjectKey(e.oid), bytes.NewReader(damaged), int64(len(damaged))))
	svc, err := xet.New(xet.Options{DB: e.db, Blobs: e.blobs, LFS: e.gc, InstanceKey: testKey, CASURL: "https://hangar.example.com/xet-cas",
		Now: e.clock, DownloadMinSize: 1 << 20})
	require.NoError(t, err)

	tries := func() int64 {
		t.Helper()
		res, err := svc.IndexMissing(ctx, nil)
		require.NoError(t, err)
		require.Zero(t, res.Indexed)
		return res.Failed
	}
	require.EqualValues(t, 1, tries(), "the damaged object fails")
	hashes, err := svc.FileHashes(ctx, []string{e.oid})
	require.NoError(t, err)
	require.Empty(t, hashes, "a damaged object gets no file hash")
	require.EqualValues(t, 0, tries(), "not again at once")
	e.advance(61 * time.Minute)
	require.EqualValues(t, 1, tries(), "again after an hour")
	e.advance(61 * time.Minute)
	require.EqualValues(t, 0, tries(), "the second wait is two hours")

	require.NoError(t, e.blobs.Put(ctx, model.LFSObjectKey(e.oid), bytes.NewReader(e.data), int64(len(e.data))))
	e.advance(time.Hour)
	res, err := svc.IndexMissing(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, res.Indexed)
	n, err := e.db.NewSelect().Model((*db.XetIndexFailure)(nil)).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "a success clears the failure")
}

// TestMissingIndexHeals checks that a record whose index blob is gone is
// deleted when a download finds it, so the object is indexed again.
func TestMissingIndexHeals(t *testing.T) {
	e := newReadEnv(t, 2<<20)
	ctx := context.Background()
	hash, err := e.svc.IndexObject(ctx, e.oid, nil)
	require.NoError(t, err)
	require.NoError(t, e.blobs.Delete(ctx, xet.IndexKey(e.oid)))
	_, err = e.svc.Reconstruct(ctx, e.readClaims(t, e.repoID), hash.String(), nil)
	require.ErrorIs(t, err, xet.ErrUnknownFile)
	hashes, err := e.svc.FileHashes(ctx, []string{e.oid})
	require.NoError(t, err)
	require.Empty(t, hashes, "the Hub API no longer names the file hash")
}

// TestXetReadRefusals checks that the CAS refuses a token for a Repo that
// does not hold the file, a tampered or expired xorb URL, and an unknown
// file hash.
func TestXetReadRefusals(t *testing.T) {
	e := newReadEnv(t, 2<<20)
	ctx := context.Background()
	hash, err := e.svc.IndexObject(ctx, e.oid, nil)
	require.NoError(t, err)

	_, err = e.svc.Reconstruct(ctx, e.readClaims(t, uuid.New()), hash.String(), nil)
	require.ErrorIs(t, err, xet.ErrUnknownFile, "another Repo's token")
	_, err = e.svc.Reconstruct(ctx, e.readClaims(t, e.repoID), strings.Repeat("ab", 32), nil)
	require.ErrorIs(t, err, xet.ErrUnknownFile)
	// A write token (create_pr needs only the right to discuss, which does
	// not check gated access) does not read.
	wtok, err := e.svc.IssueWriteToken(ctx, xet.TokenRequest{Principal: alice(), Repo: aliceRepo, RepoUUID: e.repoID, Revision: "main", CreatePR: true})
	require.NoError(t, err)
	wc, err := e.svc.VerifyToken(ctx, wtok.AccessToken)
	require.NoError(t, err)
	_, err = e.svc.Reconstruct(ctx, wc, hash.String(), nil)
	require.ErrorIs(t, err, xet.ErrScope, "a write token")

	rec, err := e.svc.Reconstruct(ctx, e.readClaims(t, e.repoID), hash.String(), nil)
	require.NoError(t, err)
	u, err := url.Parse(rec.FetchInfo[rec.Terms[0].Hash][0].URL)
	require.NoError(t, err)
	segs := strings.Split(strings.TrimPrefix(u.Path, "/xet-cas/v1/xorb-data/"), "/")
	exp, _ := strconv.ParseInt(u.Query().Get("e"), 10, 64)
	ref := xet.XorbRef{OID: segs[0], Xorb: 1, Expires: exp, Sig: u.Query().Get("s")}
	_, _, _, err = e.svc.OpenXorbData(ctx, ref, nil)
	require.ErrorIs(t, err, xet.ErrInvalidToken, "the signature covers the xorb")
	ref.Xorb, ref.Expires = 0, exp+3600
	_, _, _, err = e.svc.OpenXorbData(ctx, ref, nil)
	require.ErrorIs(t, err, xet.ErrInvalidToken, "the signature covers the expiry")
	ref.Expires = exp
	e.advance(2 * time.Hour)
	_, _, _, err = e.svc.OpenXorbData(ctx, ref, nil)
	require.ErrorIs(t, err, xet.ErrInvalidToken, "an expired URL")
}

// TestIndexMissingAndPrune runs the xet.index logic over the objects GC
// knows: it indexes a large verified object, skips a small one, and GC
// removes the index once the object is gone. A disabled service does no
// indexing.
func TestIndexMissingAndPrune(t *testing.T) {
	e := newReadEnv(t, 2<<20)
	ctx := context.Background()
	now := time.Now().UTC()
	small := []byte("too small to index")
	ssum := sha256.Sum256(small)
	smallOID := hex.EncodeToString(ssum[:])
	_, err := e.lfs.Ingest(ctx, smallOID, int64(len(small)), bytes.NewReader(small))
	require.NoError(t, err)
	for oid, size := range map[string]int64{e.oid: int64(len(e.data)), smallOID: int64(len(small))} {
		_, err := e.db.NewInsert().Model(&db.LFSObject{OID: oid, Size: size, StorageKey: "lfs/" + oid, VerifiedAt: &now, LastReferencedAt: now}).Exec(ctx)
		require.NoError(t, err)
	}
	// A disabled service returns before reading or indexing the stored object.
	disabled, err := xet.New(xet.Options{DB: e.db, Blobs: e.blobs, LFS: e.gc, InstanceKey: testKey, CASURL: "https://hangar.example.com/xet-cas",
		Now: e.clock, DownloadMinSize: 0})
	require.NoError(t, err)
	disabledRes, err := disabled.IndexMissing(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, xet.IndexResult{}, disabledRes)
	disabledHashes, err := disabled.FileHashes(ctx, []string{e.oid})
	require.NoError(t, err)
	require.Empty(t, disabledHashes)
	_, err = e.blobs.Stat(ctx, xet.IndexKey(e.oid))
	require.ErrorIs(t, err, blob.ErrNotFound)

	svc, err := xet.New(xet.Options{DB: e.db, Blobs: e.blobs, LFS: e.gc, InstanceKey: testKey, CASURL: "https://hangar.example.com/xet-cas",
		Now: e.clock, DownloadMinSize: 1 << 20})
	require.NoError(t, err)

	res, err := svc.IndexMissing(ctx, nil)
	require.NoError(t, err)
	require.Equal(t, xet.IndexResult{Indexed: 1, Bytes: int64(len(e.data))}, res)
	hashes, err := svc.FileHashes(ctx, []string{e.oid, smallOID})
	require.NoError(t, err)
	require.Len(t, hashes, 1)

	// Even with an existing read index, a disabled service refuses Xet reads.
	disabledHashes, err = disabled.FileHashes(ctx, []string{e.oid})
	require.NoError(t, err)
	require.Empty(t, disabledHashes)
	_, err = disabled.IssueReadToken(ctx, xet.TokenRequest{Principal: alice(), Repo: aliceRepo, RepoUUID: e.repoID, Revision: "main"})
	require.ErrorIs(t, err, xet.ErrUnknownFile)
	_, err = disabled.Reconstruct(ctx, e.readClaims(t, e.repoID), hashes[e.oid], nil)
	require.ErrorIs(t, err, xet.ErrUnknownFile)
	_, _, _, err = disabled.OpenXorbData(ctx, xet.XorbRef{OID: e.oid}, nil)
	require.ErrorIs(t, err, xet.ErrUnknownFile)

	res, err = svc.IndexMissing(ctx, nil)
	require.NoError(t, err)
	require.Zero(t, res.Indexed, "an indexed object is not indexed again")

	e.gc.remove(e.oid)
	e.advance(time.Minute)
	gc, err := svc.CollectGarbage(ctx, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, gc.IndexesPruned)
	hashes, err = svc.FileHashes(ctx, []string{e.oid})
	require.NoError(t, err)
	require.Empty(t, hashes)
	_, err = e.blobs.Stat(ctx, xet.IndexKey(e.oid))
	require.ErrorIs(t, err, blob.ErrNotFound)
}

// TestIndexStopsWhenCancelled: a worker that shuts down cancels its running
// Jobs and waits for them, so indexing must stop part way through an
// object, not read the rest of it. The stopped object does not count as a
// failure, which would delay it by an hour; the next run indexes it.
func TestIndexStopsWhenCancelled(t *testing.T) {
	const size = 16 << 20
	e := newReadEnv(t, size)
	now := time.Now().UTC()
	_, err := e.db.NewInsert().Model(&db.LFSObject{OID: e.oid, Size: size, StorageKey: "lfs/" + e.oid, VerifiedAt: &now, LastReferencedAt: now}).
		Exec(context.Background())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var read int64
	_, err = e.svc.IndexObject(ctx, e.oid, func(done int64) {
		cancel()
		read = done
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Positive(t, read, "indexing had started")
	require.Less(t, read, int64(size/2), "indexing stops at the next read of the object")

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	res, err := e.svc.IndexMissing(ctx, func(xet.IndexResult, string) { cancel() })
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, xet.IndexResult{}, res)

	res, err = e.svc.IndexMissing(context.Background(), nil)
	require.NoError(t, err)
	require.Equal(t, xet.IndexResult{Indexed: 1, Bytes: size}, res, "the next run indexes the object at once")
}
