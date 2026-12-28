package inet

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jancona/m17"
)

// EventFunc is called on link state changes, with the reflector name and
// module as arguments. event is one of the Event constants.
const maxRetries = 10

// An unanswered CONN is resent after connRetryInterval, the wait doubling
// each time up to maxConnRetryInterval. Without resends a reflector that is
// not up yet (a local one still starting, say) or that drops the first CONN
// would leave the client unlinked for good; without the backoff a
// reflector that stays unreachable would get a CONN every few seconds
// indefinitely.
var (
	connRetryInterval    = 5 * time.Second
	maxConnRetryInterval = time.Minute
)

// dialUDP and resolveUDPAddr open the socket to the reflector; tests
// replace them to simulate a network that isn't up yet.
var (
	dialUDP        = net.DialUDP
	resolveUDPAddr = net.ResolveUDPAddr
)

// errNoSocket is returned by sends before the socket to the reflector has
// been opened (the network isn't up yet).
var errNoSocket = errors.New("no connection to the reflector yet")

// pingTimeout is how long the link may go without a PING from the
// reflector before the client takes it as lost and links again.
var pingTimeout = 30 * time.Second

// After a ping timeout the client links again up to maxRetries times. Try n
// waits n*pingRetryStep first, then pingAcknWait for the ACKN.
var (
	pingRetryStep = 5 * time.Second
	pingAcknWait  = 5 * time.Second
)

// ErrClosed is returned by Connect on a client that has been closed. A
// closed client never links again.
var ErrClosed = errors.New("reflector client is closed")

// ProbeInterval is the wait between PARROT probes, and after the last
// one before an unanswered reflector is taken to be legacy.
var ProbeInterval = 1500 * time.Millisecond

const probeTries = 3

type reflectorKind int

const (
	reflectorUnknown reflectorKind = iota // not yet known; treated as current
	reflectorCurrent
	reflectorLegacy
)

type EventFunc func(event string, name string, module byte)

// The link events an EventFunc receives.
const (
	// EventConnect: the reflector accepted the link (ACKN).
	EventConnect = "Connect"
	// EventDisconnect: the link was lost (no PINGs, or the reflector sent
	// DISC). The client is trying to link again.
	EventDisconnect = "Disconnect"
	// EventNoAnswer: noAnswerTries CONNs in a row went unanswered. The
	// client keeps trying; sent once until the link is made.
	EventNoAnswer = "NoAnswer"
	// EventRejected: the reflector refused the link (NACK). The client
	// gives up.
	EventRejected = "Rejected"
	// EventClosed: the client was closed.
	EventClosed = "Closed"
)

// noAnswerTries is how many unanswered CONNs make an EventNoAnswer: with
// the backoff, about 35 seconds.
const noAnswerTries = 3

func (r *Client) event(event string) {
	if r.events != nil {
		r.events(event, r.Name, r.Module)
	}
}

type Client struct {
	Name            string
	Server          string
	Port            uint
	Module          byte
	EncodedName     *m17.EncodedCallsign
	encodedCallsign *m17.EncodedCallsign
	callsign        string
	connMu          sync.Mutex
	conn            *net.UDPConn // nil until the socket is open
	closed          atomic.Bool  // set by Close: stop reconnecting
	pingTimer       *time.Timer
	packetHandler   func(m17.Packet) error
	streamHandler   func(m17.StreamDatagram) error
	running         atomic.Bool // handle is reading the socket
	events          EventFunc

	// The timing settings, copied from the package variables by NewClient,
	// so a test that changes them doesn't race with a client still running
	// from an earlier test.
	connRetry, maxConnRetry, pingWait, probeEvery time.Duration
	retryStep, acknWait                           time.Duration

	// The link's state, shared by handle, Connect and the ping timer.
	linkMu     sync.Mutex
	connected  bool // the reflector accepted the link; guarded by linkMu
	connecting bool // CONN sent, no answer yet; guarded by linkMu

	// ProbeReflector, set before Connect, makes the client find out on
	// each link whether the reflector is current or legacy (see Legacy).
	ProbeReflector bool
	probeMu        sync.Mutex
	probe          *m17.Probe // the probe for this link; nil if none
	probeSent      int
	probeTimer     *time.Timer
	kind           reflectorKind
}

