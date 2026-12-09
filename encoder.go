package main

// Port of galerio/nice-flors-rolling-code-ha encode_command.py, MIT;
// see LICENSE.upstream and README for attribution.
import (
	"embed"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"time"
)

//go:embed tables.bin
var assets embed.FS
var tables, _ = assets.ReadFile("tables.bin")

const (
	// pairingFrames is a continuous press of ~9.1 s on one counter (repeat nibble
	// cycling 1..15,0 like a held remote). Nice manuals ask to hold the new
	// remote's key at least 5 s (TT units), 7 s (OXI) or 8 s (Era motors) in the
	// "copy from a paired remote" procedure.
	pairingFrames = 84
	// packetFrames is the most frames one Broadlink packet can carry. Measured on
	// an RM4 Pro: 12 frames (1328 bytes) are sent, 14 (1548 bytes) are refused
	// with "[Errno -7] Control key is expired", and ~70 or more time out in HA.
	// So a long press goes out as several packets sent back to back.
	packetFrames = 12
	// Gap after each frame. frameGapUs is the upstream encoder's; heldGapUs is
	// what a real Era MiniWay sends while held, captured through the Broadlink.
	// Normal commands keep the upstream value (its test vectors pin it); the
	// long press imitates the real remote.
	frameGapUs = 16842
	heldGapUs  = 24606
	lastGapUs  = 45680
)

func packet(serial uint32, counter uint16, button, repeats int, format string) (string, error) {
	if repeats < 1 || repeats > 15 {
		return "", fmt.Errorf("invalid encoding parameters")
	}
	return encodeFrames(serial, counter, button, repeats, format)
}

// encodeFrames encodes a whole press of `repeats` frames as one packet.
func encodeFrames(serial uint32, counter uint16, button, repeats int, format string) (string, error) {
	code, _, e := encodeRange(serial, counter, button, 1, repeats, repeats, frameGapUs, format)
	return code, e
}

// holdPackets encodes a long press (pairingFrames frames, one counter) as
// packets of at most packetFrames frames. The repeat nibble keeps counting
// across packets and only the very last frame carries the long trailer, so
// sent back to back they read as one held key. Each packet comes with its RF
// duration, which is when the next one should start.
func holdPackets(serial uint32, counter uint16, button int, format string) ([]string, []time.Duration, error) {
	var codes []string
	var durs []time.Duration
	for from := 1; from <= pairingFrames; from += packetFrames {
		to := min(from+packetFrames-1, pairingFrames)
		code, d, e := encodeRange(serial, counter, button, from, to, pairingFrames, heldGapUs, format)
		if e != nil {
			return nil, nil, e
		}
		codes = append(codes, code)
		durs = append(durs, d)
	}
	return codes, durs, nil
}

// encodeRange encodes frames from..to of a press `total` frames long, with
// gapUs after every frame but the last of the press. It also returns the
// packet's RF duration. The repetition field is four bits and wraps.
func encodeRange(serial uint32, counter uint16, button, from, to, total, gapUs int, format string) (string, time.Duration, error) {
	if serial > 0xfffffff || (button != 1 && button != 2 && button != 4) || from < 1 || to < from || to > total || total > pairingFrames || (format != "b1" && format != "b2") || len(tables) != 131328 {
		return "", 0, fmt.Errorf("invalid encoding parameters")
	}
	enc := uint64(binary.LittleEndian.Uint16(tables[int(counter)*2:]))
	ki := uint64(tables[131072+int(counter&255)]) ^ (enc & 255)
	s := uint64(serial)
	var data []byte
	sum := 0
	add := func(us int) {
		ticks := int(math.RoundToEven(float64(us) * 269 / 8192))
		sum += ticks
		if ticks < 256 {
			data = append(data, byte(ticks))
		} else {
			data = append(data, 0, byte(ticks>>8), byte(ticks))
		}
	}
	for rep := from; rep <= to; rep++ {
		word := (uint64(button)<<48 | (uint64((rep&15)^button^15)<<4|((s>>24)^ki)&15)<<40 | enc<<24 | (((s>>16)&255)^ki)<<16 | (((s>>8)&255)^ki)<<8 | ((s & 255) ^ ki)) ^ 0xfffffffffffff
		add(1492)
		add(1492)
		for bit := 51; bit >= 0; bit-- {
			if word&(uint64(1)<<bit) != 0 {
				add(487)
				add(1035)
			} else {
				add(1035)
				add(487)
			}
		}
		add(1492)
		if rep == total {
			add(lastGapUs)
		} else {
			add(gapUs)
		}
	}
	var out []byte
	if format == "b1" {
		out = []byte{0xb1, 0xc0, 0, 0, 0, 0, 0, 0}
		binary.LittleEndian.PutUint16(out[2:], uint16(len(data)+4))
		binary.LittleEndian.PutUint32(out[4:], 433920)
	} else {
		out = []byte{0xb2, 0, 0, 0}
		binary.LittleEndian.PutUint16(out[2:], uint16(len(data)))
	}
	// Broadlink ticks are 8192/269 µs.
	d := time.Duration(sum) * 8192 * time.Microsecond / 269
	return "b64:" + base64.StdEncoding.EncodeToString(append(out, data...)), d, nil
}
