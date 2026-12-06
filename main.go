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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Channel struct {
	Serial uint32 `json:"serial"`
	Next   uint32 `json:"initial_next_counter"`
}
type Config struct {
	Enabled   bool               `json:"enabled"`
	Listen    string             `json:"listen"`
	State     string             `json:"state_file"`
	HAURL     string             `json:"ha_url"`
	Remote    string             `json:"remote_entity"`
	Format    string             `json:"format"`
	Repeats   int                `json:"repeats"`
	Channels  map[string]Channel `json:"channels"`
	BackupURL string             `json:"backup_url"`
	Identity  string             `json:"identity"`
}
type Service struct {
	c                           Config
	token, haToken, backupToken string
	client                      *http.Client
	mu                          sync.Mutex
}

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func validate(c Config) error {
	u, e := url.Parse(c.HAURL)
	if e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid ha_url")
	}
	bu, be := url.Parse(c.BackupURL)
	if be != nil || bu.Scheme != "http" || bu.Host == "" || bu.User != nil || bu.RawQuery != "" || bu.Fragment != "" || bu.Path != "" || !nameRE.MatchString(c.Identity) || len(c.Identity) < 16 {
		return errors.New("backup_url must be a private HTTP origin and identity must be at least 16 safe characters")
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
	l, e := lock(s.c.State)
	if e != nil {
		http.Error(w, "state unavailable", 500)
		return
	}
	defer unlock(l)
	counter, e := s.reserveDual(ch)
	if e != nil {
		log.Printf("counter: %v", e)
		http.Error(w, "state unavailable", 500)
		return
	}
	var code string
	if pairing {
		code, e = encodeFrames(ch.Serial, counter, button, pairingFrames, s.c.Format)
	} else {
		code, e = packet(ch.Serial, counter, button, s.c.Repeats, s.c.Format)
	}
	if e != nil {
		http.Error(w, "encoding failed", 500)
		return
	}
	body, _ := json.Marshal(map[string]any{"entity_id": s.c.Remote, "command": code, "num_repeats": 1})
	req, e := http.NewRequestWithContext(r.Context(), "POST", strings.TrimRight(s.c.HAURL, "/")+"/api/services/remote/send_command", bytes.NewReader(body))
	if e != nil {
		http.Error(w, "send failed; counter consumed", 502)
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.haToken)
	req.Header.Set("Content-Type", "application/json")
	resp, e := s.client.Do(req)
	if e != nil {
		http.Error(w, "send uncertain; counter consumed", 502)
		return
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 65536))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		http.Error(w, "HA rejected; counter consumed", 502)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintln(w, `{"accepted":true}`)
}
func run() error {
	if len(os.Args) != 3 || (os.Args[1] != "serve" && os.Args[1] != "init" && os.Args[1] != "backup-init" && os.Args[1] != "backup-serve") {
		return errors.New("usage: nice-flor-bridge init|serve|backup-init|backup-serve config.json")
	}
	c, e := readConfig(os.Args[2])
	if e != nil {
		return e
	}
	if os.Args[1] == "init" || os.Args[1] == "backup-init" {
		return createState(c)
	}
	if os.Getenv("BACKUP_TOKEN") == "" {
		return errors.New("BACKUP_TOKEN required")
	}
	if _, e = readState(c); e != nil {
		return fmt.Errorf("state unavailable: %w", e)
	}
	if os.Args[1] == "backup-serve" {
		srv := &http.Server{Addr: c.Listen, Handler: &backupHandler{c: c, token: os.Getenv("BACKUP_TOKEN")}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second}
		return srv.ListenAndServe()
	}
	if os.Getenv("BRIDGE_TOKEN") == "" || os.Getenv("HA_TOKEN") == "" {
		return errors.New("BRIDGE_TOKEN and HA_TOKEN required")
	}
	if _, e = os.Stat(c.State); e != nil {
		return fmt.Errorf("initialize state first: %w", e)
	}
	s := &Service{c: c, token: os.Getenv("BRIDGE_TOKEN"), haToken: os.Getenv("HA_TOKEN"), backupToken: os.Getenv("BACKUP_TOKEN"), client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	srv := &http.Server{Addr: c.Listen, Handler: s, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("listening on %s; enabled=%v", c.Listen, c.Enabled)
	return srv.ListenAndServe()
}
func main() {
	if e := run(); e != nil {
		log.Fatal(e)
	}
}
