//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/daemon"
	"github.com/sealjay/mcp-whatsapp/internal/store"
)

// harness runs ./bin/whatsapp-mcp serve on an OS-assigned loopback port
// and offers a typed MCP tool-call helper.
type harness struct {
	t    *testing.T
	cmd  *exec.Cmd
	addr string
	// token, when set, is the daemon's bearer token; callToolModern sends it.
	token string
}

// newHarness starts a daemon on a fresh store. Every JID in allowRead is put on
// the read allowlist first, because the default is that nothing is readable.
func newHarness(t *testing.T, allowRead ...string) *harness {
	t.Helper()
	return startHarness(t, "", nil, allowRead)
}

// newConfirmHarness starts a daemon with a bearer token on /mcp and
// confirmation in the client enabled (WHATSAPP_MCP_CLIENT_CONFIRM=1).
func newConfirmHarness(t *testing.T) *harness {
	t.Helper()
	const token = "e2e-token"
	return startHarness(t, token, []string{"WHATSAPP_MCP_TOKEN=" + token, "WHATSAPP_MCP_CLIENT_CONFIRM=1"}, nil)
}

// startHarness runs the daemon with env added to the test's environment.
func startHarness(t *testing.T, token string, env, allowRead []string) *harness {
	t.Helper()
	repo := repoRoot(t)
	bin := filepath.Join(repo, "bin", "whatsapp-mcp")
	storeDir := t.TempDir()
	seedAllowlist(t, storeDir, allowRead)
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	// Build if missing.
	if _, err := os.Stat(bin); os.IsNotExist(err) {
		build := exec.Command("make", "build")
		build.Dir = repo
		build.Stdout, build.Stderr = os.Stderr, os.Stderr
		if err := build.Run(); err != nil {
			t.Fatalf("make build: %v", err)
		}
	}

	ownerKeyFile := filepath.Join(t.TempDir(), "owner-key")
	if err := daemon.CreateSecret(ownerKeyFile); err != nil {
		t.Fatalf("owner key: %v", err)
	}
	ownerKey, err := daemon.LoadSecret(ownerKeyFile)
	if err != nil {
		t.Fatalf("owner key: %v", err)
	}

	cmd := exec.Command(bin, "-store", storeDir, "serve", "-addr", addr)
	cmd.Env = append(os.Environ(), "WHATSAPP_MCP_OWNER_KEY_FILE="+ownerKeyFile)
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}

	h := &harness{t: t, cmd: cmd, addr: addr, token: token}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	h.waitForReady(ownerKey, 5*time.Second)
	return h
}

// seedAllowlist writes the read allowlist before the daemon opens the store.
func seedAllowlist(t *testing.T, storeDir string, jids []string) {
	t.Helper()
	if len(jids) == 0 {
		return
	}
	st, err := store.Open(storeDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	for _, jid := range jids {
		if err := st.AddReadAllowlist(context.Background(), jid); err != nil {
			t.Fatalf("allowlist %s: %v", jid, err)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Dir(wd)
}

// waitForReady signs in to /pair until it responds 200, or fails the test
// after d.
func (h *harness) waitForReady(ownerKey string, d time.Duration) {
	h.t.Helper()
	// *.localhost is dialled at the daemon, as a browser would.
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, h.addr)
	}}}
	deadline := time.Now().Add(d)
	var last error
	for time.Now().Before(deadline) {
		if last = signInToPair(client, h.addr, ownerKey); last == nil {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	h.t.Fatalf("daemon not ready on http://%s after %s: %v", h.addr, d, last)
}

// signInToPair redeems a sign-in link and loads the pairing page with its cookie.
func signInToPair(client *http.Client, addr, ownerKey string) error {
	link, err := daemon.OpenLink(addr, ownerKey, "/pair", time.Now())
	if err != nil {
		return err
	}
	login, err := client.Get(link) //nolint:noctx
	if err != nil {
		return err
	}
	_ = login.Body.Close()
	page, err := login.Request.URL.Parse("/pair")
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodGet, page.String(), nil)
	if err != nil {
		return err
	}
	for _, cookie := range login.Cookies() {
		req.AddCookie(cookie)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pair page: %s", resp.Status)
	}
	return nil
}

