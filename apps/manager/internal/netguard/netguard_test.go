package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

func TestPublic(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "0.0.0.0", "100.64.0.1", "192.0.0.1", "198.18.0.1",
		"224.0.0.1", "255.255.255.255", "::", "::1", "fe80::1", "fc00::1", "::ffff:10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::a9fe:a9fe", "2002:7f00:1::"} {
		if Public(netip.MustParseAddr(a)) {
			t.Errorf("%s must not be public", a)
		}
	}
	for _, a := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111", "::ffff:8.8.8.8"} {
		if !Public(netip.MustParseAddr(a)) {
			t.Errorf("%s must be public", a)
		}
	}
}

func TestCheckURL(t *testing.T) {
	g := New(map[string]bool{"Agent-X": true})
	for _, u := range []string{"http://agent-x:8000", "https://AGENT-X.", "http://agent-x:8000/base", "https://8.8.8.8"} {
		if err := g.CheckURL(t.Context(), u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{"http://127.0.0.1:8080", "http://169.254.169.254", "http://[::1]:80", "http://localhost", "ftp://agent-x", "http://", "http://agent-x@8.8.8.8",
		"http://agent-x/?q=", "http://agent-x/#f", "http://agent-x.example.invalid"} {
		if g.CheckURL(t.Context(), u) == nil {
			t.Errorf("%s must be rejected", u)
		}
	}
}

// 등록 검사를 통과한 이름이 나중에 내부 주소로 바뀌어도(DNS 재해석) 연결 시점에 막는다. 리다이렉트도 따르지 않는다.
func TestClientChecksDialedAddressAndDoesNotFollowRedirects(t *testing.T) {
	hits := 0
	inner := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer inner.Close()
	u, _ := url.Parse(inner.URL)
	for _, host := range []string{"127.0.0.1", "localhost"} {
		_, err := New(nil).Client(time.Second).Get("http://" + host + ":" + u.Port())
		if !errors.Is(err, ErrBlocked) || hits != 0 {
			t.Fatalf("%s: err=%v hits=%d", host, err, hits)
		}
	}
	redir := httptest.NewServer(http.RedirectHandler(inner.URL, http.StatusTemporaryRedirect))
	defer redir.Close()
	res, err := New(map[string]bool{"127.0.0.1": true}).Client(time.Second).Post(redir.URL, "", nil)
	if err != nil || res.StatusCode != http.StatusTemporaryRedirect || hits != 0 {
		t.Fatalf("redirect: %v %v hits=%d", res, err, hits)
	}
	res.Body.Close()
}
