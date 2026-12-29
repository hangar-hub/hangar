package xet

import (
	"bytes"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/hangar-hub/hangar/internal/blob"
	"github.com/hangar-hub/hangar/internal/db"
	"github.com/hangar-hub/hangar/internal/model"
	"github.com/hangar-hub/hangar/internal/repo"
)

// The Xet read path (docs/spec/03-hf-api.md "Xet downloads"). An LFS object
// with a read index (index.go) can be downloaded through Xet: the Hub API
// names its file hash (X-Xet-Hash, xetHash), the client gets a read token,
// asks the CAS for the file's reconstruction, and fetches the virtual
// xorbs it lists from signed URLs. huggingface_hub downloads files over
// 50 GB only this way.

// ErrUnknownFile means the CAS has no read index for a file hash, the
// token's Repo does not hold the file, or Xet downloads are turned off.
var ErrUnknownFile = errors.New("xet: unknown file")

// ErrRangeNotSatisfiable means a range starts past the end of a file or
// xorb.
var ErrRangeNotSatisfiable = errors.New("xet: range not satisfiable")

// ErrBlocked means scan.block_unsafe_downloads refuses the file. Its text
// after "xet: blocked: " is the reason users see.
var ErrBlocked = errors.New("xet: blocked")

// DownloadGate decides which LFS objects of a Repo may download
// (scan.Gate.CheckObjects): a refused OID maps to the reason.
type DownloadGate interface {
	CheckObjects(ctx context.Context, repoUUID uuid.UUID, id model.RepoID, oids []string) (map[string]error, error)
}

// Reader is the Xet read path.
type Reader interface {
	// IssueReadToken returns a short-lived read token scoped to the Repo.
	// The caller checks that the principal may read the Repo's files.
	IssueReadToken(ctx context.Context, req TokenRequest) (Token, error)
	// VerifyToken checks a CAS Bearer token.
	VerifyToken(ctx context.Context, token string) (*Claims, error)
	// FileHashes returns the Xet file hash of each of oids that has a read
	// index, keyed by OID.
	FileHashes(ctx context.Context, oids []string) (map[string]string, error)
	// Reconstruct returns how to rebuild the file with the hash, or rng of
	// it, from virtual xorbs. The token's Repo must hold the file.
	Reconstruct(ctx context.Context, c *Claims, fileHash string, rng *blob.Range) (*Reconstruction, error)
	// OpenXorbData checks a signed xorb URL and returns rng of the xorb's
	// bytes (nil for all of them), the range it covers and the xorb's
	// length.
	OpenXorbData(ctx context.Context, ref XorbRef, rng *blob.Range) (io.ReadCloser, blob.Range, int64, error)
}

var _ Reader = (*Service)(nil)

// Reconstruction is the v1 reconstruction response (hub-docs xet
// file-reconstruction.md). Term ranges are chunk indexes, end exclusive;
// url_range is a byte range, end inclusive.
type Reconstruction struct {
	OffsetIntoFirstRange uint64                 `json:"offset_into_first_range"`
	Terms                []ReconstructionTerm   `json:"terms"`
	FetchInfo            map[string][]FetchInfo `json:"fetch_info"`
}

// ReconstructionTerm is one term: a range of chunks of one xorb.
type ReconstructionTerm struct {
	Hash           string     `json:"hash"`
	UnpackedLength uint32     `json:"unpacked_length"`
	Range          ChunkRange `json:"range"`
}

// ChunkRange is a range of chunk indexes, end exclusive.
type ChunkRange struct {
	Start uint32 `json:"start"`
	End   uint32 `json:"end"`
}

// FetchInfo tells the client where to fetch the chunks of a term.
type FetchInfo struct {
	Range    ChunkRange `json:"range"`
	URL      string     `json:"url"`
	URLRange ByteRange  `json:"url_range"`
}

// ByteRange is a byte range, end inclusive.
type ByteRange struct {
	Start uint64 `json:"start"`
	End   uint64 `json:"end"`
}

// XorbRef is a signed reference to a virtual xorb: the object, the xorb's
// position in its index, and the signature's expiry and value.
type XorbRef struct {
	OID     string
	Xorb    int
	Expires int64
	Sig     string
}

// xorbURLTTL bounds how long a signed xorb URL stays valid. Access is
// checked when the reconstruction is made, so a short lifetime limits how
// long a user keeps access after it is removed. hf_xet asks for a new
// reconstruction when a URL has expired.
const xorbURLTTL = 10 * time.Minute

