# MMDVM modems over UDP: design

**Status:** proposed. Nothing here is on `master` yet.

## Problem

`[Modem] Type=mmdvm` can only open a serial port. [MMDVM-IQ](https://github.com/g4klx/MMDVM-IQ) is the MMDVM firmware built as a Linux program for SDRs. It speaks the same MMDVM protocol, but only over UDP, so the gateway can't use it.

That matters for two reasons.

**M17 has no host in the G4KLX programs any more.** G4KLX removed M17 from the MMDVM firmware and MMDVM-Host in August 2025 and from MMDVM-IQ in December 2025, and archived M17Gateway. A station built from those programs today has no M17. The M17 Project keeps forks of MMDVM, MMDVMHost and M17Gateway with M17 restored, but that means running a fork of the whole host to get one mode back.

**On an SDR, the gateway has to own the radio.** With `Type=sx1255` the gateway drives the SX1255 HAT itself (I2S, SPI and GPIO), so that radio does M17 and nothing else. The programs that could share it, MMDVM-Multi and MMDVM-IQ, have no way to hand M17 to the gateway.

```mermaid
flowchart LR
    subgraph sx["SX1255 HAT with m17-gateway: M17 only"]
        hatA["SX1255 HAT"] <-->|"I/Q over I2S (ALSA), SPI, GPIO"| gwA["m17-gateway<br/>Type=sx1255<br/>DSP, M17, reflector link"]
    end
    subgraph hs["MMDVM board with m17-gateway: M17 only"]
        hsB["MMDVM board<br/>M17 firmware"] <-->|"MMDVM protocol, serial"| gwB["m17-gateway<br/>Type=mmdvm"]
    end
    subgraph g4["Any modem with G4KLX MMDVM-Host: no M17"]
        modC["MMDVM board, or<br/>MMDVM-IQ on an SDR"] <-->|"MMDVM protocol, serial or UDP"| hostC["MMDVM-Host<br/>D-Star, DMR, YSF, P25, NXDN, FM"]
    end
    gwA <-->|"M17 reflector protocol, UDP"| refl["M17 reflector"]
    gwB <-->|"M17 reflector protocol, UDP"| refl
    hostC <-->|"per-mode gateways"| nets["DMR, D-Star and YSF networks"]
```

*Today. In each case one program owns the modem, so each radio gets either M17 or the other modes.*

## Goal

Let m17-gateway be the M17 host for any modem that speaks the MMDVM protocol, over serial or UDP, without owning the radio hardware.

Then M17 can run beside an unmodified G4KLX MMDVM-Host. MMDVM-Host keeps its modes and never hears about M17, and m17-gateway is the M17 mode: host and reflector gateway in one program, as [mqtt-design.md](mqtt-design.md) already describes it.

## Not in scope

- **Changing `Type=sx1255` or `Type=cc1200`.** They stay as they are, and stay the simplest and lightest way to run an M17-only hotspot (see [Costs](#costs)).
- **Two hosts on one modem connection.** MMDVM-IQ, like a serial board, talks to one host. A channel is either M17 on m17-gateway or MMDVM-Host's modes. Several modes sharing one frequency would need something to split the modem link between two hosts, which isn't proposed here.
- **The modem side.** This needs a modem that has the M17 mode. [What the other programs need](#what-the-other-programs-need) lists where that stands.
- **Securing the link.** As in MMDVMHost, it's plain UDP meant for the same machine.

## How it works

### Who owns the radio

```mermaid
flowchart LR
    hat["SX1255 HAT"] <-->|"I/Q over I2S (ALSA), SPI, GPIO"| multi["MMDVM-Multi<br/>SoapySDR with the SoapySX driver<br/>owns the radio, splits it into channels"]
    multi <-->|"UDP, one port pair per channel"| iq1["MMDVM-IQ, channel 1<br/>with the M17 mode"]
    multi <-->|"UDP, one port pair per channel"| iq2["MMDVM-IQ, channel 2"]
    iq1 <-. "MMDVM protocol over UDP<br/>3334 and 3335 in MMDVM-IQ's sample" .-> gw["m17-gateway<br/>Type=mmdvm, Protocol=udp<br/>M17 host and reflector link"]
    iq2 <-->|"MMDVM protocol over UDP"| host["MMDVM-Host, unmodified<br/>DMR, D-Star, YSF and the rest"]
    gw <-->|"M17 reflector protocol, UDP"| refl["M17 reflector"]
    host <-->|"per-mode gateways"| nets["DMR, D-Star and YSF networks"]
```

*Proposed. The dashed link is the only new part in m17-gateway. MMDVM-Multi owns the SX1255 and gives each channel to its own MMDVM-IQ. The M17 channel's host is m17-gateway, and the other channels' host is MMDVM-Host. With a single-channel SDR, MMDVM-IQ owns the radio itself (`Driver=Soapy`) and the right-hand side is the same.*

The gateway's modem driver doesn't change. The MMDVM protocol it already speaks to MMDVM_HS and repeater boards is what MMDVM-IQ speaks, so only the port underneath is new.

### Where the gateway sits

```mermaid
flowchart TB
    subgraph before["G4KLX programs until August 2025"]
        direction LR
        m1["Modem<br/>M17 mode"] <-->|"MMDVM protocol"| h1["MMDVMHost<br/>M17 mode"]
        h1 <-->|"local UDP"| g1["M17Gateway"]
        g1 <-->|"UDP"| r1["M17 reflector"]
    end
    subgraph now["G4KLX programs now"]
        direction LR
        m2["Modem<br/>no M17 mode"] <-->|"MMDVM protocol"| h2["MMDVM-Host<br/>no M17"]
        g2["M17Gateway<br/>archived"]
    end
    subgraph proposed["With m17-gateway"]
        direction LR
        m3["Modem<br/>M17 mode"] <-. "MMDVM protocol<br/>serial today, UDP proposed" .-> g3["m17-gateway<br/>M17 host and gateway in one"]
        g3 <-->|"UDP"| r3["M17 reflector"]
    end
```

*m17-gateway already does the work of both removed programs. Over serial it can only do that for a board it owns. Over UDP it can do it for a channel of a shared SDR.*

### The setting

MMDVMHost's keys, so one set of names covers both programs:

```ini
[Modem]
Type=mmdvm
Protocol=udp
ModemAddress=127.0.0.1   ; default
ModemPort=3334           ; required: MMDVM-IQ's [Host] LocalPort
LocalAddress=127.0.0.1   ; default
LocalPort=3335           ; required: MMDVM-IQ's [Host] HostPort
```

`Protocol=uart` with `Port` and `Speed` works as it does now. `-check-config` reports a missing or bad port number.

### The UDP port

The driver opens its port through one function and uses it as a byte stream. The UDP port goes in there and behaves like the serial port, which takes four rules:

- **It reads whole datagrams and hands out the bytes.** The driver reads one byte at a time, and a one-byte read of a UDP datagram throws the rest away. A frame may be split over datagrams, and a datagram may hold several frames.
- **Nothing to read isn't an error.** After the driver's 20 ms read timeout the port returns no bytes, as the serial port does, so an idle modem isn't taken for a lost one.
- **A silent modem is a lost modem.** UDP has no disconnect. The gateway asks for the modem's status every 250 ms and the modem always answers, so a modem that has answered once and then sends nothing for 3 seconds has stopped. The port then fails the read, and the existing lost-modem path closes it, reopens it and sets the modem up again when it's back. Before the modem has answered at all, silence isn't an error, and neither is "port unreachable": the modem may not have started yet.
- **Only the modem is heard.** The socket is connected to the modem's address, so the kernel drops datagrams from anywhere else.

### SetFrequency

MMDVMHost sends `SetFrequency` as 17 bytes, the last four being the POCSAG frequency. The gateway sends 13. MMDVM-IQ refuses anything shorter than 17, so the gateway can't start on it. The gateway doesn't use POCSAG, so it will send the TX frequency in those four bytes. This is a fix on its own: it makes the gateway send what MMDVMHost sends to every board.

With MMDVM-Multi, MMDVM-IQ accepts `SetFrequency` and ignores it, because MMDVM-Multi sets the channel frequencies. `[Radio] RXFrequency` and `TXFrequency` then have to match the channel by hand. With a single-channel SDR, MMDVM-IQ tunes to what the gateway sends.

### Reporting

The startup log names the modem by its address. The MQTT `Modem` message gives `connection` as `udp`, a value MMDVMHost's schema already has, and the modem's address as `port`. Nothing else in MQTT changes.

## What the other programs need

m17-gateway is one piece. This is where each of the others stands, and what it would take if its maintainer accepted a change:

| Program | Today | What it would need |
|---|---|---|
| **m17-gateway** | Serial only; 13-byte `SetFrequency` | This proposal. |
| **MMDVM-IQ** (G4KLX) | M17 removed December 2025 | The M17 modem mode back: `M17RX`, `M17TX` and `M17Defines`, its receive filter, and the mode's places in the protocol (mode 7, capability bit `0x20`, the enable bit, and frame types `0x45` to `0x49`). G4KLX's code has left all of these unused since the removal. No host or gateway code comes with it: the modem only finds sync and turns symbols into bits, and everything above that lives in m17-gateway. Carried meanwhile in [gx1400/MMDVM-IQ](https://github.com/gx1400/MMDVM-IQ/tree/m17), rebased on G4KLX's `master`. |
| **MMDVM firmware** (G4KLX, repeater boards) | M17 removed August 2025 | The same modem mode. The M17 Project's fork carries it. Not needed for the SDR setup above. |
| **MMDVM_HS** (hotspot boards) | Still has M17 | Nothing. |
| **MMDVM-Host** (G4KLX) | M17 removed August 2025 | Nothing. That's the point: it runs unmodified on its own channel. At most, keeping M17's protocol values reserved so a new mode doesn't take them. |
| **MMDVM-Multi** (G4KLX) | Doesn't know about modes | Nothing. |
| **SoapySX** (tejeez/sxxcvr) | Knows the SXceiver board | Only for the M17 SX1255 HAT: a board profile (reset line, no RF switch, fixed clock). Carried in [gx1400/sxxcvr](https://github.com/gx1400/sxxcvr). |

So the case to G4KLX would be small: the modem mode in MMDVM-IQ and the firmware, with nothing for him to maintain above the modem.

## Costs

- **CPU.** Splitting an SDR into channels costs more than the gateway's own SX1255 driver. Measured idle in receive on a CM4: `Type=sx1255` takes about 8 % of one core; MMDVM-Multi (250 kS/s, one channel) takes about 43 %, MMDVM-IQ 4 % and the gateway 1 %. On a Pi Zero 2 W it's about 21 % against 83 %, 6 % and 3 %. For M17 alone, `Type=sx1255` remains the better choice.
- **The gateway's SX1255 receive work doesn't apply.** AGC, AFC and the rest of that DSP are in the `sx1255` driver. On this path MMDVM-IQ demodulates.
- **One more thing to keep in step:** the frequencies, when MMDVM-Multi owns them.

## Security

The link is unauthenticated UDP, as in MMDVMHost. Both addresses default to loopback. Whoever can send from the modem's address and port can feed the gateway frames, so a non-loopback address belongs on a trusted network only. The configuration doc will say so.

## Testing

- Unit tests with a fake modem on loopback, under `go test -race`:
  - a frame in one datagram, split over two, and two frames in one;
  - the driver's frame parser across datagrams;
  - idle reads, a sender that isn't the modem, silence, nothing listening, and close;
  - the settings and `-check-config`;
  - the `Modem` MQTT message.
- End to end against a fake MMDVM-IQ that refuses a short `SetFrequency` as the real one does: the driver's whole setup, then the fake stopping and coming back at the same address, and the driver setting it up again without a restart.
- Hardware: MMDVM-IQ with the M17 mode behind MMDVM-Multi on an M17 SX1255 HAT, on a CM4 and a Pi Zero 2 W. Receive first, then transmit: M17 voice and packets each way, and stopping and restarting MMDVM-IQ mid-run. An MMDVM_HS board, to check the 17-byte `SetFrequency` changes nothing for it.

## Order of changes

Each is its own pull request, and the gateway works after each one:

1. these docs;
2. `SetFrequency` in MMDVMHost's 17-byte form;
3. the UDP port and its tests, with nothing using it yet;
4. `Protocol=udp`: the settings, `-check-config`, the log and MQTT names, the sample ini and the configuration doc, and the end-to-end test.
