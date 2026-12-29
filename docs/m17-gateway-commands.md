# m17-gateway radio commands

You can test the gateway, and ask what it's linked to, from your radio. Set the radio's **destination** to one of the commands below, then transmit. Both work for voice and for packets (text messages), in simplex and duplex.

| Destination | Voice | Text message |
|---|---|---|
| `/ECHO` or `#ECHO` | Records your transmission and plays it back when you stop. | Sends your message back to you. |
| `/INFO` or `#INFO` | Says "You're listening to", the gateway's callsign, and then "is linked to" or "is linking to" (the link isn't up, and the gateway is trying) and the reflector and module, or "is not linked". If that's because the reflector refused the link, it says so. | Replies `N1ADJ G is linked to M17-M17 C`, `N1ADJ G is not linked; trying to link to M17-M17 C`, `N1ADJ G is not linked; M17-M17 C refused the link` or `N1ADJ G is not linked to a reflector`, with your gateway's callsign and reflector. What you write in the message doesn't matter. |

There are no other commands. In particular, you can't link or unlink a reflector from the radio: set it in the [`[Reflector]` section](m17-gateway-configuration.md) of the configuration file.

## Link announcements

The gateway also speaks, without being asked, when its link to the reflector changes:

| When | What it says |
|---|---|
| The link is made: at startup, after it was lost, or after the reflector was changed while running | The gateway's callsign, "is linked to", and the reflector and module |
| The link is dropped while running, leaving the gateway RF only | The gateway's callsign and "is unlinked" |
| The link is lost | The gateway's callsign, "was disconnected from", and the reflector and module |
| The reflector doesn't answer: after about 35 seconds at startup or once the reflector has disconnected the gateway, or several minutes if the link went silent | The gateway's callsign, "is linking to", and the reflector and module: it's still trying |
| The reflector refuses the link | "The link request was refused by", and the reflector and module: the gateway doesn't try again |

Announcements are addressed to `@ALL`. They wait until nobody is transmitting, and if the link changes again meanwhile, you hear only the latest change. To turn them off, set `AnnounceLinks=false` in the [`[Reflector]` section](m17-gateway-configuration.md) of the configuration file.

## Things to know

- **The `/` or `#` is part of the command.** `ECHO` and `INFO` without it aren't gateway commands. Like any other destination, they're sent on to the reflector, which may or may not answer. The two prefixes do the same thing, so use whichever your radio can enter.
- **Commands stay local.** The gateway handles them itself and doesn't send them to the reflector, so they also work with no reflector configured.
- **They're a good first test.** If `/ECHO` comes back clearly, the radio, frequency, modem and gateway are all working in both directions, and any remaining problem is with the reflector or the link to it.
- **Set the destination back afterwards,** usually to `@ALL`, or your voice will keep echoing instead of going to the reflector.
- **Replies come from the gateway's callsign.** Echoes and text replies are addressed to your callsign. The spoken `/INFO` reply is addressed to `@ALL`.
- **Replies wait their turn.** Voice echoes and announcements go out one at a time, and voice from the reflector is held back while one plays.

## If nothing comes back

Set `Level=DEBUG` in the `[Log]` section, restart the gateway and try again. The log then shows what was received:

- `receivedRFLSF() Echo` or `receivedRFPacket() Echo` (or `Info`): the gateway recognized the command and should have answered, so look at the transmit side (frequency, offset, power).
- `receivedRFLSF() RFStream: …` or `receivedRFPacket() packet dst: …`: it heard you, but the destination, shown at the end of the line, isn't a command.
- Neither: it isn't decoding your radio. Check the receive frequency and offset, and that the radio is in M17 mode.
