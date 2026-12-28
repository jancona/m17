package inet

import (
	"bytes"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancona/m17"
)

// TestClientLinksToLateReflector: a client that starts before its
// reflector is listening (qtcd starting after m17-gateway at boot, say)
// keeps resending CONN and links once the reflector answers.
func TestClientLinksToLateReflector(t *testing.T) {
	old := connRetryInterval
	connRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = old })

	// Find a free port, and leave nothing listening on it for now.
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	events := make(chan string, 10)
	c, err := NewClient("M17-QTC", "127.0.0.1", uint(port), "A", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	// The reflector comes up late, and answers CONN with ACKN.
	time.Sleep(500 * time.Millisecond)
	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n >= 4 && string(buf[:4]) == m17.MagicCONN {
				refl.WriteToUDP([]byte(m17.MagicACKN), from)
			}
		}
	}()

	select {
	case ev := <-events:
		if ev != "Connect" {
			t.Errorf("first event %q, want Connect", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client never linked to the late reflector")
	}
}

// TestClientBacksOffCONN: a reflector that never answers gets CONNs at a
// growing interval, capped at maxConnRetryInterval.
func TestClientBacksOffCONN(t *testing.T) {
	oldRetry, oldMax := connRetryInterval, maxConnRetryInterval
	connRetryInterval, maxConnRetryInterval = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { connRetryInterval, maxConnRetryInterval = oldRetry, oldMax })

	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	conns := make(chan time.Time, 32)
	go func() {
		buf := make([]byte, 64)
		for {
			n, _, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n >= 4 && string(buf[:4]) == m17.MagicCONN {
				conns <- time.Now()
			}
		}
	}()

	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "C", "N1ADJ G", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	var at []time.Time
	for len(at) < 6 {
		select {
		case ts := <-conns:
			at = append(at, ts)
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d CONNs", len(at))
		}
	}
	// Waits after the first CONN: 100, 200, 200, 200 ms (the first resend
	// doubles 50 to 100). Allow for scheduling slack.
	for i, want := range []time.Duration{100, 200, 200, 200} {
		got := at[i+2].Sub(at[i+1])
		if got < want*time.Millisecond*8/10 || got > want*time.Millisecond*2 {
			t.Errorf("gap %d: %v, want about %vms", i+1, got, want)
		}
	}
}

// fakeReflector answers each CONN with the next reply in replies (ACKN once
// they run out), and reports what it sent on the returned channel.
func fakeReflector(t *testing.T, replies ...string) (*net.UDPConn, chan *net.UDPAddr) {
	t.Helper()
	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	clients := make(chan *net.UDPAddr, 16)
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n >= 4 && string(buf[:4]) == m17.MagicCONN {
				reply := m17.MagicACKN
				if len(replies) > 0 {
					reply, replies = replies[0], replies[1:]
				}
				refl.WriteToUDP([]byte(reply), from)
				clients <- from
			}
		}
	}()
	return refl, clients
}

func waitEvent(t *testing.T, events chan string, want string) {
	t.Helper()
	for {
		select {
		case ev := <-events:
			if ev == want {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s event", want)
		}
	}
}

// TestClientGivesUpAfterNACK: a reflector that refuses the link (NACK) is
// not asked again; the refusals the spec lists are not transient.
func TestClientGivesUpAfterNACK(t *testing.T) {
	old := connRetryInterval
	connRetryInterval = 50 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = old })
	refl, clients := fakeReflector(t, m17.MagicNACK, m17.MagicNACK)

	events := make(chan string, 16)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "Z", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitEvent(t, events, EventRejected)
	<-clients // the first CONN
	select {
	case <-clients:
		t.Error("client sent CONN again after a NACK")
	case <-time.After(time.Second):
	}
}

