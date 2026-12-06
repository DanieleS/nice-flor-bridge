package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// The state file maps decimal serials to the next unused counter.
// 65536 is the exhausted sentinel: the 16-bit counter never wraps.
const exhausted = 65536

func readState(path string) (map[string]uint32, error) {
	b, e := os.ReadFile(path)
	if e != nil {
		return nil, e
	}
	// Decode via pointers so a null value is an error instead of a silent zero.
	var raw map[string]*uint32
	d := json.NewDecoder(bytes.NewReader(b))
	if e = d.Decode(&raw); e != nil {
		return nil, fmt.Errorf("invalid state: %w", e)
	}
	if raw == nil {
		return nil, errors.New("invalid state: not an object")
	}
	m := make(map[string]uint32, len(raw))
	for k, v := range raw {
		if v == nil || *v > exhausted {
			return nil, fmt.Errorf("invalid state: counter for %q", k)
		}
		if _, e := strconv.ParseUint(k, 10, 28); e != nil {
			return nil, fmt.Errorf("invalid state: serial %q", k)
		}
		m[k] = *v
	}
	return m, nil
}

// writeState atomically replaces the state file (temp file, fsync, rename, dir fsync).
func writeState(path string, m map[string]uint32) error {
	b, e := json.Marshal(m)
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

func syncDir(path string) error {
	f, e := os.Open(filepath.Dir(path))
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}

func lock(path string) (*os.File, error) {
	f, e := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

func unlock(f *os.File) { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }

// withState runs fn on the state under the file lock and saves it if fn succeeds.
// The file must exist (see initState): a lost file should be noticed, not silently
// recreated from initial counters. Serials absent from it (newly added channels)
// start at their configured initial_next_counter.
func withState(c Config, fn func(m map[string]uint32) error) error {
	l, e := lock(c.State)
	if e != nil {
		return e
	}
	defer unlock(l)
	m, e := readState(c.State)
	if e != nil {
		return e
	}
	for _, ch := range c.Channels {
		k := strconv.FormatUint(uint64(ch.Serial), 10)
		if _, ok := m[k]; !ok {
			m[k] = ch.Next
		}
	}
	if e = fn(m); e != nil {
		return e
	}
	return writeState(c.State, m)
}

// initState creates the state file once; it never overwrites an existing one.
func initState(c Config) error {
	l, e := lock(c.State)
	if e != nil {
		return e
	}
	defer unlock(l)
	if _, e = os.Stat(c.State); e == nil {
		return errors.New("state file already exists; use advance to skip counters")
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	m := map[string]uint32{}
	for _, ch := range c.Channels {
		m[strconv.FormatUint(uint64(ch.Serial), 10)] = ch.Next
	}
	return writeState(c.State, m)
}

// reserve durably consumes the next counter for ch before anything is transmitted.
func reserve(c Config, ch Channel) (uint16, error) {
	var v uint32
	e := withState(c, func(m map[string]uint32) error {
		k := strconv.FormatUint(uint64(ch.Serial), 10)
		v = m[k]
		if v >= exhausted {
			return errors.New("counter exhausted")
		}
		m[k] = v + 1
		return nil
	})
	return uint16(v), e
}

// advance skips n counters for a channel, e.g. after restoring an old backup of
// the state file. Receivers ignore codes they have already seen, so jumping
// forward is the recovery for a rolled-back counter.
func advance(c Config, name string, n uint32) (uint32, error) {
	ch, ok := c.Channels[name]
	if !ok {
		return 0, fmt.Errorf("unknown channel %q", name)
	}
	var v uint32
	e := withState(c, func(m map[string]uint32) error {
		k := strconv.FormatUint(uint64(ch.Serial), 10)
		v = m[k] + n
		if v > exhausted || v < m[k] {
			v = exhausted
		}
		m[k] = v
		return nil
	})
	return v, e
}
