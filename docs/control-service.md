# Link control for m17-gateway: design

**Status:** proposal. The user-facing interface is in [m17-gateway-control.md](m17-gateway-control.md).

## Problem

The gateway links to the reflector in `[Reflector]` at startup and stays there. To change or drop the link, someone edits `m17-gateway.ini` and restarts the service. A restart also closes and reopens the modem, so RF is down for a few seconds, and anyone mid-over is cut off. Dashboards (rpi-dashboard, m17-admin, FerroSpot) can watch the gateway through `dashboard.log` and MQTT, but they can't control it.

## Goal

Let a local program link, relink and unlink the reflector while the gateway runs, without a restart and without touching the modem. Let it also ask what the gateway is linked to and what it could link to.

## Not in scope

- Changing anything other than the link and its announcements. Frequencies, the modem and the callsign stay in the ini file and still need a restart.
- Link commands from the radio (`M17-XXX C`, or `UNLINK` as a destination). They could use the same code, but they change what people can do on the air, so they're a separate proposal.
- Writing the ini file. A link made at runtime doesn't survive a restart.

## How it works

### One place that changes the link

Today `NewGateway` sets up the reflector client inline, and the client can only be used once. The design moves that into one function, `setLink`, which:

1. looks the reflector up (override host file first);
2. connects a new client;
3. swaps it in;
4. closes the old one.

Startup uses it too. The current client is held in an atomic pointer, so a frame arriving during a switch goes to one client or the other, never to a closed one. Events from a client that has been replaced are ignored. An unlink is a switch to no client: the gateway carries on RF-only, as it does today with no reflector configured.

### Waiting for a quiet channel

A request is checked at once: an unknown reflector or a bad module is refused, and nothing changes. An accepted request waits until the channel is quiet. That means no local RF within `RXHoldoff`, no reflector stream (one stops counting after a second without frames), and the gateway not speaking. The request then goes through.

- A caller can ask for `now` instead, which cuts off whatever is in progress.
- A newer request replaces one that's waiting.
- Asking for the link the gateway already has does nothing.
- A local over keeps going to the reflector it started on, even if the link changes partway through.

### Reporting

A change is reported the way link changes are today: in the log, in `dashboard.log`, as MQTT `link` messages, and as spoken announcements. The reason is `remote`, which `mqtt-design.md` already reserves. A switch reports the old link as `unlinked` and the new one as `linking`, then `established`. With `AnnounceLinks` on, a new link is announced once, and an unlink is announced as "… is unlinked".

Whether link changes are announced can also be changed through the socket while the gateway runs, so a dashboard can offer the switch without a restart. Turning it off also drops an announcement still waiting to be spoken. Like a link change, it isn't saved: `AnnounceLinks` decides again at startup. It's the only setting offered this way, and only on the socket: it changes what the gateway transmits, so it stays with the way in that the kernel restricts.

### Host files

Lookup and listing read the same host files the gateway links with, so a dashboard never offers a name the gateway would refuse. The files are re-read when they change on disk, so a reflector added to `M17Hosts.txt` can be linked to without a restart. If a file can't be read, the last good copy is kept.

### One control API, two ways in

The operations (status, reflectors, link, unlink) and their errors live in one place in the code. Two front ends call them, and each only parses its own input and formats the answer:

- **MQTT commands**, following MMDVMHost: text commands on `<Name>/command`, answers on `<Name>/response`, with an optional `#<id>` at the end that the answer echoes, so concurrent senders can tell their answers apart. They're off by default: `[MQTT] Commands=true` turns them on (see [Defaults](#defaults)). See [m17-gateway-control-mqtt.md](m17-gateway-control-mqtt.md).
- **A Unix socket**: HTTP with JSON at `/run/m17-gateway/control.sock`, with `m17-gateway -ctl` for shells. It's on by default and set up in `[Control]`. See [m17-gateway-control-socket.md](m17-gateway-control-socket.md).

The socket is the baseline: it gives the `m17-gateway -ctl` command line and local programs control without needing a broker, and the kernel decides who can open it. MQTT commands suit dashboards that already talk to the broker. Neither depends on the other.

### Defaults

- **The socket is on.** It opens no port, the kernel limits it to root and the `m17-gateway-control` group, and a missing directory is only a warning.
- **MQTT commands are off** until `[MQTT] Commands=true`. MMDVMHost listens for commands whenever MQTT is on, but here the default is the other way round, for three reasons:
  - **Upgrades.** Anyone who already runs MQTT for status would quietly gain a topic that changes what the gateway transmits. Off by default means updating the gateway never adds a way in that nobody asked for.
  - **Brokers.** The usual hotspot broker takes anonymous clients on localhost, so every local program could publish to `<Name>/command`. Commands are only safe once the broker has an ACL, and turning them on is the moment to add one.
  - **Cost.** Anyone who wants them adds one line. The socket already gives control without a broker, so nobody is left without a way in.

## Security

Whoever can use a way in can change what the gateway transmits.

- **The socket** opens no network port. Its group and mode limit it to root and the `m17-gateway-control` group, the group the package already uses for starting and stopping the service. Each request is logged with the caller's uid and pid.
- **MQTT commands** are off by default and only as safe as the broker. The docs give an ACL example for `<Name>/command`. The gateway can't see who published a command (MQTT 3.1.1 doesn't pass it on), so the broker's ACL decides who may send one and the broker's log records who did. Retained commands are ignored, so one left on the broker isn't replayed at every connection.

## Testing

- Unit tests with the dummy modem and fake reflectors, under `go test -race`, covering:
  - a switch mid-stream;
  - each wait condition;
  - the newest request winning;
  - refusals and unlinking;
  - exactly what's announced.
- Each front end tested against the same cases, including a check that both give the same answer.
- End to end with a real Mosquitto broker, and the socket with the real binary.
- Hardware: an SX1255 HAT, switching during an over and checking that RF never drops.

## Order of changes

Each is its own small pull request, and the gateway works after each one:

1. these docs;
2. the swappable link (no behaviour change);
3. runtime link requests;
4. host-file reload and the reflector list;
5. announcements;
6. the shared control API and MQTT subscribe;
7. MQTT commands;
8. the socket;
9. `-ctl` and packaging;
10. the announcement setting on the socket.