// TestClientRelinksAfterDISC: a reflector that drops a linked client (DISC)
// is asked to link again.
func TestClientRelinksAfterDISC(t *testing.T) {
	old := connRetryInterval
	connRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = old })
	refl, clients := fakeReflector(t)

	events := make(chan string, 16)
	c, err := NewClient("M17-QTC", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "A", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitEvent(t, events, "Connect")
	from := <-clients
	refl.WriteToUDP([]byte(m17.MagicDISC), from)
	waitEvent(t, events, "Disconnect")
	waitEvent(t, events, "Connect")
}

// parrotReflector answers CONN with ACKN and reports each packet a client
// sends it. If echo returns true for a packet (numbered from 1), the
// packet is sent back readdressed to broadcast, as mrefd's PARROT does.
func parrotReflector(t *testing.T, echo func(n int) bool) (*net.UDPConn, chan m17.Packet) {
	t.Helper()
	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	pkts := make(chan m17.Packet, 16)
	go func() {
		n := 0
		for {
			buf := make([]byte, 1024)
			l, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			buf = buf[:l]
			switch {
			case l >= 4 && string(buf[:4]) == m17.MagicCONN:
				refl.WriteToUDP([]byte(m17.MagicACKN), from)
			case l > 4 && string(buf[:4]) == m17.MagicM17Packet:
				p, err := m17.NewPacketFromBytes(buf[4:])
				if err != nil {
					t.Errorf("bad packet from client: %v", err)
					continue
				}
				n++
				pkts <- p
				if echo(n) {
					reply := p
					lsf := *p.LSF
					reply.LSF = &lsf
					reply.LSF.Dst = m17.EncodedDestinationAllBytes
					reply.LSF.CalcCRC()
					refl.WriteToUDP(append([]byte(m17.MagicM17Packet), reply.ToBytes()...), from)
				}
			}
		}
	}()
	return refl, pkts
}

