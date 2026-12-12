package modem

import (
	"math"
	"math/cmplx"

	"github.com/jancona/m17"
)

// --- Complex DC Removal ---

// ComplexDCRemoval removes DC offset from a complex IQ stream using an
// exponential moving average high-pass filter applied independently to I and Q.
type ComplexDCRemoval struct {
	avgI  float64
	avgQ  float64
	alpha float64 // smoothing factor, e.g. 0.9999
	out   []complex128
}

func NewComplexDCRemoval(alpha float64) *ComplexDCRemoval {
	return &ComplexDCRemoval{alpha: alpha}
}

func (f *ComplexDCRemoval) Process(samples []complex128) []complex128 {
	f.out = f.out[:0]
	for _, sample := range samples {
		i := real(sample)
		q := imag(sample)
		f.avgI = f.alpha*f.avgI + (1-f.alpha)*i
		f.avgQ = f.alpha*f.avgQ + (1-f.alpha)*q
		f.out = append(f.out, complex(i-f.avgI, q-f.avgQ))
	}
	return f.out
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
type FMDemodAFC struct {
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
// AFC off.
func NewFMDemodAFC(avgCnt int, fastN, slowN float64) *FMDemodAFC {
	return &FMDemodAFC{prev: complex(1, 0), avgCnt: avgCnt, fastN: fastN, slowN: slowN}
}

func (f *FMDemodAFC) Process(samples []complex128) []float64 {
	f.out = f.out[:0]
	for _, sample := range samples {
		f.out = append(f.out, f.process(sample))
	}
	return f.out
}

func (f *FMDemodAFC) process(sample complex128) float64 {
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

// --- Polyphase Decimating FIR Filter ---

// PolyphaseDecimator performs efficient decimation with FIR filtering using
// a polyphase decomposition. The input is complex IQ; the output is complex IQ
// at a lower sample rate. The FIR acts as a lowpass anti-alias/channel filter.
//
// The full-rate FIR H(z) is decomposed into M subfilters E_0..E_{M-1}.
// For each block of M input samples, ONE output is produced:
//
//	y[n] = Σ_{p=0}^{M-1} Σ_{k} E_p[k] · x[nM − p − kM]
//
// All M input samples contribute to the output through their respective
// phase subfilters, providing proper anti-alias filtering before decimation.
type PolyphaseDecimator struct {
	decimFactor int
	phases      [][]float64  // phases[phase][tap] — M subfilters
	buffer      []complex128 // circular delay line, length = numTaps (full prototype length)
	bufIdx      int          // write position in circular buffer
	count       int          // input sample counter
	out         []complex128
}

// NewPolyphaseDecimator creates a polyphase decimating FIR filter.
// taps is the full prototype lowpass FIR filter (length should be a multiple of decimFactor).
// decimFactor is the decimation ratio.
func NewPolyphaseDecimator(taps []float64, decimFactor int) *PolyphaseDecimator {
	// Pad taps to a multiple of decimFactor
	padded := taps
	if len(padded)%decimFactor != 0 {
		pad := decimFactor - len(padded)%decimFactor
		padded = make([]float64, len(taps)+pad)
		copy(padded, taps)
	}

	tapsPerPhase := len(padded) / decimFactor
	phases := make([][]float64, decimFactor)
	for p := range decimFactor {
		phases[p] = make([]float64, tapsPerPhase)
		for t := range tapsPerPhase {
			phases[p][t] = padded[t*decimFactor+p]
		}
	}

	return &PolyphaseDecimator{
		decimFactor: decimFactor,
		phases:      phases,
		// Full-length buffer holds all recent input samples so that every
		// sample contributes to the output through the correct phase subfilter.
		buffer: make([]complex128, len(padded)),
	}
}

func (f *PolyphaseDecimator) Process(samples []complex128) []complex128 {
	f.out = f.out[:0]
	for _, sample := range samples {
		f.process(sample)
	}
	return f.out
}

// process takes one sample and appends any output to f.out.
func (f *PolyphaseDecimator) process(sample complex128) {
	// Store EVERY input sample into the full-length circular buffer.
	f.buffer[f.bufIdx] = sample
	f.bufIdx = (f.bufIdx + 1) % len(f.buffer)
	f.count++

	// Produce output only on every M-th input sample (end of each block).
	if f.count%f.decimFactor != 0 {
		return
	}

	// Compute the polyphase output. x[nM] is the newest sample, so subfilter
	// E_p starts at the sample p before it and steps back M at a time.
	var acc complex128
	M := f.decimFactor
	tapsPerPhase := len(f.phases[0])
	for p := range M {
		startIdx := f.bufIdx - 1 - p
		if startIdx < 0 {
			startIdx += len(f.buffer)
		}
		for t := range tapsPerPhase {
			// Walk backwards by M samples for each tap
			idx := startIdx - t*M
			for idx < 0 {
				idx += len(f.buffer)
			}
			acc += f.buffer[idx] * complex(f.phases[p][t], 0)
		}
	}

	f.out = append(f.out, acc)
}

// --- Rational Resampler ---

// RationalResampler converts between sample rates using a polyphase FIR filter.
// Output rate = input rate * interpFactor / decimFactor.
// The prototype lowpass filter runs at interpFactor × the input rate.
type RationalResampler struct {
	interpFactor int
	decimFactor  int
	phases       [][]float64 // polyphase decomposition: phases[phase][tap]
	buffer       []float64   // circular delay line
	bufIdx       int
	outPhase     int // current output phase counter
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

	// Polyphase decomposition
	tapsPerPhase = len(taps) / interpFactor
	phases := make([][]float64, interpFactor)
	for p := range interpFactor {
		phases[p] = make([]float64, tapsPerPhase)
		for t := range tapsPerPhase {
			phases[p][t] = taps[t*interpFactor+p]
		}
	}

	return &RationalResampler{
		interpFactor: interpFactor,
		decimFactor:  decimFactor,
		phases:       phases,
		buffer:       make([]float64, tapsPerPhase),
	}
}

func (r *RationalResampler) Process(samples []float64) []float64 {
	r.out = r.out[:0]
	for _, sample := range samples {
		r.process(sample)
	}
	return r.out
}

// process takes one sample and appends any output to r.out.
func (r *RationalResampler) process(sample float64) {
	// Insert new input sample into circular buffer
	r.buffer[r.bufIdx] = sample
	r.bufIdx = (r.bufIdx + 1) % len(r.buffer)

	// Polyphase rational resampling:
	// Output samples are produced at times t_out = k / (Fs_in * L)
	// where L = interpFactor, and we skip every M = decimFactor output phases.
	// outPhase tracks our position in the polyphase filter bank (0..interpFactor-1).
	// For each input sample, produce all outputs whose phase index < interpFactor,
	// then subtract interpFactor to signal we need the next input.
	for r.outPhase < r.interpFactor {
		phase := r.outPhase
		var acc float64
		idx := r.bufIdx
		for t := range len(r.buffer) {
			idx--
			if idx < 0 {
				idx = len(r.buffer) - 1
			}
			acc += r.buffer[idx] * r.phases[phase][t]
		}
		r.out = append(r.out, acc)
		r.outPhase += r.decimFactor
	}
	r.outPhase -= r.interpFactor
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
// Algorithm: for each symbol, insert the symbol value followed by
// (samplesPerSymbol-1) zeros into a delay line, then convolve with
// the RRC FIR taps to produce each output sample.
type TXPulseShaper struct {
	rrcTaps          []float64
	samplesPerSymbol int
	delay            []float64 // circular delay line, length = len(rrcTaps)
	delayIdx         int       // write position
}

// NewTXPulseShaper creates a new TX pulse shaper.
// taps is the RRC filter (e.g., rrcTaps5), sps is samples per symbol (e.g., 5).
func NewTXPulseShaper(taps []float64, sps int) *TXPulseShaper {
	return &TXPulseShaper{
		rrcTaps:          taps,
		samplesPerSymbol: sps,
		delay:            make([]float64, len(taps)),
	}
}

// Reset clears the delay line for a new transmission.
func (p *TXPulseShaper) Reset() {
	for i := range p.delay {
		p.delay[i] = 0
	}
	p.delayIdx = 0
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
	out := make([]float64, 0, len(symbols)*p.samplesPerSymbol)
	for _, sym := range symbols {
		for j := range p.samplesPerSymbol {
			// Insert symbol at first sample, zeros for the rest (upsampling)
			if j == 0 {
				p.delay[p.delayIdx] = float64(sym)
			} else {
				p.delay[p.delayIdx] = 0
			}
			p.delayIdx = (p.delayIdx + 1) % len(p.delay)

			// Convolve: walk the delay line backwards through the taps
			var acc float64
			idx := p.delayIdx
			for t := range p.rrcTaps {
				idx--
				if idx < 0 {
					idx = len(p.delay) - 1
				}
				acc += p.delay[idx] * p.rrcTaps[t]
			}
			out = append(out, acc)
		}
	}
	return out
}

// --- Batch Rational Resampler ---

// BatchResampler performs polyphase rational resampling on a batch of samples.
// Output rate = input rate * interpFactor / decimFactor.
// State persists across calls for waveform continuity.
type BatchResampler struct {
	interpFactor int
	decimFactor  int
	phases       [][]float64 // polyphase decomposition
	buffer       []float64   // circular delay line
	bufIdx       int
	outPhase     int // current output phase counter
}

// NewBatchResampler creates a batch rational resampler.
// For 24000 → 125000 Hz, use interp=125, decim=24.
func NewBatchResampler(interpFactor, decimFactor int) *BatchResampler {
	cutoffNorm := 1.0 / float64(max(interpFactor, decimFactor))
	tapsPerPhase := 24
	taps := designLowpassFIR(interpFactor*tapsPerPhase, cutoffNorm, interpFactor)

	tapsPerPhase = len(taps) / interpFactor
	phases := make([][]float64, interpFactor)
	for p := range interpFactor {
		phases[p] = make([]float64, tapsPerPhase)
		for t := range tapsPerPhase {
			phases[p][t] = taps[t*interpFactor+p]
		}
	}

	return &BatchResampler{
		interpFactor: interpFactor,
		decimFactor:  decimFactor,
		phases:       phases,
		buffer:       make([]float64, tapsPerPhase),
	}
}

// Reset clears the delay line for a new transmission.
func (r *BatchResampler) Reset() {
	for i := range r.buffer {
		r.buffer[i] = 0
	}
	r.bufIdx = 0
	r.outPhase = 0
}

// Process resamples a batch of input samples.
// Output length ≈ len(input) * interpFactor / decimFactor.
func (r *BatchResampler) Process(input []float64) []float64 {
	// Estimate output size: ceil(len(input) * interp / decim) + margin
	estOut := len(input)*r.interpFactor/r.decimFactor + r.interpFactor
	out := make([]float64, 0, estOut)

	for _, sample := range input {
		r.buffer[r.bufIdx] = sample
		r.bufIdx = (r.bufIdx + 1) % len(r.buffer)

		for r.outPhase < r.interpFactor {
			phase := r.outPhase
			var acc float64
			idx := r.bufIdx
			for t := range len(r.buffer) {
				idx--
				if idx < 0 {
					idx = len(r.buffer) - 1
				}
				acc += r.buffer[idx] * r.phases[phase][t]
			}
			out = append(out, acc)
			r.outPhase += r.decimFactor
		}
		r.outPhase -= r.interpFactor
	}

	return out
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
		out[i] = complex(math.Cos(fm.phase), math.Sin(fm.phase))
	}

	return out
}
