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
	// A long press is ONE Broadlink packet of holdFrames frames in the b2 format,
	// whose second byte tells the Broadlink to transmit holdCopies-1 extra
	// copies by itself. Measured on an RM4 Pro (firmware 62093, 2026-12-09):
	//   - the copies follow each other with ~30 ms of extra silence, and a Nice
	//     Era Mat motor reads the whole thing as one held key;
	//   - a b2 packet of 10 frames (1104 bytes) is transmitted, one of 11 frames
	//     (1214 bytes) is acknowledged and silently NOT transmitted;
	//   - packets sent one after the other over the network do not work: the
	//     joins carry 20-200 ms of jitter and the motor reads them as releases.
	// 8 copies of 10 frames last ~8.7 s. Nice manuals ask to hold the new
	// remote's key at least 5 s (TT units), 7 s (OXI) or 8 s (Era motors).
	holdFrames = 10
	holdCopies = 8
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
	code, _, e := encode(serial, counter, button, repeats, frameGapUs, lastGapUs, format, 0)
	return code, e
}

// holdPacket encodes a long press on one counter and returns how long the
// Broadlink transmits it. Always b2: the RM4 Pro's own b1 format has no repeat
// count (its second byte is a fixed 0xc0), and the RM4 Pro accepts b2 too.
// Every frame, the last included, is followed by the held-key gap, so that the
// copies join like the frames inside one.
//
// The repeat nibble runs 1..holdFrames and starts over at every copy, while a
// real remote counts 1..15,0 through the whole press. The Era Mat does not
// mind; a full cycle (16 frames) would not fit in one packet anyway.
func holdPacket(serial uint32, counter uint16, button int) (string, time.Duration, error) {
	code, d, e := encode(serial, counter, button, holdFrames, heldGapUs, heldGapUs, "b2", holdCopies-1)
	return code, d * holdCopies, e
}

// encode builds one packet of `frames` frames on one counter, with gapUs
// after each frame and endUs after the last, and returns the RF duration of
// one copy. extra is the Broadlink repeat count (b2 only): how many more times
// the device transmits the packet on its own.
func encode(serial uint32, counter uint16, button, frames, gapUs, endUs int, format string, extra int) (string, time.Duration, error) {
	if serial > 0xfffffff || (button != 1 && button != 2 && button != 4) || frames < 1 || frames > 15 || extra < 0 || extra > 255 || (format != "b1" && format != "b2") || (format == "b1" && extra != 0) || len(tables) != 131328 {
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
	for rep := 1; rep <= frames; rep++ {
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
		if rep == frames {
			add(endUs)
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
		out = []byte{0xb2, byte(extra), 0, 0}
		binary.LittleEndian.PutUint16(out[2:], uint16(len(data)))
	}
	// Broadlink ticks are 8192/269 µs.
	d := time.Duration(sum) * 8192 * time.Microsecond / 269
	return "b64:" + base64.StdEncoding.EncodeToString(append(out, data...)), d, nil
}
