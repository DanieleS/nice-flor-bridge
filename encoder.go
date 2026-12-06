package main

// Port of galerio/nice-flors-rolling-code-ha encode_command.py, MIT;
// see LICENSE.upstream and README for attribution.
import (
	"embed"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
)

//go:embed tables.bin
var assets embed.FS
var tables, _ = assets.ReadFile("tables.bin")

// pairingFrames is an experimental continuous press of ~9.7 s on one counter
// (repeat nibble cycling 1..15,0 like a held remote). Nice manuals ask to hold
// the new remote's key at least 7 s (OXI receivers) or 8 s (Era motors) in the
// "copy from a paired remote" procedure. Not verified on Broadlink hardware.
const pairingFrames = 96

func packet(serial uint32, counter uint16, button, repeats int, format string) (string, error) {
	if repeats < 1 || repeats > 15 {
		return "", fmt.Errorf("invalid encoding parameters")
	}
	return encodeFrames(serial, counter, button, repeats, format)
}

// encodeFrames permits only bounded packets; the repetition field is four bits.
func encodeFrames(serial uint32, counter uint16, button, repeats int, format string) (string, error) {
	if serial > 0xfffffff || (button != 1 && button != 2 && button != 4) || repeats < 1 || repeats > pairingFrames || (format != "b1" && format != "b2") || len(tables) != 131328 {
		return "", fmt.Errorf("invalid encoding parameters")
	}
	enc := uint64(binary.LittleEndian.Uint16(tables[int(counter)*2:]))
	ki := uint64(tables[131072+int(counter&255)]) ^ (enc & 255)
	s := uint64(serial)
	var data []byte
	add := func(us int) {
		ticks := int(math.RoundToEven(float64(us) * 269 / 8192))
		if ticks < 256 {
			data = append(data, byte(ticks))
		} else {
			data = append(data, 0, byte(ticks>>8), byte(ticks))
		}
	}
	for rep := 1; rep <= repeats; rep++ {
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
		if rep == repeats {
			add(45680)
		} else {
			add(16842)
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
	return "b64:" + base64.StdEncoding.EncodeToString(append(out, data...)), nil
}
