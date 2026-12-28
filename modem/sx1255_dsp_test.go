package modem

import (
	"math"
	"math/cmplx"
	"math/rand"
	"testing"
)

func TestFMDemodulator_ConstantFrequency(t *testing.T) {
	// Generate a complex tone at a known frequency and verify the demodulator
	// recovers it. A tone at frequency f has phase increment 2*pi*f/Fs per sample.
	sampleRate := 125000.0
	toneFreq := 2400.0 // Hz (M17 outer deviation)
	numSamples := 1000
	phasePerSample := 2 * math.Pi * toneFreq / sampleRate

	in := make([]complex128, 0, numSamples)
	demod := NewFMDemodulator()

	// Feed a constant-frequency complex tone
	phase := 0.0
	for range numSamples {
		in = append(in, cmplx.Rect(1.0, phase))
		phase += phasePerSample
	}

	// Read outputs and check they converge to the expected phase increment
	outputs := demod.Process(in)

	if len(outputs) != numSamples {
		t.Fatalf("expected %d outputs, got %d", numSamples, len(outputs))
	}

	// Skip first sample (transient from initial state) and check the rest
	for i := 5; i < len(outputs); i++ {
		diff := math.Abs(outputs[i] - phasePerSample)
		if diff > 1e-6 {
			t.Errorf("sample %d: expected phase increment %.6f, got %.6f (diff %.6f)",
				i, phasePerSample, outputs[i], diff)
		}
	}
}

func TestFMDemodulator_4FSK(t *testing.T) {
	// Simulate M17 4FSK at 125 kSa/s: symbols at ±2.4 kHz and ±0.8 kHz deviation
	sampleRate := 125000.0
	samplesPerSymbol := 26 // ~125000/4800 ≈ 26
	symbols := []float64{2400, -2400, 800, -800, 2400, 800, -800, -2400}

	in := make([]complex128, 0, len(symbols)*samplesPerSymbol+10)
	demod := NewFMDemodulator()

	phase := 0.0
	for _, freqDev := range symbols {
		phaseInc := 2 * math.Pi * freqDev / sampleRate
		for range samplesPerSymbol {
			in = append(in, cmplx.Rect(1.0, phase))
			phase += phaseInc
		}
	}

	outputs := demod.Process(in)

	// Check the middle of each symbol period
	for i, freqDev := range symbols {
		mid := i*samplesPerSymbol + samplesPerSymbol/2
		expectedPhaseInc := 2 * math.Pi * freqDev / sampleRate
		if mid >= len(outputs) {
			break
		}
		diff := math.Abs(outputs[mid] - expectedPhaseInc)
		if diff > 1e-4 {
			t.Errorf("symbol %d (dev=%.0f Hz): expected phase inc %.6f, got %.6f",
				i, freqDev, expectedPhaseInc, outputs[mid])
		}
	}
}

func TestComplexDCRemoval(t *testing.T) {
	// Input: constant DC + small AC signal. Verify DC is removed.
	numSamples := 10000
	dcI := 100.0
	dcQ := -50.0
	in := make([]complex128, 0, numSamples)

	dcr := NewComplexDCRemoval(1000, 1000)

	for i := range numSamples {
		// DC offset + small sinusoidal signal
		sig := math.Sin(2 * math.Pi * float64(i) / 100.0)
		in = append(in, complex(dcI+sig, dcQ+sig))
	}

	outputs := make([]complex128, len(in))
	for i, sample := range in {
		outputs[i] = dcr.process(sample, false)
	}

	// After convergence, DC should be mostly removed
	// Check the last 100 samples
	for i := len(outputs) - 100; i < len(outputs); i++ {
		ri := real(outputs[i])
		rq := imag(outputs[i])
		// The remaining signal should be roughly the AC component (amplitude ~1)
		// DC offset should be < 1.0 after convergence
		if math.Abs(ri) > 5.0 {
			t.Errorf("sample %d: I channel DC not sufficiently removed, got %.2f", i, ri)
		}
		if math.Abs(rq) > 5.0 {
			t.Errorf("sample %d: Q channel DC not sufficiently removed, got %.2f", i, rq)
		}
	}
}

