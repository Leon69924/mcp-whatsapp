package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/daemon"
)

func TestIsLoopbackAddr(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8765": true,
		"127.0.0.1:0":    true,
		"[::1]:8765":     true,
		"localhost:8765": true,
		"0.0.0.0:8765":   false,
		"192.168.1.1:80": false,
		"10.0.0.1:8765":  false,
	}
	for addr, want := range cases {
		t.Run(addr, func(t *testing.T) {
			if got := isLoopbackAddr(addr); got != want {
				t.Fatalf("isLoopbackAddr(%q): want %v, got %v", addr, want, got)
			}
		})
	}
}

func envOf(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func TestResolveApprovalConfig(t *testing.T) {
	cfg, err := resolveApprovalConfig("http://127.0.0.1:8765", envOf(nil))
	if err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if cfg.TTL != 24*time.Hour || cfg.Notify || cfg.BaseURL != "http://127.0.0.1:8765" {
		t.Fatalf("defaults = %+v", cfg)
	}

	cfg, err = resolveApprovalConfig("http://x", envOf(map[string]string{
		"WHATSAPP_MCP_APPROVAL_TTL": "90m",
		"WHATSAPP_MCP_NOTIFY":       "1",
	}))
	if err != nil || cfg.TTL != 90*time.Minute || !cfg.Notify {
		t.Fatalf("configured = %+v, %v", cfg, err)
	}

	if cfg, _ = resolveApprovalConfig("http://x", envOf(map[string]string{"WHATSAPP_MCP_NOTIFY": "true"})); cfg.Notify {
		t.Fatal("only WHATSAPP_MCP_NOTIFY=1 enables notifications")
	}
}

func TestResolveApprovalConfig_RejectsBadTTL(t *testing.T) {
	for _, raw := range []string{"tomorrow", "24", "0s", "-1h"} {
		_, err := resolveApprovalConfig("http://x", envOf(map[string]string{"WHATSAPP_MCP_APPROVAL_TTL": raw}))
		if err == nil || !strings.Contains(err.Error(), "WHATSAPP_MCP_APPROVAL_TTL") {
			t.Fatalf("TTL %q: error = %v; want one naming the variable", raw, err)
		}
	}
}

func TestResolveApprovalConfig_ClientConfirmIsOptIn(t *testing.T) {
	for raw, want := range map[string]bool{"": false, "0": false, "1": true} {
		cfg, err := resolveApprovalConfig("http://x", envOf(map[string]string{"WHATSAPP_MCP_CLIENT_CONFIRM": raw}))
		if err != nil || cfg.ClientConfirm != want {
			t.Fatalf("WHATSAPP_MCP_CLIENT_CONFIRM=%q: ClientConfirm = %v, %v; want %v", raw, cfg.ClientConfirm, err, want)
		}
	}
	if _, err := resolveApprovalConfig("http://x", envOf(map[string]string{"WHATSAPP_MCP_CLIENT_CONFIRM": "true"})); err == nil {
		t.Fatal("WHATSAPP_MCP_CLIENT_CONFIRM=true: want an error, not a silent off")
	}
}

func TestResolveAuthToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	good := write("token", "s3cret\n", 0o600)

	if got, err := resolveAuthToken(envOf(nil)); err != nil || got != "" {
		t.Fatalf("unset: %q, %v; want no token", got, err)
	}
	if got, err := resolveAuthToken(envOf(map[string]string{"WHATSAPP_MCP_TOKEN": "inline"})); err != nil || got != "inline" {
		t.Fatalf("inline: %q, %v", got, err)
	}
	if got, err := resolveAuthToken(envOf(map[string]string{"WHATSAPP_MCP_TOKEN_FILE": good})); err != nil || got != "s3cret" {
		t.Fatalf("file: %q, %v; want the trimmed token", got, err)
	}
	refused := map[string]map[string]string{
		"both":    {"WHATSAPP_MCP_TOKEN": "inline", "WHATSAPP_MCP_TOKEN_FILE": good},
		"missing": {"WHATSAPP_MCP_TOKEN_FILE": filepath.Join(dir, "nope")},
		"empty":   {"WHATSAPP_MCP_TOKEN_FILE": write("empty", "\n", 0o600)},
	}
	if runtime.GOOS != "windows" {
		refused["group-readable"] = map[string]string{"WHATSAPP_MCP_TOKEN_FILE": write("loose", "s3cret", 0o640)}
	}
	for name, env := range refused {
		if got, err := resolveAuthToken(envOf(env)); err == nil {
			t.Errorf("%s: token %q; want an error", name, got)
		}
	}
}

// Confirmation in the client without a token on /mcp would let any local
// process confirm its own actions, so serve refuses to start.
func TestRunServe_ClientConfirmRequiresToken(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_ADDR", "127.0.0.1:0")
	t.Setenv("WHATSAPP_MCP_CLIENT_CONFIRM", "1")
	t.Setenv("WHATSAPP_MCP_TOKEN", "")
	t.Setenv("WHATSAPP_MCP_TOKEN_FILE", "")
	if code := runServe(t.TempDir(), nil, nil); code != 2 {
		t.Fatalf("runServe exit code = %d; want 2", code)
	}
}

