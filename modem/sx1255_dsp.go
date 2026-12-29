package modem

import (
	"math"
	"math/cmplx"
	"slices"

	"github.com/jancona/m17"
)

// --- Complex DC Removal ---

// ComplexDCRemoval removes DC offset from a complex IQ stream by subtracting
// a running average, taken of I and Q independently.
//
// The average follows the signal much more slowly while a carrier is present.
// An M17 preamble has a steady tone at the carrier frequency. From a
// transmitter within a few Hz of the receive frequency, that tone can't be told
// from DC: an average that learned it would go on subtracting it from the LSF
// and data that follow, which don't have it. The real DC changes little during
// a transmission, so what was learned before it still holds.
//
// The average must not stop altogether. A step in the DC level looks like a
// carrier arriving, and if the average then stood still, the step would never be
// removed and the carrier would never seem to go.
//
// With clip set, samples of that magnitude or more are left out of the average.
// An overloaded SX1255 compresses and clips unevenly, at -1.0 but about +0.86,
// so an overloaded stretch has a large DC of its own. Averaged in, even slowly,
// it outlasts the overload: after the AGC's first cut, 48 dB, 10 ms of it can
// be enough to lose a packet's LSF.
type ComplexDCRemoval struct {
	avg           complex128
	idle, carrier float64 // weight of a new sample in the average
	clip          float64 // 0: average every sample
}

// NewComplexDCRemoval returns the stage. idleN and carrierN are the averaging
// lengths in samples without and with a carrier.
func NewComplexDCRemoval(idleN, carrierN float64) *ComplexDCRemoval {
	return &ComplexDCRemoval{idle: 1 / idleN, carrier: 1 / carrierN}
}

func (f *ComplexDCRemoval) process(sample complex128, carrier bool) complex128 {
	k := f.idle
	if carrier {
		k = f.carrier
	}
	if f.clip == 0 || real(sample)*real(sample)+imag(sample)*imag(sample) < f.clip*f.clip {
		f.avg += complex(k*(real(sample)-real(f.avg)), k*(imag(sample)-imag(f.avg)))
	}
	return sample - f.avg
}

// --- FM Demodulator ---

// FMDemodulator extracts instantaneous frequency from a complex IQ stream
// using the conjugate-multiply-and-arg method.
// Output is in radians per sample.
type FMDemodulator struct {
	prev complex128
	out  []float64
}

func NewFMDemodulator() *FMDemodulator {
	return &FMDemodulator{
		prev: complex(1, 0), // initialize to avoid zero-divide on first sample
	}
}

func (f *FMDemodulator) Process(samples []complex128) []float64 {
	f.out = f.out[:0]
	for _, sample := range samples {
		// Conjugate multiply: sample * conj(prev)
		// The angle of the result is the instantaneous phase difference
		product := sample * cmplx.Conj(f.prev)
		f.prev = sample
		f.out = append(f.out, cmplx.Phase(product))
	}
	return f.out
}

// --- FM Demodulator with carrier-triggered AFC ---

// FMDemodAFC demodulates FM like FMDemodulator and removes the carrier's
// frequency offset (software AFC; see newSX1255RXTuned for why it is
// needed). The offset is the mean of the demodulated signal. It restarts
// whenever a carrier arrives, detected as the short-term IQ power jumping to
// more than carrierRiseSX1255 times its recent average, and then builds up
// over the samples since, settling into an exponential average over avgCnt
// samples.
//
// Fading does not restart it. A carrier counts as gone only when the power
// is back near the noise level from before it arrived, and it counts as
// arriving only when the power jumps 10x above the 100 ms average; during
// mobile flutter (picket fencing) the dropouts are too short to move that
// average, so the returning signal is not a jump. Only a dropout into the
// noise lasting a few hundred ms, long enough for the average to fall
// 10 dB, restarts the estimate, and by then re-acquiring is right. A signal
// less than 10 dB above the noise never triggers a restart and behaves like
// a plain running average.
//
// The restart is the point. With no signal, an SX1255's demodulated noise
// does not average to zero: in a capture it sat 500-1100 Hz high. A plain
// running average spends the idle time converging on that, and a
// transmission then starts with the offset hundreds of Hz wrong until the
// average catches up. With a 40 ms preamble that damaged the LSF of short
// transmissions (about 5% bit errors on one), while long overs recovered
// after their first frames.
//
// It also removes the DC from the IQ first, if dc is set, because that needs
// to know whether a carrier is present (see ComplexDCRemoval).
type FMDemodAFC struct {
	dc           *ComplexDCRemoval // nil leaves the DC in
	prev         complex128
	fast, slow   float64 // short- and long-term IQ power
	before       float64 // long-term power just before the carrier arrived
	warm         float64 // samples seen, up to slowN
	carrier      bool
	offset       float64
	n, avgCnt    int
	fastN, slowN float64
	out          []float64
}

