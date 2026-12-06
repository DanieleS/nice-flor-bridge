package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestBridgeFailsClosedAndPersistsBeforeHA(t *testing.T) {
	c := Config{Enabled: true, Identity: "unique-identity-1234", State: filepath.Join(t.TempDir(), "state"), Channels: map[string]Channel{"one": {Serial: 1, Next: 20}}, Remote: "remote.test", Format: "b1", Repeats: 1}
	b := c
	b.State = filepath.Join(t.TempDir(), "state")
	if e := createState(c); e != nil {
		t.Fatal(e)
	}
	if e := createState(b); e != nil {
		t.Fatal(e)
	}
	backup := httptest.NewServer(&backupHandler{c: b, token: "secret"})
	defer backup.Close()
	c.BackupURL = backup.URL
	sent := 0
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent++
		l, e := readState(c)
		if e != nil || l.Counters["1"] != 21 {
			t.Error("local not committed", l, e)
		}
		remote, e := readState(b)
		if e != nil || remote.Counters["1"] != 21 {
			t.Error("backup not committed", remote, e)
		}
	}))
	defer ha.Close()
	c.HAURL = ha.URL
	s := &Service{c: c, token: "bridge", haToken: "ha", backupToken: "wrong", client: &http.Client{Timeout: time.Second}}
	call := func() int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/cover/one/open", nil)
		r.Header.Set("Authorization", "Bearer bridge")
		s.ServeHTTP(w, r)
		return w.Code
	}
	if call() != 500 || sent != 0 {
		t.Fatal("sent on backup failure", sent)
	}
	s.backupToken = "secret"
	if call() != 200 || sent != 1 {
		t.Fatal("did not send", sent)
	}
}
