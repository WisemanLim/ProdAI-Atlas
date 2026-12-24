// Package netguard 는 테넌트가 등록한 주소로 나가는 요청의 SSRF 차단이다.
// 사설·루프백·링크로컬 등 내부 주소는 운영자가 허용 목록에 넣은 호스트만 닿는다. 등록할 때와 실제 연결할 때 모두 본다(DNS 재해석·리다이렉트 우회 방지).
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var ErrBlocked = errors.New("blocked address")

// 표준 라이브러리의 IsPrivate 등이 다루지 않는 비공인 대역 (IANA special-purpose registry).
var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("fec0::/10"),
}

// Public 은 인터넷에서 닿는 공인 유니캐스트 주소인지 본다.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range special {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

type Guard struct {
	allow map[string]bool
	rt    http.RoundTripper
}

// New 의 allow 는 내부 주소여도 되는 호스트 이름(정확히 일치)이다.
func New(allow map[string]bool) *Guard {
	g := &Guard{allow: map[string]bool{}}
	for h := range allow {
		g.allow[canonical(h)] = true
	}
	// Proxy 는 비운다 — 환경 프록시를 거치면 연결 시점 주소 검사가 프록시 주소만 보게 된다
	g.rt = &http.Transport{DialContext: g.dial, ForceAttemptHTTP2: true, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second}
	return g
}

func canonical(host string) string { return strings.ToLower(strings.TrimSuffix(host, ".")) }

func (g *Guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	if !g.allow[canonical(host)] {
		d.Control = func(_, address string, _ syscall.RawConn) error { // 해석이 끝난 실제 연결 주소
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !Public(ap.Addr()) {
				return fmt.Errorf("%w: %s", ErrBlocked, host)
			}
			return nil
		}
	}
	return d.DialContext(ctx, network, addr)
}

// Client 는 연결마다 주소를 검사하고 리다이렉트를 따르지 않는다. timeout 0 = 요청 컨텍스트 수명.
func (g *Guard) Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: g.rt, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// CheckURL 은 등록 시점 검사다: http(s)://host[:port][/path] 형식 + 허용 목록 밖이면 공인 주소로만 해석돼야 한다.
func (g *Guard) CheckURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("http[s]://host[:port] 형식 필요 (계정·쿼리·조각 불가)")
	}
	if g.allow[canonical(u.Hostname())] {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil {
		return fmt.Errorf("호스트 해석 실패 — 내부 호스트면 ATLAS_DEPLOY_ALLOW_HOSTS 에 추가: %s", u.Hostname())
	}
	for _, ip := range ips {
		if !Public(ip) {
			return fmt.Errorf("%w: 내부 주소 — 허용하려면 ATLAS_DEPLOY_ALLOW_HOSTS 에 추가: %s", ErrBlocked, u.Hostname())
		}
	}
	return nil
}
