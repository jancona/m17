package main

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jancona/m17"
	"github.com/jancona/m17/inet"
)

// testClips are the clips the gateway speaks, with the payload that stands
// for each.
var testClips = map[string]byte{
	"welcome": 0x10, "callsign": 0x11, "is_linked_to": 0x12, "is_linking_to": 0x13, "is_unlinked": 0x14,
	"link_refused_by": 0x15, "was_disconnected_from": 0x16, "m17-m17 c": 0x17, "m17-m17 d": 0x18,
}

// announcingGateway is a simplex gateway configured for M17-M17 C, whose
// clips are one tagged frame each.
func announcingGateway(t *testing.T) (*Gateway, *airModem) {
	t.Helper()
	g, m, _ := airGateway(t, false)
	m.frameTime = time.Millisecond
	g.callsign = "N1ADJ G"
	g.announceLinks = true
	g.inetClient.Store(&inet.Client{Name: "M17-M17", Module: 'C'})
	for name, tag := range testClips {
		clip := make([]byte, 16)
		clip[0] = tag
		g.audioClips[name] = clip
	}
	return g, m
}

// spoken returns the clips in each transmission so far.
func spoken(m *airModem) []string {
	var all []string
	runs, _ := m.sent()
	for _, r := range runs {
		var words []string
		for _, tag := range r.tags {
			for name, v := range testClips {
				if v == tag {
					words = append(words, name)
				}
			}
		}
		all = append(all, strings.Join(words, " "))
	}
	return all
}

// waitAnnounced waits until no announcement is queued or on the air.
func waitAnnounced(t *testing.T, g *Gateway) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.linkMutex.Lock()
		queued := g.announcementQueued
		g.linkMutex.Unlock()
		if !queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("announcement never made")
		}
		time.Sleep(time.Millisecond)
	}
	// announce has taken it, and is about to speak it
	time.Sleep(20 * time.Millisecond)
	waitOwnVoice(t, g)
}