func TestRationalResampler_48_25(t *testing.T) {
	// Resample 12500 Hz → 24000 Hz (ratio 48/25)
	// Input: 1 second of a 1200 Hz sine wave at 12500 Sa/s
	// Output should be the same sine wave at 24000 Sa/s
	inputRate := 12500.0
	outputRate := 24000.0
	interpFactor := 48
	decimFactor := 25
	toneFreq := 1200.0
	duration := 0.1 // seconds
	numInputSamples := int(inputRate * duration)
	expectedOutputSamples := int(outputRate * duration)

	in := make([]float64, 0, numInputSamples+10)
	rs := NewRationalResampler(interpFactor, decimFactor)

	// Generate input
	for i := range numInputSamples {
		in = append(in, math.Sin(2*math.Pi*toneFreq*float64(i)/inputRate))
	}

	// Collect output
	outputs := rs.Process(in)

	// Check output count is approximately correct (allow some tolerance for filter delay)
	countDiff := math.Abs(float64(len(outputs)-expectedOutputSamples)) / float64(expectedOutputSamples)
	if countDiff > 0.05 {
		t.Errorf("expected ~%d output samples, got %d (%.1f%% off)",
			expectedOutputSamples, len(outputs), countDiff*100)
	}

	// After filter settling, verify the output is a sine wave at the correct frequency.
	// Find zero crossings in the settled portion to estimate frequency.
	settleTime := len(outputs) / 4 // skip first quarter for filter settling
	var zeroCrossings int
	for i := settleTime + 1; i < len(outputs); i++ {
		if (outputs[i-1] >= 0 && outputs[i] < 0) || (outputs[i-1] < 0 && outputs[i] >= 0) {
			zeroCrossings++
		}
	}
	// Each full cycle has 2 zero crossings
	measuredCycles := float64(zeroCrossings) / 2.0
	measureDuration := float64(len(outputs)-settleTime) / outputRate
	measuredFreq := measuredCycles / measureDuration

	freqError := math.Abs(measuredFreq-toneFreq) / toneFreq
	if freqError > 0.05 {
		t.Errorf("measured frequency %.1f Hz, expected %.1f Hz (%.1f%% error)",
			measuredFreq, toneFreq, freqError*100)
	}
}

func TestDesignLowpassFIR(t *testing.T) {
	// Basic sanity checks on the FIR filter design
	numTaps := 480 // 10 taps per phase for 48-phase resampler
	cutoffNorm := 1.0 / 48.0
	interpFactor := 48

	taps := designLowpassFIR(numTaps, cutoffNorm, interpFactor)

	if len(taps) != numTaps {
		t.Errorf("expected %d taps, got %d", numTaps, len(taps))
	}

	// Filter should be symmetric
	for i := range len(taps) / 2 {
		j := len(taps) - 1 - i
		if math.Abs(taps[i]-taps[j]) > 1e-10 {
			t.Errorf("filter not symmetric: taps[%d]=%.6f != taps[%d]=%.6f", i, taps[i], j, taps[j])
		}
	}

	// Peak should be at center
	centerIdx := len(taps) / 2
	peakVal := taps[centerIdx]
	for i, v := range taps {
		if v > peakVal*1.01 {
			t.Errorf("tap %d (%.6f) exceeds center tap %d (%.6f)", i, v, centerIdx, peakVal)
		}
	}
}

func TestPolyphaseDecimator(t *testing.T) {
	// Decimate by 10: 125 kSa/s → 12.5 kSa/s
	// Input: constant-frequency complex tone within the passband
	inputRate := 125000.0
	decimFactor := 10
	outputRate := inputRate / float64(decimFactor)
	toneFreq := 1200.0 // well within 6.25 kHz passband
	numInputSamples := 10000

	// Design channel filter: 12.5 kHz channel at 125 kSa/s
	taps := designChannelFilter(12500, inputRate, 100)

	in := make([]complex128, 0, numInputSamples)
	pd := NewPolyphaseDecimator(taps, decimFactor)

	// Generate input tone
	for i := range numInputSamples {
		phase := 2 * math.Pi * toneFreq * float64(i) / inputRate
		in = append(in, cmplx.Rect(1.0, phase))
	}

	outputs := pd.Process(in)

	// Should get approximately numInputSamples/decimFactor outputs
	expectedOutputs := numInputSamples / decimFactor
	if math.Abs(float64(len(outputs)-expectedOutputs)) > 1 {
		t.Errorf("expected ~%d outputs, got %d", expectedOutputs, len(outputs))
	}

	// After settling, the output should be a complex tone at the same frequency
	// but at the output sample rate. Check phase increments.
	expectedPhaseInc := 2 * math.Pi * toneFreq / outputRate
	settleIdx := len(outputs) / 4
	for i := settleIdx + 1; i < len(outputs); i++ {
		// Phase difference between consecutive samples
		diff := cmplx.Phase(outputs[i] * cmplx.Conj(outputs[i-1]))
		phaseErr := math.Abs(diff - expectedPhaseInc)
		if phaseErr > 0.1 {
			t.Errorf("output %d: phase increment %.4f, expected %.4f (err %.4f)",
				i, diff, expectedPhaseInc, phaseErr)
			break // don't spam
		}
	}
}

