# Controlling m17-gateway while it runs

**Status:** planned. This describes the interface ahead of the code; see [control-service.md](control-service.md).

A local program (a dashboard, a script, `m17-gateway -ctl`) can link, relink and unlink the reflector while the gateway runs, without restarting it. The modem stays open, so RF carries on throughout. [control-service.md](control-service.md) is the design behind it.

There is one control interface with two ways in. Both offer the same operations, through the same code, with the same answers and errors:

| Way in | Default | Access control | Reference |
|---|---|---|---|
| **Unix socket**: HTTP with JSON on `/run/m17-gateway/control.sock` | **On** | File permissions: root and the `m17-gateway-control` group | [m17-gateway-control-socket.md](m17-gateway-control-socket.md) |
| **MQTT commands**: text commands on `<Name>/command`, JSON answers on `<Name>/response` | **Off**; `[MQTT] Commands=true` | The broker's ACLs: whoever may publish to `<Name>/command` | [m17-gateway-control-mqtt.md](m17-gateway-control-mqtt.md) |

Use the socket on the gateway's own machine. Use MQTT where the controller already talks to the broker, as MMDVMHost-style dashboards do, and the broker restricts who may publish.

## Operations

| Operation | Takes | Does |
|---|---|---|
| **status** | | The link, any change waiting to be made, and whether the gateway is busy |
| **reflectors** | an optional filter | The reflectors the gateway could link to: the names in the host files (`OverrideHostFile` first), with address and port, those containing the filter (any case) |
| **link** | reflector, module (`A`–`Z`, may be empty), when (`idle` or `now`) | Link, or relink to another reflector or module |
| **unlink** | when (`idle` or `now`) | Drop the link; the gateway carries on RF only |

The socket also has **wait**, which answers once a change has been made (or a time runs out). Over MQTT, watch the `link` messages on `<Name>/json` instead.

The socket also has **settings**, for the one setting that can change while the gateway runs: whether link changes are announced on the air (`AnnounceLinks`). It isn't offered over MQTT.

## What a change does, and doesn't

- **Only the link, and whether it's announced.** Frequencies, the modem, the callsign and the rest still come from the configuration file and need a restart.
- **Not saved.** A changed announcement setting lasts until the gateway restarts, when `AnnounceLinks` decides again. `[Reflector]` stays the reflector the gateway links to at startup. After a restart it links there again. To make a change last, edit the file as well.
- **Calls aren't cut off.** With `idle` (the default), a change asked for while a local radio is transmitting, a reflector stream is being relayed, or the gateway is speaking (an echo, an announcement) waits until the channel is clear. `now` changes at once and cuts the call off.
- **A local over stays with the reflector it started on.** After a change made during it, the rest of that over isn't sent to the new reflector; the next over is.
- **The last request wins.** A request made while another is still waiting replaces it.
- **Asking for the current link changes nothing,** so a controller can send its whole intended state without causing a relink.
- **Mistakes change nothing.** A reflector that isn't in the host files, or a bad module, is refused at once and the link stays as it was. (A reflector that has dropped out of the host files by the time the change is made is refused then, the same way.)
- **Host files are re-read when they change on disk,** so a reflector added to `M17Hosts.txt` or `OverrideHosts.txt` can be linked to without a restart.
- **A change is reported like any other link change:** in the log, in `dashboard.log`, as MQTT `link` messages with reason `remote`, and on the air unless `AnnounceLinks=false`: "… is linked to …" for a new link, "… is unlinked" for an unlink, once each.
- **Each request is logged** at INFO with how it came in and, for the socket, the user and process that sent it.

## Answers

Both ways in answer with the same JSON.

**Status:**

| Field | Meaning |
|---|---|
| `callsign` | The gateway's callsign |
| `state` | `linked`, `linking` (waiting for the reflector to answer), `refused` (the reflector refused the link; the gateway doesn't try again) or `unlinked` |
| `reflector`, `module` | The current link, when there is one |
| `legacy` | Once linked and probed: whether the reflector is a legacy one, which forwards only broadcasts and no packets (see the README) |
| `pending` | The request waiting for the channel, `{"id", "reflector", "module", "now"}`, or `null` |
| `last` | `{"id", "error", "at"}`: how the last request that was made went; `error` is there only if it failed |
| `busy` | Whether a change now would cut something off |

**An accepted link or unlink:** `{"request": {"id", "reflector", "module", "now"}, "status": …}`. Accepted means checked and either made or waiting for the channel: the outcome follows in the status and the `link` messages, because linking takes a few seconds.

**Reflectors:** `{"reflectors": [{"name", "server", "port", "override"}]}`, by name; `override` is true for an entry from `OverrideHostFile`.

**A refusal** is `{"code", "message"}`:

| `code` | When |
|---|---|
| `unknown_reflector` | The reflector isn't in the host files |
| `bad_reflector` | The name and module aren't a valid reflector address (the module must be `A`–`Z`) |
| `bad_request` | The request isn't one the interface takes; the message says what is |
| `failed` | Something else went wrong; the message says what |

## Security

Whoever can use a way in can change what the gateway links to, and so what it transmits. Neither way in authenticates the caller itself: the socket relies on file permissions, MQTT on the broker. Keep the socket's group to the people and programs that should control the gateway, and restrict publishing to `<Name>/command` before turning MQTT commands on (`[MQTT] Commands=true`).