// ValidateReflector checks a reflector name and module that a person typed
// or configured: the name, a space and the module, normalized by
// [m17.NormalizeCallsignModule], must pass [m17.ValidateCallsign]. This is
// the check NewClient made before EncodeCallsign took any M17 address.
func ValidateReflector(name, module string) error {
	return m17.ValidateCallsign(m17.NormalizeCallsignModule(name + " " + module))
}

// NewClient makes a client of the reflector called name at server:port,
// linked to module as callsign. It encodes callsign, and name with module,
// as M17 addresses without checking their shape: callers check what people
// typed with m17.ValidateCallsign and ValidateReflector.
func NewClient(name string, server string, port uint, module string, callsign string, events EventFunc, packetHandler func(m17.Packet) error, streamHandler func(m17.StreamDatagram) error) (*Client, error) {
	cs, err := m17.EncodeCallsign(callsign)
	if err != nil {
		return nil, fmt.Errorf("bad callsign %s: %w", callsign, err)
	}
	n := m17.NormalizeCallsignModule(name + " " + module)
	encodedName, err := m17.EncodeCallsign(n)
	if err != nil {
		return nil, fmt.Errorf("bad name/module %s: %w", n, err)
	}
	var m byte
	switch {
	case len(module) == 0:
		m = 0
	case len(module) > 1 || module[0] < 'A' || module[0] > 'Z':
		return nil, fmt.Errorf("module must be A-Z or empty, got '%s'", module)
	case len(module) == 1:
		m = []byte(module)[0]
	}
	var r *Client
	r = &Client{
		Name:            name,
		Server:          server,
		Port:            port,
		Module:          m,
		EncodedName:     encodedName,
		callsign:        callsign,
		encodedCallsign: cs,
		packetHandler:   packetHandler,
		streamHandler:   streamHandler,
		events:          events,
		connRetry:       connRetryInterval,
		maxConnRetry:    maxConnRetryInterval,
		pingWait:        pingTimeout,
		probeEvery:      ProbeInterval,
		retryStep:       pingRetryStep,
		acknWait:        pingAcknWait,
		pingTimer: time.AfterFunc(pingTimeout, func() {
			log.Printf("[INFO] Lost reflector %s: no PING for %v; relinking", r.Name, r.pingWait)
			r.pingTimer.Stop()
			r.setConnected(false)
			r.stopProbe()
			r.event(EventDisconnect)
			// A PING or ACKN can restart the timer while this loop runs,
			// so the count is this run's own.
			retryCount := 0
			for !r.isConnected() && retryCount < maxRetries && !r.closed.Load() {
				// Close connection before retrying
				r.closeConn()
				for r.running.Load() {
					time.Sleep(100 * time.Millisecond)
				}
				time.Sleep(time.Duration(retryCount) * r.retryStep)
				// Close may have run during the waits
				err := r.Connect()
				if errors.Is(err, ErrClosed) {
					return
				}
				if err != nil {
					log.Printf("[INFO] Relinking to reflector %s: %v", r.Name, err)
				}
				retryCount++
				// Wait for connection ACKN
				time.Sleep(r.acknWait)
				log.Printf("[DEBUG] Retry %d, connected: %v", retryCount, r.isConnected())
			}
			if !r.isConnected() {
				// The last Connect keeps trying by itself: it resends CONN
				// with backoff, or reopens the socket once the network is
				// back
				log.Printf("[DEBUG] Max retries exceeded; still trying in the background")
			}
		}),
	}
	r.pingTimer.Stop()
	return r, nil
}

// Connect starts linking to the reflector. If the socket can't be opened
// yet (no route because the network isn't up, as at boot before WiFi has an
// address, or a reflector name that doesn't resolve yet), Connect doesn't
// fail: it keeps trying in the background, waiting connRetryInterval at
// first and doubling up to maxConnRetryInterval, so a hotspot recovers by
// itself. Once the socket is open, an unanswered CONN is resent the same way.
func (r *Client) Connect() error {
	if r.closed.Load() {
		return ErrClosed
	}
	r.setConnecting(true)
	if err := r.dial(); errors.Is(err, ErrClosed) {
		// Closed while the socket was being opened
		return err
	} else if err != nil {
		log.Printf("[INFO] Can't reach reflector %s %s:%d yet (%v); retrying", r.Name, r.Server, r.Port, err)
		go r.redial()
		return nil
	}
	r.start()
	return nil
}

