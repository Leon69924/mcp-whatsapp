package main

import (
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/sealjay/mcp-whatsapp/internal/daemon"
)

const ownerKeyFlagUsage = "key of the owner pages, mode 0600 (default: ~/.config/whatsapp-mcp/owner-key, env WHATSAPP_MCP_OWNER_KEY_FILE)"

// resolveOwnerKeyFile applies the -owner-key-file /
// WHATSAPP_MCP_OWNER_KEY_FILE / default precedence.
func resolveOwnerKeyFile(flagValue string, getenv func(string) string, home func() (string, error)) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if env := getenv("WHATSAPP_MCP_OWNER_KEY_FILE"); env != "" {
		return env, nil
	}
	dir, err := home()
	if err != nil {
		return "", fmt.Errorf("owner key: %w", err)
	}
	return filepath.Join(dir, ".config", "whatsapp-mcp", "owner-key"), nil
}

// loadOwnerKey reads the owner key. It must differ from the MCP token, which
// MCP clients hold.
func loadOwnerKey(path, mcpToken string) (string, error) {
	key, err := daemon.LoadSecret(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("owner key: %w\ncreate it with `whatsapp-mcp owner-key`", err)
	}
	if err != nil {
		return "", fmt.Errorf("owner key: %w", err)
	}
	if key == mcpToken {
		return "", errors.New("the owner key must differ from the MCP token")
	}
	return key, nil
}

// runOwnerKey creates the owner key file.
func runOwnerKey(args []string) int {
	fs := flag.NewFlagSet("owner-key", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	flagValue := fs.String("owner-key-file", "", ownerKeyFlagUsage)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	path, err := resolveOwnerKeyFile(*flagValue, os.Getenv, os.UserHomeDir)
	if err == nil {
		err = daemon.CreateSecret(path)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "owner key written to %s\n", path)
	return 0
}

// runOpen prints a one-time sign-in link and hands it to the browser.
func runOpen(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: whatsapp-mcp open [-print] [-addr host:port] [-owner-key-file FILE] [/approvals|/access|/pair]")
		fs.PrintDefaults()
	}
	printOnly := fs.Bool("print", false, "only print the sign-in link")
	addr := fs.String("addr", "", "address of the running daemon (default: 127.0.0.1:8765, env WHATSAPP_MCP_ADDR)")
	flagValue := fs.String("owner-key-file", "", ownerKeyFlagUsage)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	target := "/approvals"
	switch fs.NArg() {
	case 0:
	case 1:
		target = fs.Arg(0)
	default:
		fs.Usage()
		return 2
	}
	path, err := resolveOwnerKeyFile(*flagValue, os.Getenv, os.UserHomeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	key, err := loadOwnerKey(path, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	link, err := daemon.OpenLink(resolveAddr(*addr), key, target, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *printOnly {
		fmt.Fprintln(stdout, link)
		return 0
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if err := openInBrowser(opener, link, os.Getenv("XDG_RUNTIME_DIR"), redirectLifetime); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n`whatsapp-mcp open -print` prints the link instead\n", err)
		return 1
	}
	return 0
}

// redirectLifetime is how long the browser has to read the redirect file.
const redirectLifetime = 10 * time.Second

// openInBrowser hands link to the browser through a file only this user can
// read: an argument would show up in the process list. The file is removed
// after lifetime, or by the next call.
func openInBrowser(opener, link, runtimeDir string, lifetime time.Duration) error {
	if err := checkRuntimeDir(runtimeDir); err != nil {
		return err
	}
	path := filepath.Join(runtimeDir, "whatsapp-mcp-open.html")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "<!doctype html>\n<meta charset=\"utf-8\">\n<meta http-equiv=\"refresh\" content=\"0;url=%s\">\n", html.EscapeString(link))
	if err := errors.Join(werr, f.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}
	cmd := exec.Command(opener, path)
	if err := cmd.Start(); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", opener, err), os.Remove(path))
	}
	// An opener that starts the browser itself returns only when that closes.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	expired := time.After(lifetime)
	select {
	case err := <-done:
		if err != nil {
			return errors.Join(fmt.Errorf("%s: %w", opener, err), os.Remove(path))
		}
		<-expired
	case <-expired:
	}
	return os.Remove(path)
}
