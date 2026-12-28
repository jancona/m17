package modem

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/jancona/m17"
)

// pacedStream sends a voice stream of n frames through the MMDVM driver, in
// a synctest bubble, and returns when each frame was handed to the modem.
// Frame i arrives at arrive(i) after the start, and waits its turn behind
// the one before, as in the reflector socket. Every sleep that waits at all
// wakes up late by oversleep, as they do on a Pi.
func pacedStream(t *testing.T, n int, oversleep time.Duration, arrive func(i int) time.Duration) []time.Duration {
	t.Helper()
	m := &MMDVM{sendCmds: make(chan []byte, 100)}
	m.sleep = func(d time.Duration) {
		if d > 0 {
			time.Sleep(d + oversleep)
		}
	}
	lsf, err := m17.NewLSF("@ALL", "N1ADJ", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var sent []time.Duration
	for i := range n {
		time.Sleep(time.Until(start.Add(arrive(i))))
		if err := m.TransmitVoiceStream(m17.NewStreamDatagram(1, uint16(i), &lsf, make([]byte, 16))); err != nil {
			t.Fatal(err)
		}
		sent = append(sent, time.Since(start))
		for len(m.sendCmds) > 0 {
			<-m.sendCmds
		}
	}
	return sent
}

func onTime(i int) time.Duration { return time.Duration(i) * m17.FrameTime }

// TestMMDVMPacingKeepsUp: sleeps that wake up late must not add up. They
// did, at 0.66 ms a frame on a Pi 3: two minutes of voice from a reflector
// ended two seconds late.
func TestMMDVMPacingKeepsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const oversleep = 660 * time.Microsecond
		sent := pacedStream(t, 3000, oversleep, onTime) // 2 minutes
		first, last := sent[0]-onTime(0), sent[len(sent)-1]-onTime(len(sent)-1)
		if grew := last - first; grew > 2*oversleep {
			t.Errorf("fell %v further behind in 2 minutes", grew)
		}
	})
}

// TestMMDVMPacingLateFrames: frames held up for a moment are caught up with,
// and after a longer gap frames are again no closer than a frame time, not
// sent in a burst to make up for the whole gap.
func TestMMDVMPacingLateFrames(t *testing.T) {
	for _, tt := range []struct {
		name     string
		gap      time.Duration
		maxBurst int // most frames sent within one frame time
	}{
		{"jitter", 100 * time.Millisecond, 4},
		{"long gap", 900 * time.Millisecond, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Everything from frame 50 on is held up until gap after
				// frame 50 was due
				arrive := func(i int) time.Duration {
					if i >= 50 {
						return max(onTime(i), onTime(50)+tt.gap)
					}
					return onTime(i)
				}
				sent := pacedStream(t, 200, 0, arrive)
				for i := range sent {
					burst := 1
					for j := i + 1; j < len(sent) && sent[j]-sent[i] < m17.FrameTime; j++ {
						burst++
					}
					if burst > tt.maxBurst {
						t.Fatalf("%d frames within %v at frame %d, want at most %d", burst, m17.FrameTime, i, tt.maxBurst)
					}
				}
				if tt.gap < maxTXCatchUpMMDVM {
					if late, before := sent[199]-onTime(199), sent[49]-onTime(49); late > before {
						t.Errorf("%v behind after the gap, %v before it", late, before)
					}
				}
			})
		})
	}
}