func probingClient(t *testing.T, refl *net.UDPConn, handler func(m17.Packet) error) (*Client, chan string) {
	t.Helper()
	old := ProbeInterval
	ProbeInterval = 100 * time.Millisecond
	t.Cleanup(func() { ProbeInterval = old })
	events := make(chan string, 16)
	c, err := NewClient("M17-QTC", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "A", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, handler, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.ProbeReflector = true
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, events
}

func nextPacket(t *testing.T, pkts chan m17.Packet) m17.Packet {
	t.Helper()
	select {
	case p := <-pkts:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("no packet from client")
	}
	return m17.Packet{}
}

// TestProbeCurrentReflector: on linking, the client sends PARROT a raw
// packet with valid CRCs; a reflector that echoes it is current, and the
// echo is not passed on.
func TestProbeCurrentReflector(t *testing.T) {
	refl, pkts := parrotReflector(t, func(int) bool { return true })
	passed := make(chan m17.Packet, 4)
	c, _ := probingClient(t, refl, func(p m17.Packet) error { passed <- p; return nil })

	p := nextPacket(t, pkts)
	if got := p.LSF.Dst.Callsign(); got != "PARROT" {
		t.Errorf("probe DST %q, want PARROT", got)
	}
	if got := p.LSF.Src.Callsign(); got != "N1ADJ G" {
		t.Errorf("probe SRC %q, want the linked callsign", got)
	}
	if p.Type != m17.PacketTypeRAW || len(p.Payload) != 8 {
		t.Errorf("probe type %v, payload % x; want a raw 8-byte tag", p.Type, p.Payload)
	}
	if !p.LSF.CheckCRC() || !p.CheckCRC() {
		t.Error("probe has a bad LSF or payload CRC")
	}
	// Wait past the point where an unanswered probe would make it legacy.
	time.Sleep(5 * ProbeInterval)
	if c.Legacy() {
		t.Error("reflector that echoed the probe is legacy")
	}
	select {
	case p := <-pkts:
		t.Errorf("probe resent after the reply: %v", p)
	default:
	}
	select {
	case p := <-passed:
		t.Errorf("probe reply passed to the packet handler: %v", p)
	default:
	}
}

// TestProbeLegacyReflector: a reflector that doesn't answer three probes
// is legacy (and current until then); a late answer makes it current.
func TestProbeLegacyReflector(t *testing.T) {
	refl, pkts := parrotReflector(t, func(n int) bool { return n == 4 })
	c, _ := probingClient(t, refl, nil)

	p1 := nextPacket(t, pkts)
	if c.Legacy() {
		t.Error("legacy before the probe went unanswered")
	}
	nextPacket(t, pkts)
	nextPacket(t, pkts)
	time.Sleep(3 * ProbeInterval / 2)
	if !c.Legacy() {
		t.Fatal("not legacy after three unanswered probes")
	}
	select {
	case p := <-pkts:
		t.Fatalf("fourth probe sent: %v", p)
	default:
	}

	// The reply to the first probe arrives late.
	p1.LSF.Dst = m17.EncodedDestinationAllBytes
	p1.LSF.CalcCRC()
	from := c.conn.LocalAddr().(*net.UDPAddr)
	refl.WriteToUDP(append([]byte(m17.MagicM17Packet), p1.ToBytes()...), from)
	deadline := time.Now().Add(2 * time.Second)
	for c.Legacy() {
		if time.Now().After(deadline) {
			t.Fatal("still legacy after a late reply")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestProbeOnRelink: each link is probed afresh, with a new tag.
func TestProbeOnRelink(t *testing.T) {
	old := connRetryInterval
	connRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = old })
	refl, pkts := parrotReflector(t, func(int) bool { return true })
	c, events := probingClient(t, refl, nil)
	waitEvent(t, events, "Connect")
	p1 := nextPacket(t, pkts)

	refl.WriteToUDP([]byte(m17.MagicDISC), c.conn.LocalAddr().(*net.UDPAddr))
	waitEvent(t, events, "Disconnect")
	waitEvent(t, events, "Connect")
	p2 := nextPacket(t, pkts)
	if bytes.Equal(p1.Payload, p2.Payload) {
		t.Error("relink probe reused the tag")
	}
}

// TestNoProbeByDefault: a client without ProbeReflector sends no probe.
func TestNoProbeByDefault(t *testing.T) {
	refl, pkts := parrotReflector(t, func(int) bool { return true })
	events := make(chan string, 16)
	c, err := NewClient("M17-QTC", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "A", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitEvent(t, events, "Connect")
	select {
	case p := <-pkts:
		t.Errorf("probe sent without ProbeReflector: %v", p)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestClientLinksOnceNetworkIsUp: at boot the network may not be up when
// the gateway starts (no route, so the socket can't be opened). Connect
// must not fail: it keeps trying and links once the network is there.
func TestClientLinksOnceNetworkIsUp(t *testing.T) {
	oldInterval, oldDial := connRetryInterval, dialUDP
	connRetryInterval = 50 * time.Millisecond
	var mu sync.Mutex
	failures := 3
	dialUDP = func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error) {
		mu.Lock()
		defer mu.Unlock()
		if failures > 0 {
			failures--
			return nil, &net.OpError{Op: "dial", Net: "udp", Err: errors.New("network is unreachable")}
		}
		return oldDial(network, laddr, raddr)
	}
	t.Cleanup(func() { connRetryInterval, dialUDP = oldInterval, oldDial })

	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	go func() {
		buf := make([]byte, 64)
		for {
			n, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n >= 4 && string(buf[:4]) == m17.MagicCONN {
				refl.WriteToUDP([]byte(m17.MagicACKN), from)
			}
		}
	}()

	events := make(chan string, 10)
	c, err := NewClient("M17-QTC", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "A", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect with the network down: %v, want nil (retry in the background)", err)
	}
	t.Cleanup(func() { c.Close() })

	select {
	case ev := <-events:
		if ev != "Connect" {
			t.Errorf("first event %q, want Connect", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client never linked once the network was up")
	}
	mu.Lock()
	defer mu.Unlock()
	if failures != 0 {
		t.Errorf("%d simulated failures left; the client linked without retrying", failures)
	}
}

// TestClientCloseWhileNetworkDown: closing a client that never managed to
// open its socket must not panic, and must stop the retries.
func TestClientCloseWhileNetworkDown(t *testing.T) {
	oldInterval, oldDial := connRetryInterval, dialUDP
	connRetryInterval = 20 * time.Millisecond
	var attempts atomic.Int32
	dialUDP = func(string, *net.UDPAddr, *net.UDPAddr) (*net.UDPConn, error) {
		attempts.Add(1)
		return nil, errors.New("network is unreachable")
	}
	t.Cleanup(func() { connRetryInterval, dialUDP = oldInterval, oldDial })

	c, err := NewClient("M17-QTC", "127.0.0.1", 17000, "A", "N1ADJ G", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := c.Close(); err != nil {
		t.Errorf("Close with no socket: %v", err)
	}
	if err := c.sendCONN(); !errors.Is(err, errNoSocket) {
		t.Errorf("send with no socket: %v, want errNoSocket", err)
	}
	// A retry already sleeping may make one more attempt; then they stop
	time.Sleep(300 * time.Millisecond)
	before := attempts.Load()
	time.Sleep(300 * time.Millisecond)
	if after := attempts.Load(); after != before {
		t.Errorf("still retrying after Close: %d attempts became %d", before, after)
	}
}

// TestNoAnswerEvent: after noAnswerTries unanswered CONNs the client
// reports EventNoAnswer once, keeps trying, and links when the reflector
// finally answers.
func TestNoAnswerEvent(t *testing.T) {
	old := connRetryInterval
	connRetryInterval = 20 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = old })
	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refl.Close() })
	go func() {
		buf := make([]byte, 64)
		conns := 0
		for {
			n, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n >= 4 && string(buf[:4]) == m17.MagicCONN {
				conns++
				if conns > noAnswerTries+1 {
					refl.WriteToUDP([]byte(m17.MagicACKN), from)
				}
			}
		}
	}()
	events := make(chan string, 16)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "C", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	var got []string
	for len(got) == 0 || got[len(got)-1] != EventConnect {
		select {
		case ev := <-events:
			got = append(got, ev)
		case <-time.After(5 * time.Second):
			t.Fatalf("events %v, no Connect", got)
		}
	}
	if len(got) != 2 || got[0] != EventNoAnswer {
		t.Errorf("events %v, want [NoAnswer Connect]", got)
	}
}

// TestClientRelinksAfterPingTimeout: a reflector that accepts the link but
// never PINGs is taken as lost when the ping timer runs out, and linked to
// again. The ping timer's reconnect runs alongside handle, and with no
// PINGs coming it fires again while the first reconnect is still waiting,
// so under -race this fails if the link state is shared without a lock.
func TestClientRelinksAfterPingTimeout(t *testing.T) {
	oldPing := pingTimeout
	pingTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pingTimeout = oldPing })
	refl, clients := fakeReflector(t)

	events := make(chan string, 64)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "Z", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	waitEvent(t, events, EventConnect)
	waitEvent(t, events, EventDisconnect)
	waitEvent(t, events, EventConnect)
	waitEvent(t, events, EventDisconnect)
	waitEvent(t, events, EventConnect)
	if n := len(clients); n < 2 {
		t.Errorf("%d CONNs seen by the reflector, want at least 2", n)
	}
}

// pingingReflector answers each CONN with what answer returns for it
// (numbered from 1: ACKN, NACK, or "" for nothing), and once the first
// CONN has arrived sends keepalive to the client every every, as a
// reflector that has added the client PINGs it. It reports when each CONN
// arrived.
func pingingReflector(t *testing.T, every time.Duration, keepalive []byte, answer func(n int) string) (*net.UDPConn, chan time.Time) {
	t.Helper()
	refl, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); refl.Close() })
	conns := make(chan time.Time, 256)
	clients := make(chan *net.UDPAddr, 1)
	go func() {
		buf := make([]byte, 64)
		n := 0
		for {
			l, from, err := refl.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if l >= 4 && string(buf[:4]) == m17.MagicCONN {
				n++
				conns <- time.Now()
				if a := answer(n); a != "" {
					refl.WriteToUDP([]byte(a), from)
				}
				if n == 1 {
					clients <- from // start the keepalives, after any answer
				}
			}
		}
	}()
	go func() {
		var from *net.UDPAddr
		select {
		case from = <-clients:
		case <-done:
			return
		}
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				refl.WriteToUDP(keepalive, from)
			case <-done:
				return
			}
		}
	}()
	return refl, conns
}

