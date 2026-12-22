package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLimitConversions(t *testing.T) {
	for _, c := range []struct {
		v     float64
		mode  int
		limit float64
	}{{-2, 0, 0}, {-1, 2, 0}, {0, 1, 0}, {2.5, 1, 2.5}} {
		m, l := limitToTR(c.v)
		if m != c.mode || l != c.limit || trToLimit(m, l) != c.v {
			t.Errorf("%v: got (%d, %v) back %v", c.v, m, l, trToLimit(m, l))
		}
	}
	f := func(s string) map[string]json.RawMessage {
		var m map[string]json.RawMessage
		json.Unmarshal([]byte(s), &m)
		return m
	}
	cases := []struct {
		cur  int64
		args string
		want int64
	}{
		{0, `{"uploadLimit":100,"uploadLimited":true}`, 100000},
		{100000, `{"uploadLimited":false}`, 0},
		{100000, `{"uploadLimit":250}`, 250000}, // already limited: new value applies
		{0, `{"uploadLimit":250}`, 0},           // not limited: value alone doesn't switch it on
		{-1, `{"uploadLimited":1,"uploadLimit":5}`, 5000},
	}
	for _, c := range cases {
		if got := newSpeedLimit(c.cur, f(c.args), "uploadLimit", "uploadLimited"); got != c.want {
			t.Errorf("cur %d %s: got %d want %d", c.cur, c.args, got, c.want)
		}
	}
}

// limitsQBT is a fake qBittorrent that records the write calls it receives.
type limitsQBT struct {
	mu          sync.Mutex
	calls       []string
	queueing    bool
	altOn       bool
	dropSeeding bool // omit seeding_time_limit from torrents/info
}

const torrentJSON = `"name":"test","priority":%d,"up_limit":%d,"dl_limit":0,"ratio_limit":-2,"seeding_time_limit":-2,"inactive_seeding_time_limit":-2,"share_limits_mode":"Default","share_limit_action":"Default"`

func (f *limitsQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v2/")
	switch path {
	case "auth/login":
		w.WriteHeader(http.StatusNoContent)
	case "sync/maindata":
		fmt.Fprintf(w, `{"rid":1,"full_update":true,"torrents":{"%s":{`+torrentJSON+`}}}`, testHash, 3, 0)
	case "torrents/info":
		body := fmt.Sprintf(`[{"hash":"%s",`+torrentJSON+`}]`, testHash, 3, 0)
		if f.dropSeeding {
			body = strings.Replace(body, `"seeding_time_limit":-2,`, "", 1)
		}
		w.Write([]byte(body))
	case "torrents/properties":
		w.Write([]byte(`{"nb_connections_limit":100}`))
	case "app/preferences":
		fmt.Fprintf(w, `{"dl_limit":0,"up_limit":500000,"alt_dl_limit":0,"alt_up_limit":0,"listen_port":56059,"queueing_enabled":%v}`, f.queueing)
	case "app/version":
		w.Write([]byte("v5.3.1"))
	case "transfer/speedLimitsMode":
		if f.altOn {
			w.Write([]byte("1"))
		} else {
			w.Write([]byte("0"))
		}
	default:
		r.ParseForm()
		f.calls = append(f.calls, path+" "+r.PostForm.Encode())
	}
}

func (f *limitsQBT) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func startLimitsFake(t *testing.T, f *limitsQBT) *httptest.Server {
	t.Helper()
	qbt := httptest.NewServer(f)
	t.Cleanup(qbt.Close)
	qBTConn.Init(qbt.URL+"/", &http.Client{Timeout: 5 * time.Second}, true)
	srv := httptest.NewServer(http.HandlerFunc(safeHandler))
	t.Cleanup(srv.Close)
	return srv
}

func expectCalls(t *testing.T, f *limitsQBT, want ...string) {
	t.Helper()
	got := f.got()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("qBittorrent calls:\n got %q\nwant %q", got, want)
	}
}

func TestSessionGetReportsRealSpeedLimits(t *testing.T) {
	srv := startLimitsFake(t, &limitsQBT{altOn: true})
	_, out := rpc(t, srv, `{"method":"session-get"}`)
	a := out["arguments"].(map[string]interface{})
	if a["speed-limit-up"] != 500.0 || a["speed-limit-up-enabled"] != true ||
		a["speed-limit-down-enabled"] != false || a["alt-speed-enabled"] != true {
		t.Errorf("got up=%v upOn=%v downOn=%v alt=%v", a["speed-limit-up"], a["speed-limit-up-enabled"], a["speed-limit-down-enabled"], a["alt-speed-enabled"])
	}
}

