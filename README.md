# Nice Flor-S bridge

Small Go service that lets Home Assistant drive Nice Flor-S (433.92 MHz rolling code) shutters through a Broadlink RF blaster:

HA template cover → authenticated HTTP request to the bridge → rolling-code packet → HA `remote.send_command` → Broadlink RM4 Pro / RM Pro.

HA owns the Broadlink integration; the bridge never talks to the Broadlink directly. **Experimental: not yet tested on real hardware.** There is no position feedback: a successful response only means HA accepted the service call. The example cover is optimistic.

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
   - `channels`: one entry per shutter, each with a **new, unique** random 28-bit decimal `serial` and `initial_next_counter` (start at 1 for a brand-new serial);
   - `state_file`: a persistent local path. Channels added later start from their `initial_next_counter` automatically.
3. Create the state once: `./nice-flor-bridge init config.json` (it refuses to overwrite an existing file).
4. Set `"enabled": true` and start the bridge (next step), then pair each virtual remote with its receiver (see below).
5. Run `BRIDGE_TOKEN=... HA_TOKEN=... ./nice-flor-bridge serve config.json`. `HA_TOKEN` is an HA long-lived token; `BRIDGE_TOKEN` is a long random secret. Keep the API on a private network.
6. Merge `homeassistant.example.yaml` into HA, put `nice_bridge_authorization: "Bearer <BRIDGE_TOKEN>"` in `secrets.yaml`, restart HA. The cover calls `POST /cover/<channel>/open|stop|close`.

## Pairing (experimental, untested on Broadlink)

The virtual remote has a new serial, so the receiver must learn it once. Most Nice receivers/motors support **copying from an already paired remote** without touching the control unit. Check your model's manual; the installer may have disabled this.

| Device | Copy procedure | Source |
|---|---|---|
| TT control units (e.g. TT2N), Mode I | hold NEW ■ ≥ 5 s until a long flash → OLD ■ 3 slow presses (1 s on / 1 s off) → NEW ■ held until the first of 3 long flashes | TT2N manual, table A2 |
| OXI receiver | hold NEW ≥ 7 s → OLD 3 presses → NEW 1 press | OXI manual |
| FLOR-S remotes / FLOX2R | hold NEW ≥ 5 s → OLD 3 slow presses → NEW 1 press | Nice FLOR-S instructions |
| Era Mat A tubular motor | hold NEW 8 s → OLD 3 pulses (0.5 s) → NEW 1 pulse, 60 s per step | Era Mat A manual |

The "hold NEW" step is the problem: a normal command is only 7 frames (~0.7 s), HA's `num_repeats` inserts gaps of ≥ 0.4 s that would look like separate presses, and **one Broadlink packet can't carry a long press**. Measured on an RM4 Pro (2026-12-09): 12 frames (1,328 bytes) are sent, 14 frames (1,548 bytes) are refused with `[Errno -7] Control key is expired`, and from ~70 frames HA times out after 10 s.

So the pairing endpoint sends **84 frames on a single counter (~9.1 s) as 7 packets of 12**, each started when the previous one's RF ends. The Broadlink acknowledges a packet in ~0.1 s, before it has finished transmitting, so they come out back to back. The repeat nibble keeps counting across packets like a held remote, and the gap between frames is 24.6 ms, as captured from a real Era MiniWay (normal commands keep the upstream 16.8 ms). Whether the joins between packets are short enough for a receiver to see one press is not verified without an SDR.

The encoder itself is verified: a real MiniWay's ■ learned by the Broadlink (`remote.learn_command`, `command_type: rf`) decodes with these tables to a consistent serial, counter and button across all its frames.

```sh
curl -X POST -H "Authorization: Bearer $BRIDGE_TOKEN" -H "X-Pairing-Confirm: long-press" \
  http://BRIDGE:8080/pair/living_room/stop
```

Procedure with the bridge enabled (`"enabled": true`; pairing is refused while disabled):

1. Stand near the receiver with the old remote. Call `/pair/<channel>/<button>` (the "hold NEW" step).
2. When it ends, press the old remote's same-function key 3 times slowly.
3. Call the normal command once: `POST /cover/<channel>/<button>` (the "NEW 1 press" step). Receivers that want this last press held until a confirmation flash (TT units) may need `/pair` here too; try the normal press first, it only costs a counter.
4. Send a couple of normal commands and check the shutter moves.

Prior art: Flipper Zero users report pairing an emulated Flor-S remote this way (hold ~5–7 s, old remote 3×, new 1×). Nobody has reported doing it through a Broadlink.

**Open risks — test before relying on it:**
- **Joins between packets.** Scheduling comes from the bridge through HA, so each join carries some jitter. If a receiver reads one as a release, the hold is too short.
- **Older RM Pro (`b2`).** The packet limit was measured on an RM4 Pro only.
- **Best check:** watch the transmission with an SDR (e.g. RTL-SDR + `rtl_433` or URH) and confirm one continuous ~9.1 s burst. Without an SDR, just try it: a failed attempt only costs a counter.

On TT units use the ■ (stop) key for every step and an old remote memorised in Mode I; two short flashes followed by a long one mean memorisation is locked, six long flashes mean memory is full (30 remotes). If copying is disabled or doesn't work, fall back to the receiver key (OXI "Mode 1": hold key A until the LED lights, then the hold step) or the motor's power-cycle procedure from its manual.

## Attribution

Encoder and `tables.bin` adapted from [galerio/nice-flors-rolling-code-ha](https://github.com/galerio/nice-flors-rolling-code-ha), commit `6972246c93641c38d02996e2ffd3617e38b29b9b`, MIT license retained in `LICENSE.upstream`. Test vectors were generated by that upstream Python encoder. Independent implementation, not endorsed by Nice or the upstream authors.
