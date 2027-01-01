package xet_test

import "math/rand/v2"

// goldenData is 2 MiB of seeded pseudo-random bytes with a 300 KiB run of
// zeros, which has no gear hash match and so is cut at the maximum size.
func goldenData() []byte {
	rng := rand.New(rand.NewPCG(2026, 1215))
	data := make([]byte, 2<<20)
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	clear(data[1<<20 : 1<<20+300<<10])
	return data
}