const (
	// A carrier arrived: short-term power above 10x (+10 dB) its recent average.
	carrierRiseSX1255 = 10.0
	// It has gone: short-term power back below twice (+3 dB) the level just
	// before it arrived. A steady carrier stays present however long it
	// lasts, so the estimate is not restarted mid-transmission, and a noise
	// spike clears itself as soon as it has passed.
	carrierFallSX1255 = 2.0
)

// NewFMDemodAFC returns the stage. fastN and slowN are the power averaging
// lengths in samples (about 1 ms and 100 ms suit M17); avgCnt < 2 turns the
// AFC off, and the carrier detector with it.
func NewFMDemodAFC(avgCnt int, fastN, slowN float64) *FMDemodAFC {
	return &FMDemodAFC{prev: complex(1, 0), avgCnt: avgCnt, fastN: fastN, slowN: slowN}
}

// Rearm returns the carrier detector to its start-up state: no carrier, and
// the trigger disarmed for hold samples, at least until the power averages
// have settled again (slowN). Call it when the receive gain goes up. The
// noise then steps up by more than carrierRiseSX1255 and looks like a carrier
// arriving, which never falls back near the noise level from before, so
// without this a real carrier's arrival would not restart the offset
// estimate.
//
// hold must cover the time until the samples taken at the new gain arrive,
// and then slowN more for the averages to follow them: the caller usually
// re-arms before those samples have come through the capture and receive
// queues.
func (f *FMDemodAFC) Rearm(hold float64) {
	f.carrier = false
	f.warm = min(0, f.slowN-hold)
}

func (f *FMDemodAFC) Process(samples []complex128) []float64 {
	f.out = f.out[:0]
	for _, sample := range samples {
		f.out = append(f.out, f.process(sample))
	}
	return f.out
}

func (f *FMDemodAFC) process(sample complex128) float64 {
	if f.dc != nil {
		sample = f.dc.process(sample, f.carrier)
	}
	d := cmplx.Phase(sample * cmplx.Conj(f.prev))
	f.prev = sample
	if f.avgCnt < 2 {
		return d
	}
	p := real(sample)*real(sample) + imag(sample)*imag(sample)
	f.fast += (p - f.fast) / f.fastN
	f.slow += (p - f.slow) / f.slowN
	// The trigger is armed only once the averages have settled: at start-up
	// they rise from zero (and a decimator's output ramps up while its filter
	// fills), which would otherwise look like a carrier arriving.
	if f.warm < f.slowN {
		f.warm++
	}
	switch {
	case !f.carrier && f.warm >= f.slowN && f.fast > carrierRiseSX1255*f.slow:
		f.carrier, f.before, f.offset, f.n = true, f.slow, 0, 0
	case f.carrier && f.fast < carrierFallSX1255*f.before:
		f.carrier = false
	}
	f.n++
	f.offset += (d - f.offset) / float64(min(f.n, f.avgCnt))
	return d - f.offset
}

// --- Decimating FIR Filter ---

// PolyphaseDecimator filters complex IQ with a real FIR and keeps one output
// in every decimFactor. The FIR acts as a lowpass anti-alias/channel filter.
// Only the outputs that are kept are computed, which is all that a polyphase
// structure would save:
//
//	y[n] = Σ_k taps[k] · x[nM + M − 1 − k]
//
// The samples are kept in order, I and Q apart, so that each output is a sum
// over plain slices. This is the receiver's most expensive stage.
type PolyphaseDecimator struct {
	decimFactor int
	taps        []float64 // in the order of the samples, oldest first
	symmetric   bool      // taps read the same both ways
	i, q        []float64 // the last len(taps)−1 samples, then new ones
	skip        int       // new samples to pass over before the next output
	out         []complex128
}

