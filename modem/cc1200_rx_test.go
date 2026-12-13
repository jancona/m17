package modem

import (
	"bytes"
	"io"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
)

// pacedPort is a serial port on which a byte arrives every 10 bits' time from
// the start of the message it belongs to. Like a real port's, its Read waits
// for a few bytes and returns what there is.
type pacedPort struct {
	messages [][]byte
	period   time.Duration // between the starts of messages
	baud     int
	start    time.Time
	read     int // bytes of messages[0] read so far
	sent     int // messages read in full
	reads    atomic.Int32
}

func (p *pacedPort) Write(b []byte) (int, error) { return len(b), nil }
func (p *pacedPort) Close() error                { return nil }

func (p *pacedPort) Read(b []byte) (int, error) {
	p.reads.Add(1)
	if len(p.messages) == 0 {
		return 0, io.EOF
	}
	msg := p.messages[0]
	started := p.start.Add(time.Duration(p.sent) * p.period)
	perByte := 10 * time.Second / time.Duration(p.baud)
	want := min(p.read+8, len(msg)) // the UART interrupts every 8 bytes
	time.Sleep(time.Until(started.Add(time.Duration(want) * perByte)))
	arrived := min(int(time.Since(started)/perByte), len(msg))
	n := copy(b, msg[p.read:max(arrived, want)])
	p.read += n
	if p.read == len(msg) {
		p.messages, p.read = p.messages[1:], 0
		p.sent++
	}
	return n, nil
}

// The samples must arrive intact, in few reads and without falling behind,
// whatever the port's real speed is.
func TestCC1200RXReads(t *testing.T) {
	const messages = 10
	for _, tt := range []struct {
		name           string
		setting, speed int
		maxReads       int // per message
	}{
		{"as set", 460800, 460800, 25},
		{"faster than set", 115200, 4000000, 25},
		{"slower than set", 921600, 460800, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := rand.New(rand.NewSource(1))
			port := &pacedPort{period: 40 * time.Millisecond, baud: tt.speed, start: time.Now()}
			var want []byte
			for range messages {
				data := make([]byte, cc1200RXBlock)
				r.Read(data)
				want = append(want, data...)
				msg, err := newCommandV2(cc1200CmdRXData, data).Bytes()
				if err != nil {
					t.Fatal(err)
				}
				port.messages = append(port.messages, msg)
			}
			m := &CC1200{
				modem:     port,
				rxWait:    cc1200RXWait(tt.setting),
				rxSamples: newRXQueue[byte]("test", samplesPerSecond, time.Second),
				cmdSource: make(chan commandV2, 1),
			}
			m.processReceivedData(nil) // until the port's EOF
			took := time.Since(port.start)
			m.rxSamples.close()
			var got []byte
			m.rxSamples.run(func(samples []byte) { got = append(got, samples...) })
			if !bytes.Equal(got, want) {
				t.Errorf("got %d samples, not the %d sent", len(got), len(want))
			}
			reads := int(port.reads.Load())
			t.Logf("%d reads for %d messages, in %v", reads, messages, took.Round(time.Millisecond))
			if tt.maxReads > 0 && reads > tt.maxReads*messages {
				t.Errorf("%d reads for %d messages, want at most %d each", reads, messages, tt.maxReads)
			}
			if limit := messages*port.period + 100*time.Millisecond; took > limit {
				t.Errorf("took %v, want under %v", took, limit)
			}
		})
	}
}
