package modem

import (
	"math/rand"
	"testing"

	"github.com/jancona/m17"
)

// BenchmarkTXSX1255 measures the SX1255's transmit chain, from symbols to the
// samples given to ALSA. Each operation is one 40 ms frame.
func BenchmarkTXSX1255(b *testing.B) {
	lsf, err := m17.NewLSF("@ALL", "N0CALL", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		b.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	var frames [25][]m17.Symbol
	var lich lichCounter
	for fn := range frames {
		payload := make([]byte, 16)
		r.Read(payload)
		frames[fn], err = generateStreamSymbols(m17.NewStreamDatagram(1, uint16(fn), &lsf, payload), lich.next())
		if err != nil {
			b.Fatal(err)
		}
	}
	m := &SX1255{
		txMod:       NewBasebandModulator(),
		txResampler: NewRationalResampler(125, 24),
		txFMMod:     NewBatchFMModulator(sampleRateSX1255),
	}
	i := 0
	b.ReportAllocs()
	for b.Loop() {
		packIQ(m.modulate(frames[i%len(frames)]))
		i++
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(m17.FrameTime.Nanoseconds())*100, "%core")
}

// BenchmarkTXEncode is what comes before the transmit chain: coding a frame of
// voice as symbols.
func BenchmarkTXEncode(b *testing.B) {
	lsf, err := m17.NewLSF("@ALL", "N0CALL", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		b.Fatal(err)
	}
	sd := m17.NewStreamDatagram(1, 0, &lsf, make([]byte, 16))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := generateStreamSymbols(sd, 0); err != nil {
			b.Fatal(err)
		}
	}
}
