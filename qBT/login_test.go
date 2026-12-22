package qBT

import (
	"net/http"
	"net/http/httptest"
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