// toolResult mirrors the MCP tool-call response shape we care about.
type toolResult struct {
	IsError bool
	Text    string
}

// callTool POSTs an MCP tools/call request and returns the first text content
// of the result plus the isError flag. Fails the test on transport errors or
// malformed responses.
func (h *harness) callTool(name string, args map[string]any) toolResult {
	h.t.Helper()
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	}
	buf, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+h.addr+"/mcp", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("POST /mcp: status %d body=%s", resp.StatusCode, rawResp)
	}

	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResp, &envelope); err != nil {
		// Maybe SSE — strip 'data: ' prefix and retry.
		body := string(rawResp)
		if strings.HasPrefix(body, "event:") || strings.Contains(body, "\ndata: ") || strings.HasPrefix(body, "data: ") {
			// Find the first data: line.
			for _, line := range strings.Split(body, "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "data: ") {
					data := strings.TrimPrefix(line, "data: ")
					if err := json.Unmarshal([]byte(data), &envelope); err == nil {
						goto decoded
					}
				}
			}
			h.t.Fatalf("no decodable data: line in SSE response: %s", rawResp)
		} else {
			h.t.Fatalf("decode response: %v (body=%s)", err, rawResp)
		}
	}
decoded:

	if envelope.Error != nil {
		h.t.Fatalf("JSON-RPC error: %s", envelope.Error.Message)
	}
	res := toolResult{IsError: envelope.Result.IsError}
	if len(envelope.Result.Content) > 0 {
		res.Text = envelope.Result.Content[0].Text
	}
	return res
}

// initializeMCP performs the legacy (pre-2026-07-28) handshake that older
// clients still send. The server is stateless, so it must succeed without
// minting an Mcp-Session-Id; later requests carry no session header.
func (h *harness) initializeMCP() {
	h.t.Helper()
	body := map[string]any{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "e2e-harness", "version": "0.0.0"},
		},
	}
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, "http://"+h.addr+"/mcp", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("initialize: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("initialize: status %d", resp.StatusCode)
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		h.t.Fatalf("stateless server minted Mcp-Session-Id %q", sid)
	}
}

// modernResult is a 2026-07-28 tools/call result, including the input request
// a gated tool answers with when the client can confirm.
type modernResult struct {
	ResultType    string `json:"resultType"`
	RequestState  string `json:"requestState"`
	IsError       bool   `json:"isError"`
	InputRequests map[string]struct {
		Method string `json:"method"`
		Params struct {
			Message string `json:"message"`
		} `json:"params"`
	} `json:"inputRequests"`
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
}

func (r modernResult) text() string {
	if len(r.Content) == 0 {
		return ""
	}
	return r.Content[0].Text
}

// callToolModern POSTs a 2026-07-28 tools/call (no initialize; version and
// client capabilities in _meta) with the harness's bearer token, if any. When
// roundTrip is non-nil it is merged into params, carrying requestState and
// inputResponses of a retry.
func (h *harness) callToolModern(name string, args, caps, roundTrip map[string]any) modernResult {
	h.t.Helper()
	resp, raw := h.postModern(name, args, caps, roundTrip, h.token)
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("tools/call %s: status %d: %s", name, resp.StatusCode, raw)
	}
	var envelope struct {
		Result *modernResult `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Result == nil {
		h.t.Fatalf("tools/call %s: undecodable result %s (%v)", name, raw, err)
	}
	return *envelope.Result
}

// postModern sends the request behind callToolModern with the given bearer
// token ("" sends none) and returns the raw response.
func (h *harness) postModern(name string, args, caps, roundTrip map[string]any, token string) (*http.Response, []byte) {
	h.t.Helper()
	params := map[string]any{
		"name":      name,
		"arguments": args,
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": caps,
		},
	}
	for k, v := range roundTrip {
		params[k] = v
	}
	buf, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	req, _ := http.NewRequest(http.MethodPost, "http://"+h.addr+"/mcp", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", name)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("POST tools/call: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}
