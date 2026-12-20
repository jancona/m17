package modem

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jancona/m17"
)

func encode(t *testing.T, callsign string) *m17.EncodedCallsign {
	t.Helper()
	e, err := m17.EncodeCallsign(callsign)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// relayed makes lsf what the gateway transmits for a stream from the
// reflector refl, or repeated from local RF if refl is "": the sender moved
// to the first ECD callsign and the gateway's own put in its place.
func relayed(t *testing.T, lsf *m17.LSF, refl string) {
	t.Helper()
	var r *m17.EncodedCallsign
	if refl != "" {
		r = encode(t, refl)
	}
	lsf.SetECD(&lsf.Src, r)
	lsf.Src = *encode(t, "N1GW")
	lsf.CalcCRC()
}

func TestStreamSource(t *testing.T) {
	newLSF := func(src string) *m17.LSF {
		lsf, err := m17.NewLSF("@ALL", src, m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
		if err != nil {
			t.Fatal(err)
		}
		return &lsf
	}
	reflector := newLSF("N0CALL")
	relayed(t, reflector, "M17-KCW A")
	repeat := newLSF("N0CALL")
	relayed(t, repeat, "")
	// An echo goes out to the sender, from the gateway, with the sender's
	// META as it came. A radio doesn't send ECD: only gateways and
	// repeaters relaying a stream do.
	echo := newLSF("N1GW")
	echo.Dst = *encode(t, "N0CALL")
	tests := []struct {
		name string
		lsf  *m17.LSF
		want string
	}{
		{"reflector", reflector, "from N0CALL (M17-KCW A)"},
		{"repeated local RF", repeat, "from N0CALL (local)"},
		{"announcement", newLSF("N1GW"), "from N1GW (local)"},
		{"echo", echo, "from N1GW (local)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := streamSource(tt.lsf); got != tt.want {
				t.Errorf("streamSource = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPacketSource(t *testing.T) {
	lsf, err := m17.NewLSF("@ALL", "N0CALL", m17.LSFTypePacket, m17.LSFDataTypeData, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The gateway keeps a packet's source, and puts its own callsign first
	lsf.SetECD(encode(t, "N1GW"), encode(t, "M17-KCW A"))
	if got, want := packetSource(&lsf), "from N0CALL (M17-KCW A)"; got != want {
		t.Errorf("reflector packet: %q, want %q", got, want)
	}
	lsf.SetECD(encode(t, "N1GW"), nil)
	if got, want := packetSource(&lsf), "from N0CALL (local)"; got != want {
		t.Errorf("repeated packet: %q, want %q", got, want)
	}
}

// An underrun says in words which frame of whose stream came late, and the
// stream's end sums them up. Another write error keeps its own text.
func TestSX1255WriteErrorLog(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"underrun", fmt.Errorf("ioctl write failed: %w", syscall.EPIPE),
			"[DEBUG] SX1255 transmit buffer ran dry: frame 0001 of stream 1234 from N0CALL (M17-KCW A) came late"},
		{"other", fmt.Errorf("ioctl write failed: %w", syscall.EIO),
			"[WARN] SX1255 playback write error at frame 0001 of stream 1234 from N0CALL (M17-KCW A), recovering: ioctl write failed: input/output error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, pb, logged := testTXSX1255(t)
			stream := testStream(t, 3)
			relayed(t, stream[0].LSF, "M17-KCW A") // the frames share it
			if err := m.TransmitVoiceStream(stream[0]); err != nil {
				t.Fatal(err)
			}
			pb.failWrites(tt.err)
			for _, sd := range stream[1:] {
				if err := m.TransmitVoiceStream(sd); err != nil {
					t.Fatal(err)
				}
			}
			waitIdle(t, m, time.Second)
			s := logged.String()
			if !strings.Contains(s, tt.want) {
				t.Errorf("want %q in:\n%s", tt.want, s)
			}
			if tt.name == "underrun" {
				if strings.Contains(s, "write error") {
					t.Errorf("an underrun logged as a write error:\n%s", s)
				}
				// Summed up once the stream ends
				const sum = "[INFO] SX1255 stream 1234 from N0CALL (M17-KCW A): the transmit buffer ran dry once, when frames came late"
				if !strings.Contains(s, sum) {
					t.Errorf("want %q in:\n%s", sum, s)
				}
			}
		})
	}
}
