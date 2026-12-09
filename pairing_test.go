package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// Decode the on-wire pulse durations of a long press split into packets,
// independently of the encoder's word construction.
func checkLongPress(t *testing.T, codes []string, format string, button int) {
	t.Helper()
	if len(codes) != (pairingFrames+packetFrames-1)/packetFrames {
		t.Fatalf("%d packets", len(codes))
	}
	frame := 0
	var baseline uint64
	for i, code := range codes {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(code, "b64:"))
		if err != nil {
			t.Fatal(err)
		}
		header := 4
		if format == "b1" {
			header = 8
			if raw[0] != 0xb1 || int(binary.LittleEndian.Uint16(raw[2:4])) != len(raw)-4 {
				t.Fatal("b1 header")
			}
		} else if raw[0] != 0xb2 || int(binary.LittleEndian.Uint16(raw[2:4])) != len(raw)-4 {
			t.Fatal("b2 header")
		}
		// The measured RM4 Pro limit: 1328 bytes go out, 1548 are refused.
		if len(raw) > 1328 {
			t.Fatalf("packet %d is %d bytes", i, len(raw))
		}
		data := raw[header:]
		pos := 0
		pulse := func() int {
			if pos >= len(data) {
				t.Fatal("truncated pulse")
			}
			n := int(data[pos])
			pos++
			if n == 0 {
				if pos+2 > len(data) {
					t.Fatal("truncated extended pulse")
				}
				n = int(binary.BigEndian.Uint16(data[pos:]))
				pos += 2
			}
			return n
		}
		for pos < len(data) {
			frame++
			if pulse() != 49 || pulse() != 49 {
				t.Fatal("preamble")
			}
			var word uint64
			for bit := 0; bit < 52; bit++ {
				a, b := pulse(), pulse()
				word <<= 1
				if a == 16 && b == 34 {
					word |= 1
				} else if a != 34 || b != 16 {
					t.Fatalf("bad pulse pair %d %d", a, b)
				}
			}
			if pulse() != 49 {
				t.Fatal("trailer")
			}
			// 24606 µs (real MiniWay) between frames, 45680 µs after the last.
			gap := pulse()
			if (frame < pairingFrames && gap != 808) || (frame == pairingFrames && gap != 1500) {
				t.Fatalf("frame %d gap %d", frame, gap)
			}
			plain := word ^ 0xfffffffffffff
			if int(plain>>48) != button {
				t.Fatalf("button at frame %d", frame)
			}
			if repeat := int((plain>>44)&15) ^ button ^ 15; repeat != frame%16 {
				t.Fatalf("frame %d repeat %d", frame, repeat)
			}
			masked := plain &^ (uint64(15) << 44)
			if frame == 1 {
				baseline = masked
			} else if baseline != masked {
				t.Fatalf("rolling data changed at frame %d", frame)
			}
		}
	}
	if frame != pairingFrames {
		t.Fatalf("%d frames", frame)
	}
}

func TestPairingPacket(t *testing.T) {
	for _, format := range []string{"b1", "b2"} {
		for _, button := range []int{1, 2, 4} {
			codes, durs, e := holdPackets(0x1234567, 42, button, format)
			if e != nil {
				t.Fatal(e)
			}
			checkLongPress(t, codes, format, button)
			var total time.Duration
			for _, d := range durs {
				total += d
			}
			if total < 9*time.Second || total > 9200*time.Millisecond {
				t.Fatalf("long press lasts %v", total)
			}
			// Same rolling code as a normal command on that counter: the first
			// frame differs only in the gap after it.
			short, err := packet(0x1234567, 42, button, 7, format)
			if err != nil {
				t.Fatal(err)
			}
			longRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(codes[0], "b64:"))
			shortRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(short, "b64:"))
			header := 4
			if format == "b1" {
				header = 8
			}
			if string(longRaw[header:header+107]) != string(shortRaw[header:header+107]) {
				t.Fatal("first frame differs from normal encoded counter")
			}
		}
	}
	if _, _, e := encodeRange(1, 1, 1, 1, 1, pairingFrames+1, heldGapUs, "b1"); e == nil {
		t.Fatal("unbounded")
	}
	if _, e := packet(1, 1, 1, 16, "b1"); e == nil {
		t.Fatal("ordinary packet extended")
	}
}

func TestPairingService(t *testing.T) {
	var mu sync.Mutex
	var got []string
	fail := false
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Command string `json:"command"`
			Num     int    `json:"num_repeats"`
			Entity  string `json:"entity_id"`
		}
		if r.Header.Get("Authorization") != "Bearer ha" || json.NewDecoder(r.Body).Decode(&b) != nil || b.Num != 1 || b.Entity != "remote.test" {
			t.Error("bad HA request")
		}
		mu.Lock()
		got = append(got, b.Command)
		failing := fail
		mu.Unlock()
		if failing {
			w.WriteHeader(500)
		}
	}))
	defer ha.Close()
	c := Config{Enabled: true, State: filepath.Join(t.TempDir(), "state"), HAURL: ha.URL, Remote: "remote.test", Format: "b1", Repeats: 7, Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	if e := initState(c); e != nil {
		t.Fatal(e)
	}
	s := &Service{c: c, token: "bridge", haToken: "ha", client: ha.Client(), noSpacing: true}
	call := func(token, confirm string) int {
		r := httptest.NewRequest("POST", "/pair/one/open", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Pairing-Confirm", confirm)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if call("bad", "long-press") != 401 || call("bridge", "") != 400 || len(got) != 0 {
		t.Fatal("authorization/confirmation")
	}
	if call("bridge", "long-press") != 200 {
		t.Fatal("pair request")
	}
	// Without spacing the packets reach HA in any order: compare as a set with
	// the long press for counter 10, whose structure TestPairingPacket checks.
	want, _, _ := holdPackets(1, 10, 1, "b1")
	checkLongPress(t, want, "b1", 1)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("HA received %d packets, not the long press for counter 10", len(got))
	}
	fail = true
	got = nil
	if call("bridge", "long-press") != 502 || len(got) != len(want) {
		t.Fatal("failed request")
	}
	if m, e := readState(c.State); e != nil || m["1"] != 12 {
		t.Fatalf("counter state %+v %v", m, e)
	}
}
