# Logging policy

m17-gateway and m17-bridge log through Go's `log` package, with the level
in brackets at the start of the message: `[ERROR]`, `[WARN]`, `[INFO]` or
`[DEBUG]`. `Level` in the `[Log]` section of the configuration sets the
lowest level written. There is no TRACE level, and adding one isn't planned: when DEBUG
is too verbose, the fix is to log less at DEBUG.

Each level answers one question, and each has a limit on how much it may
say.

## ERROR: is something broken that won't fix itself?

A person needs to do something: the modem doesn't open or answer, a
recovery attempt failed, a socket can't be opened, the configuration is
wrong. A healthy station logs nothing at ERROR. If the gateway gets past
the problem on its own (it retries, recovers or drops one packet and
carries on), the message is WARN or INFO, not ERROR.

Fatal errors (`log.Fatalf`) are ERROR too, and carry the `[ERROR]` prefix.

## WARN: did something go wrong on this station and recover?

The cause is local, in the hardware, the CPU load, the supply or the
configuration, so the operator can fix it, and it is worth fixing if it
keeps happening. Examples: a PLL that doesn't lock, the receiver falling
behind, a TX safety timeout, a configured gain the chip can't do, a full
queue.

Something that can happen on every frame is counted and summarized, or
rate limited, not logged each time.

## INFO: what did the gateway do?

- Its lifecycle: start and stop, the settings and devices it chose, the
  modem it found, and the reflector link coming and going.
- One line for each voice transmission and each packet, in each direction,
  when it ends: who, to whom, from where (RF, the reflector or the
  gateway itself), how long, and its bit error rate on RF.
- That line also summarizes the transmission's recoverable problems: joined
  late, ended without a last frame, gaps in transmitting it.

Problems that come from outside the station, such as a gap in a stream from
the reflector, a bad datagram or packet, or an RF frame with a bad CRC,
belong at INFO, not WARN: the operator can't fix them. Give each one at
most a line, and prefer counting them in the transmission's line.

INFO is meant to be left on. Expect a few lines per transmission, not more.

## DEBUG: why did the gateway do it?

- Each event behind an INFO summary: each held, lost or out-of-sequence
  frame, each recovery, each CRC failure, each underrun.
- Protocol exchanges (CONN, ACKN, DISC, NACK, the PARROT probe) and state
  changes (holding or joining a stream, TX on and off).
- Hardware details at startup: chip version, register and gain settings,
  ALSA devices found.

What DEBUG doesn't do:

- **Nothing for each frame of a healthy stream.** Frames come 25 a second.
- **No dumps of good data.** Describe a valid LSF, datagram or packet in
  one line (source, destination, type), never with the multi-line
  `String()` output or a `%#v`. Hex dumps are only for data that was
  rejected, to show why.

## Never

- A line that only says a function was called (`startTX()`, `ping()`) or
  finished. Log what happened, not where the code is.
- Logging inside a `String()` method or other formatting code: formatting a
  value for one message must not write others.
- Commented-out `log.Printf` calls. Delete them; git remembers.

## Checklist for a new message

1. Would an operator need to act? ERROR. Could they fix it, and did the
   gateway carry on? WARN.
2. Is it something the gateway did, or a problem from outside, once per
   transmission or less? INFO.
3. Is it detail behind one of those? DEBUG, if it isn't per frame and
   doesn't dump good data.
4. Otherwise, leave it out.
