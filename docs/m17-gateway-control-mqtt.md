# m17-gateway control: MQTT commands

**Status:** planned. This describes the interface ahead of the code; see [control-service.md](control-service.md).

The [control interface](m17-gateway-control.md) over MQTT, the way MMDVMHost and the G4KLX gateways take remote commands: plain-text commands on `<Name>/command`, an answer for each on `<Name>/response`. `<Name>` is `[MQTT] Name`, `m17-gateway` by default.

## Turning it on and off

MQTT commands are off by default, even with MQTT on. To take commands, set `[MQTT] Commands=true` as well as `[MQTT] Enable=true`, and restrict the broker first (below). This differs from MMDVMHost on purpose: an upgrade shouldn't give existing MQTT setups a way to change the link that nobody turned on ([control-service.md](control-service.md#defaults)).

| `[MQTT]` key | Default | What it does |
|---|---|---|
| `Commands` | `false` | Listen on `<Name>/command` while MQTT is on |

The gateway subscribes again whenever it reconnects to the broker, so commands keep working after a broker restart.

## Who may use it

Anyone who can publish to `<Name>/command` can change the link. A broker that allows anonymous clients on localhost, the usual setup, lets every local program do that. Restrict it in the broker's ACL: let only your controller publish to `<Name>/command`, and the gateway's own login read it. For example, in Mosquitto:

```
user m17-gateway
topic write m17-gateway/#
topic read m17-gateway/command

user dashboard
topic read m17-gateway/#
topic write m17-gateway/command
```

If you can't restrict the broker, leave `Commands` off and use the [Unix socket](m17-gateway-control-socket.md).

The gateway can't tell who published a command: MQTT 3.1.1 doesn't pass the sender on to subscribers, so its log says only `from MQTT`. The broker's ACL decides who may send commands, and the broker's own log records who did.

## Commands

One command per message, words separated by spaces, the command word in any case. Any command may end with an optional id, `#<id>`, described under [Matching answers to commands](#matching-answers-to-commands):

| Command | Operation |
|---|---|
| `link <reflector> [module] [now]` | link, e.g. `link M17-M17 C`; `now` changes at once, cutting a call off |
| `unlink [now]` | unlink |
| `status` | status |
| `reflectors [filter]` | reflectors, e.g. `reflectors M17-` |

The announcement setting can only be changed through the [socket](m17-gateway-control-socket.md).

```
mosquitto_pub -t m17-gateway/command -m 'link M17-M17 C #dash-42'
mosquitto_sub -v -t m17-gateway/response -t m17-gateway/json
```

The outcome of a link or unlink arrives as `link` messages on `<Name>/json`, with reason `remote`, as for any other link change ([mqtt-design.md](mqtt-design.md)).

## Answers

Each command gets one message on `<Name>/response`, not retained:

```
{"command": "link M17-M17 C", "ok": true, "result": {"request": {…}, "status": {…}}}
{"command": "link M17-ZZZ C", "ok": false, "error": {"code": "unknown_reflector", "message": "M17-ZZZ isn't in the host files"}}
```

`command` is the command answered, `result` the answer as described in the [control interface](m17-gateway-control.md#answers), and `error` a refusal. An unknown command, or the wrong arguments, is `bad_request`, and its message lists the commands.

### Matching answers to commands

Every answer goes to the same `<Name>/response` topic, so two controllers sending commands at the same time can't tell whose answer is whose from the topic alone. To match them up, end a command with `#<id>`: one to 64 characters from `A-Z`, `a-z`, `0-9`, `.`, `_` and `-`, chosen by the sender. The answer then carries the same id:

```
link M17-M17 C #dash-42
{"id": "dash-42", "command": "link M17-M17 C", "ok": true, "result": {…}}
```

- The id is optional. A command without one gets an answer without an `id` field, so plain MMDVMHost-style commands work unchanged.
- The id is only ever the last word, and only if it starts with `#`. Reflector names, modules and filters never contain `#`.
- A badly formed id (empty, too long, other characters) is refused as `bad_request` and nothing changes. The answer echoes no id then, because the gateway can't trust it.
- The gateway doesn't check that ids are unique; use a fresh one per command. It logs the id with the request (`from MQTT #dash-42`), so a log line can be matched to the sender's own records.
- The `request.id` in a link or unlink answer is a different number: the gateway's own count of link requests.

MQTT v5 has a standard way to do this (Correlation Data and a Response Topic), but it needs a v5 broker and a different client library, so the gateway uses the id suffix, which works with any broker. Moving to v5 properties is possible later without dropping the suffix.

## Messages that are ignored

- **Retained messages.** A retained command would be acted on again every time the gateway connects, so the gateway ignores a message the broker delivers as retained, and logs a warning. Publish commands without the retain flag. MQTT clears the flag when it delivers a message to a client that is already subscribed, so a retained command published while the gateway is connected is still acted on, once.
- **Empty messages**, which is how a retained message is cleared: no answer.
- **Messages over 4096 bytes.**