// NewPolyphaseDecimator creates a decimating FIR filter.
// taps is the lowpass FIR filter, for the input rate.
// decimFactor is the decimation ratio.
func NewPolyphaseDecimator(taps []float64, decimFactor int) *PolyphaseDecimator {
	reversed := slices.Clone(taps)
	slices.Reverse(reversed)
	// The designed filters are symmetric up to rounding.
	symmetric := len(taps)%2 == 0
	for k := range taps {
		if math.Abs(taps[k]-reversed[k]) > 1e-12 {
			symmetric = false
		}
	}
	return &PolyphaseDecimator{
		decimFactor: decimFactor,
		taps:        reversed,
		symmetric:   symmetric,
		i:           make([]float64, len(taps)-1),
		q:           make([]float64, len(taps)-1),
		skip:        decimFactor - 1,
	}
}

func (f *PolyphaseDecimator) Process(samples []complex128) []complex128 {
	for _, sample := range samples {
		f.i = append(f.i, real(sample))
		f.q = append(f.q, imag(sample))
	}
	f.out = f.out[:0]
	n := len(f.taps)
	start := f.skip
	for ; start+n <= len(f.i); start += f.decimFactor {
		i, q := f.i[start:start+n], f.q[start:start+n]
		if f.symmetric {
			f.out = append(f.out, firSymmetric(f.taps[:n/2], i, q))
		} else {
			f.out = append(f.out, complex(dot(f.taps, i), dot(f.taps, q)))
		}
	}
	// Move the samples still needed to the front.
	keep := len(f.i) - (n - 1)
	f.skip = start - keep
	f.i = f.i[:copy(f.i, f.i[keep:])]
	f.q = f.q[:copy(f.q, f.q[keep:])]
	return f.out
}

// firSymmetric filters i and q with symmetric taps, of which half is the first
// half. Adding the two samples that share a tap first halves the
// multiplications.
func firSymmetric(half, i, q []float64) complex128 {
	n := len(half)
	i0, i1 := i[:n], i[n:2*n]
	q0, q1 := q[:n], q[n:2*n]
	var accI, accQ float64
	for k, h := range half {
		m := n - 1 - k
		accI += h * (i0[k] + i1[m])
		accQ += h * (q0[k] + q1[m])
	}
	return complex(accI, accQ)
}

// dot returns Σ a[k]·b[k]. b must be at least as long as a.
//
// It keeps four sums going, so that an addition needn't wait for the one
// before it. On a Pi Zero 2 W that takes 40% off the time.
func dot(a, b []float64) float64 {
	b = b[:len(a)]
	var s0, s1, s2, s3 float64
	for len(a) >= 4 && len(b) >= 4 {
		s0 += a[0] * b[0]
		s1 += a[1] * b[1]
		s2 += a[2] * b[2]
		s3 += a[3] * b[3]
		a, b = a[4:], b[4:]
	}
	for k, v := range a {
		s0 += v * b[k]
	}
	return s0 + s1 + s2 + s3
}

// --- Rational Resampler ---

// RationalResampler converts between sample rates using a polyphase FIR filter.
// Output rate = input rate * interpFactor / decimFactor.
// The prototype lowpass filter runs at interpFactor × the input rate.
type RationalResampler struct {
	interpFactor int
	decimFactor  int
	phases       [][]float64 // polyphase decomposition: phases[phase][tap], oldest sample's tap first
	samples      []float64   // the last taps−1 samples, then new ones
	outPhase     int         // current output phase counter
	out          []float64
}

