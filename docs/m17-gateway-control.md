# Controlling m17-gateway over MQTT

With MQTT commands on, a dashboard or script can link, relink and unlink the reflector while the gateway runs, without restarting it. The modem stays open, so RF carries on throughout. The commands are M17Gateway's remote commands, with the same replies, so one controller can drive either program.

## Turning it on

MQTT commands are off by default. Turn on MQTT (`[MQTT] Enable=true`), then add `Commands=true`:

| `[MQTT]` key | Default | What it does |
|---|---|---|
| `Commands` | `false` | Listen for commands on `<Name>/command` and answer on `<Name>/response` |

`<Name>` is `[MQTT] Name`, `m17-gateway` by default. The gateway subscribes again whenever it reconnects to the broker.

## Who may use it

Anyone who can publish to `<Name>/command` can change the link. A broker that lets any local client publish lets every local program do that, so restrict it in the broker's ACL. For example, in Mosquitto:

```
user m17-gateway
topic write m17-gateway/#
topic read m17-gateway/command

user dashboard
topic read m17-gateway/#
topic write m17-gateway/command
```

With Mosquitto, check the ACL by sending `status` and waiting for the answer. Mosquitto doesn't refuse a subscription its ACL denies: it grants it and then delivers nothing on it. So with a wrong ACL the gateway still logs "listening on m17-gateway/command", and the commands just never arrive. A broker that refuses the subscription instead gets a warning in the log.

## Commands

One command per message:

| Command | What it does | Answer on `<Name>/response` |
|---|---|---|
| `Reflector M17-M17 C` | Link to that reflector and module, or relink | none |
| `Reflector` | Unlink; the gateway carries on RF only | none |
| `status` | | `m17:conn` when linked, `m17:disc` when not |
| `host` | | the reflector, with `_` for spaces, in quotes: `m17:"M17-M17_C"`, or `m17:"NONE"` |

The reflector can be written as `M17-M17 C` or `M17-M17_C`.

```
mosquitto_pub -t m17-gateway/command -m 'Reflector M17-M17 C'
mosquitto_pub -t m17-gateway/command -m 'status'
mosquitto_sub -v -t m17-gateway/response -t m17-gateway/json
```

How a link or unlink turns out is reported as `link` messages on `<Name>/json`, with reason `remote`, as for any other link change ([mqtt-design.md](mqtt-design.md)).

## What a change does, and doesn't

- **Only the link.** Frequencies, the modem, the callsign and the rest still come from the configuration file and need a restart.
- **Not saved.** `[Reflector]` stays the reflector the gateway links to at startup. After a restart it links there again.
- **Calls aren't cut off.** A change asked for while a local radio is transmitting, a reflector stream is being relayed, or the gateway is speaking waits until the channel is clear.
- **The last request wins.** A request made while another is still waiting replaces it.
- **Asking for the current link changes nothing,** unless the gateway is unlinked from it, in which case it links again.
- **As in M17Gateway, a reflector that isn't in the host files, or a bad module, drops the current link.**
- **Reported like any other link change:** in the log, in `dashboard.log`, as MQTT `link` messages, and on the air unless `AnnounceLinks=false`.

## Messages that are ignored

- **Commands that aren't understood**, as in M17Gateway: no answer.
- **Retained messages.** A retained command would be acted on again every time the gateway connects, so the gateway ignores a message the broker delivers as retained, and logs a warning. Publish commands without the retain flag.
- **Messages over 4096 bytes.**
