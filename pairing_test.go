package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Decode the on-wire pulse durations of a long press, independently of the
// encoder's word construction.
func checkLongPress(t *testing.T, code string, button int) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(code, "b64:"))
	if err != nil {
		t.Fatal(err)
	}
	// b2, with the Broadlink's own repeat count in the second byte.
	if raw[0] != 0xb2 || int(raw[1]) != holdCopies-1 || int(binary.LittleEndian.Uint16(raw[2:4])) != len(raw)-4 {
		t.Fatalf("header % x", raw[:4])
	}
	// The measured RM4 Pro limit for b2: 1104 bytes of pulses are transmitted,
	// 1214 are acknowledged and silently dropped.
	if len(raw)-4 > 1104 {
		t.Fatalf("%d bytes of pulses", len(raw)-4)
	}
	data := raw[4:]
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
	frame := 0
	var baseline uint64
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
		// 24606 µs, as a real MiniWay, after every frame: the last one too, so
		// that the copies the Broadlink makes join like the frames do.
		if gap := pulse(); gap != 808 {
			t.Fatalf("frame %d gap %d", frame, gap)
		}
		plain := word ^ 0xfffffffffffff
		if int(plain>>48) != button {
			t.Fatalf("button at frame %d", frame)
		}
		if repeat := int((plain>>44)&15) ^ button ^ 15; repeat != frame {
			t.Fatalf("frame %d repeat %d", frame, repeat)
		}
		masked := plain &^ (uint64(15) << 44)
		if frame == 1 {
			baseline = masked
		} else if baseline != masked {
			t.Fatalf("rolling data changed at frame %d", frame)
		}
	}
	if frame != holdFrames {
		t.Fatalf("%d frames", frame)
	}
}

func TestPairingPacket(t *testing.T) {
	for _, button := range []int{1, 2, 4} {
		code, d, e := holdPacket(0x1234567, 42, button)
		if e != nil {
			t.Fatal(e)
		}
		checkLongPress(t, code, button)
		// Era motors want 8 s; HA gives up on the next command after 10 s.
		if d < 8500*time.Millisecond || d > 9*time.Second {
			t.Fatalf("long press lasts %v", d)
		}
		// Same rolling code as a normal command on that counter: the first
		// frame differs only in the gap after it.
		short, err := packet(0x1234567, 42, button, 7, "b2")
		if err != nil {
			t.Fatal(err)
		}
		longRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(code, "b64:"))
		shortRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(short, "b64:"))
		if string(longRaw[4:4+107]) != string(shortRaw[4:4+107]) {
			t.Fatal("first frame differs from normal encoded counter")
		}
		if shortRaw[1] != 0 {
			t.Fatal("normal command asks the Broadlink to repeat")
		}
	}
	if _, _, e := encode(1, 1, 1, 7, frameGapUs, lastGapUs, "b1", 1); e == nil {
		t.Fatal("b1 has no repeat count")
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
	// The channel is configured as b1: the long press is b2 all the same.
	c := Config{Enabled: true, State: filepath.Join(t.TempDir(), "state"), HAURL: ha.URL, Remote: "remote.test", Format: "b1", Repeats: 7, Channels: map[string]Channel{"one": {Serial: 1, Next: 10}, "awning": {Serial: 2, Next: 1, Swap: true}}}
	if e := initState(c); e != nil {
		t.Fatal(e)
	}
	s := &Service{c: c, token: "bridge", haToken: "ha", client: ha.Client(), noWait: true}
	call := func(path, token, confirm string) int {
		r := httptest.NewRequest("POST", path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Pairing-Confirm", confirm)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if call("/pair/one/open", "bad", "long-press") != 401 || call("/pair/one/open", "bridge", "") != 400 || len(got) != 0 {
		t.Fatal("authorization/confirmation")
	}
	if call("/pair/one/open", "bridge", "long-press") != 200 {
		t.Fatal("pair request")
	}
	want, _, _ := holdPacket(1, 10, 1)
	if len(got) != 1 || got[0] != want {
		t.Fatalf("HA received %d packets, not the long press for counter 10", len(got))
	}
	fail = true
	got = nil
	if call("/pair/one/open", "bridge", "long-press") != 502 || len(got) != 1 {
		t.Fatal("failed request")
	}
	if m, e := readState(c.State); e != nil || m["1"] != 12 {
		t.Fatalf("counter state %+v %v", m, e)
	}

	// swap_open_close: open presses ▼ (4), close presses ▲ (1), stop stays ■.
	fail = false
	for i, v := range []struct {
		path   string
		button int
	}{{"/cover/awning/open", 4}, {"/cover/awning/close", 1}, {"/cover/awning/stop", 2}, {"/pair/awning/open", 4}} {
		got = nil
		if call(v.path, "bridge", "long-press") != 200 || len(got) != 1 {
			t.Fatal(v.path)
		}
		want, _ := packet(2, uint16(i+1), v.button, 7, "b1")
		if strings.HasPrefix(v.path, "/pair") {
			want, _, _ = holdPacket(2, uint16(i+1), v.button)
		}
		if got[0] != want {
			t.Fatalf("%s does not press key %d", v.path, v.button)
		}
	}
}