// resolveRange returns the first and last byte of rng in an object of size
// bytes (all of it when rng is nil). rng.Start < 0 asks for the last
// -rng.Start bytes. It returns ErrRangeNotSatisfiable when no byte of rng
// is in the object.
func resolveRange(rng *blob.Range, size uint64) (uint64, uint64, error) {
	if size == 0 {
		return 0, 0, ErrRangeNotSatisfiable
	}
	if rng == nil {
		return 0, size - 1, nil
	}
	if rng.Start < 0 {
		n := uint64(-rng.Start)
		return size - min(n, size), size - 1, nil
	}
	if uint64(rng.Start) >= size {
		return 0, 0, ErrRangeNotSatisfiable
	}
	end := size - 1
	if rng.End >= 0 && uint64(rng.End) < end {
		end = uint64(rng.End)
	}
	return uint64(rng.Start), end, nil
}

// IndexKey returns the Blob store key of an object's read index.
func IndexKey(oid string) string { return blob.PrefixXetIndex + oid }

// IssueReadToken implements Reader. Anonymous principals get a token for
// public Repos; the caller has checked access.
func (s *Service) IssueReadToken(_ context.Context, req TokenRequest) (Token, error) {
	if s.downloadMinSize <= 0 {
		return Token{}, ErrUnknownFile
	}
	exp := s.now().Add(s.ttl).Truncate(time.Second).UTC()
	tok, err := s.signer.issue(Claims{
		UserID: req.Principal.UserID, Username: req.Principal.Username, Repo: req.Repo, RepoUUID: req.RepoUUID,
		Revision: req.Revision, Scope: ScopeRead, Expires: exp,
	})
	if err != nil {
		return Token{}, err
	}
	return Token{AccessToken: tok, Exp: exp.Unix(), CASURL: s.casURL}, nil
}

// FileHashes implements Reader.
func (s *Service) FileHashes(ctx context.Context, oids []string) (map[string]string, error) {
	out := map[string]string{}
	if s.downloadMinSize <= 0 {
		return out, nil
	}
	for start := 0; start < len(oids); start += 500 {
		var rows []db.XetIndex
		if err := s.db.NewSelect().Model(&rows).Column("oid", "xet_hash").
			Where("oid IN (?)", bun.List(oids[start:min(start+500, len(oids))])).Scan(ctx); err != nil {
			return nil, fmt.Errorf("xet: file hashes: %w", err)
		}
		for _, r := range rows {
			out[r.OID] = r.XetHash
		}
	}
	return out, nil
}

// Reconstruct implements Reader.
func (s *Service) Reconstruct(ctx context.Context, c *Claims, fileHash string, rng *blob.Range) (*Reconstruction, error) {
	if s.downloadMinSize <= 0 {
		return nil, ErrUnknownFile
	}
	// Only a read token: a write token with create_pr needs only the right
	// to discuss, which does not check gated access.
	if c == nil || c.Scope != ScopeRead {
		return nil, ErrScope
	}
	if !ValidHash(fileHash) {
		return nil, ErrUnknownFile
	}
	var row db.XetIndex
	err := s.db.NewSelect().Model(&row).Where("xet_hash = ?", fileHash).Limit(1).Scan(ctx)
	if db.IsNotFound(err) {
		return nil, ErrUnknownFile
	}
	if err != nil {
		return nil, fmt.Errorf("xet: reconstruction of %s: %w", fileHash, err)
	}
	held, err := s.db.NewSelect().Model((*db.RepoLFS)(nil)).
		Where("repo_id = ? AND oid = ? AND present", c.RepoUUID, row.OID).Exists(ctx)
	if err != nil {
		return nil, fmt.Errorf("xet: reconstruction of %s: %w", fileHash, err)
	}
	if !held {
		return nil, ErrUnknownFile
	}
	// The signed xorb URLs are only handed out here, so checking the gate
	// here covers the xorb downloads as well.
	if s.downloads != nil {
		blocked, err := s.downloads.CheckObjects(ctx, c.RepoUUID, c.Repo, []string{row.OID})
		if err != nil {
			return nil, fmt.Errorf("xet: reconstruction of %s: %w", fileHash, err)
		}
		if reason := blocked[row.OID]; reason != nil {
			return nil, fmt.Errorf("%w: %w", ErrBlocked, reason)
		}
	}
	idx, err := s.readIndex(ctx, row.OID)
	if err != nil {
		return nil, err
	}
	start, end, err := resolveRange(rng, idx.Size)
	if err != nil {
		return nil, err
	}
	out := &Reconstruction{Terms: []ReconstructionTerm{}, FetchInfo: map[string][]FetchInfo{}}
	exp := s.now().Add(min(s.ttl, xorbURLTTL)).Truncate(time.Second).Unix()
	first := true
	for i, x := range idx.Xorbs {
		if x.RawEnd() <= start || x.RawStart > end {
			continue
		}
		if first {
			out.OffsetIntoFirstRange = start - x.RawStart
			first = false
		}
		h := x.Hash.String()
		cr := ChunkRange{Start: 0, End: x.Chunks}
		out.Terms = append(out.Terms, ReconstructionTerm{Hash: h, UnpackedLength: x.RawLength, Range: cr})
		ref := XorbRef{OID: row.OID, Xorb: i, Expires: exp}
		out.FetchInfo[h] = append(out.FetchInfo[h], FetchInfo{
			Range: cr, URL: s.xorbURL(ref), URLRange: ByteRange{Start: 0, End: uint64(x.SerializedLength) - 1},
		})
	}
	return out, nil
}

