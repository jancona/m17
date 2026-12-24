package modem

import (
	"errors"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// TestReadVersionImpossibleLength: a frame whose length byte is smaller than
// its own header, as a corrupted serial line can produce, is skipped, and the
// reply after it is read. It used to crash the gateway at startup.
func TestReadVersionImpossibleLength(t *testing.T) {
	for _, length := range []byte{1, 2} {
		p := &fakeModemPort{}
		p.queue([]byte{mmdvmFrameStart, length, 0x55})
		p.answerHandshake()
		m := &MMDVM{port: p, sendCmds: make(chan []byte, 10)}
		if err := m.readVersion(); err != nil {
			t.Fatalf("length %d: readVersion: %v", length, err)
		}
		if m.protocolVersion != 1 {
			t.Errorf("length %d: protocol %d, want 1", length, m.protocolVersion)
		}
	}
}

// TestModemReceiveShortFrames: frames too short for their type are dropped
// while running, and what follows is still handled. An EOT, which the
// firmware sends with no payload, is not too short.
func TestModemReceiveShortFrames(t *testing.T) {
	for _, protocol := range []byte{1, 2} {
		p := &fakeModemPort{}
		p.queue([]byte{mmdvmFrameStart, 2, 0x55})
		for _, typ := range []byte{mmdvmGetStatus, mmdvmNAK, mmdvmM17LinkSetup, mmdvmM17Stream,
			mmdvmM17Packet, mmdvmDebug2, mmdvmDebug3, mmdvmDebug4, mmdvmDebug5} {
			p.queue(modemMsg(typ, nil))
			p.queue(modemMsg(typ, []byte{0}))
		}
		p.queue(modemMsg(mmdvmM17Stream, make([]byte, 49)))
		p.queue(modemMsg(mmdvmM17EOT, nil))

		m, _ := newReconnectTestModem(p)
		m.protocolVersion = protocol
		got := make(chan uint16, 20)
		m.frameSink = func(typ uint16, _ []m17.SoftBit) { got <- typ }
		done := make(chan struct{})
		go func() { m.modemReceive(); close(done) }()
		for _, want := range []uint16{m17.StreamSync, m17.EOTMarker} {
			select {
			case typ := <-got:
				if typ != want {
					t.Errorf("protocol %d: got frame %04x, want %04x", protocol, typ, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("protocol %d: frame %04x never arrived", protocol, want)
			}
		}
		m.setExit(true)
		p.fail(errors.New("port closed"))
		waitReceive(t, done, time.Second)
	}
}
