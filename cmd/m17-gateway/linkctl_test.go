package main

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancona/m17"
	"github.com/jancona/m17/inet"
)

// linkReporter records link reports as "action reason reflector module".
type linkReporter struct {
	nopReporter
	mu    sync.Mutex
	links []string
}

func (r *linkReporter) link(action, reason, refl string, m byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	mod := ""
	if m != 0 {
		mod = " " + string(m)
	}
	r.links = append(r.links, strings.TrimSpace(fmt.Sprintf("%s %s %s%s", action, reason, refl, mod)))
}

func (r *linkReporter) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.links)
}

func (r *linkReporter) has(s string) bool { return slices.Contains(r.got(), s) }

// logBuffer collects log output; safe while the gateway goes on logging.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// silentReflector is a UDP port that never answers.
func silentReflector(t *testing.T) uint {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	go func() {
		buf := make([]byte, 64)
		for {
			if _, _, err := conn.ReadFromUDP(buf); err != nil {
				return
			}
		}
	}()
	return uint(conn.LocalAddr().(*net.UDPAddr).Port)
}

// requestGateway is a gateway that runs link requests, linked to M17-AAA C.
// Its host file has M17-AAA and M17-BBB (fake reflectors that ACKN) and
// M17-SIL (one that never answers).
func requestGateway(t *testing.T) (*Gateway, *linkReporter) {
	t.Helper()
	port := func(r *fakeReflector) uint { return uint(r.conn.LocalAddr().(*net.UDPAddr).Port) }
	a, b := newFakeReflector(t, true), newFakeReflector(t, true)
	hf := filepath.Join(t.TempDir(), "M17Hosts.txt")
	hosts := fmt.Sprintf("M17-AAA 127.0.0.1 %d\nM17-BBB 127.0.0.1 %d\nM17-SIL 127.0.0.1 %d\n", port(a), port(b), silentReflector(t))
	if err := os.WriteFile(hf, []byte(hosts), 0o644); err != nil {
		t.Fatal(err)
	}
	hostfile, err := inet.NewHostfile(hf)
	if err != nil {
		t.Fatal(err)
	}
	r := &linkReporter{}
	g := &Gateway{modem: &capturingModem{}, state: Idle, callsign: "N1ADJ G", rep: r,
		rxHoldoff: 200 * time.Millisecond, hostfile: hostfile,
		packetQueue: make(chan func() error, packetQueueLen)}
	cs, err := m17.EncodeCallsign(g.callsign)
	if err != nil {
		t.Fatal(err)
	}
	g.encodedCallsign = *cs
	go g.sendPackets()
	go g.runLinkRequests()
	t.Cleanup(func() {
		g.stopLinkRequests()
		if c := g.inetClient.Load(); c != nil {
			c.Close()
		}
		close(g.packetQueue)
	})
	if err := g.setLink("M17-AAA", "C", reasonStartup); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-AAA C")
	return g, r
}

// current is the current link as "M17-AAA C", or "" for none.
func current(g *Gateway) string {
	if c := g.inetClient.Load(); c != nil {
		return reflectorName(c.Name, c.Module)
	}
	return ""
}

