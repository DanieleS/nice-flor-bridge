package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Channel struct {
	Serial uint32 `json:"serial"`
	Next   uint32 `json:"initial_next_counter"`
}
type Config struct {
	Enabled  bool               `json:"enabled"`
	Listen   string             `json:"listen"`
	State    string             `json:"state_file"`
	HAURL    string             `json:"ha_url"`
	Remote   string             `json:"remote_entity"`
	Format   string             `json:"format"`
	Repeats  int                `json:"repeats"`
	Channels map[string]Channel `json:"channels"`
}
type Service struct {
	c              Config
	token, haToken string
	client         *http.Client
	mu             sync.Mutex
	noSpacing      bool // tests: send the packets of a long press without waiting
}

// send asks HA to transmit one Broadlink packet.
func (s *Service) send(r *http.Request, code string) error {
	body, _ := json.Marshal(map[string]any{"entity_id": s.c.Remote, "command": code, "num_repeats": 1})
	req, e := http.NewRequestWithContext(r.Context(), "POST", strings.TrimRight(s.c.HAURL, "/")+"/api/services/remote/send_command", bytes.NewReader(body))
	if e != nil {
		return errors.New("send failed")
	}
	req.Header.Set("Authorization", "Bearer "+s.haToken)
	req.Header.Set("Content-Type", "application/json")
	resp, e := s.client.Do(req)
	if e != nil {
		return errors.New("send uncertain")
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 65536))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("HA rejected")
	}
	return nil
}

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func validate(c Config) error {
	u, e := url.Parse(c.HAURL)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid ha_url")
	}
	if c.Listen == "" || c.State == "" || !strings.HasPrefix(c.Remote, "remote.") || (c.Format != "b1" && c.Format != "b2") || c.Repeats < 1 || c.Repeats > 15 || len(c.Channels) == 0 {
		return errors.New("invalid configuration")
	}
	seen := map[uint32]bool{}
	for n, ch := range c.Channels {
		if !nameRE.MatchString(n) || ch.Serial > 0xfffffff || ch.Next > 65535 || seen[ch.Serial] {
			return fmt.Errorf("invalid channel %q or duplicate serial", n)
		}
		seen[ch.Serial] = true
	}
	return nil
}
func readConfig(path string) (Config, error) {
	var c Config
	b, e := os.ReadFile(path)
	if e != nil {
		return c, e
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	e = d.Decode(&c)
	if e == nil {
		e = validate(c)
	}
	return c, e
}
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	expected := sha256.Sum256([]byte("Bearer " + s.token))
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if s.token == "" || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 || (parts[0] != "cover" && parts[0] != "pair") {
		http.NotFound(w, r)
		return
	}
	pairing := parts[0] == "pair"
	if pairing && r.Header.Get("X-Pairing-Confirm") != "long-press" {
		http.Error(w, "explicit pairing confirmation required", http.StatusBadRequest)
		return
	}
	ch, ok := s.c.Channels[parts[1]]
	if !ok {
		http.NotFound(w, r)
		return
	}
	buttons := map[string]int{"open": 1, "stop": 2, "close": 4}
	button, ok := buttons[parts[2]]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.c.Enabled {
		http.Error(w, "disabled", 503)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	counter, e := reserve(s.c, ch)
	if e != nil {
		log.Printf("counter: %v", e)
		http.Error(w, "state unavailable", 500)
		return
	}
	var codes []string
	var durs []time.Duration
	if pairing {
		codes, durs, e = holdPackets(ch.Serial, counter, button, s.c.Format)
	} else {
		var code string
		code, e = packet(ch.Serial, counter, button, s.c.Repeats, s.c.Format)
		codes = []string{code}
	}
	if e != nil {
		http.Error(w, "encoding failed", 500)
		return
	}
	// Each packet starts when the previous one's RF ends, without waiting for
	// HA: the Broadlink answers in ~0.1 s, before it has finished transmitting,
	// so the packets come out back to back. Nothing is retried.
	errs := make(chan error, len(codes))
	var at time.Duration
	start := time.Now()
	for i, code := range codes {
		if i > 0 && !s.noSpacing {
			at += durs[i-1]
			time.Sleep(time.Until(start.Add(at)))
		}
		go func(code string) { errs <- s.send(r, code) }(code)
	}
	for range codes {
		if err := <-errs; err != nil && e == nil {
			e = err
		}
	}
	if e != nil {
		log.Printf("send: %v", e)
		http.Error(w, e.Error()+"; counter consumed", 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintln(w, `{"accepted":true}`)
}
func run() error {
	usage := errors.New("usage: nice-flor-bridge init|serve config.json | advance config.json <channel> <n>")
	if len(os.Args) < 3 {
		return usage
	}
	c, e := readConfig(os.Args[2])
	if e != nil {
		return e
	}
	switch {
	case os.Args[1] == "init" && len(os.Args) == 3:
		return initState(c)
	case os.Args[1] == "advance" && len(os.Args) == 5:
		n, e := strconv.ParseUint(os.Args[4], 10, 16)
		if e != nil || n == 0 {
			return errors.New("n must be between 1 and 65535")
		}
		v, e := advance(c, os.Args[3], uint32(n))
		if e == nil {
			log.Printf("channel %s: next counter is now %d", os.Args[3], v)
		}
		return e
	case os.Args[1] != "serve" || len(os.Args) != 3:
		return usage
	}
	if os.Getenv("BRIDGE_TOKEN") == "" || os.Getenv("HA_TOKEN") == "" {
		return errors.New("BRIDGE_TOKEN and HA_TOKEN required")
	}
	if _, e = readState(c.State); e != nil {
		return fmt.Errorf("state unavailable (run init for a new installation): %w", e)
	}
	s := &Service{c: c, token: os.Getenv("BRIDGE_TOKEN"), haToken: os.Getenv("HA_TOKEN"), client: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	srv := &http.Server{Addr: c.Listen, Handler: s, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s; enabled=%v", c.Listen, c.Enabled)
	return srv.ListenAndServe()
}
func main() {
	if e := run(); e != nil {
		log.Fatal(e)
	}
}