// keyFile writes an owner key file and returns its path.
func keyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "owner-key")
	if err := os.WriteFile(path, []byte(content+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadOwnerKey_Refusals(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "owner-key")
	if _, err := loadOwnerKey(missing, "token"); err == nil || !strings.Contains(err.Error(), "whatsapp-mcp owner-key") {
		t.Fatalf("missing key: %v; want one naming the command", err)
	}
	if _, err := loadOwnerKey(keyFile(t, "same"), "same"); err == nil || !strings.Contains(err.Error(), "differ") {
		t.Fatalf("key equal to the token: %v", err)
	}
}

func TestRunServe_RefusesWithoutUsableOwnerKey(t *testing.T) {
	t.Setenv("WHATSAPP_MCP_ADDR", "127.0.0.1:0")
	t.Setenv("WHATSAPP_MCP_CLIENT_CONFIRM", "")
	t.Setenv("WHATSAPP_MCP_TOKEN", "same")
	t.Setenv("WHATSAPP_MCP_TOKEN_FILE", "")
	for name, path := range map[string]string{"missing": filepath.Join(t.TempDir(), "none"), "equal to token": keyFile(t, "same")} {
		t.Setenv("WHATSAPP_MCP_OWNER_KEY_FILE", path)
		if code := runServe(t.TempDir(), nil, nil); code != 2 {
			t.Errorf("%s: runServe exit code = %d; want 2", name, code)
		}
	}
}

func TestRunOwnerKey_CreatesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config", "owner-key")
	t.Setenv("WHATSAPP_MCP_OWNER_KEY_FILE", path)
	if code := runOwnerKey(nil); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	first, err := daemon.LoadSecret(path)
	if err != nil || len(first) != 64 {
		t.Fatalf("key of length %d, %v", len(first), err)
	}
	if code := runOwnerKey(nil); code != 1 {
		t.Fatalf("second run: exit code = %d; want 1", code)
	}
	if again, err := daemon.LoadSecret(path); err != nil || again != first {
		t.Fatalf("key was overwritten: %v", err)
	}
}

// idleDriver is a paired WhatsApp client that does nothing.
type idleDriver struct{}

func (idleDriver) IsLoggedIn() bool { return true }
func (idleDriver) StartPairing(context.Context, func(string), func()) error {
	return nil
}
func (idleDriver) Connect(context.Context, func()) error { return nil }
func (idleDriver) Logout(context.Context) error          { return nil }
func (idleDriver) Disconnect()                           {}

// startDaemon runs a daemon with the given owner key and returns its address.
func startDaemon(t *testing.T, key string) string {
	t.Helper()
	d, err := daemon.New(daemon.Config{Addr: "127.0.0.1:0", Driver: idleDriver{}, OwnerKey: key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = d.Run(ctx) }()
	for deadline := time.Now().Add(2 * time.Second); d.BoundAddr() == ""; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
	}
	return d.BoundAddr()
}

func TestRunOpen_PrintsLinkToAnOwnerPageOnly(t *testing.T) {
	addr := startDaemon(t, "fake-owner-key")
	t.Setenv("WHATSAPP_MCP_ADDR", addr)
	t.Setenv("WHATSAPP_MCP_OWNER_KEY_FILE", keyFile(t, "fake-owner-key"))
	for args, target := range map[string]string{"": "/approvals", "/access": "/access", "/pair": "/pair"} {
		var out strings.Builder
		if code := runOpen(append([]string{"-print"}, strings.Fields(args)...), &out); code != 0 {
			t.Fatalf("open %q: exit code = %d", args, code)
		}
		link, err := url.Parse(strings.TrimSpace(out.String()))
		if err != nil || !strings.HasSuffix(link.Hostname(), ".localhost") || link.Path != "/login" || link.Query().Get("to") != target {
			t.Fatalf("open %q: link %q, %v", args, out.String(), err)
		}
		if strings.Contains(out.String(), "fake-owner-key") {
			t.Fatal("key in link")
		}
	}
	for _, target := range []string{"/mcp", "//evil.example", "http://evil.example/", "/pair/reset"} {
		var out strings.Builder
		if code := runOpen([]string{"-print", target}, &out); code == 0 || out.Len() != 0 {
			t.Errorf("open %q: exit code = %d, output %q; want a refusal", target, code, out.String())
		}
	}
	// A service with another key does not get a link.
	t.Setenv("WHATSAPP_MCP_OWNER_KEY_FILE", keyFile(t, "another-fake-key"))
	var out strings.Builder
	if code := runOpen([]string{"-print"}, &out); code != 1 || out.Len() != 0 {
		t.Fatalf("other key: exit code = %d, output %q", code, out.String())
	}
}

// The link reaches the opener in a private file, never as an argument.
func TestOpenInBrowser_PassesAPrivateFileNotTheLink(t *testing.T) {
	dir, seen := t.TempDir(), t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	opener := filepath.Join(t.TempDir(), "opener")
	script := "#!/bin/sh\nprintf '%s' \"$*\" > " + seen + "/args\nls -l \"$1\" > " + seen + "/mode\ncp \"$1\" " + seen + "/file\n"
	if err := os.WriteFile(opener, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	link := "http://abc.localhost:1/login?nonce=n&sig=s"
	if err := openInBrowser(opener, link, dir, time.Second); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(seen, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	path := filepath.Join(dir, "whatsapp-mcp-open.html")
	if read("args") != path {
		t.Fatalf("arguments %q", read("args"))
	}
	if !strings.HasPrefix(read("mode"), "-rw-------") {
		t.Fatalf("mode %q", read("mode"))
	}
	if !strings.Contains(read("file"), "url=http://abc.localhost:1/login?nonce=n&amp;sig=s") {
		t.Fatalf("file %q", read("file"))
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the file stayed", err)
	}
}

func TestOpenInBrowser_RefusesWithoutAPrivateRuntimeDir(t *testing.T) {
	loose := t.TempDir()
	if err := os.Chmod(loose, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{"unset": "", "missing": filepath.Join(loose, "none"), "open to others": loose} {
		err := openInBrowser("/bin/false", "http://x", dir, time.Second)
		if err == nil || !strings.Contains(err.Error(), "XDG_RUNTIME_DIR") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
