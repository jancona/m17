package m17

import (
	"math/bits"
	"math/rand/v2"
	"os"
	"testing"
)

// Exhaustive and regression tests for Golay(24,12) decoding.
//
// Bit numbering: bit 0 is the LSB of the 24-bit codeword. Data occupies bits
// 23..12, check bits 11..0 (bit 0 is the overall parity bit).

// golayConformanceVectors are the M17 conformance decode vectors that the
// library originally reported as uncorrectable.
var golayConformanceVectors = []struct {
	name        string
	received    uint32
	transmitted uint32
}{
	{"000-1err", 0x100000, 0x000000},
	{"800-1err", 0x810c75, 0x800c75},
	{"000-3err-1", 0x140100, 0x000000},
	{"123-3err-1", 0x3228ac, 0x1230ac},
	{"123-3err-2", 0x1630aa, 0x1230ac},
	{"a5c-3err-1", 0xa0cab3, 0xa5cab2},
	{"a5c-3err-2", 0xa5e832, 0xa5cab2},
	{"fff-3err-1", 0xffefeb, 0xffffff},
	{"fff-3err-2", 0x7fb7ff, 0xffffff},
	// These passed before the fix; keep them as guards.
	{"000-2err", 0x000000 ^ (1 << 10) ^ (1 << 20), 0x000000},
	{"123-2err", 0x1230ac ^ (1 << 12) ^ (1 << 23), 0x1230ac},
}

func TestHardDecode24ConformanceVectors(t *testing.T) {
	for _, v := range golayConformanceVectors {
		t.Run(v.name, func(t *testing.T) {
			if !IsValidCodeword(v.transmitted) {
				t.Fatalf("transmitted %06x is not a codeword", v.transmitted)
			}
			want := uint16(v.transmitted >> 12)
			got, err := HardDecode24(v.received)
			if err != nil {
				t.Fatalf("HardDecode24(%06x): %v, want %03x", v.received, err, want)
			}
			if got != want {
				t.Fatalf("HardDecode24(%06x) = %03x, want %03x", v.received, got, want)
			}
			if sd := SoftDecode24(hardToSoft24(v.received)); sd != want {
				t.Fatalf("SoftDecode24(%06x) = %03x, want %03x", v.received, sd, want)
			}
		})
	}
}

// hardToSoft24 converts a 24-bit word to the SoftDecode24 layout
// (index 0 = bit 23, the first bit on air).
func hardToSoft24(w uint32) [24]SoftBit {
	var s [24]SoftBit
	for i := 0; i < 24; i++ {
		if (w>>(23-i))&1 != 0 {
			s[i] = SoftOne
		}
	}
	return s
}

// golayErrorPatterns returns every 24-bit pattern of the given weight.
func golayErrorPatterns(weight int) []uint32 {
	var out []uint32
	for e := uint32(1); e < 1<<24; e++ {
		if bits.OnesCount32(e) == weight {
			out = append(out, e)
		}
	}
	return out
}

type golayTally struct {
	cases, fails int
	// fails indexed by number of flipped data bits (bits 23..12)
	failsByData [5]int
	casesByData [5]int
}

func (g *golayTally) add(e uint32, ok bool) {
	nd := bits.OnesCount32(e & 0xFFF000)
	g.cases++
	g.casesByData[nd]++
	if !ok {
		g.fails++
		g.failsByData[nd]++
	}
}

func (g *golayTally) report(t *testing.T, label string, weight int) {
	t.Logf("%s weight %d: %d/%d failures", label, weight, g.fails, g.cases)
	for nd := 0; nd <= weight && nd < 5; nd++ {
		t.Logf("    %d data bits flipped: %d/%d failures", nd, g.failsByData[nd], g.casesByData[nd])
	}
}

