package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// Decode the on-wire pulse durations independently of the encoder's word construction.
func checkLongPacket(t *testing.T, code, format string, button int) {
	t.Helper()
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
	if len(raw) != header+7040 {
		t.Fatalf("packet bytes %d", len(raw))
	}
	data := raw[header:]
	pos, ticks := 0, 0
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
		ticks += n
		return n
	}
	var baseline uint64
	for frame := 1; frame <= 64; frame++ {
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
		gap := pulse()
		if (frame < 64 && gap != 553) || (frame == 64 && gap != 1500) {
			t.Fatalf("gap %d", gap)
		}
		plain := word ^ 0xfffffffffffff
		if int(plain>>48) != button {
			t.Fatalf("button at frame %d", frame)
		}
		repeat := int((plain>>44)&15) ^ button ^ 15
		if repeat != frame%16 {
			t.Fatalf("frame %d repeat %d", frame, repeat)
		}
		masked := plain &^ (uint64(15) << 44)
		if frame == 1 {
			baseline = masked
		} else if baseline != masked {
			t.Fatalf("rolling data changed at frame %d", frame)
		}
	}
	if pos != len(data) || ticks != 212147 {
		t.Fatalf("pos=%d ticks=%d", pos, ticks)
	}
}

func TestPairingPacket(t *testing.T) {
	for _, format := range []string{"b1", "b2"} {
		for _, button := range []int{1, 2, 4} {
			p, e := encodeFrames(0x1234567, 42, button, pairingFrames, format)
			if e != nil {
				t.Fatal(e)
			}
			checkLongPacket(t, p, format, button)
			short, err := packet(0x1234567, 42, button, 7, format)
			if err != nil {
				t.Fatal(err)
			}
			longRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(p, "b64:"))
			shortRaw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(short, "b64:"))
			header := 4
			if format == "b1" {
				header = 8
			}
			if string(longRaw[header:header+110]) != string(shortRaw[header:header+110]) {
				t.Fatal("first frame differs from normal encoded counter")
			}
		}
	}
	if _, e := encodeFrames(1, 1, 1, 65, "b1"); e == nil {
		t.Fatal("unbounded")
	}
	if _, e := packet(1, 1, 1, 16, "b1"); e == nil {
		t.Fatal("ordinary packet extended")
	}
}

func TestPairingService(t *testing.T) {
	calls := 0
	fail := false
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var b struct {
			Command string `json:"command"`
			Num     int    `json:"num_repeats"`
			Entity  string `json:"entity_id"`
		}
		if r.Header.Get("Authorization") != "Bearer ha" || json.NewDecoder(r.Body).Decode(&b) != nil || b.Num != 1 || b.Entity != "remote.test" {
			t.Error("bad HA request")
		}
		checkLongPacket(t, b.Command, "b1", 1)
		if fail {
			w.WriteHeader(500)
		}
	}))
	defer ha.Close()
	c := Config{Enabled: true, State: filepath.Join(t.TempDir(), "state"), HAURL: ha.URL, Remote: "remote.test", Format: "b1", Repeats: 7, Identity: "test-identity-123456", Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	bc := c
	bc.State = filepath.Join(t.TempDir(), "state")
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	if e := createState(bc); e != nil {
		t.Fatal(e)
	}
	backup := httptest.NewServer(&backupHandler{c: bc, token: "backup"})
	defer backup.Close()
	c.BackupURL = backup.URL
	s := &Service{c: c, token: "bridge", haToken: "ha", backupToken: "backup", client: ha.Client()}
	call := func(token, confirm string) int {
		r := httptest.NewRequest("POST", "/pair/one/open", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Pairing-Confirm", confirm)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if call("bad", "long-press") != 401 || call("bridge", "") != 400 || calls != 0 {
		t.Fatal("authorization/confirmation")
	}
	if call("bridge", "long-press") != 200 || calls != 1 {
		t.Fatal("pair request")
	}
	fail = true
	if call("bridge", "long-press") != 502 || calls != 2 {
		t.Fatal("failed request")
	}
	for _, cfg := range []Config{c, bc} {
		state, e := readState(cfg)
		if e != nil || state.Counters["1"] != 12 {
			t.Fatalf("counter state %+v %v", state, e)
		}
	}
}
