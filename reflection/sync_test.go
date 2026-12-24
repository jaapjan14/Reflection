package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// sessionQBT behaves like qBittorrent 5.3 for a whitelisted address: an
// unknown or expired session cookie is not refused, it gets a new session,
// and a new session always gets the full torrent list.
type sessionQBT struct {
	mu       sync.Mutex
	torrents map[string]string // hash -> JSON fields
	removed  []string
	session  int
	rid      int
	full     int
	trackers map[string]string // hash -> trackers JSON
	asked    int
}

func (f *sessionQBT) startSession(w http.ResponseWriter) {
	f.session++
	f.rid = 0
	http.SetCookie(w, &http.Cookie{Name: "QBT_SID_1", Value: fmt.Sprint("s", f.session), Path: "/"})
}

func (f *sessionQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/v2/auth/login":
		f.startSession(w)
		w.WriteHeader(http.StatusNoContent)
	case "/api/v2/sync/maindata":
		c, err := r.Cookie("QBT_SID_1")
		if err != nil || c.Value != fmt.Sprint("s", f.session) {
			f.startSession(w)
		}
		full := f.rid == 0 || r.URL.Query().Get("rid") != fmt.Sprint(f.rid)
		f.rid++
		if !full {
			fmt.Fprintf(w, `{"rid":%d,"torrents_removed":["%s"]}`, f.rid, strings.Join(f.removed, `","`))
			f.removed = nil
			return
		}
		f.full++
		f.removed = nil
		var items []string
		for hash, fields := range f.torrents {
			items = append(items, `"`+hash+`":`+fields)
		}
		if len(items) == 0 {
			fmt.Fprintf(w, `{"rid":%d,"full_update":true}`, f.rid)
			return
		}
		fmt.Fprintf(w, `{"rid":%d,"full_update":true,"torrents":{%s}}`, f.rid, strings.Join(items, ","))
	case "/api/v2/torrents/trackers":
		f.asked++
		fmt.Fprint(w, f.trackers[r.URL.Query().Get("hash")])
	default:
		http.NotFound(w, r)
	}
}

func (f *sessionQBT) change(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func startSessionFake(t *testing.T, f *sessionQBT) *httptest.Server {
	t.Helper()
	qbt := httptest.NewServer(f)
	t.Cleanup(qbt.Close)
	qBTConn.Init(qbt.URL+"/", &http.Client{Timeout: 5 * time.Second}, true)
	if !qBTConn.Login("u", "p") {
		t.Fatal("login failed")
	}
	srv := httptest.NewServer(http.HandlerFunc(safeHandler))
	t.Cleanup(srv.Close)
	return srv
}

func hashN(n int) string { return fmt.Sprintf("%040d", n) }

func get(t *testing.T, srv *httptest.Server, ids string) (torrents []interface{}, removed []interface{}) {
	t.Helper()
	code, out := rpc(t, srv, `{"method":"torrent-get","arguments":{`+ids+`"fields":["id","hashString","error","errorString"]}}`)
	if code != 200 || out["result"] != "success" {
		t.Fatalf("got %d %v", code, out)
	}
	args := out["arguments"].(map[string]interface{})
	torrents, _ = args["torrents"].([]interface{})
	removed, _ = args["removed"].([]interface{})
	return
}

func TestRemovalSeenAfterSessionExpired(t *testing.T) {
	f := &sessionQBT{torrents: map[string]string{hashN(1): `{"state":"stalledUP"}`, hashN(2): `{"state":"stalledUP"}`}}
	srv := startSessionFake(t, f)
	if got, _ := get(t, srv, ""); len(got) != 2 {
		t.Fatalf("got %d torrents, want 2", len(got))
	}

	// The session expires; one copy is removed and another one added.
	f.change(func() {
		f.session += 100
		delete(f.torrents, hashN(1))
		f.torrents[hashN(3)] = `{"state":"downloading"}`
	})
	_, removed := get(t, srv, `"ids":"recently-active",`)
	if len(removed) != 1 {
		t.Errorf("removed = %v, want one id", removed)
	}
	got, _ := get(t, srv, "")
	for _, item := range got {
		if item.(map[string]interface{})["hashString"] == hashN(1) {
			t.Error("removed torrent is still listed")
		}
	}
	if len(got) != 2 {
		t.Errorf("got %d torrents, want 2", len(got))
	}

	// The new session is kept, so only one more full list was needed.
	if f.full != 2 {
		t.Errorf("qBittorrent sent %d full lists, want 2", f.full)
	}

	// The normal way of learning about removals works in the new session,
	// also for a hash we never knew.
	f.change(func() { delete(f.torrents, hashN(2)); f.removed = []string{hashN(2), hashN(9)} })
	if got, _ := get(t, srv, ""); len(got) != 1 {
		t.Errorf("got %d torrents, want 1", len(got))
	}

	// Last torrent removed while the session was expired.
	f.change(func() { f.session += 100; f.torrents = nil })
	if got, _ := get(t, srv, ""); len(got) != 0 {
		t.Errorf("got %d torrents, want 0", len(got))
	}
}

func TestFailingTrackerIsReported(t *testing.T) {
	const dht = `{"url":"** [DHT] **","status":2,"msg":"no"},`
	f := &sessionQBT{
		torrents: map[string]string{
			hashN(11): `{"state":"stalledUP"}`,
			hashN(12): `{"state":"stalledUP","has_tracker_error":true}`,
			hashN(13): `{"state":"stalledUP","has_other_announce_error":true}`,
			hashN(14): `{"state":"stalledUP","has_tracker_warning":true}`,
			hashN(15): `{"state":"missingFiles","has_tracker_error":true}`,
		},
		trackers: map[string]string{
			hashN(12): `[` + dht + `{"url":"http://t/","status":5,"msg":"Unregistered torrent"}]`,
			hashN(13): `[` + dht + `{"url":"http://t/","status":4,"msg":""}]`,
			hashN(14): `[` + dht + `{"url":"http://t/","status":2,"msg":"Slow down"}]`,
		},
	}
	srv := startSessionFake(t, f)
	want := map[string]string{
		hashN(11): "0 ",
		hashN(12): "2 Unregistered torrent",
		hashN(13): "2 Tracker is not working",
		hashN(14): "1 Slow down",
		hashN(15): "3 Files are missing",
	}
	for i := 0; i < 2; i++ {
		got, _ := get(t, srv, "")
		if len(got) != len(want) {
			t.Fatalf("got %d torrents, want %d", len(got), len(want))
		}
		for _, item := range got {
			m := item.(map[string]interface{})
			hash := m["hashString"].(string)
			if s := fmt.Sprint(m["error"], " ", m["errorString"]); s != want[hash] {
				t.Errorf("%s: got %q, want %q", hash, s, want[hash])
			}
		}
	}
	if f.asked != 3 {
		t.Errorf("asked for trackers %d times, want 3 (cached, failing torrents only)", f.asked)
	}
}
