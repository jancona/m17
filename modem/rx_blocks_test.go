package modem

import (
	"bytes"
	"log"
	"math/rand"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// How a signal is divided into blocks must not affect what a receive chain
// makes of it: each stage has to carry its state across.
func TestRXBlockSizes(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	raw := make([]byte, 20000*bytesPerIQSX1255)
	r.Read(raw)
	for _, chain := range []struct {
		name       string
		sampleSize int
		newRX      func() func([]byte) []float32
	}{
		{"SX1255", bytesPerIQSX1255, func() func([]byte) []float32 { return newSX1255RX().ProcessRaw }},
		{"CC1200", 1, func() func([]byte) []float32 { return newCC1200RX().Process }},
	} {
		t.Run(chain.name, func(t *testing.T) {
			in := raw[:20000*chain.sampleSize]
			want := slices.Clone(chain.newRX()(in))
			if len(want) == 0 {
				t.Fatal("no symbols")
			}
			for _, most := range []int{1, 7, 2500} { // samples
				process := chain.newRX()
				var got []float32
				for rest := in; len(rest) > 0; {
					n := min(len(rest), (1+r.Intn(most))*chain.sampleSize)
					got = append(got, process(rest[:n])...)
					rest = rest[n:]
				}
				if !slices.Equal(got, want) {
					t.Errorf("blocks of up to %d samples: output differs from a single block's", most)
				}
			}
		})
	}
}

// The sync search must find the same frames however its input is divided, and
// Flush must find one that ends with the input.
func TestSymbolSearchBlockSizes(t *testing.T) {
	bb, err := PacketBaseband(*testPacket(t))
	if err != nil {
		t.Fatal(err)
	}
	rx, err := newBasebandRX(BasebandSampleRate)
	if err != nil {
		t.Fatal(err)
	}
	symbols := rx.Process(append(bb, make([]float64, BasebandSampleRate/50)...))
	type frame struct {
		typ  uint16
		bits []m17.SoftBit
	}
	search := func(size int) (frames []frame) {
		s := newSymbolSearch(func(typ uint16, bits []m17.SoftBit) { frames = append(frames, frame{typ, bits}) }, basebandSPS)
		for block := range slices.Chunk(symbols, size) {
			s.Process(block)
		}
		s.Flush()
		return frames
	}
	want := search(len(symbols))
	if len(want) < 3 || want[0].typ != m17.LSFSync || want[len(want)-1].typ != m17.EOTMarker {
		t.Fatalf("found %d frames, want an LSF, packet frames and an EOT", len(want))
	}
	for _, size := range []int{1, 13, 480} {
		got := search(size)
		if !slices.EqualFunc(got, want, func(a, b frame) bool { return a.typ == b.typ && slices.Equal(a.bits, b.bits) }) {
			t.Errorf("blocks of %d symbols: frames differ from a single block's", size)
		}
	}
}

// put waits for room, and run delivers everything in order before returning.
func TestRXQueuePut(t *testing.T) {
	q := newRXQueue[int]("test", 1000, 10*time.Millisecond) // holds 10
	want := make([]int, 1000)
	for i := range want {
		want[i] = i
	}
	go func() {
		for block := range slices.Chunk(want, 37) {
			q.put(block)
		}
		q.close()
	}()
	var got []int
	q.run(func(block []int) {
		if len(block) > 10 {
			t.Errorf("got %d samples at once from a queue of 10", len(block))
		}
		got = append(got, block...)
	})
	if !slices.Equal(got, want) {
		t.Errorf("got %d samples, not the %d put in order", len(got), len(want))
	}
}

// offer never waits: what doesn't fit is dropped whole, and reported once the
// reader has started.
func TestRXQueueOffer(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	q := newRXQueue[int]("test", 1000, 10*time.Millisecond) // holds 10
	q.offer(make([]int, 8))
	q.offer(make([]int, 8))
	if logged.Len() > 0 {
		t.Errorf("logged %q before the reader started", logged.String())
	}
	var blocks []int
	first := true
	q.run(func(block []int) {
		blocks = append(blocks, len(block))
		if first { // a reader that has fallen behind
			first = false
			q.offer(make([]int, 6))
			q.offer(make([]int, 5))
			q.offer(make([]int, 4))
			q.close()
		}
	})
	if want := []int{8, 10}; !slices.Equal(blocks, want) {
		t.Errorf("read blocks of %v samples, want %v", blocks, want)
	}
	if n := strings.Count(logged.String(), "dropped 5ms of signal"); n != 1 {
		t.Errorf("want one warning of 5ms dropped, logged %q", logged.String())
	}
}
