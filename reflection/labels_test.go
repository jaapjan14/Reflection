package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSplitLabels(t *testing.T) {
	cats := []string{"BeyondHD", "PTP", "RED"}
	cases := []struct {
		labels   []string
		category string
		tags     []string
	}{
		{[]string{"BeyondHD", "auto"}, "BeyondHD", []string{"auto"}},
		{[]string{"auto", "beyondhd"}, "BeyondHD", []string{"auto"}}, // order and case don't matter
		{[]string{"auto", "delete"}, "", []string{"auto", "delete"}}, // no category label clears it
		{[]string{"PTP", "RED", "keep"}, "PTP", []string{"keep"}},    // one category only
		{[]string{" auto ", "auto", "", "AUTO"}, "", []string{"auto"}},
		{[]string{}, "", nil},
	}
	for _, c := range cases {
		cat, tags := splitLabels(c.labels, cats)
		if cat != c.category || !reflect.DeepEqual(tags, c.tags) {
			t.Errorf("%q: got (%q, %q), want (%q, %q)", c.labels, cat, tags, c.category, c.tags)
		}
	}
}

// labelQBT records the label-related calls a fake qBittorrent receives.
type labelQBT struct {
	mu    sync.Mutex
	calls []string
	form  map[string]string
}

func (f *labelQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/api/v2/auth/login":
		w.WriteHeader(http.StatusNoContent)
	case "/api/v2/sync/maindata":
		w.Write([]byte(`{"rid":1,"full_update":true,"torrents":{"` + testHash + `":{"name":"test","category":"PTP","tags":"old"}}}`))
	case "/api/v2/app/preferences":
		w.Write([]byte(`{}`))
	case "/api/v2/app/version":
		w.Write([]byte(`v5.3.1`))
	case "/api/v2/torrents/categories":
		w.Write([]byte(`{"BeyondHD":{"name":"BeyondHD","savePath":""},"PTP":{"name":"PTP","savePath":""}}`))
	case "/api/v2/torrents/setCategory", "/api/v2/torrents/removeTags", "/api/v2/torrents/addTags":
		r.ParseForm()
		f.calls = append(f.calls, strings.TrimPrefix(r.URL.Path, "/api/v2/torrents/")+" "+r.PostForm.Encode())
	case "/api/v2/torrents/add":
		r.ParseMultipartForm(1 << 20)
		f.form = map[string]string{}
		for k, v := range r.MultipartForm.Value {
			f.form[k] = v[0]
		}
	default:
		http.NotFound(w, r)
	}
}

func startLabelFake(t *testing.T, f *labelQBT) string {
	t.Helper()
	qbt := httptest.NewServer(f)
	t.Cleanup(qbt.Close)
	qBTConn.Init(qbt.URL+"/", &http.Client{Timeout: 5 * time.Second}, true)
	srv := httptest.NewServer(http.HandlerFunc(safeHandler))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTorrentSetLabels(t *testing.T) {
	f := &labelQBT{}
	srv := startLabelFake(t, f)
	code, out := rpc(t, &httptest.Server{URL: srv}, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"labels":["auto","beyondhd","delete"]}}`)
	if code != 200 || out["result"] != "success" {
		t.Fatalf("got %d %v", code, out)
	}
	want := []string{
		"setCategory category=BeyondHD&hashes=" + testHash,
		"removeTags hashes=" + testHash,
		"addTags hashes=" + testHash + "&tags=auto%2Cdelete",
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls:\n got %q\nwant %q", f.calls, want)
	}
}

func TestTorrentSetEmptyLabelsClears(t *testing.T) {
	f := &labelQBT{}
	srv := startLabelFake(t, f)
	rpc(t, &httptest.Server{URL: srv}, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"labels":[]}}`)
	want := []string{"setCategory category=&hashes=" + testHash, "removeTags hashes=" + testHash}
	if !reflect.DeepEqual(f.calls, want) {
		t.Errorf("calls:\n got %q\nwant %q", f.calls, want)
	}
}

func TestTorrentSetUnsupportedFieldSaysSo(t *testing.T) {
	f := &labelQBT{}
	srv := startLabelFake(t, f)
	_, out := rpc(t, &httptest.Server{URL: srv}, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"trackerAdd":["http://tracker.invalid/announce"],"labels":["auto"]}}`)
	if out["result"] != "not supported by Reflection: trackerAdd" {
		t.Errorf("result = %v", out["result"])
	}
	if len(f.calls) != 3 { // labels still applied
		t.Errorf("labels not applied alongside unsupported field: %q", f.calls)
	}
}

func TestTorrentAddWithLabels(t *testing.T) {
	f := &labelQBT{}
	srv := startLabelFake(t, f)
	rpc(t, &httptest.Server{URL: srv}, `{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:`+testHash+`&dn=test","labels":["PTP","auto"]}}`)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.form["category"] != "PTP" || f.form["tags"] != "auto" {
		t.Errorf("add form = %v, want category=PTP tags=auto", f.form)
	}
}

func TestSessionAdvertisesLabels(t *testing.T) {
	srv := startLabelFake(t, &labelQBT{})
	_, out := rpc(t, &httptest.Server{URL: srv}, `{"method":"session-get"}`)
	args, _ := out["arguments"].(map[string]interface{})
	if v, _ := args["rpc-version"].(float64); v < 16 {
		t.Errorf("rpc-version = %v, want >= 16 so clients enable labels", args["rpc-version"])
	}
}