// NewRationalResampler creates a rational resampler.
// interpFactor/decimFactor is the rate change ratio.
// For 12500 → 24000 Hz, use interp=48, decim=25.
func NewRationalResampler(interpFactor, decimFactor int) *RationalResampler {
	// Design the prototype lowpass filter
	// Cutoff at the lower of the two Nyquist rates, normalized to the upsampled rate
	// cutoff = min(1/interp, 1/decim) in normalized frequency
	// Cutoff at the input Nyquist, normalized to the upsampled rate's Nyquist.
	// For L=48, M=25: cutoff = 1/max(L,M) = 1/48 of the upsampled Nyquist.
	cutoffNorm := 1.0 / float64(max(interpFactor, decimFactor))
	// Use enough taps per phase for a clean filter. More taps = sharper rolloff.
	tapsPerPhase := 24
	taps := designLowpassFIR(interpFactor*tapsPerPhase, cutoffNorm, interpFactor)

	return newRationalResampler(taps, interpFactor, decimFactor)
}

// newRationalResampler creates a resampler with the given prototype filter.
func newRationalResampler(taps []float64, interpFactor, decimFactor int) *RationalResampler {
	// Polyphase decomposition. Phases that run out of taps end with a zero.
	tapsPerPhase := (len(taps) + interpFactor - 1) / interpFactor
	phases := make([][]float64, interpFactor)
	for p := range phases {
		phases[p] = make([]float64, tapsPerPhase)
	}
	for i, tap := range taps {
		phases[i%interpFactor][tapsPerPhase-1-i/interpFactor] = tap
	}

	return &RationalResampler{
		interpFactor: interpFactor,
		decimFactor:  decimFactor,
		phases:       phases,
		samples:      make([]float64, tapsPerPhase-1),
	}
}

// Reset empties the filter for a new transmission.
func (r *RationalResampler) Reset() {
	clear(r.samples)
	r.outPhase = 0
}

// Process resamples samples. What it returns is valid until the next call.
func (r *RationalResampler) Process(samples []float64) []float64 {
	r.samples = append(r.samples, samples...)
	r.out = r.out[:0]
	taps := len(r.phases[0])
	for n := range samples {
		// Polyphase rational resampling:
		// Output samples are produced at times t_out = k / (Fs_in * L)
		// where L = interpFactor, and we skip every M = decimFactor output phases.
		// outPhase tracks our position in the polyphase filter bank (0..interpFactor-1).
		// For each input sample, produce all outputs whose phase index < interpFactor,
		// then subtract interpFactor to signal we need the next input.
		for r.outPhase < r.interpFactor {
			r.out = append(r.out, dot(r.phases[r.outPhase], r.samples[n:n+taps]))
			r.outPhase += r.decimFactor
		}
		r.outPhase -= r.interpFactor
	}
	r.samples = r.samples[:copy(r.samples, r.samples[len(samples):])]
	return r.out
}

// --- FIR Filter Design ---

// designLowpassFIR designs a lowpass FIR filter using a windowed sinc method.
// numTaps: number of filter taps (will be rounded up to a multiple of interpFactor)
// cutoffNorm: normalized cutoff frequency (0 to 1, where 1 = Fs/2 of the upsampled rate)
// interpFactor: interpolation factor (used for gain normalization)
func designLowpassFIR(numTaps int, cutoffNorm float64, interpFactor int) []float64 {
	// Round up to multiple of interpFactor
	if numTaps%interpFactor != 0 {
		numTaps += interpFactor - numTaps%interpFactor
	}

	taps := make([]float64, numTaps)
	center := float64(numTaps-1) / 2.0
	// cutoffNorm is 0..1 where 1 = Fs/2 (Nyquist).
	// Normalized angular cutoff: wc = cutoffNorm * pi.
	wc := cutoffNorm * math.Pi

	for i := range numTaps {
		n := float64(i) - center
		// Windowed sinc: h[n] = sin(wc * n) / (pi * n)
		var h float64
		if math.Abs(n) < 1e-10 {
			h = wc / math.Pi // limit of sin(wc*n)/(pi*n) as n→0
		} else {
			h = math.Sin(wc*n) / (math.Pi * n)
		}
		// Blackman window
		w := 0.42 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(numTaps-1)) +
			0.08*math.Cos(4*math.Pi*float64(i)/float64(numTaps-1))
		taps[i] = h * w * float64(interpFactor) // scale by interpFactor for unity gain
	}

	return taps
}

