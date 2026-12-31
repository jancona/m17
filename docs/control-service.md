# Link control for m17-gateway: design

**Status:** implemented (#64, #70, #73–#77). The commands are described in [m17-gateway-control.md](m17-gateway-control.md).

## Problem

The gateway links to the reflector in `[Reflector]` at startup and stays there. To change or drop the link, someone edits `m17-gateway.ini` and restarts the service. A restart also closes and reopens the modem, so RF is down for a few seconds, and anyone mid-over is cut off. Dashboards can watch the gateway through `dashboard.log` and MQTT, but they can't control it.

## Goal

Let the link be changed while the gateway runs, without a restart and without touching the modem, by MQTT commands compatible with M17Gateway's.

## Not in scope

- Changing anything other than the link. Frequencies, the modem and the callsign stay in the ini file and still need a restart.
- Writing the ini file. A link made at runtime doesn't survive a restart.
- A list of reflectors, re-reading the host files, and runtime settings. These can come later if there's a need.

## How it works

### One place that changes the link

Today `NewGateway` sets up the reflector client inline, and the client can only be used once. The design moves that into one function, `setLink`, which:

1. looks the reflector up (override host file first);
2. connects a new client;
3. swaps it in;
4. closes the old one.

Startup uses it too, as do the MQTT commands. Whoever asks, the link is changed in this one place.

The current client is held in an atomic pointer, so a frame arriving during a switch goes to one client or the other, never to a closed one. Anything from a client that has been replaced is ignored: its events, and the voice and packets it still receives. An unlink is a switch to no client: the gateway carries on RF-only, as it does today with no reflector configured.

A replaced client is closed, and it must stay closed. Today the ping-timeout retry in `inet/client.go` checks `closed`, sleeps, and then calls `Connect()` without checking again, so a client closed during that sleep links again. Step 2 fixes that: `Connect` does nothing on a closed client, and the retry checks `closed` after each wait.

### Requests

A request names who asked (`remote` for MQTT) and goes into one queue. It waits until the channel is quiet: no local RF within `RXHoldoff`, no reflector stream (one stops counting after a second without frames), and the gateway not speaking. Then it's made.

- A newer request replaces one that's waiting.
- Asking for the link the gateway already has does nothing, unless it's currently unlinked from it.
- A local over keeps going to the reflector it started on.

### Reporting

A change is reported the way link changes are today: in the log, in `dashboard.log`, as MQTT `link` messages, and as spoken announcements. The reason is `remote` for MQTT, which `mqtt-design.md` already reserves. A switch reports the old link as `unlinked` and the new one as `linking`, then `established`. With `AnnounceLinks` on, a new link is announced once, and an unlink is announced as "… is unlinked".

### MQTT commands

With `[MQTT] Commands=true` (off by default), the gateway listens on `<Name>/command` and answers on `<Name>/response`. It takes M17Gateway's remote commands with M17Gateway's reply formats, so one controller can drive both programs:

- `Reflector M17-M17 C` links;
- `Reflector` unlinks;
- `status` and `host` answer.

Retained commands are ignored, so a command left on the broker isn't replayed at every connection.

Some cases are handled the way M17Gateway handles them, so the two programs behave the same:

- A reflector that isn't in the host files, or a bad module, drops the current link.
- Commands that aren't understood get no answer.

Anything more, such as reporting a refused link, should be agreed for both programs first.

## Security

Anyone who can publish to `<Name>/command` can change what the gateway transmits. That's why commands are off by default, and the docs recommend a broker ACL on that topic.

## Testing

- Unit tests with the dummy modem and fake reflectors, under `go test -race`, covering:
  - a switch mid-stream;
  - each wait condition;
  - the newest request winning;
  - unknown reflectors and unlinking;
  - exactly what's announced;
  - each command and reply format;
  - a client closed during its ping-timeout retry staying closed.
- End to end with a real Mosquitto broker.
- Hardware: an SX1255 HAT, switching during an over and checking that RF never drops.

## Order of changes

Each is its own small pull request, and the gateway works after each one:

1. these docs;
2. the swappable link (no behaviour change), and a closed client stays closed;
3. runtime link requests (the queue, waiting for a quiet channel, the reasons);
4. announcements for a runtime switch and an unlink;
5. MQTT subscribe in `mqttstatus`;
6. the MQTT commands.
