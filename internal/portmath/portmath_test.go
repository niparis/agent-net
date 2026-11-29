package portmath

import (
	"encoding/binary"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"testing"
)

// sweep is a fixed set of inputs over the ranges a drawing uses: angles of a
// few turns, lengths of a few thousand pixels, and small values.
func sweep() []float64 {
	rng := rand.New(rand.NewPCG(1, 2))
	out := []float64{0, 1, -1, .5, math.Pi, -math.Pi / 2, 1e-9, 3e-300}
	for _, scale := range []float64{1, 8 * math.Pi, 4000} {
		for i := 0; i < 4000; i++ {
			out = append(out, (float64(rng.Float64())-.5)*scale)
		}
	}
	return out
}

// results runs every function over the sweep and hands each result to f.
func results(f func(float64)) {
	xs := sweep()
	for i, x := range xs {
		y := xs[(i*7+3)%len(xs)]
		f(Sin(x))
		f(Cos(x))
		f(Atan2(y, x))
		f(Hypot(x, y))
		f(Lerp(x, y, .3))
	}
}

// The results have the same bits on every CPU. The sum was taken on amd64,
// where Go never fuses a product into an add.
func TestSameBitsOnEveryCPU(t *testing.T) {
	h := fnv.New64a()
	var b [8]byte
	results(func(v float64) {
		binary.LittleEndian.PutUint64(b[:], math.Float64bits(v))
		h.Write(b[:])
	})
	if got, want := h.Sum64(), uint64(0x8e825932c40e1457); got != want {
		t.Fatalf("hash %#x, want %#x: this CPU gives other bits", got, want)
	}
}