// --- Max-Abs m17.Symbol Decimator ---

// MaxAbsDecimator reduces the sample rate by picking the sample with the
// largest absolute value from each group of N input samples. This performs
// a simple form of symbol clock recovery: the RRC-filtered symbol peak has
// the largest magnitude, so picking max-abs approximates optimal timing.
type MaxAbsDecimator struct {
	factor int
	buf    []float32
	count  int
	out    []float32
}

func NewMaxAbsDecimator(factor int) *MaxAbsDecimator {
	return &MaxAbsDecimator{
		factor: factor,
		buf:    make([]float32, factor),
	}
}

func (d *MaxAbsDecimator) Process(samples []float32) []float32 {
	d.out = d.out[:0]
	for _, sample := range samples {
		d.buf[d.count] = sample
		d.count++
		if d.count < d.factor {
			continue
		}
		d.count = 0

		// Pick the sample with the largest absolute value
		best := d.buf[0]
		bestAbs := math.Abs(float64(best))
		for _, s := range d.buf[1:] {
			if a := math.Abs(float64(s)); a > bestAbs {
				best = s
				bestAbs = a
			}
		}
		d.out = append(d.out, best)
	}
	return d.out
}

// designChannelFilter designs a lowpass FIR suitable for extracting a
// single radio channel from a wideband IQ stream before decimation.
// channelBWHz: desired channel bandwidth in Hz (e.g., 12500 for M17)
// sampleRate: input sample rate in Hz (e.g., 125000)
// numTaps: number of filter taps
func designChannelFilter(channelBWHz, sampleRate float64, numTaps int) []float64 {
	// Cutoff at half the channel bandwidth, normalized to Nyquist (Fs/2).
	// For a 12.5 kHz channel at 125 kSa/s: cutoff = 6250 / 62500 = 0.1
	cutoffNorm := channelBWHz / sampleRate // channelBW/2 divided by Fs/2 = channelBW/Fs
	return designLowpassFIR(numTaps, cutoffNorm, 1)
}

// softenFilter rounds off a lowpass filter's passband: it convolves the taps
// with a Gaussian of unit gain at DC whose response is down by dB at hz. The
// result is 2*reach taps longer, where reach is the Gaussian's half-length.
func softenFilter(taps []float64, dB, hz, sampleRate float64, reach int) []float64 {
	// The response exp(-k·f²) has the impulse response exp(-(π·t)²/k).
	k := dB * math.Ln10 / 20 / (hz * hz)
	g := make([]float64, 2*reach+1)
	var sum float64
	for i := range g {
		t := math.Pi * float64(i-reach) / sampleRate
		g[i] = math.Exp(-t * t / k)
		sum += g[i]
	}
	out := make([]float64, len(taps)+2*reach)
	for i, a := range taps {
		for j, b := range g {
			out[i+j] += a * b / sum
		}
	}
	return out
}

// ==========================================================================
// Batch TX DSP blocks
//
// The TX pipeline processes symbols in batches (one frame at a time).
// State persists across calls for waveform continuity between frames.
// ==========================================================================

// --- TX RRC Pulse Shaper ---

// TXPulseShaper performs RRC pulse shaping on M17 symbols, producing
// samplesPerSymbol output samples per input symbol. State persists across
// calls so that consecutive invocations produce a continuous waveform.
//
// Upsampling puts samplesPerSymbol-1 zeros between symbols. A polyphase filter
// skips them, which leaves one multiplication in samplesPerSymbol.
type TXPulseShaper struct {
	rrcTaps          []float64
	samplesPerSymbol int
	fir              *RationalResampler
	symbols          []float64 // Process's symbols, as the filter takes them
}

// NewTXPulseShaper creates a new TX pulse shaper.
// taps is the RRC filter (e.g., rrcTaps5), sps is samples per symbol (e.g., 5).
func NewTXPulseShaper(taps []float64, sps int) *TXPulseShaper {
	return &TXPulseShaper{
		rrcTaps:          taps,
		samplesPerSymbol: sps,
		fir:              newRationalResampler(taps, sps, 1),
	}
}

