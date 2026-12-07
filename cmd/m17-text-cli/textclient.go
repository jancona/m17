package main

// Inspired by https://github.com/jhudson8/golang-chat-example/

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jancona/m17/inet"

	"github.com/jancona/m17"
)

var (
	serverArg   *string = flag.String("server", "", "Reflector server address (e.g. m17.openquad.net)")
	portArg     *uint   = flag.Uint("port", 17000, "Port the reflector listens on")
	moduleArg   *string = flag.String("module", "P", "Module to connect to")
	callsignArg *string = flag.String("callsign", "N0CALL", "Client user's callsign (e.g. N1ADJ)")
	helpArg     *bool   = flag.Bool("h", false, "Print arguments")
)

func main() {
	flag.Parse()
	if *helpArg {
		flag.Usage()
		return
	}

	var err error
	*callsignArg = m17.NormalizeCallsignModule(*callsignArg)
	err = m17.ValidateCallsign(*callsignArg)
	if err != nil {
		fmt.Printf("Bad callsign %s: %v", *callsignArg, err)
		os.Exit(1)
	}
	// The reflector's name is the server here: like any name, it must look
	// like a callsign or reflector name
	err = inet.ValidateReflector(*serverArg, *moduleArg)
	if err != nil {
		fmt.Printf("Error creating client: bad name/module: %v", err)
		os.Exit(1)
	}

	// TODO: Add name argument and hostfile lookup
	r, err := inet.NewClient(*serverArg, *serverArg, *portArg, *moduleArg, *callsignArg, nil, handleM17, nil)
	if err != nil {
		fmt.Printf("Error creating client: %v", err)
		os.Exit(1)
	}
	err = r.Connect()
	if err != nil {
		fmt.Printf("Error connecting to %s:%d %s: %v", *serverArg, *portArg, *moduleArg, err)
		os.Exit(1)
	}
	defer r.Close()

	handleConsoleInput(r)
}

func handleM17(p m17.Packet) error {
	// // A packet is an LSF + type code 0x05 for SMS + data up to 823 bytes
	// log.Printf("[DEBUG] p: %#v", p)
	dst, err := m17.DecodeCallsign(p.LSF.Dst[:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Bad dst callsign: %v", err)
	}
	src, err := m17.DecodeCallsign(p.LSF.Src[:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Bad src callsign: %v", err)
	}
	msg := p.SMSText()
	if p.Type == m17.PacketTypeSMS && (dst == *callsignArg || dst == m17.DestinationAll || strings.HasPrefix(dst, "#")) {
		fmt.Printf("\n%s %s>%s: %s\n> ", time.Now().Format(time.DateTime), src, dst, msg)
	}
	return nil
}

// keep watching for console input
// send the "message" command to the chat server when we have some
func handleConsoleInput(c *inet.Client) {
	var done bool

	reader := bufio.NewReader(os.Stdin)

	for !done {
		print("> ")
		input, err := reader.ReadString('\n')
		if err != nil {
			fmt.Printf("Couldn't read from console: %v", err)
			os.Exit(1)
		}

		input = strings.TrimSpace(input)
		if input != "" {
			command, callsign, message, ok := parseInput(input)
			if !ok {
				// Ignore bad input
				fmt.Printf("Error parsing command \"%s\"\n", command)
				continue
			}

			if command == "" {
				// Add a trailing NUL
				msg := append([]byte(message), 0)
				if err := m17.ValidateCallsign(callsign); err != nil {
					fmt.Printf("Error creating Packet: bad dst callsign: %v\n", err)
					continue
				}
				// log.Printf("[DEBUG] sending dst: %s, src: %s, msg: %s", callsign, *callsignArg, msg)
				p, err := m17.NewPacket(callsign, *callsignArg, m17.PacketTypeSMS, msg)
				if err != nil {
					fmt.Printf("Error creating Packet: %v\n", err)
					continue
				}
				err = c.SendPacket(*p)
				if err != nil {
					fmt.Printf("Error sending message: %v\n", err)
					continue
				}
			} else {
				switch command {
				case "quit":
					done = true

				default:
					fmt.Printf("Unknown command \"%s\"\n", command)
				}
			}
		}
	}
}

// Inputs are of the forms:
//
//	/command message
//	callsign: message
func parseInput(input string) (command, callsign, message string, ok bool) {
	if input[0] == '/' {
		// It's a command
		command, message, _ = strings.Cut(input[1:], " ")
		ok = true
		return
	}
	callsign, message, ok = strings.Cut(input, ": ")
	callsign = m17.NormalizeCallsignModule(callsign)
	// log.Printf("[DEBUG] callsign: %s, message: %s", callsign, message)
	return
}
