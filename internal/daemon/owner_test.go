package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testOwnerKey = "fake-owner-key"

// at sends requests to the server at addr whatever host the URL names, as a
// browser does for *.localhost.
func at(addr string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// pages is the base URL of the owner pages.
func pages(t *testing.T, s *Server) string {
	t.Helper()
	_, port, err := net.SplitHostPort(s.BoundAddr())
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + pageHost(s.owner.label, port)
}

func newLink(t *testing.T, s *Server, label, key, target string, when time.Time) string {
	t.Helper()
	link, err := loginLink(s.BoundAddr(), label, key, target, when)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func redeem(t *testing.T, s *Server, link string) (*http.Response, string) {
	t.Helper()
	resp, err := at(s.BoundAddr()).Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// signIn returns a session cookie of the server.
func signIn(t *testing.T, s *Server) *http.Cookie {
	t.Helper()
	link, err := OpenLink(s.BoundAddr(), testOwnerKey, "/approvals", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	resp, _ := redeem(t, s, link)
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) != 1 {
		t.Fatalf("sign-in: status %d, %d cookies", resp.StatusCode, len(resp.Cookies()))
	}
	return resp.Cookies()[0]
}

// call sends one request and returns status and body.
func call(t *testing.T, s *Server, method, target string, header map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := at(s.BoundAddr()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// startOwnerServer runs a paired daemon with operator pages, a token and a
// stand-in MCP handler.
func startOwnerServer(t *testing.T) (*Server, string, *fakeApprovals, *fakeAccess) {
	t.Helper()
	drv := newFakePairDriver(true)
	drv.logoutFn = func(context.Context) error {
		t.Error("logout reached without a session")
		return nil
	}
	s, err := New(Config{Addr: "127.0.0.1:0", Driver: drv, AuthToken: "fake-mcp-token", OwnerKey: testOwnerKey})
	if err != nil {
		t.Fatal(err)
	}
	_, ap, ac, gr := newOperatorTest()
	s.SetOperator(ap, ac, gr)
	s.SetMCPMount(func(mux *http.ServeMux) {
		mux.HandleFunc("/mcp", func(http.ResponseWriter, *http.Request) {})
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = s.Run(ctx) }()
	<-s.listenerOK
	return s, "http://" + s.BoundAddr(), ap, ac
}

var ownerRoutes = []string{
	"GET /pair", "GET /pair/qr.png", "POST /pair/reset", "POST /pair/code",
	"GET /approvals", "POST /approvals/approve", "POST /approvals/reject",
	"GET /access", "POST /access/save",
}

func TestOwnerRoutesNeedASession(t *testing.T) {
	s, base, ap, ac := startOwnerServer(t)
	for name, header := range map[string]map[string]string{
		"no cookie":      nil,
		"made-up cookie": {"Cookie": sessionCookie + "=made-up"},
		"MCP token":      {"Authorization": "Bearer fake-mcp-token"},
	} {
		for _, route := range ownerRoutes {
			method, path, _ := strings.Cut(route, " ")
			status, body := call(t, s, method, pages(t, s)+path, header)
			if status != http.StatusUnauthorized || !strings.Contains(body, "whatsapp-mcp open") {
				t.Errorf("%s, %s: %d %q", name, route, status, body)
			}
		}
	}
	// A valid session does not count under another host.
	signedIn := map[string]string{"Cookie": signIn(t, s).String()}
	_, port, _ := net.SplitHostPort(s.BoundAddr())
	for _, other := range []string{base, "http://localhost:" + port} {
		for _, route := range ownerRoutes {
			method, path, _ := strings.Cut(route, " ")
			status, body := call(t, s, method, other+path, signedIn)
			if status != http.StatusUnauthorized || !strings.Contains(body, "whatsapp-mcp open") {
				t.Errorf("%s under %s: %d %q", route, other, status, body)
			}
		}
	}
	for _, other := range []string{"http://wrong.localhost:" + port, "http://" + s.owner.label + ".localhost:1", "http://attacker.example:" + port} {
		if status, _ := call(t, s, "GET", other+"/approvals", signedIn); status != http.StatusMisdirectedRequest {
			t.Errorf("%s: status = %d; want 421", other, status)
		}
	}
	if len(ap.approved)+len(ap.rejected)+len(ac.replaced) != 0 {
		t.Fatal("a refused request changed something")
	}
}

func TestOwnerCookieAndPageHostDoNotOpenMCP(t *testing.T) {
	s, base, _, _ := startOwnerServer(t)
	session := map[string]string{"Cookie": signIn(t, s).String()}
	if status, _ := call(t, s, "POST", base+"/mcp", session); status != http.StatusUnauthorized {
		t.Fatalf("cookie on /mcp: status = %d; want 401", status)
	}
	bearer := map[string]string{"Authorization": "Bearer fake-mcp-token"}
	if status, _ := call(t, s, "POST", base+"/mcp", bearer); status != http.StatusOK {
		t.Fatalf("/mcp with the token: status = %d", status)
	}
	if status, _ := call(t, s, "POST", pages(t, s)+"/mcp", bearer); status != http.StatusMisdirectedRequest {
		t.Fatalf("/mcp under the page host: status = %d; want 421", status)
	}
}

func TestSignInLink(t *testing.T) {
	s, _, _, _ := startOwnerServer(t)
	label := s.owner.label

	link := newLink(t, s, label, testOwnerKey, "/access", time.Now())
	if strings.Contains(link, testOwnerKey) {
		t.Fatal("key in link")
	}
	resp, body := redeem(t, s, link)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `content="0;url=/access"`) || len(resp.Cookies()) != 1 {
		t.Fatalf("status %d: %q", resp.StatusCode, body)
	}
	cookie := resp.Cookies()[0]
	if cookie.Name != "whatsapp_mcp_owner" || cookie.Domain != "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("cookie %+v", cookie)
	}
	signedIn := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
	if status, _ := call(t, s, "GET", pages(t, s)+"/access", signedIn); status != http.StatusOK {
		t.Fatalf("signed in: status = %d", status)
	}

	fresh := newLink(t, s, label, testOwnerKey, "/access", time.Now())
	// A valid signature does not make a foreign target acceptable.
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	foreign := url.Values{"nonce": {"n"}, "ts": {ts}, "to": {"//evil.example"},
		"sig": {sign(testOwnerKey, "login", s.owner.port, "n", ts, label, "//evil.example")}}
	// The link of an earlier start, sent to this start's host.
	earlierLabel := strings.Replace(newLink(t, s, "earlier", testOwnerKey, "/access", time.Now()), "earlier.localhost", label+".localhost", 1)

	for name, bad := range map[string]string{
		"used twice":       link,
		"expired":          newLink(t, s, label, testOwnerKey, "/access", time.Now().Add(-linkTTL-time.Second)),
		"future":           newLink(t, s, label, testOwnerKey, "/access", time.Now().Add(time.Hour)),
		"before the start": newLink(t, s, label, testOwnerKey, "/access", s.owner.started.Add(-2*time.Second)),
		"other label":      earlierLabel,
		"other key":        newLink(t, s, label, "fake-mcp-token", "/access", time.Now()),
		"altered nonce":    strings.Replace(fresh, "nonce=", "nonce=A", 1),
		"altered target":   strings.Replace(fresh, "to=%2Faccess", "to=%2Fpair", 1),
		"foreign target":   pages(t, s) + loginPath + "?" + foreign.Encode(),
		"unsigned":         pages(t, s) + loginPath,
	} {
		resp, _ := redeem(t, s, bad)
		if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
			t.Errorf("%s: status %d, %d cookies", name, resp.StatusCode, len(resp.Cookies()))
		}
	}

	// Twelve hours later the session is gone.
	s.owner.mu.Lock()
	s.owner.now = func() time.Time { return time.Now().Add(sessionTTL + time.Second) }
	s.owner.mu.Unlock()
	if status, _ := call(t, s, "GET", pages(t, s)+"/access", signedIn); status != http.StatusUnauthorized {
		t.Fatalf("expired session: status = %d", status)
	}
}

func TestEveryStartHasItsOwnPageHost(t *testing.T) {
	a, b := newOwnerGate(testOwnerKey), newOwnerGate(testOwnerKey)
	if a.label == b.label || len(a.label) < 20 {
		t.Fatalf("labels %q, %q", a.label, b.label)
	}
}

// The label is told only to a holder of the key, once per request.
func TestOpenRequestIsAuthenticated(t *testing.T) {
	s, base, _, _ := startOwnerServer(t)
	request := func(key string, when time.Time) string {
		ts := strconv.FormatInt(when.Unix(), 10)
		return base + openPath + "?" + url.Values{"nonce": {"n" + ts + key}, "ts": {ts}, "sig": {sign(key, "open request", s.owner.port, "n"+ts+key, ts)}}.Encode()
	}
	good := request(testOwnerKey, time.Now())
	if status, body := call(t, s, "GET", good, nil); status != http.StatusOK || !strings.Contains(body, s.owner.label) {
		t.Fatalf("%d %q", status, body)
	}
	for name, bad := range map[string]string{
		"replayed":         good,
		"other key":        request("fake-mcp-token", time.Now()),
		"before the start": request(testOwnerKey, s.owner.started.Add(-2*time.Second)),
		"unsigned":         base + openPath,
	} {
		if status, body := call(t, s, "GET", bad, nil); status != http.StatusUnauthorized || strings.Contains(body, s.owner.label) {
			t.Errorf("%s: %d %q", name, status, body)
		}
	}
}

// A process that took over the port while the service is down gets no link.
func TestOpenLinkRefusesAnAnswerThatDoesNotVerify(t *testing.T) {
	var port string
	for name, answer := range map[string]func(nonce string) openAnswer{
		"no signature": func(string) openAnswer { return openAnswer{Label: "evil"} },
		"other key": func(n string) openAnswer {
			return openAnswer{Label: "evil", MAC: sign("guess", "open answer", port, n, "evil")}
		},
		"other nonce": func(string) openAnswer {
			return openAnswer{Label: "evil", MAC: sign(testOwnerKey, "open answer", port, "old", "evil")}
		},
		"other port": func(n string) openAnswer {
			return openAnswer{Label: "evil", MAC: sign(testOwnerKey, "open answer", "1", n, "evil")}
		},
		"request domain": func(n string) openAnswer {
			return openAnswer{Label: "evil", MAC: sign(testOwnerKey, "open request", port, n, "evil")}
		},
	} {
		squatter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(answer(r.URL.Query().Get("nonce")))
		}))
		addr := strings.TrimPrefix(squatter.URL, "http://")
		var err error
		if _, port, err = net.SplitHostPort(addr); err != nil {
			t.Fatal(err)
		}
		link, err := OpenLink(addr, testOwnerKey, "/approvals", time.Now())
		squatter.Close()
		if err == nil || link != "" || !strings.Contains(err.Error(), "does not verify") {
			t.Errorf("%s: link %q, %v", name, link, err)
		}
	}
}