func TestSessionSetSpeedLimitsAndTurtle(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"session-set","arguments":{"speed-limit-down":300,"speed-limit-down-enabled":true,"speed-limit-up-enabled":false,"alt-speed-up":50,"alt-speed-enabled":true,"peer-port":56059}}`)
	if out["result"] != "success" {
		t.Errorf("result = %v (unchanged peer-port should be accepted)", out["result"])
	}
	expectCalls(t, f,
		"app/setPreferences json="+url.QueryEscape(`{"alt_up_limit":50000,"dl_limit":300000,"up_limit":0}`),
		"transfer/setSpeedLimitsMode mode=1")
}

func TestSessionSetChangedUnsupportedFieldSaysSo(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"session-set","arguments":{"peer-port":51413}}`)
	if out["result"] != "not supported by Reflection: peer-port" {
		t.Errorf("result = %v", out["result"])
	}
	expectCalls(t, f)
}

func TestTorrentSetSpeedAndRatio(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"uploadLimit":100,"uploadLimited":true,"seedRatioMode":1,"seedRatioLimit":2.5,"bandwidthPriority":0,"peer-limit":100}}`)
	if out["result"] != "success" {
		t.Errorf("result = %v", out["result"])
	}
	expectCalls(t, f,
		"torrents/setUploadLimit hashes="+testHash+"&limit=100000",
		"torrents/setShareLimits hashes="+testHash+"&inactiveSeedingTimeLimit=-2&ratioLimit=2.5&seedingTimeLimit=-2&shareLimitAction=Default&shareLimitsMode=Default")
}

func TestTorrentSetUnlimitedRatioAndIdle(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	rpc(t, srv, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"seedRatioMode":2,"seedIdleMode":1,"seedIdleLimit":45}}`)
	expectCalls(t, f,
		"torrents/setShareLimits hashes="+testHash+"&inactiveSeedingTimeLimit=45&ratioLimit=-1&seedingTimeLimit=-2&shareLimitAction=Default&shareLimitsMode=Default")
}

func TestTorrentSetRefusesWhenLimitsMissing(t *testing.T) {
	f := &limitsQBT{dropSeeding: true}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"torrent-set","arguments":{"ids":["`+testHash+`"],"seedRatioMode":2}}`)
	if res, _ := out["result"].(string); !strings.Contains(res, "seeding_time_limit") {
		t.Errorf("result = %v, want an error naming seeding_time_limit", out["result"])
	}
	expectCalls(t, f) // nothing written
}

func TestTorrentGetReportsLimitsAndQueue(t *testing.T) {
	srv := startLimitsFake(t, &limitsQBT{})
	_, out := rpc(t, srv, `{"method":"torrent-get","arguments":{"fields":["id","uploadLimit","uploadLimited","seedRatioMode","queuePosition"]}}`)
	tor := out["arguments"].(map[string]interface{})["torrents"].([]interface{})[0].(map[string]interface{})
	if tor["uploadLimited"] != false || tor["seedRatioMode"] != 0.0 || tor["queuePosition"] != 2.0 {
		t.Errorf("got %v", tor)
	}
}

func TestReannounce(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"torrent-reannounce","arguments":{"ids":["`+testHash+`"]}}`)
	if out["result"] != "success" {
		t.Errorf("result = %v", out["result"])
	}
	expectCalls(t, f, "torrents/reannounce hashes="+testHash)
}

func TestQueueMove(t *testing.T) {
	f := &limitsQBT{}
	srv := startLimitsFake(t, f)
	_, out := rpc(t, srv, `{"method":"queue-move-top","arguments":{"ids":["`+testHash+`"]}}`)
	if res, _ := out["result"].(string); !strings.Contains(res, "queueing is turned off") {
		t.Errorf("queueing off: result = %v", out["result"])
	}
	expectCalls(t, f)

	f.mu.Lock()
	f.queueing = true
	f.mu.Unlock()
	for _, m := range []string{"top", "up", "down", "bottom"} {
		rpc(t, srv, `{"method":"queue-move-`+m+`","arguments":{"ids":["`+testHash+`"]}}`)
	}
	h := "hashes=" + testHash
	expectCalls(t, f, "torrents/topPrio "+h, "torrents/increasePrio "+h, "torrents/decreasePrio "+h, "torrents/bottomPrio "+h)
}
