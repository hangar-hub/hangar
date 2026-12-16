package xet

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// A read index describes a stored LFS object as Xet sees it, so that the
// object can be downloaded through Xet without storing it a second time
// (docs/spec/03-hf-api.md "Xet downloads"). The object is cut into
// content-defined chunks (SplitChunks) and the chunks are grouped, in
// order, into virtual xorbs: groups of at most MaxXorbChunks chunks and
// indexXorbBytes bytes. A virtual xorb is never stored. Its bytes are the
// chunks of the object, each behind an uncompressed chunk header, made as
// they are read (xorbData).
//
// The index keeps what reconstruction and xorb reads need: the file hash,
// one entry for each virtual xorb, and the length of every chunk. It does
// not keep chunk hashes; they are only needed to compute the xorb and file
// hashes, once, when the index is built.
//
// Layout, little-endian:
//
//	header      readIndexHeaderSize bytes: magic, object size, xorb count,
//	            chunk count, file hash
//	xorb table  readIndexXorbSize bytes for each xorb: xorb hash, first chunk,
//	            chunk count, offset of its first byte in the object, raw
//	            length, serialised length
//	chunk table 4 bytes for each chunk: its length

const (
	readIndexMagic      = "HXRIDX01"
	readIndexHeaderSize = 64
	readIndexXorbSize   = 64
	// IndexMaxChunks bounds the chunk count an index may describe: an
	// object of up to 2 TiB at the minimum chunk size. It keeps a corrupt
	// header from asking for an absurd amount of memory.
	IndexMaxChunks = 1 << 28
)

// indexXorbBytes is the most raw bytes a virtual xorb holds. It is a
// variable so tests can make small xorbs.
var indexXorbBytes = MaxXorbBytes - MaxXorbChunks*chunkHeaderSize

// ErrBadIndex reports a read index that cannot be parsed.
var ErrBadIndex = errors.New("xet: bad read index")

// IndexXorb is one virtual xorb of a read index.
type IndexXorb struct {
	Hash Hash
	// FirstChunk is the index of its first chunk in the object.
	FirstChunk uint32
	// Chunks is its chunk count.
	Chunks uint32
	// RawStart is the offset of its first byte in the object.
	RawStart uint64
	// RawLength is the sum of its chunk lengths.
	RawLength uint32
	// SerializedLength is RawLength plus one chunk header for each chunk.
	SerializedLength uint32
}

// RawEnd is the offset just past its last byte in the object.
func (x IndexXorb) RawEnd() uint64 { return x.RawStart + uint64(x.RawLength) }

// ReadIndex is the header and xorb table of a read index.
type ReadIndex struct {
	Size     uint64
	FileHash Hash
	Chunks   uint32
	Xorbs    []IndexXorb
}

// chunkTableOffset is where the chunk table starts in the marshalled index.
func (x *ReadIndex) chunkTableOffset() int64 {
	return int64(readIndexHeaderSize) + int64(len(x.Xorbs))*readIndexXorbSize
}