// TestPolyphaseDecimatorIsFIR: the decimator gives the same output as running
// the whole filter and keeping every decimFactor'th sample.
func TestPolyphaseDecimatorIsFIR(t *testing.T) {
	const decimFactor = 5
	r := rand.New(rand.NewSource(1))
	uneven := make([]float64, 60)
	for i := range uneven {
		uneven[i] = r.NormFloat64()
	}
	in := make([]complex128, 2000)
	for i := range in {
		in[i] = complex(r.NormFloat64(), r.NormFloat64())
	}
	for _, tt := range []struct {
		name string
		taps []float64
	}{
		{"channel filter", designChannelFilter(12500, sampleRateSX1255, 200)},
		{"not symmetric", uneven},
		{"odd length", designChannelFilter(12500, sampleRateSX1255, 43)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := NewPolyphaseDecimator(tt.taps, decimFactor).Process(in)
			if len(out) != len(in)/decimFactor {
				t.Fatalf("%d outputs, want %d", len(out), len(in)/decimFactor)
			}
			for n, got := range out {
				newest := (n+1)*decimFactor - 1
				var want complex128
				for k, tap := range tt.taps {
					if newest-k >= 0 {
						want += in[newest-k] * complex(tap, 0)
					}
				}
				if cmplx.Abs(got-want) > 1e-12 {
					t.Fatalf("output %d is %v, want %v", n, got, want)
				}
			}
		})
	}
}

// TestSX1255ChannelRejection: the receive chain's channel filter passes the
// signal and removes neighboring channels.
func TestSX1255ChannelRejection(t *testing.T) {
	for _, tt := range []struct{ hz, min, max float64 }{
		{0, -0.1, 0.1},
		{2400, -0.7, -0.4},
		{4000, -1.7, -1.3},
		{12500, -300, -70},
		{20000, -300, -70},
		{-25000, -300, -70},
		{50000, -300, -70},
	} {
		in := make([]complex128, 5000)
		for i := range in {
			in[i] = cmplx.Rect(1, 2*math.Pi*tt.hz*float64(i)/sampleRateSX1255)
		}
		out := newSX1255RX().channel.Process(in)
		db := 20 * math.Log10(cmplx.Abs(out[len(out)-1]))
		if db < tt.min || db > tt.max {
			t.Errorf("%+.0f Hz: gain %.1f dB, want %.1f to %.1f", tt.hz, db, tt.min, tt.max)
		}
	}
}

// TestSX1255StrongNeighbor: a packet decodes with a signal 20 dB stronger
// 25 kHz away.
func TestSX1255StrongNeighbor(t *testing.T) {
	iq := synthPacket(t, 300, "the quick brown fox jumps over the lazy dog")
	other := synthPacket(t, 0, "an unrelated transmission on another channel, at the same time")
	for i := range iq {
		iq[i] += other[(i+3000)%len(other)] * cmplx.Rect(10, 2*math.Pi*25000*float64(i)/sampleRateSX1255)
	}
	lsf, pk := decodeIQ(iq, newSX1255RX())
	if len(lsf) != 1 || len(pk) != 1 {
		t.Fatalf("decoded %d LSF and %d packets, want 1 and 1", len(lsf), len(pk))
	}
	if lsf[0] > 0.5 || pk[0] > 0.5 {
		t.Errorf("LSF BER %.2f%%, packet BER %.2f%%, want under 0.5%%", lsf[0], pk[0])
	}
}
