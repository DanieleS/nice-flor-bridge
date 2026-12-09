# Nice Flor-S bridge

Small Go service that lets Home Assistant drive Nice Flor-S (433.92 MHz rolling code) shutters through a Broadlink RF blaster:

HA template cover → authenticated HTTP request to the bridge → rolling-code packet → HA `remote.send_command` → Broadlink RM4 Pro / RM Pro.

HA owns the Broadlink integration; the bridge never talks to the Broadlink directly. **Tested on one setup:** a Broadlink RM4 Pro (firmware 62093) and an awning with a Nice Era Mat tubular motor, paired and driven entirely through the Broadlink (see [Pairing](#pairing)). Other receivers are untested. There is no position feedback: a successful response only means HA accepted the service call. The example cover is optimistic.

## How the counter works

Every Flor-S frame carries a 16-bit counter. The receiver accepts a code only if its counter is ahead of the last one it saw for that serial, so:

- **reusing** a counter is harmless: the receiver ignores it, the shutter simply doesn't move;
- **skipping** counters is fine: the next higher code is accepted.

The bridge therefore keeps a single local state file (`{"<serial>": <next counter>}`), and writes the incremented counter atomically (temp file, fsync, rename, directory fsync) **before** asking HA to transmit. A failed or timed-out send still consumes the counter; nothing is retried automatically.

If the state file is ever lost or restored from an old backup and the shutter stops responding, skip ahead:

```sh
./nice-flor-bridge advance config.json living_room 200
```

Don't jump by thousands at once: receivers accept forward jumps only within a limited window (the exact size is receiver-specific and unverified here). The counter does not wrap: 65535 is used once, then the channel reports "counter exhausted" (years of normal use).

Run a single bridge instance per set of serials, and never reuse a serial that belongs to a physical remote.

## Setup

1. Install Go 1.24+, then `go test -race ./...` and `go build -o nice-flor-bridge .` (or build the Dockerfile).
2. Copy `config.example.json` to `config.json`:
   - `ha_url`, `remote_entity` (your Broadlink `remote.*` entity), `format` (`b1` for RM4 Pro, `b2` for older RM Pro);
   - `channels`: one entry per shutter, each with a **new, unique** random 28-bit decimal `serial` and `initial_next_counter` (start at 1 for a brand-new serial). `open` presses the remote's ▲ key and `close` its ▼ key, which is right for a shutter; on an awning ▲ retracts it, so add `"swap_open_close": true` to that channel;
   - `state_file`: a persistent local path. Channels added later start from their `initial_next_counter` automatically.
3. Create the state once: `./nice-flor-bridge init config.json` (it refuses to overwrite an existing file).
4. Set `"enabled": true` and start the bridge (next step), then pair each virtual remote with its receiver (see below).
5. Run `BRIDGE_TOKEN=... HA_TOKEN=... ./nice-flor-bridge serve config.json`. `HA_TOKEN` is an HA long-lived token; `BRIDGE_TOKEN` is a long random secret. Keep the API on a private network.
6. Merge `homeassistant.example.yaml` into HA, put `nice_bridge_authorization: "Bearer <BRIDGE_TOKEN>"` in `secrets.yaml`, restart HA. The cover calls `POST /cover/<channel>/open|stop|close`.

### With Docker

Every push to `main` builds a multi-arch image (amd64 and arm64): `ghcr.io/danieles/nice-flor-bridge`. Use a dated tag from the [package page](https://github.com/DanieleS/nice-flor-bridge/pkgs/container/nice-flor-bridge), such as `2026.12.09-0ff5943`, not `main`, which moves.

The container runs as UID 10001 and by default executes `serve /config/config.json`. Point `state_file` at a mounted directory that UID can write, and listen on `0.0.0.0:8080` instead of the example's loopback address.

```sh
IMG=ghcr.io/danieles/nice-flor-bridge:2026.12.09-0ff5943
mkdir state && sudo chown 10001:10001 state      # config.json: "state_file": "/state/state.json"

# once: create the state
docker run --rm -v "$PWD/config.json:/config/config.json:ro" -v "$PWD/state:/state" $IMG init /config/config.json

docker run -d --name nice-flor-bridge --restart unless-stopped \
  -e BRIDGE_TOKEN=... -e HA_TOKEN=... \
  -v "$PWD/config.json:/config/config.json:ro" -v "$PWD/state:/state" \
  -p 127.0.0.1:8080:8080 $IMG

# later, to skip counters
docker exec nice-flor-bridge nice-flor-bridge advance /config/config.json living_room 200
```

## Pairing

The virtual remote has a new serial, so the receiver must learn it once. Most Nice receivers and motors can **copy from an already paired remote** without touching the control unit. Check your model's manual; the installer may have disabled this.

| Device | Copy procedure | Source |
|---|---|---|
| Era Mat tubular motors | hold NEW ■ 8 s → OLD ■ 3 pulses (0.5 s) → NEW ■ 1 pulse; 60 s per step; 3 movements = done, 6 = memory full | Era Mat manual, "Mode I" |
| TT control units (e.g. TT2N), Mode I | hold NEW ■ ≥ 5 s until a long flash → OLD ■ 3 slow presses (1 s on / 1 s off) → NEW ■ held until the first of 3 long flashes | TT2N manual, table A2 |
| OXI receiver | hold NEW ≥ 7 s → OLD 3 presses → NEW 1 press | OXI manual |
| FLOR-S remotes / FLOX2R | hold NEW ≥ 5 s → OLD 3 slow presses → NEW 1 press | Nice FLOR-S instructions |

Only the Era Mat row has been done with this bridge.

```sh
curl -X POST -H "Authorization: Bearer $BRIDGE_TOKEN" -H "X-Pairing-Confirm: long-press" \
  http://BRIDGE:8080/pair/living_room/stop
```

Procedure, with the bridge enabled (pairing is refused while disabled):

1. Put the shutter where the manual says (an Era Mat awning: around mid-travel) and stand near the receiver with the old remote.
2. Call `/pair/<channel>/stop`: the "hold NEW" step. It answers after ~10 s, when the transmission is over.
3. Press the old remote's ■ three times, slowly.
4. Call the normal command once: `POST /cover/<channel>/stop`, the "NEW 1 press" step. The motor confirms (Era Mat: 3 short movements).
5. Send a normal command and check the shutter moves.

Receivers that want the last press held until a confirmation flash (TT units) may need `/pair` in step 4 too; try the normal press first, it only costs a counter.

### How the long press is sent

"Hold the new remote's key for 8 seconds" is the hard part, and it took a day of wrong turns. What works is **one packet in the Broadlink's `b2` format that carries 10 frames and asks the Broadlink itself to repeat it**: the second byte of a `b2` packet is the number of extra copies the device transmits on its own. The bridge sends 10 frames × 8 copies on a single counter, ~8.7 s, whatever `format` is configured.

Measured on an RM4 Pro, firmware 62093, on 2026-12-09:

| What | Result |
|---|---|
| `b2` packet, repeat byte *n* | transmitted *n*+1 times, with ~30 ms of extra silence between copies. An Era Mat reads the whole thing as one held key. |
| `b2` packet of 10 frames (1,104 bytes of pulses) | transmitted |
| `b2` packet of 11 frames (1,214 bytes) or more | **acknowledged and silently not transmitted**, with or without repeats |
| `b1` packet (the RM4 Pro's own format, with the carrier in bytes 4–7) of 12 frames (1,328 bytes) | accepted (7 frames are verified on the air, 12 are not) |
| `b1` packet of 14 frames (1,548 bytes) | refused: `[Errno -7] Control key is expired` |
| `b1` packet, second byte changed from `c0` to `c5` | no repeat: that byte is not a repeat count in `b1` |
| several `b1` packets sent back to back over the network | read by the motor as separate presses, with any spacing: the joins carry 20–200 ms of jitter |
| one `b1` packet with the 12 frames spread over 5.9 s (0.44 s gaps) | not read as a held key either: the motor wants the frames close together |

Two details of the long press:

- Every frame is followed by a 24.6 ms gap, which is what a real Era MiniWay sends while held (normal commands keep the upstream encoder's 16.8 ms). The last frame of the packet has the same gap, so the copies join like the frames inside one.
- A real remote counts the repeat nibble 1…15, 0, 1… through the whole press. Here it runs 1…10 and starts over at every copy, because a full cycle of 16 frames doesn't fit in a packet. The Era Mat doesn't mind.

While it repeats a packet the Broadlink holds back its answer to the *next* command until the transmission is over, and HA gives up after 10 s. That is why `/pair` answers only when the long press has ended, and why the press isn't longer.

### Testing a long press without pairing anything

Two tricks that need no SDR, for anyone adapting this to another receiver or Broadlink.

**Is the packet on the air, and for how long?** Send the packet under test with a made-up serial (no receiver reacts), then any short command 0.3 s later, and time the answer to the second one. If the Broadlink is repeating, the second answer comes when the transmission ends; if it comes at once, the first packet was not transmitted. This is how the 10-frame limit was found: nothing else tells an accepted-and-dropped packet from a transmitted one.

**Does the receiver see one held key?** An Era Mat opens a programming menu when ■ is held ~5 s on a remote it already knows: 2 short movements, and it leaves the menu by itself after 60 s with 6 movements. So a long ■ sent with the serial and the next counter of a paired remote must produce the 2 movements, before the new serial is involved at all.

That needs the old remote's serial and counter. `remote.learn_command` with `command_type: rf` captures it (the code lands in HA's `.storage/broadlink_remote_<mac>_codes`), and the capture decodes with `tables.bin` to serial, counter, button and repeat nibble, the same for every frame. Three things cost hours here:

- **Learning wants the key held 10–15 s, then one short press.** The capture is of the *held* press; the short press that follows uses the next counter. A synthetic command on "captured + 1" is therefore a replay and the receiver drops it. Use at least +3.
- **Hold a key that does nothing.** ■ held 5 s opens the menu above; the closing arrow with the awning already closed is harmless.
- **Every synthetic command sent with the old remote's serial leaves the real remote one press behind.** It is ignored that many times, then works again.

With the old remote's serial and counter in hand, step 3 of the pairing can be sent through the Broadlink as well (three normal ■ commands 1.6 s apart), so nobody has to stand there with the remote. That is how the pairing above was actually done. The bridge doesn't do it for you, and shouldn't be left configured with a physical remote's serial.

### If it doesn't work

- **Wrong counter.** A code at or behind the receiver's counter is ignored without a sign. `advance` the channel and retry.
- **Wind or sun sensors** on the awning can block manual commands; so does a locked memory (Era Mat manual, "locking the memory").
- **Older RM Pro.** The `b2` limits were measured on an RM4 Pro only.
- **Other receivers.** If yours rejects the repeat nibble starting over, there is no known way around it on a Broadlink: a transmitter you control pulse by pulse (ESP32 + CC1101, Flipper Zero) can do the pairing once, and the Broadlink the daily commands.

On TT units use the ■ key for every step and an old remote memorised in Mode I; two short flashes followed by a long one mean memorisation is locked, six long flashes mean memory is full (30 remotes). If copying is disabled, fall back to the receiver key (OXI "Mode 1": hold key A until the LED lights, then the hold step) or the motor's power-cycle procedure from its manual.

## License

Copyright (C) 2026 Davide Specchia.

This program is free software: you can redistribute it and/or modify it under the terms of the GNU Affero General Public License as published by the Free Software Foundation, either version 3 of the License, or (at your option) any later version. It comes with no warranty. See [LICENSE](LICENSE).

The encoder and `tables.bin` derive from an MIT-licensed project and keep its copyright notice: see below and `LICENSE.upstream`.

## Attribution

Encoder and `tables.bin` adapted from [galerio/nice-flors-rolling-code-ha](https://github.com/galerio/nice-flors-rolling-code-ha), commit `6972246c93641c38d02996e2ffd3617e38b29b9b`, MIT license retained in `LICENSE.upstream`. Test vectors were generated by that upstream Python encoder. Independent implementation, not endorsed by Nice or the upstream authors.