// dial opens the UDP socket to the reflector.
func (r *Client) dial() error {
	addr, err := resolveUDPAddr("udp", fmt.Sprintf("%s:%d", r.Server, r.Port))
	if err != nil {
		return fmt.Errorf("failed to resolve address: %w", err)
	}
	c, err := dialUDP("udp", nil, addr)
	if err != nil {
		return fmt.Errorf("failed to connect: %w", err)
	}
	r.connMu.Lock()
	r.conn = c
	r.connMu.Unlock()
	// Close sets closed before closing the socket, so a socket opened while
	// Close ran is either closed by it or closed here
	if r.closed.Load() {
		c.Close()
		return ErrClosed
	}
	return nil
}

// redial retries dial until it works or the client is closed, then starts
// linking.
func (r *Client) redial() {
	gap := r.connRetry
	for {
		time.Sleep(gap)
		if r.closed.Load() {
			return
		}
		if err := r.dial(); errors.Is(err, ErrClosed) {
			return
		} else if err != nil {
			gap = min(2*gap, r.maxConnRetry)
			log.Printf("[DEBUG] Still can't reach reflector %s (%v); next try in %v", r.Name, err, gap)
			continue
		}
		log.Printf("[INFO] Reached reflector %s %s:%d", r.Name, r.Server, r.Port)
		r.start()
		return
	}
}

// start sends CONN on the open socket and handles what comes back. A CONN
// that can't be sent is resent by handle when no answer arrives.
func (r *Client) start() {
	if err := r.sendCONN(); err != nil {
		log.Printf("[DEBUG] %v; will resend", err)
	}
	go r.handle(r.socket())
}

// linkState reports whether the link is up and whether a CONN is waiting
// for an answer.
func (r *Client) linkState() (connected, connecting bool) {
	r.linkMu.Lock()
	defer r.linkMu.Unlock()
	return r.connected, r.connecting
}

func (r *Client) setLinkState(connected, connecting bool) {
	r.linkMu.Lock()
	r.connected, r.connecting = connected, connecting
	r.linkMu.Unlock()
}

func (r *Client) isConnected() bool {
	connected, _ := r.linkState()
	return connected
}

func (r *Client) setConnected(connected bool) {
	r.linkMu.Lock()
	r.connected = connected
	r.linkMu.Unlock()
}

func (r *Client) setConnecting(connecting bool) {
	r.linkMu.Lock()
	r.connecting = connecting
	r.linkMu.Unlock()
}

// socket returns the socket to the reflector, or nil if it isn't open.
func (r *Client) socket() *net.UDPConn {
	r.connMu.Lock()
	defer r.connMu.Unlock()
	return r.conn
}

// write sends b to the reflector.
func (r *Client) write(b []byte) (int, error) {
	c := r.socket()
	if c == nil {
		return 0, errNoSocket
	}
	return c.Write(b)
}

// closeConn closes the socket, if it is open.
func (r *Client) closeConn() error {
	c := r.socket()
	if c == nil {
		return nil
	}
	return c.Close()
}

func (r *Client) Close() error {
	r.closed.Store(true)
	r.running.Store(false)
	r.pingTimer.Stop()
	r.stopProbe()
	r.sendDISC()
	r.event(EventClosed)
	return r.closeConn()
}

