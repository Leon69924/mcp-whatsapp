package daemon

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testOwnerKey = "fake-owner-key"

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func loginLink(t *testing.T, base, key, target string, at time.Time) string {
	t.Helper()
	link, err := LoginLink(strings.TrimPrefix(base, "http://"), key, target, at)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

// redeem follows a sign-in link without the redirect.
func redeem(t *testing.T, link string) *http.Response {
	t.Helper()
	resp, err := noRedirect.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

// signIn returns a session cookie of the server at base.
func signIn(t *testing.T, base string) *http.Cookie {
	t.Helper()
	resp := redeem(t, loginLink(t, base, testOwnerKey, "/approvals", time.Now()))
	if resp.StatusCode != http.StatusSeeOther || len(resp.Cookies()) != 1 {
		t.Fatalf("sign-in: status %d, %d cookies", resp.StatusCode, len(resp.Cookies()))
	}
	return resp.Cookies()[0]
}

// call sends one request and returns status and body.
func call(t *testing.T, method, target string, header map[string]string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := noRedirect.Do(req)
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

func TestOwnerRoutesNeedASession(t *testing.T) {
	_, base, ap, ac := startOwnerServer(t)
	for name, header := range map[string]map[string]string{
		"no cookie":      nil,
		"made-up cookie": {"Cookie": sessionCookie + "=made-up"},
		"MCP token":      {"Authorization": "Bearer fake-mcp-token"},
	} {
		for _, route := range []string{
			"GET /pair", "GET /pair/qr.png", "POST /pair/reset", "POST /pair/code",
			"GET /approvals", "POST /approvals/approve", "POST /approvals/reject",
			"GET /access", "POST /access/save",
		} {
			method, path, _ := strings.Cut(route, " ")
			status, body := call(t, method, base+path, header)
			if status != http.StatusUnauthorized || !strings.Contains(body, "whatsapp-mcp open") {
				t.Errorf("%s, %s: %d %q", name, route, status, body)
			}
		}
	}
	if len(ap.approved)+len(ap.rejected)+len(ac.replaced) != 0 {
		t.Fatal("a refused request changed something")
	}
}

func TestOwnerCookieDoesNotOpenMCP(t *testing.T) {
	_, base, _, _ := startOwnerServer(t)
	session := signIn(t, base)
	if status, _ := call(t, "POST", base+"/mcp", map[string]string{"Cookie": session.String()}); status != http.StatusUnauthorized {
		t.Fatalf("status = %d; want 401", status)
	}
}

func TestSignInLink(t *testing.T) {
	s, base, _, _ := startOwnerServer(t)

	link := loginLink(t, base, testOwnerKey, "/access", time.Now())
	if strings.Contains(link, testOwnerKey) {
		t.Fatal("key in link")
	}
	resp := redeem(t, link)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/access" || len(resp.Cookies()) != 1 {
		t.Fatalf("status %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookie := resp.Cookies()[0]
	if cookie.Name != "whatsapp_mcp_owner" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != int(sessionTTL.Seconds()) {
		t.Fatalf("cookie %+v", cookie)
	}
	signedIn := map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}
	if status, _ := call(t, "GET", base+"/access", signedIn); status != http.StatusOK {
		t.Fatalf("signed in: status = %d", status)
	}

	fresh := loginLink(t, base, testOwnerKey, "/access", time.Now())
	// A valid signature does not make a foreign target acceptable.
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	foreign := url.Values{"nonce": {"n"}, "ts": {ts}, "to": {"//evil.example"},
		"sig": {signLink([]byte(testOwnerKey), "n", ts, "//evil.example")}}

	for name, bad := range map[string]string{
		"used twice":     link,
		"expired":        loginLink(t, base, testOwnerKey, "/access", time.Now().Add(-linkTTL-time.Second)),
		"future":         loginLink(t, base, testOwnerKey, "/access", time.Now().Add(time.Hour)),
		"other key":      loginLink(t, base, "fake-mcp-token", "/access", time.Now()),
		"altered nonce":  strings.Replace(fresh, "nonce=", "nonce=A", 1),
		"altered target": strings.Replace(fresh, "to=%2Faccess", "to=%2Fpair", 1),
		"foreign target": base + loginPath + "?" + foreign.Encode(),
		"unsigned":       base + loginPath,
	} {
		resp := redeem(t, bad)
		if resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 || resp.Header.Get("Location") != "" {
			t.Errorf("%s: status %d, %d cookies", name, resp.StatusCode, len(resp.Cookies()))
		}
	}

	// Twelve hours later the session is gone.
	s.owner.mu.Lock()
	s.owner.now = func() time.Time { return time.Now().Add(sessionTTL + time.Second) }
	s.owner.mu.Unlock()
	if status, _ := call(t, "GET", base+"/access", signedIn); status != http.StatusUnauthorized {
		t.Fatalf("expired session: status = %d", status)
	}
}

func TestLoginLinkRefusesForeignTargets(t *testing.T) {
	for _, target := range []string{"", "/", "/mcp", "//evil.example", "http://evil.example/", "/approvals/approve"} {
		if link, err := LoginLink("127.0.0.1:8765", testOwnerKey, target, time.Now()); err == nil {
			t.Errorf("%q: link %q; want an error", target, link)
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
