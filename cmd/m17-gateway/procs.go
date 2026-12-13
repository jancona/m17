package main

import (
	"log"
	"os"
	"runtime"
)

// minProcs is the fewest goroutines the gateway needs able to run at once.
const minProcs = 4

// allowBlockingCalls sees to it that Go runs at least minProcs goroutines at
// once, whatever the number of cores, unless GOMAXPROCS is set in the
// environment.
//
// Modem drivers wait in system calls: an ALSA read or write holds its thread
// until there are samples or room for more. On one core Go runs one goroutine
// at a time, and one waiting like that counts until the runtime notices, 10 ms
// or more later. Meanwhile nothing else runs, though the core is idle. On a
// single core the SX1255 receiver fell behind and transmissions broke up with a
// third of the core to spare.
func allowBlockingCalls() {
	if os.Getenv("GOMAXPROCS") != "" {
		return
	}
	if n := runtime.GOMAXPROCS(0); n < minProcs {
		runtime.GOMAXPROCS(minProcs)
		log.Printf("[INFO] Raised GOMAXPROCS from %d to %d", n, minProcs)
	}
}
