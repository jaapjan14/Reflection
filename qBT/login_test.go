package qBT

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestLoginResult(t *testing.T) {
	sid := &http.Cookie{Name: "SID", Value: "abc"}
	portSid := &http.Cookie{Name: "QBT_SID_52864", Value: "def"}
	cases := []struct {
		name       string
		status     int
		body       string
		cookies    []*http.Cookie
		ok         bool
		cookieName string
	}{
		{"5.2 ok with SID", 200, "Ok.", []*http.Cookie{sid}, true, "SID"},
		{"5.3 whitelisted 204 no cookie", 204, "", nil, true, ""},
		{"5.3 204 with port cookie", 204, "", []*http.Cookie{portSid}, true, "QBT_SID_52864"},
		{"200 port cookie no body", 200, "", []*http.Cookie{portSid}, true, "QBT_SID_52864"},
		{"wrong password", 200, "Fails.", nil, false, ""},
		{"banned", 403, "Your IP address has been banned", nil, false, ""},
		{"unauthorized", 401, "", nil, false, ""},
		{"200 empty no cookie", 200, "", nil, false, ""},
	}
	for _, c := range cases {
		ok, ck := loginResult(c.status, []byte(c.body), c.cookies)
		if ok != c.ok || ck.Name != c.cookieName {
			t.Errorf("%s: got (%v, %q), want (%v, %q)", c.name, ok, ck.Name, c.ok, c.cookieName)
		}
	}
}

func TestLoginAndNoEmptyCookie(t *testing.T) {
	var gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			w.WriteHeader(http.StatusNoContent)
		default:
			gotCookie = r.Header.Get("Cookie")
			w.Write([]byte("v5.3.1"))
		}
	}))
	defer srv.Close()
	var q Connection
	q.Init(srv.URL+"/", &http.Client{}, true)
	if !q.Login("", "") {
		t.Fatal("login with 204 should succeed")
	}
	if string(q.DoGET(q.MakeRequestURL("app/version"))) != "v5.3.1" {
		t.Fatal("request after login failed")
	}
	if gotCookie != "" {
		t.Fatalf("sent an empty cookie header: %q", gotCookie)
	}
}

func TestReloginOnExpiredSession(t *testing.T) {
	var mu sync.Mutex
	logins, calls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/v2/auth/login":
			logins++
			if r.FormValue("password") != "secret" {
				w.Write([]byte("Fails."))
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: strconv.Itoa(logins)})
			w.Write([]byte("Ok."))
		default:
			calls++
			if c, _ := r.Cookie("SID"); c == nil || c.Value != strconv.Itoa(logins) || calls == 1 {
				w.WriteHeader(http.StatusForbidden) // first call: pretend the session expired
				return
			}
			w.Write([]byte("v5.3.1"))
		}
	}))
	defer srv.Close()

	var q Connection
	q.Init(srv.URL+"/", &http.Client{}, true)
	if !q.Login("admin", "secret") {
		t.Fatal("first login failed")
	}
	if got := string(q.DoGET(q.MakeRequestURL("app/version"))); got != "v5.3.1" {
		t.Fatalf("got %q after re-login", got)
	}
	if logins != 2 {
		t.Errorf("logins = %d, want 2 (initial + re-login)", logins)
	}
}

func TestForbiddenWithoutLoginPanicsClearly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	var q Connection
	q.Init(srv.URL+"/", &http.Client{}, true)
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "403") {
			t.Errorf("want a 403 panic, got %v", r)
		}
	}()
	q.DoGET(q.MakeRequestURL("app/version"))
}