// Reset empties the filter for a new transmission.
func (p *TXPulseShaper) Reset() {
	p.fir.Reset()
}

// Flush returns the rest of the filter's output, as if zero symbols followed
// the last one until every tap had passed it, and then empties the filter. It
// returns whole symbols' worth of samples, so later output stays on the
// symbol grid; samples past the last tap are zero.
func (p *TXPulseShaper) Flush() []float64 {
	n := (len(p.rrcTaps) - 1 + p.samplesPerSymbol - 1) / p.samplesPerSymbol
	out := p.Process(make([]m17.Symbol, n))
	p.Reset()
	return out
}

// Process converts a batch of symbols to pulse-shaped baseband samples.
// Output length = len(symbols) * samplesPerSymbol.
func (p *TXPulseShaper) Process(symbols []m17.Symbol) []float64 {
	p.symbols = p.symbols[:0]
	for _, sym := range symbols {
		p.symbols = append(p.symbols, float64(sym))
	}
	return slices.Clone(p.fir.Process(p.symbols))
}

// --- FM Modulator (batch) ---

// BatchFMModulator converts a real-valued baseband signal (representing
// frequency deviation) to complex IQ samples via FM modulation.
// Phase accumulates continuously across calls for seamless multi-frame TX.
//
// The input signal is scaled such that a value of 1.0 corresponds to
// deviationHz Hz of frequency deviation. For M17 4FSK:
//
//	symbol +1 → +800 Hz, symbol +3 → +2400 Hz
//
// So deviationHz should be 800.0, and the RRC output (which equals the
// symbol values at optimal sample points) maps directly to the correct deviation.
type BatchFMModulator struct {
	phase      float64 // accumulated phase (radians)
	sampleRate float64 // output sample rate (125000)
}

// NewBatchFMModulator creates an FM modulator for the given sample rate.
func NewBatchFMModulator(sampleRate float64) *BatchFMModulator {
	return &BatchFMModulator{
		sampleRate: sampleRate,
	}
}

// Reset clears the phase accumulator for a new transmission.
func (fm *BatchFMModulator) Reset() {
	fm.phase = 0
}

// Modulate converts baseband samples to complex IQ via FM modulation.
// deviationHz is the deviation in Hz per unit of input (e.g., 800.0 for M17).
// Output length = len(baseband).
func (fm *BatchFMModulator) Modulate(baseband []float64, deviationHz float64) []complex128 {
	out := make([]complex128, len(baseband))
	phaseScale := 2.0 * math.Pi * deviationHz / fm.sampleRate

	for i, sample := range baseband {
		fm.phase += sample * phaseScale
		// Keep phase in [-π, π] to avoid float64 precision loss
		if fm.phase > math.Pi {
			fm.phase -= 2 * math.Pi
		} else if fm.phase < -math.Pi {
			fm.phase += 2 * math.Pi
		}
		out[i] = unitIQ(fm.phase)
	}

	return out
}

// unitCircle is e^(jφ) at unitCircleSteps evenly spaced phases.
const unitCircleSteps = 256

var unitCircle = func() (t [unitCircleSteps]complex128) {
	for i := range t {
		sin, cos := math.Sincos(2 * math.Pi * float64(i) / unitCircleSteps)
		t[i] = complex(cos, sin)
	}
	return t
}()

// unitIQ returns e^(jφ) for φ within ±2π.
//
// It turns the nearest point of unitCircle by the little that is left, at most
// π/256, for which a few terms of the series are enough: the error is under
// 1e-9, or 2 steps of a 32-bit sample. math.Sin and math.Cos, in software and
// once per sample, took a good part of the time a slow core spent transmitting.
func unitIQ(phase float64) complex128 {
	const step = 2 * math.Pi / unitCircleSteps
	i := int(phase*(1/step) + 2*unitCircleSteps + 0.5) // positive, so this rounds
	d := phase - float64(i-2*unitCircleSteps)*step
	c, s := 1-d*d/2, d*(1-d*d/6)
	p := unitCircle[i%unitCircleSteps]
	return complex(real(p)*c-imag(p)*s, imag(p)*c+real(p)*s)
}