// BuildIndex chunks r, which holds an object of size bytes, and returns
// its read index and the length of every chunk. It fails if r does not
// hold exactly size bytes. progress, which may be nil, gets the bytes read
// so far.
func BuildIndex(r io.Reader, size int64, progress func(done int64)) (*ReadIndex, []uint32, error) {
	var (
		file     merkleBuilder
		hasher   = newChunkHasher()
		idx      = &ReadIndex{}
		sizes    []uint32
		pending  []Chunk // the chunks of the xorb being filled
		xorb     IndexXorb
		done     int64
		lastNote int64
	)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		xorb.Hash = XorbHash(pending)
		xorb.SerializedLength = xorb.RawLength + uint32(len(pending))*chunkHeaderSize //nolint:gosec // at most MaxXorbChunks.
		idx.Xorbs = append(idx.Xorbs, xorb)
		xorb = IndexXorb{FirstChunk: uint32(len(sizes)), RawStart: uint64(done)} //nolint:gosec // bounded by IndexMaxChunks.
		pending = pending[:0]
	}
	err := SplitChunks(r, func(data []byte) error {
		n := len(data)
		if len(pending) == MaxXorbChunks || int(xorb.RawLength)+n > indexXorbBytes {
			flush()
		}
		if len(sizes) == IndexMaxChunks {
			return fmt.Errorf("%w: more than %d chunks", ErrTooLarge, IndexMaxChunks)
		}
		c := Chunk{Hash: hasher.sum(data), Size: uint64(n)}
		file.add(c)
		pending = append(pending, c)
		sizes = append(sizes, uint32(n)) //nolint:gosec // a chunk is at most MaxChunkSize.
		xorb.Chunks++
		xorb.RawLength += uint32(n) //nolint:gosec // at most indexXorbBytes.
		done += int64(n)
		if progress != nil && done-lastNote >= 1<<20 {
			progress(done)
			lastNote = done
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	flush()
	if done != size {
		return nil, nil, fmt.Errorf("xet: the object has %d bytes, expected %d", done, size)
	}
	if progress != nil {
		progress(done)
	}
	idx.Size, idx.Chunks, idx.FileHash = uint64(done), uint32(len(sizes)), file.fileHash() //nolint:gosec // bounded by IndexMaxChunks.
	return idx, sizes, nil
}

// MarshalIndex returns the stored form of an index and its chunk lengths.
func MarshalIndex(idx *ReadIndex, sizes []uint32) []byte {
	b := make([]byte, idx.chunkTableOffset()+int64(len(sizes))*4)
	copy(b, readIndexMagic)
	binary.LittleEndian.PutUint64(b[8:], idx.Size)
	binary.LittleEndian.PutUint32(b[16:], uint32(len(idx.Xorbs))) //nolint:gosec // bounded by IndexMaxChunks.
	binary.LittleEndian.PutUint32(b[20:], idx.Chunks)
	copy(b[24:56], idx.FileHash[:])
	for i, x := range idx.Xorbs {
		e := b[readIndexHeaderSize+i*readIndexXorbSize:]
		copy(e, x.Hash[:])
		binary.LittleEndian.PutUint32(e[32:], x.FirstChunk)
		binary.LittleEndian.PutUint32(e[36:], x.Chunks)
		binary.LittleEndian.PutUint64(e[40:], x.RawStart)
		binary.LittleEndian.PutUint32(e[48:], x.RawLength)
		binary.LittleEndian.PutUint32(e[52:], x.SerializedLength)
	}
	t := b[idx.chunkTableOffset():]
	for i, n := range sizes {
		binary.LittleEndian.PutUint32(t[i*4:], n)
	}
	return b
}

// ParseIndexHeader reads the header and xorb table of a stored index from
// r, which starts at the beginning of the index, and checks that they are
// consistent.
func ParseIndexHeader(r io.Reader) (*ReadIndex, error) {
	var h [readIndexHeaderSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadIndex, err)
	}
	if string(h[:8]) != readIndexMagic {
		return nil, fmt.Errorf("%w: wrong magic", ErrBadIndex)
	}
	idx := &ReadIndex{Size: binary.LittleEndian.Uint64(h[8:]), Chunks: binary.LittleEndian.Uint32(h[20:])}
	nx := binary.LittleEndian.Uint32(h[16:])
	if idx.Chunks > IndexMaxChunks || nx > idx.Chunks || (idx.Chunks > 0 && nx == 0) {
		return nil, fmt.Errorf("%w: %d xorbs for %d chunks", ErrBadIndex, nx, idx.Chunks)
	}
	copy(idx.FileHash[:], h[24:56])
	table := make([]byte, int(nx)*readIndexXorbSize)
	if _, err := io.ReadFull(r, table); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadIndex, err)
	}
	idx.Xorbs = make([]IndexXorb, nx)
	var chunk uint32
	var raw uint64
	for i := range idx.Xorbs {
		e := table[i*readIndexXorbSize:]
		x := IndexXorb{
			FirstChunk: binary.LittleEndian.Uint32(e[32:]), Chunks: binary.LittleEndian.Uint32(e[36:]),
			RawStart: binary.LittleEndian.Uint64(e[40:]), RawLength: binary.LittleEndian.Uint32(e[48:]),
			SerializedLength: binary.LittleEndian.Uint32(e[52:]),
		}
		copy(x.Hash[:], e[:32])
		if x.FirstChunk != chunk || x.Chunks == 0 || x.Chunks > MaxXorbChunks || x.RawStart != raw ||
			x.SerializedLength != x.RawLength+x.Chunks*chunkHeaderSize {
			return nil, fmt.Errorf("%w: xorb %d is inconsistent", ErrBadIndex, i)
		}
		chunk += x.Chunks
		raw += uint64(x.RawLength)
		idx.Xorbs[i] = x
	}
	if chunk != idx.Chunks || raw != idx.Size {
		return nil, fmt.Errorf("%w: the xorbs cover %d chunks and %d bytes", ErrBadIndex, chunk, raw)
	}
	return idx, nil
}

// parseChunkSizes decodes n chunk lengths that must add up to raw bytes.
func parseChunkSizes(b []byte, n uint32, raw uint32) ([]uint32, error) {
	if len(b) != int(n)*4 {
		return nil, fmt.Errorf("%w: %d bytes for %d chunk lengths", ErrBadIndex, len(b), n)
	}
	sizes := make([]uint32, n)
	var sum uint64
	for i := range sizes {
		sizes[i] = binary.LittleEndian.Uint32(b[i*4:])
		if sizes[i] == 0 || sizes[i] > MaxChunkSize {
			return nil, fmt.Errorf("%w: chunk length %d", ErrBadIndex, sizes[i])
		}
		sum += uint64(sizes[i])
	}
	if sum != uint64(raw) {
		return nil, fmt.Errorf("%w: chunk lengths add up to %d, not %d", ErrBadIndex, sum, raw)
	}
	return sizes, nil
}
