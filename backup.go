package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

// Values are the next unused counter, including 65536 as the exhausted sentinel.
type counterState struct {
	Identity string            `json:"identity"`
	Counters map[string]uint32 `json:"counters"`
}

// UnmarshalJSON rejects null values: decoding null into uint32 otherwise silently
// yields zero and could turn corruption into counter reuse.
func (s *counterState) UnmarshalJSON(data []byte) error {
	var wire struct {
		Identity *string            `json:"identity"`
		Counters map[string]*uint32 `json:"counters"`
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&wire); err != nil {
		return err
	}
	if wire.Identity == nil || wire.Counters == nil {
		return errors.New("missing state fields")
	}
	s.Identity = *wire.Identity
	s.Counters = make(map[string]uint32, len(wire.Counters))
	for k, v := range wire.Counters {
		if v == nil {
			return errors.New("null counter")
		}
		s.Counters[k] = *v
	}
	return nil
}

func initialState(c Config) counterState {
	s := counterState{Identity: c.Identity, Counters: map[string]uint32{}}
	for _, ch := range c.Channels {
		s.Counters[fmt.Sprint(ch.Serial)] = ch.Next
	}
	return s
}
func checkState(s counterState, c Config) error {
	if s.Identity != c.Identity || s.Identity == "" || len(s.Counters) != len(c.Channels) {
		return errors.New("state identity or channel set mismatch")
	}
	for _, ch := range c.Channels {
		v, ok := s.Counters[fmt.Sprint(ch.Serial)]
		if !ok || v > 65536 {
			return errors.New("missing or invalid counter")
		}
	}
	return nil
}
func readState(c Config) (counterState, error) {
	var s counterState
	b, e := os.ReadFile(c.State)
	if e != nil {
		return s, e
	}
	if e = json.Unmarshal(b, &s); e != nil {
		return s, e
	}
	return s, checkState(s, c)
}
func createState(c Config) error {
	l, e := lock(c.State)
	if e != nil {
		return e
	}
	defer unlock(l)
	b, e := json.Marshal(initialState(c))
	if e != nil {
		return e
	}
	f, e := os.OpenFile(c.State, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e == nil {
		e = syncDir(c.State)
	}
	return e
}
func writeState(path string, s counterState) error {
	b, e := json.Marshal(s)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".counter-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	if ce := f.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	if e = os.Rename(tmp, path); e != nil {
		return e
	}
	return syncDir(path)
}
func mergeMax(a, b counterState) counterState {
	for k, v := range b.Counters {
		if v > a.Counters[k] {
			a.Counters[k] = v
		}
	}
	return a
}

type backupHandler struct {
	c     Config
	token string
}

func (h *backupHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	expected := sha256.Sum256([]byte("Bearer " + h.token))
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if h.token == "" || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	if r.URL.Path != "/v1/state" {
		http.NotFound(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "PUT" {
		http.Error(w, "method not allowed", 405)
		return
	}
	l, e := lock(h.c.State)
	if e != nil {
		http.Error(w, "state unavailable", 500)
		return
	}
	defer unlock(l)
	state, e := readState(h.c)
	if e != nil {
		http.Error(w, "state unavailable", 500)
		return
	}
	if r.Method == "PUT" {
		var proposed counterState
		dec := json.NewDecoder(io.LimitReader(r.Body, 65537))
		dec.DisallowUnknownFields()
		e = dec.Decode(&proposed)
		if e == nil {
			var extra any
			if dec.Decode(&extra) != io.EOF {
				e = errors.New("trailing data")
			}
		}
		if e != nil || checkState(proposed, h.c) != nil {
			http.Error(w, "invalid state", 400)
			return
		}
		state = mergeMax(state, proposed)
		if e = writeState(h.c.State, state); e != nil {
			http.Error(w, "state unavailable", 500)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(state)
}
func (s *Service) backup(method string, state counterState) (counterState, error) {
	var out counterState
	var body io.Reader
	if method == "PUT" {
		b, e := json.Marshal(state)
		if e != nil {
			return out, e
		}
		body = bytes.NewReader(b)
	}
	req, e := http.NewRequest(method, s.c.BackupURL+"/v1/state", body)
	if e != nil {
		return out, e
	}
	req.Header.Set("Authorization", "Bearer "+s.backupToken)
	req.Header.Set("Content-Type", "application/json")
	resp, e := s.client.Do(req)
	if e != nil {
		return out, e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return out, fmt.Errorf("backup status %d", resp.StatusCode)
	}
	d := json.NewDecoder(io.LimitReader(resp.Body, 65537))
	d.DisallowUnknownFields()
	if e = d.Decode(&out); e != nil {
		return out, e
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return out, errors.New("invalid backup response")
	}
	return out, checkState(out, s.c)
}
func (s *Service) reserveDual(ch Channel) (uint16, error) {
	if s.backupToken == "" {
		return 0, errors.New("backup token missing")
	}
	local, e := readState(s.c)
	if e != nil {
		return 0, e
	}
	remote, e := s.backup("GET", counterState{})
	if e != nil {
		return 0, e
	}
	local = mergeMax(local, remote)
	key := fmt.Sprint(ch.Serial)
	v := local.Counters[key]
	if v > 65535 {
		return 0, errors.New("counter exhausted")
	}
	local.Counters[key] = v + 1
	saved, e := s.backup("PUT", local)
	if e != nil {
		return 0, e
	}
	// A concurrent independent writer is unsupported; never transmit if it advanced us.
	for k, v := range local.Counters {
		if saved.Counters[k] != v {
			return 0, errors.New("backup advanced concurrently; transmission blocked")
		}
	}
	if e = writeState(s.c.State, saved); e != nil {
		return 0, e
	}
	return uint16(v), nil
}
