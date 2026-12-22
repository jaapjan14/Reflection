package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/ioutil"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testHash = "0123456789abcdef0123456789abcdef01234567"

// fakeQBT is a minimal stand-in for qBittorrent's Web API.
type fakeQBT struct {
	mu       sync.Mutex
	added    bool
	addForm  map[string]string
	syncWait time.Duration
}

func (f *fakeQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v2/auth/login":
		w.WriteHeader(http.StatusNoContent)
	case "/api/v2/sync/maindata":
		time.Sleep(f.syncWait)
		f.mu.Lock()
		added := f.added
		f.mu.Unlock()
		torrents := "{}"
		if added {
			torrents = `{"` + testHash + `":{"name":"test","state":"stoppedDL"}}`
		}
		fmt.Fprintf(w, `{"rid":1,"full_update":true,"torrents":%s}`, torrents)
	case "/api/v2/torrents/add":
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f.mu.Lock()
		f.added = true
		f.addForm = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			f.addForm[k] = v[0]
		}
		f.mu.Unlock()
		w.Write([]byte("Ok."))
	default:
		http.NotFound(w, r)
	}
}

func startFake(t *testing.T, f *fakeQBT, timeout time.Duration) *httptest.Server {
	t.Helper()
	qbt := httptest.NewServer(f)
	t.Cleanup(qbt.Close)
	qBTConn.Init(qbt.URL+"/", &http.Client{Timeout: timeout}, true)
	srv := httptest.NewServer(http.HandlerFunc(safeHandler))
	t.Cleanup(srv.Close)
	return srv
}

func rpc(t *testing.T, srv *httptest.Server, body string) (int, map[string]interface{}) {
	t.Helper()
	resp, err := http.Post(srv.URL, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatalf("connection dropped instead of a reply: %v", err)
	}
	defer resp.Body.Close()
	data, _ := ioutil.ReadAll(resp.Body)
	var out map[string]interface{}
	json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func TestBadRequestIsRejectedNotCrashed(t *testing.T) {
	srv := startFake(t, &fakeQBT{}, 5*time.Second)
	for _, body := range []string{"", "{", `{"arguments":{}}`} {
		if code, _ := rpc(t, srv, body); code != http.StatusBadRequest {
			t.Errorf("body %q: got HTTP %d, want 400", body, code)
		}
	}
}

func TestUnsupportedMethodSaysSo(t *testing.T) {
	srv := startFake(t, &fakeQBT{}, 5*time.Second)
	code, out := rpc(t, srv, `{"method":"session-set","arguments":{}}`)
	if code != 200 || out["result"] != "method not supported by Reflection: session-set" {
		t.Errorf("got %d %v", code, out)
	}
}

func TestSlowQBittorrentGivesErrorNotHang(t *testing.T) {
	srv := startFake(t, &fakeQBT{syncWait: 2 * time.Second}, 200*time.Millisecond)
	start := time.Now()
	code, out := rpc(t, srv, `{"method":"torrent-get","arguments":{"fields":["id"]}}`)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("took %v; the timeout should have cut it off", elapsed)
	}
	res, _ := out["result"].(string)
	if code != 200 || !strings.HasPrefix(res, "error:") {
		t.Errorf("got %d %v, want an error result", code, out)
	}
}

func TestAddPausedSendsStopped(t *testing.T) {
	f := &fakeQBT{}
	srv := startFake(t, f, 5*time.Second)
	body := `{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:` + testHash + `&dn=test","paused":true}}`
	code, out := rpc(t, srv, body)
	if code != 200 || out["result"] != "success" {
		t.Fatalf("got %d %v", code, out)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addForm["stopped"] != "true" || f.addForm["paused"] != "true" {
		t.Errorf("add form = %v, want stopped=true and paused=true", f.addForm)
	}
}
