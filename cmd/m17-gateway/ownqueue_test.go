package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// airModem takes frameTime to transmit each voice frame, and records the
// streams it was sent and how many of the gateway's own transmissions were
// under way at once.
type airModem struct {
	recordingModem
	g         *Gateway
	frameTime time.Duration

	mu     sync.Mutex
	runs   []airRun
	maxOwn int32
}

// airRun is consecutive frames of one stream. A stream that another
// interrupts makes two runs.
type airRun struct {
	sid      uint16
	src, dst string
	fns      []uint16
	tags     []byte // first payload byte of each frame
}

func (m *airModem) TransmitVoiceStream(sd m17.StreamDatagram) error {
	m.mu.Lock()
	m.maxOwn = max(m.maxOwn, m.g.ownTX.Load())
	if len(m.runs) == 0 || m.runs[len(m.runs)-1].sid != sd.StreamID {
		m.runs = append(m.runs, airRun{sid: sd.StreamID,
			src: strings.TrimSpace(sd.LSF.Src.Callsign()), dst: strings.TrimSpace(sd.LSF.Dst.Callsign())})
	}
	r := &m.runs[len(m.runs)-1]
	r.fns = append(r.fns, sd.FrameNumber)
	r.tags = append(r.tags, sd.Payload[0])
	m.mu.Unlock()
	time.Sleep(m.frameTime)
	return nil
}

func (m *airModem) sent() ([]airRun, int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.runs), m.maxOwn
}

func airGateway(t *testing.T, duplex bool) (*Gateway, *airModem, *eventReporter) {
	t.Helper()
	g, _, r := ownTXGateway(t)
	m := &airModem{g: g, frameTime: 10 * time.Millisecond}
	g.modem = m
	g.inetClient.Store(nil)
	g.duplex = duplex
	g.audioClips = map[string][]byte{}
	return g, m, r
}