func ping() []byte {
	p := make([]byte, 10)
	copy(p, m17.MagicPING)
	return p
}

func never(int) string { return "" }

func pingedClient(t *testing.T, refl *net.UDPConn) chan string {
	t.Helper()
	events := make(chan string, 16)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "C", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return events
}

// noMoreEvents fails if another event arrives within d.
func noMoreEvents(t *testing.T, events chan string, d time.Duration) {
	t.Helper()
	select {
	case ev := <-events:
		t.Errorf("unexpected event %q", ev)
	case <-time.After(d):
	}
}

// TestPingWhileLinkingLinks: the reflector took the CONN but its ACKN was
// lost, so it PINGs. The first PING links, with no resend.
func TestPingWhileLinkingLinks(t *testing.T) {
	oldRetry := connRetryInterval
	connRetryInterval = 10 * time.Second
	t.Cleanup(func() { connRetryInterval = oldRetry })
	refl, conns := pingingReflector(t, 20*time.Millisecond, ping(), never)
	events := pingedClient(t, refl)
	select {
	case ev := <-events:
		if ev != EventConnect {
			t.Fatalf("event %q, want Connect", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("not linked by the PINGs (%d CONNs; the resend is 10s away)", len(conns))
	}
	noMoreEvents(t, events, 200*time.Millisecond)
	if n := len(conns); n != 1 {
		t.Errorf("%d CONNs, want 1", n)
	}
}

// TestPingLinksWhereRepeatCONNIsRefused: mrefd NACKs a CONN from a client
// it already has, so after a lost ACKN a resent CONN is refused. The
// PINGs link before that can happen, and no NACK is seen.
func TestPingLinksWhereRepeatCONNIsRefused(t *testing.T) {
	oldRetry := connRetryInterval
	connRetryInterval = 100 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = oldRetry })
	refl, conns := pingingReflector(t, 20*time.Millisecond, ping(), func(n int) string {
		if n == 1 {
			return "" // the ACKN that was lost
		}
		return m17.MagicNACK // "is trying to link again"
	})
	events := pingedClient(t, refl)
	waitEvent(t, events, EventConnect)
	noMoreEvents(t, events, 400*time.Millisecond)
	if n := len(conns); n != 1 {
		t.Errorf("%d CONNs, want 1: a resend would be refused", n)
	}
}