func (r *Client) handle(conn *net.UDPConn) {
	r.running.Store(true)
	connGap := r.connRetry // wait before resending an unanswered CONN
	unanswered := 0        // CONNs in a row with no reply
	// While linking, the next CONN is due connGap after the last one was
	// sent, however much else arrives meanwhile. A reflector that took a
	// CONN but whose ACKN was lost PINGs every 3 seconds, and a read
	// timeout restarted by each datagram would never expire, so the CONN
	// was never resent and NoAnswer never came.
	var nextConn time.Time
	wasConnecting := false
	for {
		connected, connecting := r.linkState()
		if !connected && !connecting {
			break
		}
		if connecting && !wasConnecting {
			// A CONN was just sent (start), or a DISC asks to wait before
			// the first one
			nextConn = time.Now().Add(connGap)
		}
		wasConnecting = connecting
		deadline := time.Now().Add(10 * time.Second)
		if connecting {
			deadline = nextConn
		}
		// A read deadline only: SetDeadline would also expire writes, so a
		// resent CONN, or any packet sent after a quiet spell, would fail.
		conn.SetReadDeadline(deadline)
		// Receiving a message
		buffer := make([]byte, 1024)
		l, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			switch {
			case errors.Is(err, os.ErrDeadlineExceeded):
				if _, connecting := r.linkState(); connecting {
					if time.Now().Before(nextConn) {
						continue
					}
					unanswered++
					if unanswered == noAnswerTries {
						r.event(EventNoAnswer)
					}
					connGap = min(2*connGap, r.maxConnRetry)
					nextConn = time.Now().Add(connGap)
					log.Printf("[DEBUG] No answer to CONN; resending (next in %v)", connGap)
					if err := r.sendCONN(); err != nil {
						log.Printf("[DEBUG] Resending CONN: %v", err)
					}
				} else {
					log.Printf("[DEBUG] Reflector read timed out")
				}
				continue
			case errors.Is(err, net.ErrClosed):
				log.Printf("[DEBUG] Reflector connection closed")
				r.running.Store(false)
			default:
				// A UDP socket reports "connection refused" when nothing
				// was listening for an earlier datagram. Keep going: the
				// reflector may be starting up.
				log.Printf("[DEBUG] Error reading from reflector: %v; retrying", err)
				time.Sleep(time.Second)
				continue
			}
			break
		}
		buffer = buffer[:l]
		if l < 4 {
			// too short
			log.Printf("[DEBUG] Short message received from reflector: [% 02x]", buffer)
			continue
		}
		magic := string(buffer[0:4])
		switch magic {
		case m17.MagicACKN:
			log.Printf("[INFO] Reflector %s accepted the link (ACKN)", r.Name)
			r.linked()
			connGap = r.connRetry
			unanswered = 0
		case m17.MagicNACK:
			// Refused: the M17 inet spec's reasons (no such module, blocked
			// by the GateKeeper, a mismatched interlink) are not transient,
			// so asking again would only annoy the reflector. Give up.
			r.pingTimer.Stop()
			r.setLinkState(false, false)
			r.stopProbe()
			log.Print("[INFO] Reflector refused the link (NACK); not retrying")
			r.event(EventRejected)
		case m17.MagicDISC:
			// Dropped by the reflector. The spec says the reflector can be
			// assumed to be going down for maintenance, and the client may
			// reconnect after an appropriate time: ask again with the
			// unanswered-CONN backoff. The ping timer's reconnect is stopped
			// so the two cannot run at once.
			r.pingTimer.Stop()
			r.setLinkState(false, true)
			r.stopProbe()
			log.Printf("[INFO] Reflector disconnected us (DISC); relinking in %v", connGap)
			r.event(EventDisconnect)
		case m17.MagicPING:
			r.sendPONG()
			r.pingTimer.Reset(r.pingWait)
			if _, connecting := r.linkState(); connecting {
				// A reflector PINGs only clients it has added, so it took a
				// CONN whose ACKN was lost. Resending the CONN doesn't
				// recover everywhere: mrefd NACKs a CONN from a client it
				// already has.
				log.Printf("[INFO] Reflector %s is PINGing while linking: its ACKN was lost; taking the link as accepted", r.Name)
				r.linked()
				connGap = r.connRetry
				unanswered = 0
			}
			// case magicINFO:
		case m17.MagicM17Stream: // M17 voice stream
			if r.streamHandler != nil {
				sd, err := m17.NewStreamDatagramFromBytes(buffer)
				if err != nil {
					log.Printf("[INFO] Dropping bad stream datagram: %v", err)
				} else {
					r.streamHandler(sd)
				}
			}
		case m17.MagicM17Packet: // M17 packet
			if r.packetHandler != nil || r.ProbeReflector {
				p, err := m17.NewPacketFromBytes(buffer[4:])
				if err != nil {
					log.Printf("[INFO] Dropping bad packet from reflector: %v", err)
					continue
				}
				if r.probeReply(p) || r.packetHandler == nil {
					continue
				}
				r.packetHandler(p)
			}
		}
	}
	r.running.Store(false)
}

// linked marks the link as made, after an ACKN or (see handle) a PING
// while linking.
func (r *Client) linked() {
	r.setLinkState(true, false)
	r.event(EventConnect)
	r.pingTimer.Reset(r.pingWait)
	if r.ProbeReflector {
		r.startProbe()
	}
}

