package main

import (
	"testing"
	"time"

	"github.com/jancona/m17"
	"github.com/jancona/m17/inet"
)

// TestReplacedClientIgnored: once a client has been replaced, its events,
// packets and voice are dropped; the same calls through the current
// client's handlers go through.
func TestReplacedClientIgnored(t *testing.T) {
	g, m := testGateway(t, 0, 10*time.Millisecond)
	old := &inet.Client{}
	events, packets, streams := g.clientHandlers(&old)
	lsf, err := m17.NewLSF("@ALL", "W2JJT C", m17.LSFTypeStream, m17.LSFDataTypeVoice, 0)
	if err != nil {
		t.Fatal(err)
	}
	send := func() {
		events(inet.EventConnect, "M17-M17", 'C')
		if err := packets(smsPacket(t, "hi")); err != nil {
			t.Fatal(err)
		}
		if err := streams(m17.NewStreamDatagram(0x1234, 0x8000, &lsf, make([]byte, 16))); err != nil {
			t.Fatal(err)
		}
	}
	linked := func() bool {
		g.linkMutex.Lock()
		defer g.linkMutex.Unlock()
		return g.link == statusLinked
	}

	g.inetClient.Store(&inet.Client{}) // old has been replaced
	send()
	time.Sleep(100 * time.Millisecond)
	if linked() {
		t.Error("a replaced client's Connect event changed the link status")
	}
	if n := len(m.times()); n != 0 {
		t.Errorf("%d packets from a replaced client sent", n)
	}
	if got := m.voiceFrames(); len(got) != 0 {
		t.Errorf("voice frames %v from a replaced client transmitted", got)
	}

	g.inetClient.Store(old) // the same handlers, for the current client
	send()
	waitSent(t, m, 1)
	if !linked() {
		t.Error("the current client's Connect event didn't change the link status")
	}
	if got := m.voiceFrames(); len(got) != 1 {
		t.Errorf("voice frames %v from the current client, want 1", got)
	}
}