// xorbURL returns the signed URL of a virtual xorb. hf_xet fetches it
// with no Authorization header, so the URL carries its own signature.
func (s *Service) xorbURL(ref XorbRef) string {
	q := url.Values{"e": {strconv.FormatInt(ref.Expires, 10)}, "s": {s.xorbSig(ref)}}
	return s.casURL + "/v1/xorb-data/" + ref.OID + "/" + strconv.Itoa(ref.Xorb) + "?" + q.Encode()
}

func (s *Service) xorbSig(ref XorbRef) string {
	return s.signer.mac("xorb-data\x00" + ref.OID + "\x00" + strconv.Itoa(ref.Xorb) + "\x00" + strconv.FormatInt(ref.Expires, 10))
}

// OpenXorbData implements Reader.
func (s *Service) OpenXorbData(ctx context.Context, ref XorbRef, rng *blob.Range) (io.ReadCloser, blob.Range, int64, error) {
	if s.downloadMinSize <= 0 {
		return nil, blob.Range{}, 0, ErrUnknownFile
	}
	if !hmac.Equal([]byte(ref.Sig), []byte(s.xorbSig(ref))) || s.now().After(time.Unix(ref.Expires, 0).Add(s.skew)) {
		return nil, blob.Range{}, 0, ErrInvalidToken
	}
	idx, err := s.readIndex(ctx, ref.OID)
	if err != nil {
		return nil, blob.Range{}, 0, err
	}
	if ref.Xorb < 0 || ref.Xorb >= len(idx.Xorbs) {
		return nil, blob.Range{}, 0, ErrUnknownFile
	}
	x := idx.Xorbs[ref.Xorb]
	total := int64(x.SerializedLength)
	first, last, err := resolveRange(rng, uint64(x.SerializedLength))
	if err != nil {
		return nil, blob.Range{}, total, err
	}
	r := blob.Range{Start: int64(first), End: int64(last)} //nolint:gosec // at most MaxXorbBytes.
	sizes, err := s.chunkSizes(ctx, ref.OID, idx, x)
	if err != nil {
		return nil, blob.Range{}, 0, err
	}
	rc, err := openXorbData(ctx, s.lfs, ref.OID, x, sizes, r)
	if err != nil {
		return nil, blob.Range{}, 0, err
	}
	return rc, r, total, nil
}

// readIndex returns the header and xorb table of an object's read index,
// from a small cache: a download asks for it once for each reconstruction
// and xorb request.
func (s *Service) readIndex(ctx context.Context, oid string) (*ReadIndex, error) {
	if idx, ok := s.readIndexes.get(oid); ok {
		return idx, nil
	}
	rc, _, err := s.blobs.Get(ctx, IndexKey(oid), nil)
	if errors.Is(err, blob.ErrNotFound) {
		// A row without its index: a GC run and a new index of the same
		// object overlapped. Delete the row, so the xet.index Job indexes
		// the object again and the Hub API stops naming its file hash.
		if _, derr := s.db.NewDelete().Model((*db.XetIndex)(nil)).Where("oid = ?", oid).Exec(ctx); derr != nil {
			return nil, fmt.Errorf("xet: read index of %s: %w", oid, derr)
		}
		s.log.WarnContext(ctx, "deleted a Xet read index record whose index is missing", "oid", oid)
		return nil, ErrUnknownFile
	}
	if err != nil {
		return nil, fmt.Errorf("xet: read index of %s: %w", oid, err)
	}
	defer func() { _ = rc.Close() }()
	idx, err := ParseIndexHeader(rc)
	if err != nil {
		return nil, fmt.Errorf("xet: read index of %s: %w", oid, err)
	}
	s.readIndexes.put(oid, idx)
	return idx, nil
}

