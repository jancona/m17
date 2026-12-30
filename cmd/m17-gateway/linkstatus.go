package main

import (
	"log"
	"slices"

	"github.com/jancona/m17/inet"
)

// The link to the reflector, as the client's events describe it, and the
// spoken announcements of its changes.
//
// Nobody asked for an announcement, so it waits for a clear channel, as a
// packet does, rather than talking over a local radio or reflector voice.
// If the link changes again meanwhile, only the latest change is announced.

// linkStatus is the gateway's link to its reflector.
type linkStatus int

const (
	statusLinking linkStatus = iota // not linked (yet, or any longer); the client is trying
	statusLinked
	statusUnlinked // not linked, and the client isn't trying: refused or closed
)

// reflectorName is a reflector's name and module as spoken and shown.
// module is 0 for none.
func reflectorName(name string, module byte) string {
	if module == 0 {
		return name
	}
	return name + " " + string(module)
}

// linkStatus returns the state of the link, statusUnlinked if no reflector
// is configured.
func (g *Gateway) linkStatus() linkStatus {
	if g.inetClient.Load() == nil {
		return statusUnlinked
	}
	g.linkMutex.Lock()
	defer g.linkMutex.Unlock()
	return g.link
}

// linkChanged notes a reflector client event and announces it. An event
// that repeats the last one (a second ACKN, say) isn't announced again.
func (g *Gateway) linkChanged(event, name string, module byte) {
	refl := reflectorName(name, module)
	var status linkStatus
	var msg []string
	switch event {
	case inet.EventConnect:
		status, msg = statusLinked, []string{"callsign", "is_linked_to", refl}
	case inet.EventDisconnect:
		status, msg = statusLinking, []string{"callsign", "was_disconnected_from", refl}
	case inet.EventNoAnswer:
		status, msg = statusLinking, []string{"callsign", "is_linking_to", refl}
	case inet.EventRejected:
		status, msg = statusUnlinked, []string{"link_refused_by", refl}
	case inet.EventClosed:
		// Shutting down: the modem is about to be closed
		status = statusUnlinked
	default:
		return
	}
	g.linkMutex.Lock()
	defer g.linkMutex.Unlock()
	g.link = status
	if event == g.lastLinkEvent {
		return
	}
	g.lastLinkEvent = event
	g.announcement = msg
	g.queueAnnouncement()
}

// linkSwitched notes a change of link made while running (setLink), rather
// than a client event. After a switch the gateway is linking, so /INFO
// says so until the new reflector answers, and the new link's events are
// announced even if the old link's last event was the same. After an
// unlink it's unlinked, and that's announced: no client event would say
// so, since the replaced client's events are ignored.
func (g *Gateway) linkSwitched(linked bool) {
	g.linkMutex.Lock()
	defer g.linkMutex.Unlock()
	g.announcement = nil // anything queued was about the old link
	if linked {
		g.link = statusLinking
		g.lastLinkEvent = ""
		return
	}
	g.link = statusUnlinked
	g.lastLinkEvent = eventUnlinked
	g.announcement = []string{"callsign", "is_unlinked"}
	g.queueAnnouncement()
}

// eventUnlinked stands for an unlink in lastLinkEvent: not a client event.
const eventUnlinked = "Unlinked"

// startAnnouncing allows announcements, once the modem is running, unless
// they're turned off. A link made before then is announced now.
func (g *Gateway) startAnnouncing() {
	if !g.announceLinks {
		return
	}
	g.linkMutex.Lock()
	defer g.linkMutex.Unlock()
	g.announcing = true
	g.queueAnnouncement()
}

// queueAnnouncement gets g.announcement spoken once the channel is clear.
// It goes through the packet queue, which waits for that and keeps it from
// starting during a packet. Must be called with linkMutex held.
func (g *Gateway) queueAnnouncement() {
	if !g.announcing || g.announcementQueued || g.announcement == nil {
		return
	}
	select {
	case g.packetQueue <- g.announce:
		g.announcementQueued = true
	default:
		log.Printf("[WARN] Packet queue full; dropping announcement %q", g.announcement)
		g.announcement = nil
	}
}

// announce speaks the latest announcement. It runs on the packet sender.
func (g *Gateway) announce() error {
	g.linkMutex.Lock()
	msg := slices.Clone(g.announcement)
	g.announcement = nil
	g.announcementQueued = false
	g.linkMutex.Unlock()
	if msg != nil {
		g.speak(func() error { return g.playMessage(msg...) })
	}
	return nil
}

// infoMessage is the spoken reply to /INFO.
func (g *Gateway) infoMessage() []string {
	c := g.inetClient.Load()
	if c == nil {
		return []string{"welcome", "callsign", "is_unlinked"}
	}
	refl := reflectorName(c.Name, c.Module)
	switch g.linkStatus() {
	case statusLinked:
		return []string{"welcome", "callsign", "is_linked_to", refl}
	case statusLinking:
		return []string{"welcome", "callsign", "is_linking_to", refl}
	}
	return []string{"welcome", "callsign", "is_unlinked", "link_refused_by", refl}
}

// infoText is the reply to an /INFO packet.
func (g *Gateway) infoText() string {
	c := g.inetClient.Load()
	if c == nil {
		return g.callsign + " is not linked to a reflector"
	}
	refl := reflectorName(c.Name, c.Module)
	switch g.linkStatus() {
	case statusLinked:
		return g.callsign + " is linked to " + refl
	case statusLinking:
		return g.callsign + " is not linked; trying to link to " + refl
	}
	return g.callsign + " is not linked; " + refl + " refused the link"
}