// TestNoAnswerWhileOtherTrafficArrives: datagrams other than PING, ACKN,
// NACK or DISC arriving while linking don't hold off the CONN resends or
// NoAnswer, which come on the usual schedule (here 50+100+200 ms). Before,
// any datagram restarted the wait.
func TestNoAnswerWhileOtherTrafficArrives(t *testing.T) {
	oldRetry, oldMax := connRetryInterval, maxConnRetryInterval
	connRetryInterval, maxConnRetryInterval = 50*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { connRetryInterval, maxConnRetryInterval = oldRetry, oldMax })
	refl, conns := pingingReflector(t, 10*time.Millisecond, []byte("JUNKJUNK"), never)
	start := time.Now()
	events := pingedClient(t, refl)
	select {
	case ev := <-events:
		if ev != EventNoAnswer {
			t.Fatalf("event %q, want NoAnswer", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no NoAnswer while datagrams arrive; %d CONNs sent", len(conns))
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Errorf("NoAnswer after %v, want about 350ms", elapsed)
	}
	// The first CONN and two or three resends; one per datagram would be ~35
	if n := len(conns); n < noAnswerTries || n > noAnswerTries+3 {
		t.Errorf("%d CONNs at NoAnswer, want one per schedule step (%d to %d)", n, noAnswerTries, noAnswerTries+3)
	}
}

// TestACKNLinksWhilePinged: the normal path. One CONN, ACKN, then PINGs on
// a live link send no more CONNs and raise no more events.
func TestACKNLinksWhilePinged(t *testing.T) {
	oldRetry := connRetryInterval
	connRetryInterval = 50 * time.Millisecond
	t.Cleanup(func() { connRetryInterval = oldRetry })
	refl, conns := pingingReflector(t, 5*time.Millisecond, ping(), func(int) string { return m17.MagicACKN })
	events := pingedClient(t, refl)
	waitEvent(t, events, EventConnect)
	noMoreEvents(t, events, 300*time.Millisecond)
	if n := len(conns); n != 1 {
		t.Errorf("%d CONNs, want 1", n)
	}
}

// TestClosedClientStaysClosed: a client closed while its ping-timeout retry
// is waiting to link again sends no more CONNs. Before, the retry checked
// closed only at the top of its loop, then slept and called Connect.
func TestClosedClientStaysClosed(t *testing.T) {
	oldPing, oldStep, oldWait, oldRetry := pingTimeout, pingRetryStep, pingAcknWait, connRetryInterval
	pingTimeout, pingRetryStep, pingAcknWait, connRetryInterval = 100*time.Millisecond, 300*time.Millisecond, 100*time.Millisecond, 10*time.Second
	t.Cleanup(func() {
		pingTimeout, pingRetryStep, pingAcknWait, connRetryInterval = oldPing, oldStep, oldWait, oldRetry
	})
	// ACKN the first CONN only, and never PING: the link times out, and the
	// relinks go unanswered
	refl, clients := fakeReflector(t, m17.MagicACKN, "x", "x", "x", "x")
	events := make(chan string, 64)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "C", "N1ADJ G",
		func(event, _ string, _ byte) { events <- event }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, events, EventConnect)
	waitEvent(t, events, EventDisconnect)
	for i := 0; i < 2; i++ { // the first CONN, then the first relink
		select {
		case <-clients:
		case <-time.After(2 * time.Second):
			t.Fatalf("CONN %d not sent", i+1)
		}
	}
	// The retry now waits pingAcknWait, then pingRetryStep before the next
	// CONN: close in the middle of that
	time.Sleep(pingAcknWait + pingRetryStep/2)
	c.Close()
	select {
	case <-clients:
		t.Fatal("a closed client sent a CONN")
	case <-time.After(2 * pingRetryStep):
	}
	if err := c.Connect(); !errors.Is(err, ErrClosed) {
		t.Errorf("Connect on a closed client: %v, want ErrClosed", err)
	}
}

// TestConnectClosedDuringDial: a client closed while Connect is opening its
// socket returns ErrClosed, closes the socket, and doesn't retry or send a
// CONN.
func TestConnectClosedDuringDial(t *testing.T) {
	refl, clients := fakeReflector(t)
	c, err := NewClient("M17-M17", "127.0.0.1", uint(refl.LocalAddr().(*net.UDPAddr).Port), "C", "N1ADJ G",
		func(string, string, byte) {}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	oldDial := dialUDP
	t.Cleanup(func() { dialUDP = oldDial })
	dialUDP = func(network string, laddr, raddr *net.UDPAddr) (*net.UDPConn, error) {
		c.Close()
		return oldDial(network, laddr, raddr)
	}
	if err := c.Connect(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Connect closed during dial: %v, want ErrClosed", err)
	}
	select {
	case <-clients:
		t.Fatal("a client closed during dial sent a CONN")
	case <-time.After(300 * time.Millisecond):
	}
}
