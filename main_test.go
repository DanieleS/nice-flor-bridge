package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestUpstreamHashes(t *testing.T) {
	vectors := []struct {
		serial          uint32
		counter         uint16
		button, repeats int
		format, hash    string
	}{
		{0x1234567, 0, 1, 7, "b1", "707cb8a0e285e271c4d7b89eac6ecbb219e98f8680a12404abf4f3e409c8b363"},
		{0x1234568, 42, 2, 7, "b1", "4103520852d16c74713c3c3832d18aa6c67237a81a6da47b99562681cf789464"},
		{0xabcdef1, 65535, 4, 7, "b1", "9a3bf7a1def631227693e164363744f8befd888053fdf23b8cea91c1d6d26fb5"},
		{0x1234569, 777, 4, 6, "b2", "8ab79dd6ad147ca05fb008f898ebe3f4acea61be9c09b9a2007554dc4cdaa071"},
	}
	for _, v := range vectors {
		p, e := packet(v.serial, v.counter, v.button, v.repeats, v.format)
		if e != nil {
			t.Fatal(e)
		}
		if fmt.Sprintf("%x", sha256.Sum256([]byte(p))) != v.hash {
			t.Fatalf("vector mismatch: %+v", v)
		}
	}
}
func TestUpstreamVector(t *testing.T) {
	got, e := packet(0x1234567, 42, 1, 1, "b1")
	if e != nil {
		t.Fatal(e)
	}
	want := "b64:scByAACfBgAxMRAiECIQIiIQIhAiECIQIhAiEBAiECIiEBAiECIQIiIQECIiEBAiIhAQIhAiIhAQIiIQECIiEBAiIhAQIhAiECIiEBAiIhAiECIQIhAiEBAiIhAiEBAiIhAiECIQECIQIiIQIhAiECIQMQAF3A=="
	if got != want {
		t.Fatalf("vector mismatch: %s", got)
	}
}
func TestService(t *testing.T) {
	var mu sync.Mutex
	codes := map[string]bool{}
	fail := false
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/services/remote/send_command" || r.Header.Get("Authorization") != "Bearer hatoken" {
			t.Error("bad HA request")
		}
		var b struct {
			Command string `json:"command"`
			Num     int    `json:"num_repeats"`
		}
		if json.NewDecoder(r.Body).Decode(&b) != nil || b.Num != 1 {
			t.Error("bad HA body")
		}
		mu.Lock()
		defer mu.Unlock()
		if codes[b.Command] {
			t.Error("duplicate code")
		}
		codes[b.Command] = true
		if fail {
			w.WriteHeader(500)
		}
	}))
	defer ha.Close()
	c := Config{Enabled: true, Listen: "127.0.0.1:0", State: filepath.Join(t.TempDir(), "state"), HAURL: ha.URL, Remote: "remote.test", Format: "b1", Repeats: 1, Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	if e := validate(c); e != nil {
		t.Fatal(e)
	}
	if e := initState(c); e != nil {
		t.Fatal(e)
	}
	if initState(c) == nil {
		t.Fatal("init overwrote state")
	}
	s := &Service{c: c, token: "bridge", haToken: "hatoken", client: ha.Client()}
	call := func(token string) int {
		r := httptest.NewRequest("POST", "/cover/one/open", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if call("wrong") != 401 {
		t.Fatal("auth")
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if call("bridge") != 200 {
				t.Error("request failed")
			}
		}()
	}
	wg.Wait()
	if len(codes) != 20 {
		t.Fatal(len(codes))
	}
	if m, _ := readState(c.State); m["1"] != 30 {
		t.Fatal(m)
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if call("bridge") != 502 {
		t.Fatal("failure not reported")
	}
	if m, _ := readState(c.State); m["1"] != 31 {
		t.Fatal("failed send did not consume counter")
	}
	s.c.Enabled = false
	if call("bridge") != 503 {
		t.Fatal("disabled")
	}
	if m, _ := readState(c.State); m["1"] != 31 {
		t.Fatal("disabled consumed counter")
	}
}
func TestExhaustion(t *testing.T) {
	c := Config{State: filepath.Join(t.TempDir(), "state"), Channels: map[string]Channel{"a": {Serial: 4, Next: 65535}}}
	if e := initState(c); e != nil {
		t.Fatal(e)
	}
	if v, e := reserve(c, c.Channels["a"]); e != nil || v != 65535 {
		t.Fatal(v, e)
	}
	if _, e := reserve(c, c.Channels["a"]); e == nil {
		t.Fatal("wrapped")
	}
}
func TestStateRecovery(t *testing.T) {
	dir := t.TempDir()
	c := Config{State: filepath.Join(dir, "state"), Channels: map[string]Channel{"a": {Serial: 4, Next: 100}}}
	if _, e := reserve(c, c.Channels["a"]); e == nil {
		t.Fatal("missing state file must fail, not restart from initial counters")
	}
	if e := initState(c); e != nil {
		t.Fatal(e)
	}
	if v, e := advance(c, "a", 50); e != nil || v != 150 {
		t.Fatal(v, e)
	}
	if v, e := reserve(c, c.Channels["a"]); e != nil || v != 150 {
		t.Fatal(v, e)
	}
	if v, e := advance(c, "a", 65535); e != nil || v != exhausted {
		t.Fatal("advance must saturate", v, e)
	}
	if _, e := advance(c, "missing", 1); e == nil {
		t.Fatal("unknown channel")
	}
	// A channel added later starts at its configured counter; others are kept.
	c.Channels["b"] = Channel{Serial: 5, Next: 7}
	if v, e := reserve(c, c.Channels["b"]); e != nil || v != 7 {
		t.Fatal(v, e)
	}
	if m, _ := readState(c.State); m["4"] != exhausted || m["5"] != 8 {
		t.Fatal(m)
	}
	for _, bad := range []string{`{"4":null}`, `{"4":65537}`, `{"x":1}`, `null`, `[]`, `{"4":-1}`} {
		if e := os.WriteFile(c.State, []byte(bad), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := reserve(c, c.Channels["a"]); e == nil {
			t.Fatalf("accepted corrupt state %s", bad)
		}
	}
}
func TestInvalid(t *testing.T) {
	for _, c := range []Config{{}, {Listen: "x", State: "x", HAURL: "http://localhost", Remote: "remote.x", Format: "b1", Repeats: 7, Channels: map[string]Channel{"a": {Serial: 1}, "b": {Serial: 1}}}} {
		if validate(c) == nil {
			t.Fatal(fmt.Sprint(c))
		}
	}
}