// TestLinkAnnouncements: each change of the link is spoken, once, and
// nothing is at shutdown.
func TestLinkAnnouncements(t *testing.T) {
	g, m := announcingGateway(t)
	g.startAnnouncing()
	for _, ev := range []string{
		inet.EventConnect, inet.EventConnect, inet.EventDisconnect, inet.EventNoAnswer, inet.EventNoAnswer,
		inet.EventConnect, inet.EventRejected, inet.EventClosed,
	} {
		g.linkEvent(ev, "M17-M17", 'C')
		waitAnnounced(t, g)
	}
	want := []string{
		"callsign is_linked_to m17-m17 c",
		"callsign was_disconnected_from m17-m17 c",
		"callsign is_linking_to m17-m17 c",
		"callsign is_linked_to m17-m17 c",
		"link_refused_by m17-m17 c",
	}
	if got := spoken(m); !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestAnnouncementsOff: with AnnounceLinks off no change is spoken, but
// /INFO still answers, and knows the link is up.
func TestAnnouncementsOff(t *testing.T) {
	g, m := announcingGateway(t)
	g.announceLinks = false
	g.startAnnouncing()
	g.linkEvent(inet.EventConnect, "M17-M17", 'C')
	time.Sleep(50 * time.Millisecond)
	rfOver(t, g, "N1ADJ", "/INFO", 3, 0, 1)
	waitOwnVoice(t, g)
	if got, want := spoken(m), []string{"welcome callsign is_linked_to m17-m17 c"}; !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestAnnouncementWaitsForModem: a link made before the modem is running
// is announced once it is.
func TestAnnouncementWaitsForModem(t *testing.T) {
	g, m := announcingGateway(t)
	g.linkEvent(inet.EventConnect, "M17-M17", 'C')
	time.Sleep(50 * time.Millisecond)
	if got := spoken(m); len(got) > 0 {
		t.Fatalf("spoke %q before the modem was running", got)
	}
	g.startAnnouncing()
	waitAnnounced(t, g)
	if got, want := spoken(m), []string{"callsign is_linked_to m17-m17 c"}; !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestAnnouncementWaitsForRF: an announcement doesn't talk over a local
// radio, and only the latest of those that waited is made.
func TestAnnouncementWaitsForRF(t *testing.T) {
	g, m := announcingGateway(t)
	g.rxHoldoff = 100 * time.Millisecond
	g.startAnnouncing()
	g.rxHeard()
	g.linkEvent(inet.EventDisconnect, "M17-M17", 'C')
	for range 10 {
		g.rxHeard()
		time.Sleep(20 * time.Millisecond)
	}
	g.linkEvent(inet.EventConnect, "M17-M17", 'C')
	if got := spoken(m); len(got) > 0 || g.ownTX.Load() > 0 {
		t.Fatalf("spoke %q while RF was being received", got)
	}
	waitAnnounced(t, g)
	if got, want := spoken(m), []string{"callsign is_linked_to m17-m17 c"}; !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestInfoLinkStatus: /INFO, spoken and by packet, says whether the link is
// up, not just which reflector is configured.
func TestInfoLinkStatus(t *testing.T) {
	for _, tc := range []struct {
		name, event string // event "" for none yet
		voice, text string
	}{
		{"starting", "", "welcome callsign is_linking_to m17-m17 c", "N1ADJ G is not linked; trying to link to M17-M17 C"},
		{"linked", inet.EventConnect, "welcome callsign is_linked_to m17-m17 c", "N1ADJ G is linked to M17-M17 C"},
		{"lost", inet.EventDisconnect, "welcome callsign is_linking_to m17-m17 c", "N1ADJ G is not linked; trying to link to M17-M17 C"},
		{"no answer", inet.EventNoAnswer, "welcome callsign is_linking_to m17-m17 c", "N1ADJ G is not linked; trying to link to M17-M17 C"},
		{"refused", inet.EventRejected, "welcome callsign is_unlinked link_refused_by m17-m17 c", "N1ADJ G is not linked; M17-M17 C refused the link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, m := announcingGateway(t)
			if tc.event != "" {
				g.linkEvent(tc.event, "M17-M17", 'C') // not announced: startAnnouncing wasn't called
			}
			rfOver(t, g, "N1ADJ", "/INFO", 3, 0, 1)
			waitOwnVoice(t, g)
			if got := spoken(m); !slices.Equal(got, []string{tc.voice}) {
				t.Errorf("spoke %q, want %q", got, tc.voice)
			}
			if got := g.infoText(); got != tc.text {
				t.Errorf("text %q, want %q", got, tc.text)
			}
		})
	}
}

// TestInfoNoReflector: with no reflector, /INFO says only that it isn't linked.
func TestInfoNoReflector(t *testing.T) {
	g, m := announcingGateway(t)
	g.inetClient.Store(nil)
	rfOver(t, g, "N1ADJ", "/INFO", 3, 0, 1)
	waitOwnVoice(t, g)
	if got, want := spoken(m), []string{"welcome callsign is_unlinked"}; !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestAnnouncementClipsExist: every clip an announcement uses is in audio/.
func TestAnnouncementClipsExist(t *testing.T) {
	cs, err := m17.EncodeCallsign("N1ADJ G")
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{encodedCallsign: *cs}
	if err := g.loadAudioClips("audio", "N1ADJ G"); err != nil {
		t.Fatal(err)
	}
	for name := range testClips {
		if !strings.HasPrefix(name, "m17-m17 ") && len(g.audioClips[name]) == 0 { // reflector names are spelled out
			t.Errorf("no clip %q", name)
		}
	}
}

// switchingGateway is an announcing gateway whose host file has M17-M17 at
// a fake reflector that ACKNs, linked to M17-M17 C at startup.
func switchingGateway(t *testing.T, announce bool) (*Gateway, *airModem) {
	t.Helper()
	g, m := announcingGateway(t)
	g.announceLinks = announce
	refl := newFakeReflector(t, true)
	hf := filepath.Join(t.TempDir(), "M17Hosts.txt")
	if err := os.WriteFile(hf, []byte(fmt.Sprintf("M17-M17 127.0.0.1 %d\n", refl.conn.LocalAddr().(*net.UDPAddr).Port)), 0o644); err != nil {
		t.Fatal(err)
	}
	hosts, err := inet.NewHostfile(hf)
	if err != nil {
		t.Fatal(err)
	}
	g.hostfile = hosts
	g.inetClient.Store(nil)
	t.Cleanup(func() {
		if c := g.inetClient.Load(); c != nil {
			c.Close()
		}
	})
	g.startAnnouncing()
	if err := g.setLink("M17-M17", "C", reasonStartup); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-M17 C")
	waitAnnounced(t, g)
	return g, m
}

// TestRuntimeChangesAnnounced: each change made while running is spoken
// once: a switch as "is linked to" the new reflector, with nothing about
// the old one; an unlink as "is unlinked"; a relink from unlinked as "is
// linked to". Unlinking again, or asking for the current link, says
// nothing.
func TestRuntimeChangesAnnounced(t *testing.T) {
	g, m := switchingGateway(t, true)
	for _, c := range []struct{ name, module, state string }{
		{"M17-M17", "D", "M17-M17 D"},
		{"M17-M17", "D", "M17-M17 D"}, // the current link: nothing
		{"", "", ""},
		{"", "", ""}, // unlinked already: nothing
		{"M17-M17", "C", "M17-M17 C"},
	} {
		if err := g.setLink(c.name, c.module, reasonRemote); err != nil {
			t.Fatal(err)
		}
		st := statusLinked
		if c.state == "" {
			st = statusUnlinked
		}
		waitLink(t, g, st, c.state)
		time.Sleep(50 * time.Millisecond)
		waitAnnounced(t, g)
	}
	want := []string{
		"callsign is_linked_to m17-m17 c", // startup
		"callsign is_linked_to m17-m17 d",
		"callsign is_unlinked",
		"callsign is_linked_to m17-m17 c",
	}
	if got := spoken(m); !slices.Equal(got, want) {
		t.Errorf("spoke %q, want %q", got, want)
	}
}

// TestRuntimeChangesNotAnnouncedWhenOff: with AnnounceLinks off, a switch
// and an unlink are not spoken.
func TestRuntimeChangesNotAnnouncedWhenOff(t *testing.T) {
	g, m := switchingGateway(t, false)
	if err := g.setLink("M17-M17", "D", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-M17 D")
	if err := g.setLink("", "", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusUnlinked, "")
	time.Sleep(100 * time.Millisecond)
	if got := spoken(m); len(got) != 0 {
		t.Errorf("spoke %q with AnnounceLinks off", got)
	}
}
