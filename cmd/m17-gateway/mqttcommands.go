package main

import (
	"fmt"
	"log"
	"strings"

	"github.com/jancona/m17/mqttstatus"
)

// MQTT commands: M17Gateway's remote commands, with the same replies
// (docs/m17-gateway-control.md). They arrive on <Name>/command, and
// replies go on <Name>/response.

// commandHandler returns the handler for <Name>/command: it runs each
// command and publishes the reply, if there is one, through p.
func (g *Gateway) commandHandler(p *mqttstatus.Publisher) func([]byte) {
	return func(b []byte) {
		if reply := g.command(string(b)); reply != "" {
			p.Text("response", reply)
		}
	}
}

// command runs one command and returns the reply, "" for none. It runs on
// the MQTT client's goroutine, so it must not block: a link change is
// only queued (requestLink), and the rest read the current state.
func (g *Gateway) command(cmd string) string {
	// Tools such as netcat add a line ending
	cmd = strings.TrimRight(cmd, " \t\r\n")
	// As M17Gateway: each command is matched by its start
	switch {
	case strings.HasPrefix(cmd, "Reflector"):
		arg := ""
		if len(cmd) > 10 {
			arg = cmd[10:]
		}
		g.remoteLink(arg)
		return ""
	case strings.HasPrefix(cmd, "status"):
		if g.linkStatus() == statusLinked {
			return "m17:conn"
		}
		return "m17:disc"
	case strings.HasPrefix(cmd, "host"):
		if c := g.inetClient.Load(); c != nil {
			return hostReply(c.Name, c.Module)
		}
		return `m17:"NONE"`
	default:
		if len(cmd) > 40 {
			cmd = cmd[:40] + "..."
		}
		log.Printf("[WARN] MQTT: ignoring an unknown command %q", cmd)
		return ""
	}
}

// remoteLink acts on "Reflector <arg>": it links to the reflector arg
// names, or unlinks when arg is empty. As in M17Gateway, a reflector
// that isn't in the host files, or a module that isn't A-Z, drops the
// current link.
func (g *Gateway) remoteLink(arg string) {
	name, module := parseReflector(arg)
	if name == "" {
		log.Printf("[INFO] MQTT: unlink requested")
		g.requestLink("", "", reasonRemote) // never refused
		return
	}
	log.Printf("[INFO] MQTT: link to %s requested", reflectorName(name, moduleByte(module)))
	err := errBadReflector
	if module != "" {
		err = g.requestLink(name, module, reasonRemote)
	}
	if err != nil {
		log.Printf("[WARN] MQTT: can't link to %q: %v; unlinking, as M17Gateway does", strings.TrimSpace(arg), err)
		g.requestLink("", "", reasonRemote)
	}
}

// parseReflector reads a reflector and module as M17Gateway does
// (CM17Utils::reflectorName): "_" stands for a space, and the module is
// the ninth character, so "M17-M17 C", "M17-M17_C" and "M17-AB C" all
// work. module is "" when the ninth character is a space.
func parseReflector(text string) (name, module string) {
	s := strings.TrimRight(strings.ReplaceAll(text, "_", " "), " ")
	// A name shorter than seven characters followed by a module: the
	// module goes in the last place
	if n := len(s); n >= 3 && n < 9 && s[n-2] == ' ' {
		s = fmt.Sprintf("%-8s%c", s[:n-1], s[n-1])
	}
	s = fmt.Sprintf("%-9.9s", s)
	return strings.TrimRight(s[:8], " "), strings.TrimSpace(s[8:])
}

// hostReply is the answer to host: the reflector as M17Gateway writes
// it, the name padded to eight characters then the module, with "_" for
// each space, in quotes.
func hostReply(name string, module byte) string {
	if module == 0 {
		module = ' '
	}
	return `m17:"` + strings.ReplaceAll(fmt.Sprintf("%-8s%c", name, module), " ", "_") + `"`
}
