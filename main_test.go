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
	c := Config{Enabled: true, Listen: "127.0.0.1:0", State: filepath.Join(t.TempDir(), "state"), HAURL: ha.URL, Remote: "remote.test", Format: "b1", Repeats: 1, Identity: "test-identity-123456", BackupURL: "http://127.0.0.1:1", Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	bc := c
	bc.State = filepath.Join(t.TempDir(), "state")
	if e := createState(bc); e != nil {
		t.Fatal(e)
	}
	backup := httptest.NewServer(&backupHandler{c: bc, token: "backup"})
	defer backup.Close()
	c.BackupURL = backup.URL
	if e := validate(c); e != nil {
		t.Fatal(e)
	}
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	if createState(c) == nil {
		t.Fatal("init overwrote state")
	}
	s := &Service{c: c, token: "bridge", haToken: "hatoken", backupToken: "backup", client: ha.Client()}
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
	b, _ := os.ReadFile(c.State)
	var state counterState
	json.Unmarshal(b, &state)
	m := state.Counters
	if m["1"] != 30 {
		t.Fatal(string(b))
	}
	mu.Lock()
	fail = true
	mu.Unlock()
	if call("bridge") != 502 {
		t.Fatal("failure not reported")
	}
	b, _ = os.ReadFile(c.State)
	json.Unmarshal(b, &state)
	m = state.Counters
	if m["1"] != 31 {
		t.Fatal("failed send did not consume counter")
	}
	s.c.Enabled = false
	if call("bridge") != 503 {
		t.Fatal("disabled")
	}
	b, _ = os.ReadFile(c.State)
	json.Unmarshal(b, &state)
	m = state.Counters
	if m["1"] != 31 {
		t.Fatal("disabled consumed counter")
	}
}
func TestExhaustion(t *testing.T) {
	c := Config{Identity: "test-identity-123456", State: filepath.Join(t.TempDir(), "state"), Channels: map[string]Channel{"a": {Serial: 4, Next: 65535}}}
	bc := c
	bc.State = filepath.Join(t.TempDir(), "state")
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	if e := createState(bc); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(&backupHandler{c: bc, token: "secret"})
	defer server.Close()
	c.BackupURL = server.URL
	s := &Service{c: c, backupToken: "secret", client: server.Client()}
	for i := 0; i < 2; i++ {
		v, e := s.reserveDual(c.Channels["a"])
		if i == 0 && (e != nil || v != 65535) {
			t.Fatal(v, e)
		}
		if i == 1 && e == nil {
			t.Fatal("wrapped")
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
