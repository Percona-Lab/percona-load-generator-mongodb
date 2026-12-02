package oplogimport

import (
	"hash/fnv"
	"math"
	"math/bits"
)

// hllPrecision gives 2^14 one-byte registers (16 KiB) and about 0.8% error.
const hllPrecision = 14

// hyperLogLog estimates how many distinct values were added, in fixed memory.
// Only 64-bit hashes of the values are used; values are never kept.
type hyperLogLog struct {
	reg [1 << hllPrecision]uint8
}

func (h *hyperLogLog) add(b []byte) {
	f := fnv.New64a()
	f.Write(b)
	x := mix64(f.Sum64())
	idx := x >> (64 - hllPrecision)
	rest := x<<hllPrecision | 1<<(hllPrecision-1) // guard bit bounds the rank
	rank := uint8(bits.LeadingZeros64(rest)) + 1
	if rank > h.reg[idx] {
		h.reg[idx] = rank
	}
}

func (h *hyperLogLog) estimate() uint64 {
	const m = float64(1 << hllPrecision)
	sum, zeros := 0.0, 0
	for _, r := range h.reg {
		sum += math.Ldexp(1, -int(r))
		if r == 0 {
			zeros++
		}
	}
	est := 0.7213 / (1 + 1.079/m) * m * m / sum
	if est <= 2.5*m && zeros > 0 {
		est = m * math.Log(m/float64(zeros)) // linear counting for small sets
	}
	return uint64(math.Round(est))
}

// mix64 is the splitmix64 finalizer, spreading FNV's bits over the word.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}
