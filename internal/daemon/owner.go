package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The owner pages decide what a model may do, and other local processes can
// reach a loopback port: agents in a sandbox that shares the network, other
// users. Only whoever can read the owner key file gets in. `whatsapp-mcp open`
// signs a short-lived one-time link with that key, and the link is exchanged
// for a session cookie. The key itself never leaves the file.
//
// Browsers send a cookie for a host to every port of it, so the pages live on a
// host of their own, <label>.localhost, with a new random label at each start.
// `open` asks the running service for the label; request and answer are signed
// with the owner key, so neither a stranger learns the label nor does a process
// that took over the port get a sign-in link. All signatures name the port, so
// an exchange relayed from another port does not verify.

const (
	linkTTL = time.Minute
	// linkSkew tolerates the clock moving back between `open` and the click.
	linkSkew   = 5 * time.Second
	sessionTTL = 12 * time.Hour
	// sessionCookie must differ from chat-local's: cookies are shared between
	// the ports of 127.0.0.1.
	sessionCookie = "whatsapp_mcp_owner"
	loginPath     = "/login"
	openPath      = "/open"
	loginNeeded   = "sign-in required: run `whatsapp-mcp open` on this machine"
)

var errLoginLink = errors.New("this sign-in link is not valid, has expired or was used already: run `whatsapp-mcp open` again")

// loginTargets is where a sign-in may lead.
var loginTargets = map[string]bool{"/approvals": true, "/access": true, "/pair": true}

// OpenLink asks the service listening on addr for its current host and returns
// a one-time sign-in link to the owner page at target.
func OpenLink(addr, key, target string, now time.Time) (string, error) {
	if !loginTargets[target] {
		return "", fmt.Errorf("not an owner page: %q (use /approvals, /access or /pair)", target)
	}
	label, err := askLabel(addr, key, now)
	if err != nil {
		return "", err
	}
	return loginLink(addr, label, key, target, now)
}

func loginLink(addr, label, key, target string, now time.Time) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("service address: %w", err)
	}
	nonce := rand.Text()
	issued := strconv.FormatInt(now.Unix(), 10)
	query := url.Values{"nonce": {nonce}, "ts": {issued}, "to": {target}, "sig": {sign(key, "login", port, nonce, issued, label, target)}}
	return (&url.URL{Scheme: "http", Host: pageHost(label, port), Path: loginPath, RawQuery: query.Encode()}).String(), nil
}

// askLabel fetches the label of the running service and verifies that the
// answer comes from a holder of the owner key.
func askLabel(addr, key string, now time.Time) (string, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("service address: %w", err)
	}
	nonce := rand.Text()
	issued := strconv.FormatInt(now.Unix(), 10)
	query := url.Values{"nonce": {nonce}, "ts": {issued}, "sig": {sign(key, "open request", port, nonce, issued)}}
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Get((&url.URL{Scheme: "http", Host: addr, Path: openPath, RawQuery: query.Encode()}).String())
	if err != nil {
		return "", fmt.Errorf("the service at %s does not answer (is it running?): %w", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the service at %s refused the request (%s): does it use the same owner key?", addr, resp.Status)
	}
	var answer openAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&answer); err != nil {
		return "", fmt.Errorf("unreadable answer from %s: %w", addr, err)
	}
	if !hmac.Equal([]byte(answer.MAC), []byte(sign(key, "open answer", port, nonce, answer.Label))) {
		return "", fmt.Errorf("the answer from %s does not verify: another program may be listening on that port", addr)
	}
	return answer.Label, nil
}

type openAnswer struct {
	Label string `json:"label"`
	MAC   string `json:"mac"`
}

// sign is the HMAC of parts under the owner key, separated by domain.
func sign(key, domain string, parts ...string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte("whatsapp-mcp " + domain + "\n" + strings.Join(parts, "\n")))
	return hex.EncodeToString(m.Sum(nil))
}

func pageHost(label, port string) string { return label + ".localhost:" + port }

// ownerGate holds the host label, used nonces and live sessions. All are in
// memory only, so a restart signs everybody out and voids earlier links.
type ownerGate struct {
	key   string
	label string
	// port is the bound port, set before the first request is served.
	port    string
	started time.Time
	now     func() time.Time

	mu       sync.Mutex
	used     map[string]time.Time // nonce -> when it may be forgotten
	sessions map[string]time.Time // cookie value -> expiry
}

func newOwnerGate(key string) *ownerGate {
	return &ownerGate{
		key: key, label: strings.ToLower(rand.Text()), started: time.Now(), now: time.Now,
		used: map[string]time.Time{}, sessions: map[string]time.Time{},
	}
}

