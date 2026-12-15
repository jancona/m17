package main

import (
	"slices"
	"testing"
	"time"

	"github.com/jancona/m17"
)

func TestStreamFrames(t *testing.T) {
	for _, c := range []struct {
		first, last uint16
		want        int
	}{
		{0, 0, 1},
		{0, 2, 3},
		{0x63f, 0x63f, 1},
		{100, 102, 3},
		{0x7ffe, 1, 4}, // wraps
	} {
		if got := streamFrames(c.first, c.last); got != c.want {
			t.Errorf("streamFrames(%#x, %#x) = %d, want %d", c.first, c.last, got, c.want)
		}
	}
}

// A reflector stream is reported as long as what was heard of it. One
// joined partway through (late entry) must not count the frames before it
// was joined: a one-frame stream carrying frame 0x63f was reported as 64 s.
func TestNetStreamLength(t *testing.T) {
	lsf, err := m17.NewLSF("@ALL", "AE5ME E", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		frames []uint16
		want   string
	}{
		{"from the start", []uint16{0, 1, 2 | 0x8000}, "end network 3"},
		{"late entry", []uint16{0x63f | 0x8000}, "end network 1"},
		{"late entry, several frames", []uint16{100, 101, 102 | 0x8000}, "end network 3"},
		{"frame numbers wrap", []uint16{0x7ffe, 0x7fff, 0, 1 | 0x8000}, "end network 4"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, _, r := ownTXGateway(t)
			for _, fn := range c.frames {
				if err := g.TransmitVoiceStream(m17.NewStreamDatagram(0x4321, fn, &lsf, make([]byte, 16))); err != nil {
					t.Fatal(err)
				}
			}
			if got := r.got(); !slices.Contains(got, c.want) {
				t.Errorf("reported %q, want %q", got, c.want)
			}
		})
	}
}

// A late-entry reflector stream that is lost (its last frame never comes)
// is reported as long as what was heard of it, too.
func TestNetLostLateEntryLength(t *testing.T) {
	g, _, r := ownTXGateway(t)
	lsf, err := m17.NewLSF("@ALL", "EC0LIN D", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fn := range []uint16{0x63d, 0x63e} {
		if err := g.TransmitVoiceStream(m17.NewStreamDatagram(0xf8c3, fn, &lsf, make([]byte, 16))); err != nil {
			t.Fatal(err)
		}
	}
	// The backstop for a missing last frame is 1 s.
	deadline := time.Now().Add(2 * time.Second)
	for !slices.Contains(r.got(), "end network 2") {
		if time.Now().After(deadline) {
			t.Fatalf("reported %q, want \"end network 2\"", r.got())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// An RF stream joined partway through, as when its LSF is rebuilt from the
// LICH, is reported as long as what was heard of it.
func TestRFLateEntryLength(t *testing.T) {
	g, _ := testGateway(t, 10*time.Millisecond, 10*time.Millisecond)
	r := &eventReporter{}
	g.rep = r
	lsf, err := m17.NewLSF("@ALL", "N1ADJ", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	over := func(frames ...uint16) {
		t.Helper()
		if err := g.receivedRFLSF(lsf, 0); err != nil {
			t.Fatal(err)
		}
		for _, fn := range frames {
			if err := g.receivedRFStreamFrame(lsf, make([]byte, 16), 0x1111, fn, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.receivedRFStreamEOT(lsf, 0x1111, frames[len(frames)-1], 0); err != nil {
			t.Fatal(err)
		}
	}
	over(50, 51, 52|0x8000)
	over(0, 1, 2, 3|0x8000)
	over(200, 201) // lost: no last frame
	want := []string{"end rf 3", "end rf 4", "end rf 2"}
	var got []string
	for _, e := range r.got() {
		if len(e) > 4 && e[:4] == "end " {
			got = append(got, e)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("reported %q, want %q", got, want)
	}
}