// golayDataWords picks the data words to test: all 4096, or a spread of
// ~256 under -short.
func golayDataWords() []uint16 {
	var out []uint16
	if !testing.Short() {
		for d := 0; d < 4096; d++ {
			out = append(out, uint16(d))
		}
		return out
	}
	for d := 0; d < 4096; d += 16 { // 256 words
		out = append(out, uint16(d))
	}
	// Also the words from the conformance vectors.
	return append(out, 0x123, 0xa5c, 0x800, 0xfff, 0xd78)
}

type golayDecoderFn func(received uint32) (uint16, bool)

func golayHard(r uint32) (uint16, bool) {
	d, err := HardDecode24(r)
	return d, err == nil
}

func golaySoft(r uint32) (uint16, bool) {
	d := SoftDecode24(hardToSoft24(r))
	return d, d != 0xFFFF
}

func runGolayExhaustive(t *testing.T, label string, dec golayDecoderFn) {
	words := golayDataWords()
	for w := 1; w <= 3; w++ {
		var tally golayTally
		for _, e := range golayErrorPatterns(w) {
			for _, d := range words {
				got, ok := dec(Encode24(d) ^ e)
				tally.add(e, ok && got == d)
			}
		}
		tally.report(t, label, w)
		if tally.fails != 0 {
			t.Errorf("%s: %d weight-%d patterns not corrected", label, tally.fails, w)
		}
	}
	// Weight 4: must always be reported uncorrectable (never miscorrected and
	// never "corrected" by luck, since no codeword lies within distance 3).
	// Every weight-4 pattern for every data word is ~43.6M decodes per
	// decoder (several minutes), so by default the patterns are sampled; set
	// GOLAY_EXHAUSTIVE=1 for the full run.
	w4 := golayErrorPatterns(4)
	stride := 13
	if testing.Short() {
		stride = 97
	}
	if os.Getenv("GOLAY_EXHAUSTIVE") != "" {
		stride = 1
	}
	var tally golayTally
	for i := 0; i < len(w4); i += stride {
		e := w4[i]
		for j, d := range words {
			if testing.Short() && j%8 != i%8 {
				continue
			}
			_, ok := dec(Encode24(d) ^ e)
			tally.add(e, !ok)
		}
	}
	tally.report(t, label+" (detect)", 4)
	if tally.fails != 0 {
		t.Errorf("%s: %d weight-4 patterns not reported uncorrectable", label, tally.fails)
	}
}

// TestGolayExhaustiveHard checks HardDecode24 against every error pattern of
// weight 1-3 (must correct) and weight 4 (must detect). Under -short a subset
// of data words and weight-4 patterns is used.
func TestGolayExhaustiveHard(t *testing.T) {
	runGolayExhaustive(t, "HardDecode24", golayHard)
}

// TestGolayExhaustiveSoft does the same through SoftDecode24 with hard
// soft-bits (SoftZero / SoftOne).
func TestGolayExhaustiveSoft(t *testing.T) {
	runGolayExhaustive(t, "SoftDecode24", golaySoft)
}