// consume accepts a signed nonce once, while it is fresh and only if it was
// issued since the service started.
func (g *ownerGate) consume(nonce, issued string) bool {
	unix, err := strconv.ParseInt(issued, 10, 64)
	if err != nil || nonce == "" {
		return false
	}
	now, at := g.now(), time.Unix(unix, 0)
	// Timestamps are whole seconds.
	if at.Before(g.started.Truncate(time.Second)) || at.After(now.Add(linkSkew)) || now.After(at.Add(linkTTL)) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for n, until := range g.used {
		if now.After(until) {
			delete(g.used, n)
		}
	}
	if _, ok := g.used[nonce]; ok {
		return false
	}
	g.used[nonce] = at.Add(linkTTL)
	return true
}

// open tells a holder of the owner key the label of this start.
func (g *ownerGate) open(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query := r.URL.Query()
	nonce, issued := query.Get("nonce"), query.Get("ts")
	if !hmac.Equal([]byte(query.Get("sig")), []byte(sign(g.key, "open request", g.port, nonce, issued))) || !g.consume(nonce, issued) {
		http.Error(w, loginNeeded, http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(openAnswer{Label: g.label, MAC: sign(g.key, "open answer", g.port, nonce, g.label)})
}

// redeem consumes a sign-in link and returns a new session and the page the
// link leads to.
func (g *ownerGate) redeem(query url.Values) (session, target string, err error) {
	nonce, issued, target := query.Get("nonce"), query.Get("ts"), query.Get("to")
	if !loginTargets[target] || !hmac.Equal([]byte(query.Get("sig")), []byte(sign(g.key, "login", g.port, nonce, issued, g.label, target))) || !g.consume(nonce, issued) {
		return "", "", errLoginLink
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for s, expiry := range g.sessions {
		if now.After(expiry) {
			delete(g.sessions, s)
		}
	}
	session = rand.Text()
	g.sessions[session] = now.Add(sessionTTL)
	return session, target, nil
}

// onPageHost serves next only under this start's page host. The other loopback
// names get the sign-in sentence, everything else is refused.
func (g *ownerGate) onPageHost(boundAddr func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, boundPort, err := net.SplitHostPort(boundAddr())
		if err == nil && r.Host == pageHost(g.label, boundPort) {
			next.ServeHTTP(w, r)
			return
		}
		host, port, splitErr := net.SplitHostPort(r.Host)
		if err == nil && splitErr == nil && port == boundPort && isLoopbackName(host) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, loginNeeded, http.StatusUnauthorized)
			return
		}
		http.Error(w, "host: the owner pages are served only under the address `whatsapp-mcp open` gives", http.StatusMisdirectedRequest)
	})
}

func (g *ownerGate) signedIn(r *http.Request) bool {
	cookie, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	expiry, ok := g.sessions[cookie.Value]
	return ok && g.now().Before(expiry)
}

// require lets only a signed-in owner through.
func (g *ownerGate) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.signedIn(r) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, loginNeeded, http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (g *ownerGate) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	session, target, err := g.redeem(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: session, Path: "/", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	// Not a redirect: the browser comes here from the local file `open` wrote,
	// and would withhold a SameSite=Strict cookie for the rest of that
	// cross-site navigation. A refresh from this page is same-site, and the
	// link still leaves the address bar.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, "<!doctype html>\n<meta charset=\"utf-8\">\n<meta http-equiv=\"refresh\" content=\"0;url=%s\">\n<p><a href=\"%s\">Continue</a></p>\n", target, target)
}

// LoadSecret reads a token or key from a file only its owner can read.
func LoadSecret(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	// Windows has no POSIX mode bits; os.Stat reports 0666 for every file.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must not be readable by group or others (mode %04o; use chmod 600)", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(raw))
	if secret == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return secret, nil
}

// CreateSecret writes random content to a new file only its owner can read.
// It never overwrites.
func CreateSecret(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s exists already; it is not overwritten", path)
	}
	if err != nil {
		return err
	}
	_, werr := f.WriteString(hex.EncodeToString(raw) + "\n")
	return errors.Join(werr, f.Close())
}

// listenLoopback listens on addr and on the same port of 127.0.0.1 and ::1: a
// browser may resolve <label>.localhost to either, and whoever held the other
// one would receive the sign-in link and the session cookie. The first
// listener is the one of addr. Only a machine without IPv6 goes without ::1.
func listenLoopback(addr string) ([]net.Listener, error) {
	first, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen: %w", err)
	}
	listeners := []net.Listener{first}
	bound, ok := first.Addr().(*net.TCPAddr)
	if !ok {
		return nil, errors.Join(fmt.Errorf("listen: %s is not a TCP address", first.Addr()), first.Close())
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		if bound.IP.Equal(net.ParseIP(host)) {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(bound.Port)))
		if host == "::1" && (errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT)) {
			continue
		}
		if err != nil {
			for _, open := range listeners {
				err = errors.Join(err, open.Close())
			}
			return nil, fmt.Errorf("listen: the port must be free on 127.0.0.1 and ::1: %w", err)
		}
		listeners = append(listeners, ln)
	}
	return listeners, nil
}
