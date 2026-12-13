//go:build unix

package modem

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// These benchmarks measure what the software receivers cost with no signal,
// which is how a hotspot spends most of its time: noise through the whole
// chain, sync search included. The figure to read is %core, CPU time per
// second of signal as a percentage of one core.
//
// FlatOut feeds samples as fast as the chain takes them. RealTime feeds them
// in the blocks and at the rate the hardware delivers them, so it also counts
// the cost of the chain repeatedly going idle and waking up.
//
// Measure on the hardware that matters. A desktop CPU understates the cost of
// the arithmetic relative to that of passing samples between goroutines. To
// cross-compile for a Pi Zero:
//
//	GOOS=linux GOARCH=arm GOARM=6 CGO_ENABLED=0 go test -c -o modem.test ./modem
//	./modem.test -test.run '^$' -test.bench RX

// processCPU returns the CPU time this process has used.
func processCPU(b *testing.B) time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		b.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// benchmarkRX runs one second of blocks through a receiver per iteration.
// newRX returns a receive chain's Process. The samples go through an rxQueue of
// the given length as they do in the modem, except that a full queue blocks
// rather than dropping them.
func benchmarkRX(b *testing.B, blocks [][]byte, queue time.Duration, newRX func() func([]byte) []float32) {
	for _, mode := range []struct {
		name  string
		paced bool
	}{{"FlatOut", false}, {"RealTime", true}} {
		b.Run(mode.name, func(b *testing.B) {
			q := newRXQueue[byte]("benchmark", len(blocks)*len(blocks[0]), queue)
			done := make(chan struct{})
			go func() {
				defer close(done)
				process := newRX()
				search := newSymbolSearch(func(uint16, []m17.SoftBit) {}, basebandSPS)
				q.run(func(block []byte) { search.Process(process(block)) })
				search.Flush()
			}()
			interval := time.Second / time.Duration(len(blocks))
			cpu := processCPU(b)
			next := time.Now()
			seconds := 0
			b.ReportAllocs()
			for b.Loop() {
				for _, block := range blocks {
					if mode.paced {
						next = next.Add(interval)
						time.Sleep(time.Until(next))
					}
					q.put(block)
				}
				seconds++
			}
			q.close()
			<-done
			cpu = processCPU(b) - cpu
			b.ReportMetric(100*cpu.Seconds()/float64(seconds), "%core")
		})
	}
}

// BenchmarkRXSX1255 covers the SX1255 receiver from the bytes read from ALSA
// on: 20 ms blocks of S32_LE stereo.
func BenchmarkRXSX1255(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	blocks := make([][]byte, sampleRateSX1255/captureReadFramesSX1255)
	for i := range blocks {
		blocks[i] = make([]byte, captureReadFramesSX1255*bytesPerIQSX1255)
		for off := 0; off < len(blocks[i]); off += 4 {
			binary.LittleEndian.PutUint32(blocks[i][off:], uint32(int32(r.NormFloat64()*0.003*(1<<31))))
		}
	}
	benchmarkRX(b, blocks, 500*time.Millisecond, func() func([]byte) []float32 { return newSX1255RX().ProcessRaw })
}

// BenchmarkRXCC1200 covers the CC1200 receiver from the samples in the
// modem's messages on: 960 of them, 40 ms, at a time.
func BenchmarkRXCC1200(b *testing.B) {
	const samplesPerMessage = 960
	r := rand.New(rand.NewSource(1))
	blocks := make([][]byte, samplesPerSecond/samplesPerMessage)
	for i := range blocks {
		blocks[i] = make([]byte, samplesPerMessage)
		for j := range blocks[i] {
			blocks[i][j] = byte(int8(max(-128, min(127, r.NormFloat64()*40))))
		}
	}
	benchmarkRX(b, blocks, time.Second, func() func([]byte) []float32 { return newCC1200RX().Process })
}

// BenchmarkSyncDistance is the sync search's inner step, run once per sample
// at 24 kSa/s.
func BenchmarkSyncDistance(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	symbols := make([]m17.Symbol, (m17.SymbolsPerFrame+16)*basebandSPS)
	for i := range symbols {
		symbols[i] = m17.Symbol(r.NormFloat64())
	}
	for b.Loop() {
		syncDistance(symbols, 0, basebandSPS)
	}
}

// BenchmarkSymbolSearch is the whole sync search, over a second of symbols:
// receiver noise, and back-to-back transmissions.
func BenchmarkSymbolSearch(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	noise := make([]byte, samplesPerSecond)
	for i := range noise {
		noise[i] = byte(int8(max(-128, min(127, r.NormFloat64()*40))))
	}
	p, err := m17.NewPacket("N1ADJ", "N1ADJ 8", m17.PacketTypeSMS, append(bytes.Repeat([]byte("M17 "), 100), 0))
	if err != nil {
		b.Fatal(err)
	}
	bb, err := PacketBaseband(*p)
	if err != nil {
		b.Fatal(err)
	}
	rx, err := newBasebandRX(BasebandSampleRate)
	if err != nil {
		b.Fatal(err)
	}
	signal := slices.Clone(rx.Process(bb))
	for len(signal) < samplesPerSecond {
		signal = append(signal, signal...)
	}
	for _, in := range []struct {
		name    string
		symbols []float32
	}{
		{"Noise", newCC1200RX().Process(noise)},
		{"Signal", signal[:samplesPerSecond]},
	} {
		b.Run(in.name, func(b *testing.B) {
			search := newSymbolSearch(func(uint16, []m17.SoftBit) {}, basebandSPS)
			for b.Loop() {
				for block := range slices.Chunk(in.symbols, 480) {
					search.Process(block)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(in.symbols)), "ns/sample")
		})
	}
}
