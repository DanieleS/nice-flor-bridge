package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDualRecoveryAndFailures(t *testing.T) {
	c := Config{Identity: "unique-identity-1234", State: filepath.Join(t.TempDir(), "state"), Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	remote := c
	remote.State = filepath.Join(t.TempDir(), "state")
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	if e := createState(remote); e != nil {
		t.Fatal(e)
	}
	h := &backupHandler{c: remote, token: "secret"}
	server := httptest.NewServer(h)
	defer server.Close()
	c.BackupURL = server.URL
	s := &Service{c: c, backupToken: "secret", client: &http.Client{Timeout: time.Second}}
	oldLocal, _ := os.ReadFile(c.State)
	oldRemote, _ := os.ReadFile(remote.State)
	if v, e := s.reserveDual(c.Channels["one"]); e != nil || v != 10 {
		t.Fatal(v, e)
	}
	// Crash after remote commits but before local write, e.g. lost response.
	if e := os.WriteFile(c.State, oldLocal, 0600); e != nil {
		t.Fatal(e)
	}
	if v, e := s.reserveDual(c.Channels["one"]); e != nil || v != 11 {
		t.Fatal(v, e)
	}
	// A stale remote alone is repaired from the local maximum.
	if e := os.WriteFile(remote.State, oldRemote, 0600); e != nil {
		t.Fatal(e)
	}
	if v, e := s.reserveDual(c.Channels["one"]); e != nil || v != 12 {
		t.Fatal(v, e)
	}
	for _, path := range []string{c.State, remote.State} {
		b, e := os.ReadFile(path)
		if e != nil {
			t.Fatal(e)
		}
		var st counterState
		if json.Unmarshal(b, &st) != nil || st.Counters["1"] != 13 {
			t.Fatal(string(b))
		}
	}
	// Missing and foreign states are never initialized or transmitted through.
	os.Remove(remote.State)
	if _, e := s.reserveDual(c.Channels["one"]); e == nil {
		t.Fatal("missing remote accepted")
	}
	foreign := initialState(remote)
	foreign.Identity = "different-identity"
	if e := writeState(remote.State, foreign); e != nil {
		t.Fatal(e)
	}
	if _, e := s.reserveDual(c.Channels["one"]); e == nil {
		t.Fatal("foreign state accepted")
	}
	os.Remove(c.State)
	if _, e := s.reserveDual(c.Channels["one"]); e == nil {
		t.Fatal("missing local accepted")
	}
}
func TestBackupAuthMonotonicAndAmbiguousTimeout(t *testing.T) {
	c := Config{Identity: "unique-identity-1234", State: filepath.Join(t.TempDir(), "state"), Channels: map[string]Channel{"one": {Serial: 1, Next: 10}}}
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	h := &backupHandler{c: c, token: "secret"}
	r := httptest.NewRequest("GET", "/v1/state", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	advanced := initialState(c)
	advanced.Counters["1"] = 30
	b, _ := json.Marshal(advanced)
	r = httptest.NewRequest("PUT", "/v1/state", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	lower := initialState(c)
	b, _ = json.Marshal(lower)
	r = httptest.NewRequest("PUT", "/v1/state", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer secret")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var got counterState
	json.Unmarshal(w.Body.Bytes(), &got)
	if got.Counters["1"] != 30 {
		t.Fatal(got)
	}
	// Commit then lose the response, as in a timeout; no local transmission can follow.
	local := c
	local.State = filepath.Join(t.TempDir(), "state")
	if e := createState(local); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			h.ServeHTTP(httptest.NewRecorder(), r)
			time.Sleep(80 * time.Millisecond)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	local.BackupURL = server.URL
	s := &Service{c: local, backupToken: "secret", client: &http.Client{Timeout: 20 * time.Millisecond}}
	if _, e := s.reserveDual(local.Channels["one"]); e == nil {
		t.Fatal("timeout accepted")
	}
	st, _ := readState(c)
	if st.Counters["1"] != 31 {
		t.Fatal(st)
	}
	st, _ = readState(local)
	if st.Counters["1"] != 10 {
		t.Fatal(st)
	}
	server.Close()
	server = httptest.NewServer(h)
	defer server.Close()
	s.c.BackupURL = server.URL
	s.client = &http.Client{Timeout: time.Second}
	if v, e := s.reserveDual(local.Channels["one"]); e != nil || v != 31 {
		t.Fatal(v, e)
	}
}
