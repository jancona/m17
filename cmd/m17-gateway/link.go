package main

import (
	"errors"
	"fmt"
	"log"

	"github.com/jancona/m17"
	"github.com/jancona/m17/inet"
)

// The link to the reflector. Every change goes through setLink, whoever
// asks for it: it resolves the name, makes a new client, swaps it in and
// closes the old one. Everything else reads the current client with
// g.inetClient.Load(), once per use, so a frame arriving during a switch
// goes to one client or the other, never to a closed one. A client that has
// been replaced is ignored: its events, packets and streams are dropped.

// reflectorAddress is the current reflector's M17 address (its name and
// module), or nil when the gateway isn't linked.
func (g *Gateway) reflectorAddress() *m17.EncodedCallsign {
	if c := g.inetClient.Load(); c != nil {
		return c.EncodedName
	}
	return nil
}

// lookupReflector finds a reflector by name, in the override host file
// first.
func (g *Gateway) lookupReflector(name string) (inet.Host, bool) {
	if g.overrideHostfile != nil {
		if h, ok := g.overrideHostfile.Hosts[name]; ok {
			return h, true
		}
	}
	if g.hostfile != nil {
		if h, ok := g.hostfile.Hosts[name]; ok {
			return h, true
		}
	}
	return inet.Host{}, false
}

// clientHandlers returns the event, packet and stream handlers for the
// client *c. Each does nothing once *c is no longer the current client, so
// whatever a replaced client still receives is dropped.
func (g *Gateway) clientHandlers(c **inet.Client) (func(event, name string, module byte), func(m17.Packet) error, func(m17.StreamDatagram) error) {
	current := func() bool { return *c != nil && g.inetClient.Load() == *c }
	return func(event, name string, module byte) {
			if current() {
				g.linkEvent(event, name, module)
			}
		},
		func(p m17.Packet) error {
			if !current() {
				return nil
			}
			return g.queuePacket(p)
		},
		func(sd m17.StreamDatagram) error {
			if !current() {
				return nil
			}
			return g.TransmitVoiceStream(sd)
		}
}

// errStopping is returned by setLink once Close has started.
var errStopping = errors.New("the gateway is stopping")

// beforeSwap, if set, is called by setLink just before it stores the new
// client. Tests use it to run Close at that point.
var beforeSwap func()

// swapClient makes c the current client (nil to unlink) and runs report,
// unless the gateway is stopping; it reports whether it did. Close takes
// clientMu to set stopping and load the client, so either Close sees c and
// closes it, or c is never stored. report runs under the lock too, so a
// link report for c can't come after Close's report of c closing.
func (g *Gateway) swapClient(c *inet.Client, report func()) bool {
	g.clientMu.Lock()
	defer g.clientMu.Unlock()
	if g.stopping {
		return false
	}
	g.inetClient.Store(c)
	report()
	return true
}

// checkReflector checks a reflector name and module: the module is empty
// or one letter A-Z, and together they make a valid M17 address.
func checkReflector(name, module string) error {
	if len(module) > 1 || (len(module) == 1 && (module[0] < 'A' || module[0] > 'Z')) {
		return fmt.Errorf("module must be A-Z or empty, got %q", module)
	}
	return inet.ValidateReflector(name, module)
}

// setLink links to reflector name, module module, replacing the current
// link, or unlinks when name is empty. reason is reported with the change:
// reasonStartup when the gateway starts, else who asked for it. It returns
// an error, and changes nothing, when the name isn't in a host file or the
// name and module aren't a valid reflector address. Asking for the link the
// gateway already has, or is making, changes nothing.
func (g *Gateway) setLink(name, module, reason string) error {
	g.linkSetMu.Lock()
	defer g.linkSetMu.Unlock()
	startup := reason == reasonStartup
	old := g.inetClient.Load()
	if name == "" {
		if startup {
			// No reflector: RF only. Nothing is sent to or received from
			// the network; local RF works as usual, and a duplex hotspot
			// repeats.
			log.Printf("[INFO] No reflector configured: RF only")
			g.report().link(linkUnlinked, reason, "", 0)
			return nil
		}
		if old == nil {
			return nil
		}
		if beforeSwap != nil {
			beforeSwap()
		}
		if !g.swapClient(nil, func() {
			log.Printf("[INFO] Unlinked from reflector %s (%s): RF only", reflectorName(old.Name, old.Module), reason)
			g.report().link(linkUnlinked, reason, old.Name, old.Module)
			g.linkSwitched(false)
		}) {
			return errStopping // Close closes old
		}
		old.Close() // replaced, so its Closed event is ignored
		return nil
	}
	h, ok := g.lookupReflector(name)
	if !ok {
		return fmt.Errorf("reflector %s not found", name)
	}
	if err := checkReflector(name, module); err != nil {
		return fmt.Errorf("error creating client: bad name/module: %v", err)
	}
	if old != nil && old.Name == name && old.Module == moduleByte(module) && g.linkStatus() != statusUnlinked {
		log.Printf("[INFO] Already linked or linking to reflector %s", reflectorName(name, old.Module))
		return nil
	}
	var c *inet.Client
	events, packets, streams := g.clientHandlers(&c)
	c, err := inet.NewClient(name, h.Server, h.Port, module, g.callsign, events, packets, streams)
	if err != nil {
		return fmt.Errorf("error creating client: %v", err)
	}
	c.ProbeReflector = true
	if beforeSwap != nil {
		beforeSwap()
	}
	// c isn't connected yet, so it has no socket, and if it's never stored
	// there's nothing to close
	if !g.swapClient(c, func() {
		if old != nil {
			log.Printf("[INFO] Unlinking from reflector %s (%s)", reflectorName(old.Name, old.Module), reason)
			g.report().link(linkUnlinked, reason, old.Name, old.Module)
		}
		log.Printf("[INFO] Linking to reflector %s module %s at %s:%d", name, module, h.Server, h.Port)
		g.report().link(linkLinking, reason, name, moduleByte(module))
		if !startup {
			g.linkSwitched(true)
		}
	}) {
		return errStopping // Close closes old
	}
	if old != nil {
		old.Close() // replaced, so its Closed event is ignored
	}
	if err := c.Connect(); errors.Is(err, inet.ErrClosed) {
		return errStopping // Close ran after the swap and closed c
	} else if err != nil {
		return fmt.Errorf("error connecting to %s %s:%d %s: %v", name, h.Server, h.Port, module, err)
	}
	return nil
}
