package xet_test

import (
	"bytes"
	"io"
	"math/rand/v2"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/hangar-hub/hangar/internal/xet"
)

func chunkSizes(t testing.TB, r io.Reader) []int {
	t.Helper()
	var sizes []int
	require.NoError(t, xet.SplitChunks(r, func(c []byte) error {
		sizes = append(sizes, len(c))
		return nil
	}))
	return sizes
}

// stutterReader returns reads of varying small sizes.
type stutterReader struct {
	r   io.Reader
	rng *rand.Rand
}

func (s *stutterReader) Read(p []byte) (int, error) {
	n := 1 + s.rng.IntN(70_000)
	return s.r.Read(p[:min(len(p), n)])
}

// TestSplitChunks checks properties the reference test does not: chunks do
// not depend on how the input arrives, stay within the size limits, and
// cover every byte.
func TestSplitChunks(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	data := make([]byte, 9<<20+12345)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	// Long runs of one byte value never match, so they cut at the maximum.
	copy(data[3<<20:], bytes.Repeat([]byte{0}, 1<<20))

	whole := chunkSizes(t, bytes.NewReader(data))
	require.Equal(t, whole, chunkSizes(t, &stutterReader{r: bytes.NewReader(data), rng: rand.New(rand.NewPCG(3, 4))}))
	require.Equal(t, whole, chunkSizes(t, iotest.HalfReader(bytes.NewReader(data))))

	total, sawMax := 0, false
	for i, n := range whole {
		total += n
		require.LessOrEqual(t, n, xet.MaxChunkSize, "chunk %d", i)
		if i < len(whole)-1 {
			require.GreaterOrEqual(t, n, 8<<10, "chunk %d", i)
		}
		sawMax = sawMax || n == xet.MaxChunkSize
	}
	require.Equal(t, len(data), total)
	require.True(t, sawMax, "the zero run is cut at the maximum chunk size")

	require.Empty(t, chunkSizes(t, bytes.NewReader(nil)))
	require.Equal(t, []int{100}, chunkSizes(t, bytes.NewReader(data[:100])))
}

func BenchmarkSplitChunks(b *testing.B) {
	data := make([]byte, 64<<20)
	rng := rand.New(rand.NewPCG(5, 6))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	b.SetBytes(int64(len(data)))
	for b.Loop() {
		_ = xet.SplitChunks(bytes.NewReader(data), func([]byte) error { return nil })
	}
}

// TestSplitChunksGolden pins the chunk boundaries and file hash of
// goldenData. They come from this chunker after TestReferenceChunker
// (-tags xetref) showed that it matches xet-core on the reference file, so
// a change that would make Xet hashes differ from the Hub's fails here
// without the reference download.
func TestSplitChunksGolden(t *testing.T) {
	want := []int{14260, 21935, 131072, 11657, 8314, 16369, 15062, 27239, 131072, 11716, 131072, 18222, 44727, 99837, 56559,
		131072, 40986, 27408, 131072, 131072, 131072, 48484, 26014, 21345, 8962, 8979, 131072, 44901, 131072, 81807, 11699,
		77878, 131072, 42072}
	var chunks []xet.Chunk
	var sizes []int
	require.NoError(t, xet.SplitChunks(bytes.NewReader(goldenData()), func(c []byte) error {
		chunks = append(chunks, xet.Chunk{Hash: xet.ChunkHash(c), Size: uint64(len(c))})
		sizes = append(sizes, len(c))
		return nil
	}))
	require.Equal(t, want, sizes)
	require.Equal(t, "2a2bcab0ea7de4657ab64e9238fba82cbc7cc0ba97f235956503235d60f29dc3", xet.FileHash(chunks).String())
}