// waitLink waits until no request is held and the link is to refl ("" for
// none) with status st.
func waitLink(t *testing.T, g *Gateway, st linkStatus, refl string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for g.pendingLink() || current(g) != refl || g.linkStatus() != st {
		if time.Now().After(deadline) {
			t.Fatalf("link %q status %v pending %v, want %q status %v", current(g), g.linkStatus(), g.pendingLink(), refl, st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitReport waits for the link report want. setLink stores the new
// client before it logs and reports the change, so a test that has seen
// the link change waits for the report before reading either.
func waitReport(t *testing.T, r *linkReporter, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !r.has(want) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q report in %q", want, r.got())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// keepRFBusy has a local radio transmitting for d.
func keepRFBusy(g *Gateway, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		g.rxHeard()
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLinkRequestRelinks: a request moves the link to another reflector and
// reports the old link's end and the new one's start; the old client's
// close isn't reported as the gateway stopping.
func TestLinkRequestRelinks(t *testing.T) {
	g, r := requestGateway(t)
	if err := g.requestLink("M17-BBB", "D", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-BBB D")
	for _, want := range []string{"unlinked remote M17-AAA C", "linking remote M17-BBB D", "linking established M17-BBB D"} {
		if !r.has(want) {
			t.Errorf("no %q report in %q", want, r.got())
		}
	}
	if r.has("unlinked shutdown M17-AAA C") {
		t.Errorf("replaced client reported as stopping: %q", r.got())
	}
}

// TestLinkRequestWaitsForRF: a request made while a local radio transmits
// is held until the channel is clear.
func TestLinkRequestWaitsForRF(t *testing.T) {
	g, _ := requestGateway(t)
	done := make(chan struct{})
	go func() { keepRFBusy(g, 500*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	if err := g.requestLink("M17-BBB", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if current(g) != "M17-AAA C" || !g.pendingLink() {
		t.Errorf("during RF: link %q, pending %v; want M17-AAA C with the request held", current(g), g.pendingLink())
	}
	<-done
	waitLink(t, g, statusLinked, "M17-BBB C")
}

// TestLinkRequestWaitsForNetStream: a request made while a reflector stream
// is relayed is held until the stream ends.
func TestLinkRequestWaitsForNetStream(t *testing.T) {
	g, _ := requestGateway(t)
	g.netStreamMutex.Lock()
	g.netStreamActive = true
	g.netStreamMutex.Unlock()
	if err := g.requestLink("M17-BBB", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if current(g) != "M17-AAA C" {
		t.Errorf("during a reflector stream: link %q, want M17-AAA C", current(g))
	}
	g.netStreamMutex.Lock()
	g.netStreamActive = false
	g.netStreamMutex.Unlock()
	waitLink(t, g, statusLinked, "M17-BBB C")
}

// TestLinkRequestWaitsForOwnTX: a request made while the gateway transmits
// something of its own is held until it's done.
func TestLinkRequestWaitsForOwnTX(t *testing.T) {
	g, _ := requestGateway(t)
	g.ownTX.Add(1)
	if err := g.requestLink("M17-BBB", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if current(g) != "M17-AAA C" {
		t.Errorf("while the gateway transmits: link %q, want M17-AAA C", current(g))
	}
	g.ownTX.Add(-1)
	waitLink(t, g, statusLinked, "M17-BBB C")
}

// TestLinkRequestLatestWins: of two requests held at once, only the later
// one is made.
func TestLinkRequestLatestWins(t *testing.T) {
	g, r := requestGateway(t)
	done := make(chan struct{})
	go func() { keepRFBusy(g, 300*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	if err := g.requestLink("M17-BBB", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	if err := g.requestLink("M17-BBB", "D", reasonRemote); err != nil {
		t.Fatal(err)
	}
	<-done
	waitLink(t, g, statusLinked, "M17-BBB D")
	if r.has("linking remote M17-BBB C") {
		t.Errorf("the replaced request was made: %q", r.got())
	}
}

// TestLinkRequestRefused: an unknown reflector or a bad module is refused
// at once, and the link is kept.
func TestLinkRequestRefused(t *testing.T) {
	g, _ := requestGateway(t)
	for _, c := range []struct{ name, module string }{{"M17-ZZZ", "C"}, {"M17-BBB", "c"}, {"M17-BBB", "CD"}} {
		if err := g.requestLink(c.name, c.module, reasonRemote); err == nil {
			t.Errorf("request for %s %s accepted", c.name, c.module)
		}
	}
	if g.pendingLink() {
		t.Error("a refused request is held")
	}
	time.Sleep(150 * time.Millisecond)
	waitLink(t, g, statusLinked, "M17-AAA C")
}

// TestUnlinkRequest: unlinking leaves the gateway RF only; it's reported,
// logged as an unlink, and /INFO says unlinked.
func TestUnlinkRequest(t *testing.T) {
	g, r := requestGateway(t)
	logs := &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	if err := g.requestLink("", "", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusUnlinked, "")
	waitReport(t, r, "unlinked remote M17-AAA C")
	if s := logs.String(); !strings.Contains(s, "Unlinked from reflector M17-AAA C (remote): RF only") || strings.Contains(s, "No reflector configured") {
		t.Errorf("unlink logged as:\n%s", s)
	}
	if got, want := g.infoText(), "N1ADJ G is not linked to a reflector"; got != want {
		t.Errorf("/INFO %q, want %q", got, want)
	}
	// Unlinking again does nothing
	if err := g.requestLink("", "", reasonRemote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if n := strings.Count(strings.Join(r.got(), "\n"), "unlinked remote"); n != 1 {
		t.Errorf("%d unlink reports, want 1: %q", n, r.got())
	}
}

// TestSameLinkRequest: asking for the current link changes nothing; after
// an unlink, asking for it again links.
func TestSameLinkRequest(t *testing.T) {
	g, r := requestGateway(t)
	before := len(r.got())
	if err := g.requestLink("M17-AAA", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if got := r.got()[before:]; len(got) != 0 {
		t.Errorf("asking for the current link reported %q", got)
	}
	if err := g.requestLink("", "", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusUnlinked, "")
	if err := g.requestLink("M17-AAA", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-AAA C")
}

// TestSwitchSaysLinking: right after a switch, /INFO says the gateway is
// linking to the new reflector, not linked, until it answers.
func TestSwitchSaysLinking(t *testing.T) {
	g, _ := requestGateway(t)
	if err := g.requestLink("M17-SIL", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinking, "M17-SIL C")
	if got, want := g.infoText(), "N1ADJ G is not linked; trying to link to M17-SIL C"; got != want {
		t.Errorf("/INFO %q, want %q", got, want)
	}
	if got := g.infoMessage(); !slices.Equal(got, []string{"welcome", "callsign", "is_linking_to", "M17-SIL C"}) {
		t.Errorf("spoken /INFO %q, want is_linking_to M17-SIL C", got)
	}
}

// TestSwitchAnnouncesNewLink: the new link's Connect isn't taken as a
// repeat of the old link's, so it's announced.
func TestSwitchAnnouncesNewLink(t *testing.T) {
	g, _ := requestGateway(t)
	g.linkMutex.Lock()
	g.announcement = nil // the startup link's
	g.linkMutex.Unlock()
	if err := g.requestLink("M17-BBB", "D", reasonRemote); err != nil {
		t.Fatal(err)
	}
	waitLink(t, g, statusLinked, "M17-BBB D")
	g.linkMutex.Lock()
	got := slices.Clone(g.announcement)
	g.linkMutex.Unlock()
	if want := []string{"callsign", "is_linked_to", "M17-BBB D"}; !slices.Equal(got, want) {
		t.Errorf("announcement %q, want %q", got, want)
	}
}

// TestStopDropsRequest: a request held when the gateway stops is dropped.
func TestStopDropsRequest(t *testing.T) {
	g, r := requestGateway(t)
	done := make(chan struct{})
	go func() { keepRFBusy(g, 300*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	if err := g.requestLink("M17-BBB", "C", reasonRemote); err != nil {
		t.Fatal(err)
	}
	g.stopLinkRequests()
	<-done
	time.Sleep(200 * time.Millisecond)
	if current(g) != "M17-AAA C" || r.has("linking remote M17-BBB C") {
		t.Errorf("after stopping: link %q, reports %q", current(g), r.got())
	}
}

// TestCloseDuringSwitch: Close while setLink is between making the new
// client and storing it. The new client is never stored or connected,
// and the last link report is the old link's shutdown, not "linking".
func TestCloseDuringSwitch(t *testing.T) {
	g, r := requestGateway(t)
	reached, release := make(chan struct{}), make(chan struct{})
	beforeSwap = func() { close(reached); <-release }
	t.Cleanup(func() { beforeSwap = nil })
	if err := g.requestLink("M17-BBB", "D", reasonRemote); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the request wasn't made")
	}
	g.Close()
	close(release)
	time.Sleep(300 * time.Millisecond)
	if got := current(g); got == "M17-BBB D" {
		t.Errorf("the new client was stored after Close")
	}
	if r.has("linking remote M17-BBB D") {
		t.Errorf("the new link was reported after Close: %q", r.got())
	}
	got := r.got()
	if last := got[len(got)-1]; last != "unlinked shutdown M17-AAA C" {
		t.Errorf("last link report %q, want the old link's shutdown; all: %q", last, got)
	}
}

// TestUnlinkRequestNamedInLog: a held unlink replaced by a link, or the
// other way round, is logged as "unlink".
func TestUnlinkRequestNamedInLog(t *testing.T) {
	g, _ := requestGateway(t)
	logs := &logBuffer{}
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	done := make(chan struct{})
	go func() { keepRFBusy(g, 300*time.Millisecond); close(done) }()
	time.Sleep(50 * time.Millisecond)
	for _, req := range [][2]string{{"", ""}, {"M17-BBB", "C"}, {"", ""}} {
		if err := g.requestLink(req[0], req[1], reasonRemote); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	s := logs.String()
	for _, want := range []string{`for "M17-BBB C" replaces one for "unlink"`, `for "unlink" replaces one for "M17-BBB C"`} {
		if !strings.Contains(s, want) {
			t.Errorf("no %s in the log:\n%s", want, s)
		}
	}
	if strings.Contains(s, `""`) {
		t.Errorf("a request logged as \"\":\n%s", s)
	}
}
