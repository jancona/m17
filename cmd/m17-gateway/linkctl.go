package main

import (
	"errors"
	"log"
	"sync"
	"time"
)

// Link changes asked for while the gateway runs. A request is checked at
// once, then held until the channel is clear and made by one goroutine
// (runLinkRequests) through setLink. A newer request replaces a held one.

// Errors for a request that is refused; nothing changes.
var (
	errUnknownReflector = errors.New("reflector not found in the host files")
	errBadReflector     = errors.New("not a valid reflector name and module")
)

// linkPoll is how often a held request rechecks the channel.
const linkPoll = 100 * time.Millisecond

// linkRequest is a requested link change. Name "" unlinks.
type linkRequest struct {
	Name, Module string
	Reason       string // who asked, reported with the change
}

// linkControl holds the requests. The zero value is ready to use.
type linkControl struct {
	mu      sync.Mutex
	pending *linkRequest
	wake    chan struct{} // a request is waiting; buffered, one slot
	stop    chan struct{}
}

// init makes the channels; must be called with mu held.
func (lc *linkControl) init() {
	if lc.wake == nil {
		lc.wake = make(chan struct{}, 1)
		lc.stop = make(chan struct{})
	}
}

// checkLink checks a requested link: the reflector must be in a host file
// and the name and module a valid reflector address. Name "" (unlink)
// always passes.
func (g *Gateway) checkLink(name, module string) error {
	if name == "" {
		return nil
	}
	if _, ok := g.lookupReflector(name); !ok {
		return errUnknownReflector
	}
	if err := checkReflector(name, module); err != nil {
		return errBadReflector
	}
	return nil
}

// requestLink asks for a link change, checked at once and made when the
// channel is next clear. reason says who asked.
func (g *Gateway) requestLink(name, module, reason string) error {
	if err := g.checkLink(name, module); err != nil {
		return err
	}
	g.lc.mu.Lock()
	defer g.lc.mu.Unlock()
	g.lc.init()
	if p := g.lc.pending; p != nil {
		log.Printf("[INFO] Link request for %q replaces one for %q, not yet made", requestName(name, module), requestName(p.Name, p.Module))
	}
	g.lc.pending = &linkRequest{Name: name, Module: module, Reason: reason}
	select {
	case g.lc.wake <- struct{}{}:
	default:
	}
	return nil
}

// requestName names a request in the log: the reflector and module, or
// "unlink".
func requestName(name, module string) string {
	if name == "" {
		return "unlink"
	}
	return reflectorName(name, moduleByte(module))
}

// pendingLink reports whether a request is held.
func (g *Gateway) pendingLink() bool {
	g.lc.mu.Lock()
	defer g.lc.mu.Unlock()
	return g.lc.pending != nil
}

// busy reports whether a link change now would cut something off: a local
// radio is transmitting (or only just stopped), a reflector stream is being
// relayed, or the gateway is transmitting something of its own. These are
// timers and counters, not the gateway state, so a missed EOT can't hold a
// change forever: a reflector stream ends a second after its last frame.
func (g *Gateway) busy() bool {
	if g.localRFActive() || g.ownTX.Load() > 0 {
		return true
	}
	g.netStreamMutex.Lock()
	defer g.netStreamMutex.Unlock()
	return g.netStreamActive
}

// runLinkRequests makes held requests until stopLinkRequests.
func (g *Gateway) runLinkRequests() {
	g.lc.mu.Lock()
	g.lc.init()
	wake, stop := g.lc.wake, g.lc.stop
	g.lc.mu.Unlock()
	poll := time.NewTicker(linkPoll)
	defer poll.Stop()
	for {
		select {
		case <-stop:
			return
		case <-wake:
		case <-poll.C:
		}
		g.applyLinkRequest()
	}
}

// stopLinkRequests ends runLinkRequests. A held request is dropped.
func (g *Gateway) stopLinkRequests() {
	g.lc.mu.Lock()
	defer g.lc.mu.Unlock()
	g.lc.init()
	g.lc.pending = nil
	select {
	case <-g.lc.stop:
	default:
		close(g.lc.stop)
	}
}

// applyLinkRequest makes the held change, if there is one and the channel
// is clear.
func (g *Gateway) applyLinkRequest() {
	g.lc.mu.Lock()
	r := g.lc.pending
	g.lc.mu.Unlock()
	if r == nil || g.busy() {
		return
	}
	g.lc.mu.Lock()
	if g.lc.pending != r { // replaced meanwhile; the next round takes it
		g.lc.mu.Unlock()
		return
	}
	g.lc.pending = nil
	g.lc.mu.Unlock()
	if err := g.setLink(r.Name, r.Module, r.Reason); err != nil && !errors.Is(err, errStopping) {
		log.Printf("[WARN] Link request for %s failed: %v", requestName(r.Name, r.Module), err)
	}
}
