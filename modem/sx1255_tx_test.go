package modem

import (
	"slices"
	"testing"

	"github.com/jancona/m17"
)

// A transmission must have enough samples in its first write that the next ones
// can be made while they play, and they must all fit in the playback buffer.
// Writing them together must not change the samples.
func TestSX1255TransmitStart(t *testing.T) {
	stream := testStream(t, 1)
	first := stream[0]
	first.LastFrame = false
	streamStart, err := streamFrameBursts(first, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	packet, err := packetBursts(*testPacket(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, bursts := range map[string][][]m17.Symbol{"stream": streamStart, "packet": packet} {
		t.Run(name, func(t *testing.T) {
			modulated := func(start bool) (writes []int, all []complex128) {
				m := &SX1255{
					txMod:       NewBasebandModulator(),
					txResampler: NewBatchResampler(125, 24),
					txFMMod:     NewBatchFMModulator(sampleRateSX1255),
				}
				err := m.modulateBursts(bursts, start, func(iq []complex128) error {
					writes = append(writes, len(iq))
					all = append(all, iq...)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return writes, all
			}
			writes, got := modulated(true)
			const want = sampleRateSX1255 * 110 / 1000
			if writes[0] < want || writes[0] > captureBufferSizeSX1255 {
				t.Errorf("first write is %d samples, want %d to %d", writes[0], want, captureBufferSizeSX1255)
			}
			single, plain := modulated(false)
			if len(single) != len(bursts) {
				t.Errorf("%d writes for %d bursts under way, want one each", len(single), len(bursts))
			}
			if !slices.Equal(got, plain) {
				t.Error("samples differ from those written a burst at a time")
			}
		})
	}
}
