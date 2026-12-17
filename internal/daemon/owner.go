package daemon

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The owner pages decide what a model may do, and other local processes can
// reach a loopback port: agents in a sandbox that shares the network, other
// users. Only whoever can read the owner key file gets in. `whatsapp-mcp open`
// signs a short-lived one-time link with that key, and the link is exchanged
// for a session cookie. The key itself never leaves the file.

const (
	linkTTL = time.Minute
	// linkSkew tolerates the clock moving back between `open` and the click.
	linkSkew   = 5 * time.Second
	sessionTTL = 12 * time.Hour
	// sessionCookie must differ from chat-local's: cookies are shared between
	// the ports of 127.0.0.1.
	sessionCookie = "whatsapp_mcp_owner"
	loginPath     = "/login"
	loginNeeded   = "sign-in required: run `whatsapp-mcp open` on this machine"
)

var errLoginLink = errors.New("this sign-in link is not valid, has expired or was used already: run `whatsapp-mcp open` again")

// loginTargets is where a sign-in may lead.
var loginTargets = map[string]bool{"/approvals": true, "/access": true, "/pair": true}

// LoginLink is the one-time sign-in link for the service listening on addr,
// leading to the owner page at target.
func LoginLink(addr, key, target string, now time.Time) (string, error) {
	if !loginTargets[target] {
		return "", fmt.Errorf("not an owner page: %q (use /approvals, /access or /pair)", target)
	}
	nonce := rand.Text()
	issued := strconv.FormatInt(now.Unix(), 10)
	query := url.Values{"nonce": {nonce}, "ts": {issued}, "to": {target}, "sig": {signLink([]byte(key), nonce, issued, target)}}
	return (&url.URL{Scheme: "http", Host: addr, Path: loginPath, RawQuery: query.Encode()}).String(), nil
}

func signLink(key []byte, nonce, issued, target string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("whatsapp-mcp login\n" + nonce + "\n" + issued + "\n" + target))
	return hex.EncodeToString(m.Sum(nil))
}

// ownerGate holds used links and live sessions. Both are in memory only, so a
// restart signs everybody out; a link older than the restart is at most
// linkTTL old.
type ownerGate struct {
	key []byte
	now func() time.Time

	mu       sync.Mutex
	used     map[string]time.Time // link nonce -> when it may be forgotten
	sessions map[string]time.Time // cookie value -> expiry
}

func newOwnerGate(key string) *ownerGate {
	return &ownerGate{key: []byte(key), now: time.Now, used: map[string]time.Time{}, sessions: map[string]time.Time{}}
}

// redeem consumes a sign-in link and returns a new session and the page the
// link leads to.
func (g *ownerGate) redeem(query url.Values) (session, target string, err error) {
	nonce, issued, target := query.Get("nonce"), query.Get("ts"), query.Get("to")
	if nonce == "" || !loginTargets[target] || !hmac.Equal([]byte(query.Get("sig")), []byte(signLink(g.key, nonce, issued, target))) {
		return "", "", errLoginLink
	}
	unix, err := strconv.ParseInt(issued, 10, 64)
	if err != nil {
		return "", "", errLoginLink
	}
	now, at := g.now(), time.Unix(unix, 0)
	if at.After(now.Add(linkSkew)) || now.After(at.Add(linkTTL)) {
		return "", "", errLoginLink
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	for n, until := range g.used {
		if now.After(until) {
			delete(g.used, n)
		}
	}
	if _, ok := g.used[nonce]; ok {
		return "", "", errLoginLink
	}
	g.used[nonce] = at.Add(linkTTL)
	for s, expiry := range g.sessions {
		if now.After(expiry) {
			delete(g.sessions, s)
		}
	}
	session = rand.Text()
	g.sessions[session] = now.Add(sessionTTL)
	return session, target, nil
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
	// The link leaves the address bar.
	http.Redirect(w, r, target, http.StatusSeeOther)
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
