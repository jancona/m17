package main

import (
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

// setLink links to reflector name, module module, replacing the current
// link, or unlinks when name is empty. reason is reported with the change.
// It returns an error, and changes nothing, when the name isn't in a host
// file or the name and module aren't a valid reflector address.
func (g *Gateway) setLink(name, module, reason string) error {
	g.linkSetMu.Lock()
	defer g.linkSetMu.Unlock()
	if name == "" {
		old := g.inetClient.Swap(nil)
		// No reflector: RF only. Nothing is sent to or received from the
		// network; local RF works as usual, and a duplex hotspot repeats.
		log.Printf("[INFO] No reflector configured: RF only")
		g.report().link(linkUnlinked, reason, "", 0)
		if old != nil {
			old.Close()
		}
		return nil
	}
	h, ok := g.lookupReflector(name)
	if !ok {
		return fmt.Errorf("reflector %s not found", name)
	}
	if err := inet.ValidateReflector(name, module); err != nil {
		return fmt.Errorf("error creating client: bad name/module: %v", err)
	}
	log.Printf("[INFO] Linking to reflector %s module %s at %s:%d", name, module, h.Server, h.Port)
	g.report().link(linkLinking, reason, name, moduleByte(module))
	var c *inet.Client
	events, packets, streams := g.clientHandlers(&c)
	c, err := inet.NewClient(name, h.Server, h.Port, module, g.callsign, events, packets, streams)
	if err != nil {
		return fmt.Errorf("error creating client: %v", err)
	}
	c.ProbeReflector = true
	old := g.inetClient.Swap(c)
	if old != nil {
		old.Close() // replaced, so its Closed event is ignored
	}
	if err := c.Connect(); err != nil {
		return fmt.Errorf("error connecting to %s %s:%d %s: %v", name, h.Server, h.Port, module, err)
	}
	return nil
}