// chunkSizes reads the lengths of one xorb's chunks from the index.
func (s *Service) chunkSizes(ctx context.Context, oid string, idx *ReadIndex, x IndexXorb) ([]uint32, error) {
	start := idx.chunkTableOffset() + int64(x.FirstChunk)*4
	rc, _, err := s.blobs.Get(ctx, IndexKey(oid), &blob.Range{Start: start, End: start + int64(x.Chunks)*4 - 1})
	if err != nil {
		return nil, fmt.Errorf("xet: chunk lengths of %s: %w", oid, err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, int64(x.Chunks)*4+1))
	if err != nil {
		return nil, fmt.Errorf("xet: chunk lengths of %s: %w", oid, err)
	}
	return parseChunkSizes(b, x.Chunks, x.RawLength)
}

// openXorbData returns bytes r of a virtual xorb: each chunk of the object
// behind an uncompressed chunk header (CompressionNone), made as they are
// read from one ranged read of the object. The read covers only the chunks
// that r touches.
func openXorbData(ctx context.Context, lfs repo.LFSStore, oid string, x IndexXorb, sizes []uint32, r blob.Range) (io.ReadCloser, error) {
	// Find the chunk that byte r.Start of the xorb falls in.
	var serial, raw int64
	k := 0
	for ; k < len(sizes); k++ {
		next := serial + chunkHeaderSize + int64(sizes[k])
		if next > r.Start {
			break
		}
		serial, raw = next, raw+int64(sizes[k])
	}
	// Find the chunk that byte r.End falls in, and the raw bytes up to its
	// end.
	endSerial, rawEnd := serial, raw
	m := k
	for ; m < len(sizes); m++ {
		endSerial += chunkHeaderSize + int64(sizes[m])
		rawEnd += int64(sizes[m])
		if endSerial > r.End {
			m++
			break
		}
	}
	body, _, err := lfs.Open(ctx, oid, &blob.Range{Start: int64(x.RawStart) + raw, End: int64(x.RawStart) + rawEnd - 1}) //nolint:gosec // offsets within the object, which is smaller than 2^63 bytes.
	if err != nil {
		return nil, fmt.Errorf("xet: open %s: %w", oid, err)
	}
	d := &xorbData{body: body, sizes: sizes[k:m]}
	if _, err := io.CopyN(io.Discard, d, r.Start-serial); err != nil {
		_ = body.Close()
		return nil, fmt.Errorf("xet: open %s: %w", oid, err)
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(d, r.End-r.Start+1), body}, nil
}

// xorbData serialises chunks read from body: for each length in sizes, a
// chunk header and then that many bytes of body.
type xorbData struct {
	body   io.Reader
	sizes  []uint32
	header bytes.Reader
	left   int64 // bytes of the current chunk still to copy from body
}

func (d *xorbData) Read(p []byte) (int, error) {
	for {
		if d.header.Len() > 0 {
			return d.header.Read(p)
		}
		if d.left > 0 {
			n, err := d.body.Read(p[:min(int64(len(p)), d.left)])
			d.left -= int64(n)
			if errors.Is(err, io.EOF) && d.left > 0 {
				err = io.ErrUnexpectedEOF
			} else if errors.Is(err, io.EOF) {
				err = nil
			}
			return n, err
		}
		if len(d.sizes) == 0 {
			return 0, io.EOF
		}
		n := d.sizes[0]
		d.sizes = d.sizes[1:]
		h := ChunkHeader{CompressedSize: n, Scheme: CompressionNone, Size: n}.Marshal()
		d.header.Reset(h[:])
		d.left = int64(n)
	}
}

// readIndexCache keeps the headers and xorb tables of recently read indexes.
// A 2 TiB object has about 32,000 xorbs, so an entry is at most about
// 2 MB.
type readIndexCache struct {
	mu      sync.Mutex
	entries map[string]*ReadIndex
	order   []string
}

const readIndexCacheEntries = 16

func (c *readIndexCache) get(oid string) (*ReadIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx, ok := c.entries[oid]
	return idx, ok
}

func (c *readIndexCache) put(oid string, idx *ReadIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]*ReadIndex{}
	}
	if _, ok := c.entries[oid]; !ok {
		c.order = append(c.order, oid)
	}
	c.entries[oid] = idx
	for len(c.order) > readIndexCacheEntries {
		delete(c.entries, c.order[0])
		c.order = c.order[1:]
	}
}

// forget drops an object's index from the cache.
func (c *readIndexCache) forget(oid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, oid)
}