func TestOpenLinkRefusesForeignTargets(t *testing.T) {
	for _, target := range []string{"", "/", "/mcp", "//evil.example", "http://evil.example/", "/approvals/approve"} {
		if link, err := OpenLink("127.0.0.1:1", testOwnerKey, target, time.Now()); err == nil || !strings.Contains(err.Error(), "not an owner page") {
			t.Errorf("%q: link %q, %v", target, link, err)
		}
	}
}

func TestLoadSecretRefusesADirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "key")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(dir); err == nil {
		t.Fatal("want an error")
	}
}

// A process on another port that passes the exchange on to the service gets no
// link.
func TestOpenLinkRefusesARelay(t *testing.T) {
	_, base, _, _ := startOwnerServer(t)
	service, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(service) }})
	defer relay.Close()
	link, err := OpenLink(strings.TrimPrefix(relay.URL, "http://"), testOwnerKey, "/approvals", time.Now())
	if err == nil || link != "" {
		t.Fatalf("link %q, %v", link, err)
	}
}

// ipv6Loopback listens on a free port of ::1.
func ipv6Loopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	return ln
}

func TestServiceHoldsBothLoopbackAddresses(t *testing.T) {
	ipv6Loopback(t).Close()
	s, _, _, _ := startOwnerServer(t)
	_, port, err := net.SplitHostPort(s.BoundAddr())
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		if ln, err := net.Listen("tcp", net.JoinHostPort(host, port)); err == nil {
			ln.Close()
			t.Errorf("%s:%s is free for another program", host, port)
		}
	}
}

func TestServiceRefusesAPortTakenOnTheOtherLoopback(t *testing.T) {
	squatter := ipv6Loopback(t)
	defer squatter.Close()
	_, port, err := net.SplitHostPort(squatter.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	listeners, err := listenLoopback("127.0.0.1:" + port)
	if err == nil {
		t.Fatalf("%d listeners; want an error", len(listeners))
	}
}
