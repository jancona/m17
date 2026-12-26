# m17-gateway control: Unix socket

**Status:** planned. This describes the interface ahead of the code; see [control-service.md](control-service.md).

The [control interface](m17-gateway-control.md) over a Unix domain socket: HTTP with JSON bodies, on the gateway's own machine only. There's no network port.

## Turning it on and off

It's on by default, on `/run/m17-gateway/control.sock`. The packaged systemd unit creates `/run/m17-gateway` (`RuntimeDirectory=`), and the sample ini gives the socket the group `m17-gateway-control`. Run some other way, the gateway needs that directory to exist and be writable; if it isn't, the gateway logs a warning and runs without the socket. To turn it off, set `[Control] Enable=false`.

| `[Control]` key | Default | What it does |
|---|---|---|
| `Enable` | `true` | Listen on the socket |
| `Socket` | `/run/m17-gateway/control.sock` | Its path (absolute). A socket left there by a gateway that didn't stop cleanly is replaced; anything else at the path, or a socket another process is using, is an error and the gateway runs without it. |
| `Group` | empty: the gateway's own | The socket's group. The sample ini sets `m17-gateway-control`. A group that doesn't exist is a configuration error. |
| `Mode` | `0660` | The socket's permissions |

The socket is created under a temporary name, given its group and mode, then renamed into place, so it is never reachable with looser permissions. It's removed when the gateway stops.

## Who may use it

Whoever can open the socket can change the link. With the sample settings that is root and members of `m17-gateway-control`, the group the package already lets start, stop and restart the service. Add a user with `sudo usermod -aG m17-gateway-control <user>` (they need to log in again). Each request is logged at INFO with the caller's uid and pid.

## From the shell

```
m17-gateway -ctl status
m17-gateway -ctl reflectors M17-        # names containing "M17-"
m17-gateway -ctl link M17-M17 C         # waits for the channel to be clear
m17-gateway -ctl -now link M17-XOR A    # changes at once, cutting a call off
m17-gateway -ctl unlink
m17-gateway -ctl wait 15s               # until the change has been made
m17-gateway -ctl announce off           # stop announcing link changes until restart
```

`-ctl` finds the socket from `-config` (default `./gateway.ini`) or `-socket`, and puts its options before the command. It prints the JSON answer and exits 0 when the request was accepted, 1 when it was refused or the socket can't be reached, 2 for a usage mistake.

## Requests

For example `curl --unix-socket /run/m17-gateway/control.sock http://localhost/v1/status`. Paths start with `/v1`; an incompatible later version would use `/v2`.

| Request | Operation | Answer |
|---|---|---|
| `GET /v1/status` | status | `200`, the status |
| `GET /v1/reflectors[?q=text]` | reflectors | `200` |
| `PUT /v1/link` with `{"reflector": "M17-M17", "module": "C", "when": "idle"}` | link | `202`, the accepted request. `when` is `idle` (default) or `now`; `module` may be empty. |
| `DELETE /v1/link[?when=now]` | unlink | `202`, the accepted request |
| `GET /v1/settings` | settings | `200`, `{"announce_links": true\|false}` |
| `PUT /v1/settings` with `{"announce_links": false}` | settings | `200`, the settings after the change. Not saved: after a restart, `[Reflector] AnnounceLinks` decides again. |
| `GET /v1/link?wait=15s` | wait | `200`, `{"settled": true\|false, "status": …}` once no change is waiting and the link isn't still being made, or when the wait (at most a minute) runs out. Without `wait`, at once. |

The answers' JSON is described in the [control interface](m17-gateway-control.md#answers). A refusal is `{"error": {"code", "message"}}` with an HTTP status:

| Status | `code` |
|---|---|
| `400` | `bad_request` (a body that isn't one JSON object of those fields, an unknown field, a missing reflector, a bad `when` or `wait`), `bad_reflector` |
| `404` | `unknown_reflector`, or `not_found` for a path that doesn't exist |
| `405` | `method_not_allowed`: a path that exists, with the wrong method |
| `500` | `failed` |

Bodies are at most 4096 bytes.