// rfOver receives an over of n frames, interval apart, each tagged with tag.
func rfOver(t *testing.T, g *Gateway, src, dst string, n int, interval time.Duration, tag byte) {
	t.Helper()
	lsf, err := m17.NewLSF(dst, src, m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	sid := uint16(tag) << 8
	payload := make([]byte, 16)
	payload[0] = tag
	g.receivedRFLSF(lsf, 0)
	var fn uint16
	for i := range n {
		fn = uint16(i)
		if i == n-1 {
			fn |= 0x8000
		}
		if err := g.receivedRFStreamFrame(lsf, payload, sid, fn, 0); err != nil {
			t.Error(err)
		}
		time.Sleep(interval)
	}
	g.receivedRFStreamEOT(lsf, sid, fn, 0)
}

// waitOwnVoice waits until the gateway has nothing of its own to transmit.
func waitOwnVoice(t *testing.T, g *Gateway) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for g.ownTX.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the gateway's own voice never ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// checkRun checks that r is a whole transmission, as recorded: n frames in
// order, all tagged with tag, the last one flagged.
func checkRun(t *testing.T, r airRun, src, dst string, n int, tag byte) {
	t.Helper()
	if r.src != src || r.dst != dst {
		t.Errorf("transmission %s>%s, want %s>%s", r.src, r.dst, src, dst)
	}
	if len(r.fns) != n {
		t.Errorf("%d frames from %s to %s, want %d", len(r.fns), r.src, r.dst, n)
		return
	}
	for i, fn := range r.fns {
		want := uint16(i)
		if i == n-1 {
			want |= 0x8000
		}
		if fn != want || r.tags[i] != tag {
			t.Errorf("frame %d is %04x of over %d, want %04x of over %d", i, fn, r.tags[i], want, tag)
			return
		}
	}
}

// TestEchoDuringEcho: an #ECHO over received while another is being played
// back is recorded, and played once the first has finished.
func TestEchoDuringEcho(t *testing.T) {
	g, m, r := airGateway(t, true)
	rfOver(t, g, "N1ADJ", "#ECHO", 50, 0, 1)
	time.Sleep(400 * time.Millisecond) // the playback starts after 250 ms
	rfOver(t, g, "W1AW", "#ECHO", 20, 0, 2)
	waitOwnVoice(t, g)

	runs, maxOwn := m.sent()
	if maxOwn != 1 {
		t.Errorf("%d own transmissions at once, want 1", maxOwn)
	}
	if len(runs) != 2 {
		t.Fatalf("%d transmissions, want 2", len(runs))
	}
	checkRun(t, runs[0], "N1ADJ G", "N1ADJ", 50, 1)
	checkRun(t, runs[1], "N1ADJ G", "W1AW", 20, 2)
	if got, want := r.got(), []string{
		"start rf N1ADJ>#ECHO", "end rf 50", "start network N1ADJ G>N1ADJ",
		"start rf W1AW>#ECHO", "end rf 20", "end network 50",
		"start network N1ADJ G>W1AW", "end network 20",
	}; !slices.Equal(got, want) {
		t.Errorf("reports %q, want %q", got, want)
	}
	if s := g.getState(); s != Idle {
		t.Errorf("state %v afterward, want Idle", s)
	}
}

// TestOverDuringEcho: an over to anywhere else, received during a playback,
// is reported and leaves the playback alone. In duplex it is repeated only
// once the playback has finished.
func TestOverDuringEcho(t *testing.T) {
	t.Run("ends first", func(t *testing.T) {
		g, m, r := airGateway(t, true)
		rfOver(t, g, "N1ADJ", "#ECHO", 50, 0, 1)
		time.Sleep(300 * time.Millisecond)
		rfOver(t, g, "W1AW", "@ALL", 10, 0, 2)
		waitOwnVoice(t, g)
		runs, _ := m.sent()
		if len(runs) != 1 {
			t.Fatalf("%d transmissions, want 1", len(runs))
		}
		checkRun(t, runs[0], "N1ADJ G", "N1ADJ", 50, 1)
		if got := r.got(); !slices.Contains(got, "start rf W1AW>@ALL") || !slices.Contains(got, "end rf 10") {
			t.Errorf("reports %q, want the second over's", got)
		}
	})
	t.Run("outlasts it", func(t *testing.T) {
		g, m, _ := airGateway(t, true)
		rfOver(t, g, "N1ADJ", "#ECHO", 20, 0, 1)
		rfOver(t, g, "W1AW", "@ALL", 60, 20*time.Millisecond, 2)
		waitOwnVoice(t, g)
		runs, _ := m.sent()
		if len(runs) != 2 {
			t.Fatalf("%d transmissions, want 2", len(runs))
		}
		checkRun(t, runs[0], "N1ADJ G", "N1ADJ", 20, 1)
		if n := len(runs[1].fns); runs[1].tags[0] != 2 || n == 0 || n >= 60 || runs[1].fns[n-1] != 59|0x8000 {
			t.Errorf("second transmission is frames %x of over %d, want the end of over 2", runs[1].fns, runs[1].tags[0])
		}
		// The next over is repeated whole.
		rfOver(t, g, "W1AW", "@ALL", 10, 0, 3)
		runs, _ = m.sent()
		checkRun(t, runs[len(runs)-1], "N1ADJ G", "@ALL", 10, 3)
	})
}

// TestOverDuringEchoReachesReflector: all of an over received during a
// playback goes to the reflector.
func TestOverDuringEchoReachesReflector(t *testing.T) {
	g, _, refl := linkedGateway(t, true)
	rfOver(t, g, "N1ADJ", "#ECHO", 5, 0, 1)
	rfOver(t, g, "W1AW", "@ALL", 10, 0, 2) // before the playback starts
	waitStreams(t, refl, 10)
	waitOwnVoice(t, g)
}

// TestInfoDuringInfo: announcements take turns too, with each other and
// with echoes.
func TestInfoDuringInfo(t *testing.T) {
	for _, dst := range []string{"#INFO", "#ECHO"} {
		t.Run(dst, func(t *testing.T) {
			g, m, _ := airGateway(t, true)
			g.audioClips["welcome"] = make([]byte, 20*16)
			rfOver(t, g, "N1ADJ", "#INFO", 3, 0, 1)
			time.Sleep(50 * time.Millisecond)
			rfOver(t, g, "W1AW", dst, 3, 0, 2)
			waitOwnVoice(t, g)
			runs, maxOwn := m.sent()
			if maxOwn != 1 || len(runs) != 2 {
				t.Fatalf("%d own transmissions at once, %d in all; want 1 and 2", maxOwn, len(runs))
			}
			for _, r := range runs {
				if r.fns[0] != 0 || r.fns[len(r.fns)-1]&0x8000 == 0 {
					t.Errorf("frames %x, want a whole transmission", r.fns)
				}
			}
		})
	}
}

// TestOwnVoiceQueueBounded: what doesn't fit in the queue is dropped, and
// the queue empties.
func TestOwnVoiceQueueBounded(t *testing.T) {
	g, m, _ := airGateway(t, true)
	m.frameTime = time.Millisecond
	for range 1 + ownVoiceQueueLen + 3 {
		rfOver(t, g, "N1ADJ", "#ECHO", 2, 0, 1)
	}
	waitOwnVoice(t, g)
	if runs, _ := m.sent(); len(runs) != 1+ownVoiceQueueLen {
		t.Errorf("%d transmissions, want %d", len(runs), 1+ownVoiceQueueLen)
	}
}

// TestNetTimeoutDuringEchoRecording: a reflector stream that times out while
// an echo is being recorded doesn't start the playback early.
func TestNetTimeoutDuringEchoRecording(t *testing.T) {
	for _, duplex := range []bool{false, true} {
		t.Run(fmt.Sprintf("duplex %v", duplex), func(t *testing.T) {
			g, m, _ := airGateway(t, duplex)
			timer := time.NewTimer(time.Hour)
			defer timer.Stop()
			lsf, err := m17.NewLSF("#ECHO", "N1ADJ", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
			if err != nil {
				t.Fatal(err)
			}
			payload := make([]byte, 16)
			g.receivedRFLSF(lsf, 0)
			g.receivedRFStreamFrame(lsf, payload, 1, 0, 0)
			g.lastFrameTimer, g.lastLSF = timer, &lsf
			g.netStreamTimedOut(timer)
			g.receivedRFStreamFrame(lsf, payload, 1, 1, 0)
			g.receivedRFStreamFrame(lsf, payload, 1, 2|0x8000, 0)
			g.receivedRFStreamEOT(lsf, 1, 2|0x8000, 0)
			waitOwnVoice(t, g)
			time.Sleep(20 * time.Millisecond)
			runs, _ := m.sent()
			if len(runs) != 1 {
				t.Fatalf("%d transmissions, want 1", len(runs))
			}
			checkRun(t, runs[0], "N1ADJ G", "N1ADJ", 3, 0)
		})
	}
}

// TestSimplexEcho: in simplex an echo is played back as recorded, and other
// overs are not repeated.
func TestSimplexEcho(t *testing.T) {
	g, m, _ := airGateway(t, false)
	rfOver(t, g, "W1AW", "@ALL", 5, 0, 1)
	rfOver(t, g, "N1ADJ", "#ECHO", 5, 0, 2)
	time.Sleep(50 * time.Millisecond)
	waitOwnVoice(t, g)
	runs, _ := m.sent()
	if len(runs) != 1 {
		t.Fatalf("%d transmissions, want 1", len(runs))
	}
	checkRun(t, runs[0], "N1ADJ G", "N1ADJ", 5, 2)
}