// TestDecodeLICHErrors puts error patterns of weight 0-3 into each of the four
// Golay blocks of a LICH and checks DecodeLICH recovers all six bytes.
func TestDecodeLICHErrors(t *testing.T) {
	lichs := [][]byte{
		{0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		{0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc},
		{0x00, 0x00, 0x7c, 0x6d, 0xf4, 0x00},
		{0xa5, 0xc3, 0x5a, 0x3c, 0x0f, 0xe0},
	}
	var patterns []uint32
	patterns = append(patterns, 0)
	for w := 1; w <= 3; w++ {
		p := golayErrorPatterns(w)
		stride := 1
		if testing.Short() {
			stride = 7
		}
		for i := 0; i < len(p); i += stride {
			patterns = append(patterns, p[i])
		}
	}
	fails, cases := 0, 0
	failsByData := [4]int{}
	for _, in := range lichs {
		enc := EncodeLICH(in)
		clean := make([]SoftBit, 96)
		for i := 0; i < 96; i++ {
			if enc[i/8]&(0x80>>(i%8)) != 0 {
				clean[i] = SoftOne
			}
		}
		for block := 0; block < 4; block++ {
			for _, e := range patterns {
				soft := append([]SoftBit(nil), clean...)
				for b := 0; b < 24; b++ {
					if (e>>(23-b))&1 != 0 {
						soft[block*24+b] ^= 0xFFFF
					}
				}
				out := DecodeLICH(soft)
				cases++
				for i := range in {
					if out[i] != in[i] {
						fails++
						failsByData[bits.OnesCount32(e&0xFFF000)]++
						break
					}
				}
			}
		}
	}
	t.Logf("DecodeLICH: %d/%d failures; by data bits flipped: %v", fails, cases, failsByData)
	if fails != 0 {
		t.Errorf("DecodeLICH failed on %d of %d LICHs with <=3 errors per block", fails, cases)
	}
}

// TestSoftDecode24Erasures checks the soft decoder's guarantee: f flipped
// bits and e erasures (SoftErasure) decode to the transmitted word whenever
// 2f+e < 8, the code's minimum distance. A hard decoder only manages f+e <= 3.
// Every (f, e) combination is covered, at random positions and data words.
func TestSoftDecode24Erasures(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	trials := 200000
	if testing.Short() {
		trials = 20000
	}
	type fe struct{ f, e int }
	var combos []fe
	for f := 0; f <= 3; f++ {
		for e := 0; 2*f+e < 8; e++ {
			combos = append(combos, fe{f, e})
		}
	}
	fails := map[fe]int{}
	for n := range trials {
		c := combos[n%len(combos)]
		d := uint16(r.IntN(4096))
		s := hardToSoft24(Encode24(d))
		pos := r.Perm(24)
		for _, b := range pos[:c.f] {
			s[b] ^= SoftOne
		}
		for _, b := range pos[c.f : c.f+c.e] {
			s[b] = SoftErasure
		}
		if got := SoftDecode24(s); got != d {
			if fails[c] == 0 {
				t.Errorf("%d flips at %v, %d erasures at %v: data %03x decoded as %03x",
					c.f, pos[:c.f], c.e, pos[c.f:c.f+c.e], d, got)
			}
			fails[c]++
		}
	}
	if len(fails) != 0 {
		t.Errorf("failures by (flips, erasures): %v", fails)
	}
}

// TestSoftDecode24BeyondRadius: a word with 4 full bit errors is reported,
// never decoded to the codeword it is equally near, even when the other bits
// are off full scale (by up to a sixteenth of full scale).
func TestSoftDecode24BeyondRadius(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		d := uint16(r.IntN(4096))
		s := hardToSoft24(Encode24(d))
		pos := r.Perm(24)
		for _, b := range pos[:4] {
			s[b] ^= SoftOne
		}
		// Nudge the rest a little toward the wrong side, as real soft
		// values are rarely exactly 0 or 0xFFFF.
		for _, b := range pos[4:] {
			if s[b] == SoftOne {
				s[b] -= SoftBit(r.IntN(0x1000))
			} else {
				s[b] += SoftBit(r.IntN(0x1000))
			}
		}
		if got := SoftDecode24(s); got != 0xFFFF {
			t.Fatalf("4 errors at %v on %03x: decoded as %03x, want failure", pos[:4], d, got)
		}
	}
}

// TestGolayDecodeMatrix: decodeMatrix is the transpose of encodeMatrix, and
// encodeMatrix times its transpose is the identity, which the syndrome
// decoder relies on.
func TestGolayDecodeMatrix(t *testing.T) {
	for i := range 12 {
		for j := range 12 {
			if (decodeMatrix[i]>>j)&1 != (encodeMatrix[j]>>i)&1 {
				t.Fatalf("decodeMatrix[%d] bit %d is not encodeMatrix[%d] bit %d", i, j, j, i)
			}
		}
		var row uint16
		for k := range 12 {
			if encodeMatrix[i]&(1<<k) != 0 {
				row ^= decodeMatrix[k]
			}
		}
		if row != 1<<i {
			t.Fatalf("row %d of B·Bᵀ is %03x, want %03x", i, row, 1<<i)
		}
	}
}
