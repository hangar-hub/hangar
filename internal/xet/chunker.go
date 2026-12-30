package xet

import (
	"errors"
	"io"
)

// Content-defined chunking parameters of xet-core (xorb_object/constants.rs
// and deduplication/chunking.rs): a 64 KiB target, an 8 KiB minimum and a
// 128 KiB maximum (MaxChunkSize). A boundary falls where the top 16 bits of
// the gear hash are zero.
const (
	targetChunkSize = 64 << 10
	minChunkSize    = targetChunkSize / 8
	gearMask        = uint64(0xFFFF) << 48
	// gearWindow is the number of bytes a gear hash depends on: each byte
	// shifts the hash left by one bit, so older bytes fall out after 64.
	gearWindow = 64
)

// chunkBufSize is how much input SplitChunks reads at a time.
const chunkBufSize = 4 << 20

// SplitChunks cuts the content of r into the content-defined chunks that
// xet-core's chunker makes (hub-docs xet/chunking.md), and calls fn with
// each chunk in order. The slice passed to fn is only valid until fn
// returns. Empty input makes no chunks.
func SplitChunks(r io.Reader, fn func(chunk []byte) error) error {
	buf := make([]byte, chunkBufSize+MaxChunkSize)
	start, end := 0, 0 // buf[start:end] is read but not yet chunked
	eof := false
	for {
		if !eof && end-start < MaxChunkSize {
			// Move the unchunked tail to the front and fill the buffer.
			end = copy(buf, buf[start:end])
			start = 0
			n, err := io.ReadFull(r, buf[end:])
			end += n
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				eof = true
			} else if err != nil {
				return err
			}
		}
		if start == end {
			return nil
		}
		n := nextBoundary(buf[start:end])
		if n == 0 {
			if !eof {
				continue
			}
			n = end - start
		}
		if err := fn(buf[start : start+n]); err != nil {
			return err
		}
		start += n
	}
}

// nextBoundary returns the length of the first chunk in data, or 0 when
// data holds no boundary yet (it is shorter than a maximum chunk and has no
// hash match). It follows chunking.rs next_boundary: the hash starts from
// zero at the chunk start, matches before the minimum size are ignored, and
// a chunk that reaches the maximum size is cut there.
func nextBoundary(data []byte) int {
	limit := min(len(data), MaxChunkSize)
	// The hash at a position depends only on the last gearWindow bytes, so
	// hashing can start just before the minimum size, as xet-core does.
	i := max(0, minChunkSize-gearWindow-1)
	if i >= limit {
		return 0
	}
	var h uint64
	for ; i < limit; i++ {
		h = h<<1 + gearTable[data[i]]
		if h&gearMask == 0 && i+1 >= minChunkSize {
			return i + 1
		}
	}
	if limit == MaxChunkSize {
		return MaxChunkSize
	}
	return 0
}