// Legacy reports whether the reflector is a legacy one (all urfd, and mrefd
// before 1.0.0). Those forward only streams addressed to their reflector
// and module, and support neither PARROT nor packet mode; current ones
// forward traffic to its real destination. A reflector is legacy if it
// did not answer the PARROT probe sent when the client linked; until then
// it is treated as current. Always false unless ProbeReflector is set.
func (r *Client) Legacy() bool {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	return r.kind == reflectorLegacy
}

// startProbe sends the reflector a new Probe. A current reflector sends
// it back; a legacy one does not.
func (r *Client) startProbe() {
	probe := m17.NewProbe()
	r.probeMu.Lock()
	if r.probeTimer != nil {
		r.probeTimer.Stop()
	}
	r.kind = reflectorUnknown
	r.probe = &probe
	r.probeSent = 0
	r.probeMu.Unlock()
	r.sendProbe(&probe)
}

// sendProbe sends probe, unless it has been answered or superseded, and
// resends it after ProbeInterval. Once probeTries have gone unanswered,
// the reflector is legacy.
func (r *Client) sendProbe(probe *m17.Probe) {
	r.probeMu.Lock()
	if probe != r.probe || r.kind != reflectorUnknown {
		r.probeMu.Unlock()
		return
	}
	if r.probeSent == probeTries {
		r.kind = reflectorLegacy
		r.probeMu.Unlock()
		log.Printf("[INFO] No reply from %s to PARROT; treating it as a legacy reflector", r.Name)
		return
	}
	r.probeSent++
	r.probeTimer = time.AfterFunc(r.probeEvery, func() { r.sendProbe(probe) })
	r.probeMu.Unlock()
	if err := r.SendPacket(probe.Packet(*r.encodedCallsign)); err != nil {
		log.Printf("[INFO] Sending PARROT probe: %v", err)
	}
}

// stopProbe stops probing the reflector, as the link has gone.
func (r *Client) stopProbe() {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probeTimer != nil {
		r.probeTimer.Stop()
	}
	r.probe = nil
}

// probeReply reports whether p is the reflector's reply to the probe, and
// if so, notes the reflector is current.
func (r *Client) probeReply(p m17.Packet) bool {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	if r.probe == nil || !r.probe.IsReply(p) {
		return false
	}
	r.probeTimer.Stop()
	if r.kind == reflectorLegacy {
		log.Printf("[INFO] Late reply from %s to PARROT; treating it as a current reflector", r.Name)
	} else {
		log.Printf("[DEBUG] %s replied to PARROT: current reflector", r.Name)
	}
	r.kind = reflectorCurrent
	return true
}

func (r *Client) SendPacket(p m17.Packet) error {
	b := p.ToBytes()
	cmd := make([]byte, 0, m17.MagicLen+len(b))
	cmd = append(cmd, []byte(m17.MagicM17Packet)...)
	cmd = append(cmd, b...)

	_, err := r.write(cmd)
	if err != nil {
		return fmt.Errorf("error sending packet message: %w", err)
	}
	return nil
}

func (r *Client) SendStream(sd m17.StreamDatagram) error {
	_, err := r.write(sd.ToBytes())
	if err != nil {
		return fmt.Errorf("error sending stream message: %w", err)
	}
	return nil
}

func (r *Client) sendCONN() error {
	cmd := make([]byte, 11)
	copy(cmd, []byte(m17.MagicCONN))
	copy(cmd[4:10], r.encodedCallsign[:])
	cmd[10] = r.Module
	log.Printf("[DEBUG] Sending CONN as %s, module %s", r.callsign, string(r.Module))
	_, err := r.write(cmd)
	if err != nil {
		return fmt.Errorf("error sending CONN: %w", err)
	}
	return nil
}
func (r *Client) sendPONG() error {
	cmd := make([]byte, 10)
	copy(cmd, []byte(m17.MagicPONG))
	copy(cmd[4:10], r.encodedCallsign[:])
	_, err := r.write(cmd)
	if err != nil {
		return fmt.Errorf("error sending PONG: %w", err)
	}
	return nil
}
func (r *Client) sendDISC() error {
	cmd := make([]byte, 10)
	copy(cmd, []byte(m17.MagicDISC))
	copy(cmd[4:10], r.encodedCallsign[:])
	log.Printf("[DEBUG] Sending DISC")
	_, err := r.write(cmd)
	if err != nil {
		return fmt.Errorf("error sending DISC: %w", err)
	}
	return nil
}
