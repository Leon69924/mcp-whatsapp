package main

import (
	"errors"
	"flag"
	"fmt"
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
	link, err := daemon.LoginLink(resolveAddr(*addr), key, target, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Fprintln(stdout, link)
	if *printOnly {
		return 0
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if err := exec.Command(opener, link).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "%s (open the link above within a minute): %v\n", opener, err)
		return 1
	}
	return 0
}
