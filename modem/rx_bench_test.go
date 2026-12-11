//go:build unix

package modem

import (
	"encoding/binary"
	"math/rand"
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
// start starts the receiver and returns a function that feeds it a block, and
// one that ends the input and waits for the receiver to finish.
func benchmarkRX[T any](b *testing.B, blocks []T, start func(b *testing.B) (feed func(T), finish func())) {
	for _, mode := range []struct {
		name  string
		paced bool
	}{{"FlatOut", false}, {"RealTime", true}} {
		b.Run(mode.name, func(b *testing.B) {
			feed, finish := start(b)
			interval := time.Second / time.Duration(len(blocks))
			cpu := processCPU(b)
			next := time.Now()
			seconds := 0
			for b.Loop() {
				for _, block := range blocks {
					if mode.paced {
						next = next.Add(interval)
						time.Sleep(time.Until(next))
					}
					feed(block)
				}
				seconds++
			}
			finish()
			cpu = processCPU(b) - cpu
			b.ReportMetric(100*cpu.Seconds()/float64(seconds), "%core")
		})
	}
}

// BenchmarkRXSX1255 covers the SX1255 receiver from the bytes read from ALSA
// on: 20 ms blocks of S32_LE stereo, converted and queued as captureLoop does,
// except that a full queue blocks rather than dropping samples.
func BenchmarkRXSX1255(b *testing.B) {
	const bytesPerFrame = 8
	r := rand.New(rand.NewSource(1))
	blocks := make([][]byte, sampleRateSX1255/captureReadFramesSX1255)
	for i := range blocks {
		blocks[i] = make([]byte, captureReadFramesSX1255*bytesPerFrame)
		for off := 0; off < len(blocks[i]); off += 4 {
			binary.LittleEndian.PutUint32(blocks[i][off:], uint32(int32(r.NormFloat64()*0.003*(1<<31))))
		}
	}
	benchmarkRX(b, blocks, func(b *testing.B) (func([]byte), func()) {
		iq := make(chan complex128, sampleRateSX1255/2)
		finish := drainRX(iq, sx1255RXPipeline(iq))
		return func(block []byte) {
			for off := 0; off < len(block); off += bytesPerFrame {
				i := int32(binary.LittleEndian.Uint32(block[off : off+4]))
				q := int32(binary.LittleEndian.Uint32(block[off+4 : off+8]))
				iq <- complex(float64(i)/2147483648.0, float64(q)/2147483648.0)
			}
		}, finish
	})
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
	benchmarkRX(b, blocks, func(b *testing.B) (func([]byte), func()) {
		samples := make(chan int8, samplesPerSecond)
		symbols, err := new(CC1200).rxPipeline(samples)
		if err != nil {
			b.Fatal(err)
		}
		finish := drainRX(samples, symbols)
		return func(block []byte) {
			for _, s := range block {
				samples <- int8(s)
			}
		}, finish
	})
}

// drainRX runs the sync search over a receive chain's output, and returns a
// function that closes the chain's input and waits for the search to finish.
func drainRX[T any](in chan T, symbols <-chan float32) (finish func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		processSymbolStream(symbols, func(uint16, []m17.SoftBit) {}, basebandSPS)
	}()
	return func() {
		close(in)
		<-done
	}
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
