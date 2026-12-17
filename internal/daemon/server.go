package daemon

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// pairDriver is the minimal surface the Server needs from the underlying
// WhatsApp client. Production wiring (cmd/whatsapp-mcp/production_driver.go)
// satisfies this via *client.Client. Tests substitute a fake.
type pairDriver interface {
	IsLoggedIn() bool
	// StartPairing begins an unpaired session. onQR is invoked every time
	// whatsmeow emits a new pairing code. onSuccess is invoked once
	// pairing succeeds.
	StartPairing(ctx context.Context, onQR func(code string), onSuccess func()) error
	// Connect attaches event handlers (including LoggedOut) on an already-
	// paired session. onLoggedOut fires when the remote device revokes the
	// session.
	Connect(ctx context.Context, onLoggedOut func()) error
	Logout(ctx context.Context) error
	Disconnect()
}

// Config configures a daemon Server. Addr may be "host:port" or "host:0"
// (the latter only for tests). MCPMount, if non-nil, is called once the
// mux is being built so the caller can attach additional handlers (in
// practice, the /mcp Streamable HTTP handler from internal/mcp).
//
// OwnerKey signs the sign-in links of /pair, /approvals and /access; those
// pages need the session cookie a link is exchanged for.
//
// AuthToken, if non-empty, gates /mcp behind the HTTP header
// `Authorization: Bearer <token>`. Remote marks a non-loopback bind
// (-allow-remote): it requires AuthToken, which then also gates the pages, on
// top of the session.
type Config struct {
	Addr      string
	Driver    pairDriver
	MCPMount  func(mux *http.ServeMux)
	AuthToken string
	OwnerKey  string
	Remote    bool
}

// Server is the long-lived daemon process. Safe for a single Run call.
type Server struct {
	cfg   Config
	cache *PairCache
	owner *ownerGate
	// operator serves /approvals and /access; nil when no backends were set.
	operator *operatorHandlers

	mu         sync.Mutex
	httpServer *http.Server
	boundAddr  string
	listenerOK chan struct{} // closed once the listener is bound (tests use this)
}

// New constructs a Server but does not start any goroutines yet.
func New(cfg Config) (*Server, error) {
	if cfg.Addr == "" {
		return nil, errors.New("daemon.New: Addr required")
	}
	if cfg.Driver == nil {
		return nil, errors.New("daemon.New: Driver required")
	}
	if cfg.OwnerKey == "" {
		return nil, errors.New("daemon.New: OwnerKey required")
	}
	if cfg.Remote && cfg.AuthToken == "" {
		return nil, errors.New("daemon.New: a remote bind requires AuthToken")
	}
	return &Server{
		cfg:        cfg,
		cache:      NewPairCache(),
		owner:      newOwnerGate(cfg.OwnerKey),
		listenerOK: make(chan struct{}),
	}, nil
}

// Cache exposes the pair cache so the MCP server can answer pairing_status
// (and for tests). The daemon owns the cache, so callers must construct the
// daemon before wiring the cache into the MCP server.
func (s *Server) Cache() *PairCache { return s.cache }

// SetOperator installs the backends of the operator pages (/approvals and
// /access). Like SetMCPMount, it must be called before Run; without it the
// pages are not served.
func (s *Server) SetOperator(approvals approvalBackend, access accessBackend, groups groupsBackend) {
	s.operator = newOperatorHandlers(approvals, access, groups)
}

// SetMCPMount installs the MCP HTTP mount after construction. The daemon owns
// the pair cache, so serve.go builds the daemon first, hands its cache to the
// MCP server, then mounts the MCP handler here. cfg.MCPMount is read in Run,
// so setting it any time before Run takes effect.
func (s *Server) SetMCPMount(fn func(mux *http.ServeMux)) { s.cfg.MCPMount = fn }

// BoundAddr returns the address the HTTP listener actually bound to, useful
// when Addr was "host:0". Only valid after <-s.listenerOK fires.
func (s *Server) BoundAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.boundAddr
}

// Run starts the HTTP listener, begins the pairing state machine, and
// blocks until ctx is cancelled. On cancel, performs the shutdown
// sequence: drain HTTP → Disconnect driver.
func (s *Server) Run(ctx context.Context) error {
	mux := http.NewServeMux()
	var coder pairCoder
	if pc, ok := s.cfg.Driver.(pairCoder); ok {
		coder = pc
	}
	pages := http.NewServeMux()
	handlers := newPairHandlers(s.cache, s.cfg.Driver, coder)
	handlers.mount(pages)
	if s.operator != nil {
		s.operator.mount(pages)
	}
	owner := http.NewServeMux()
	owner.HandleFunc("GET "+loginPath, s.owner.login)
	owner.Handle("/", s.owner.require(pages))

	mcpMux := http.NewServeMux()
	if s.cfg.MCPMount != nil {
		s.cfg.MCPMount(mcpMux)
	} else {
		// No MCP attached (tests). Provide a 503 so the shape is observable.
		mcpMux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "mcp not mounted", http.StatusServiceUnavailable)
		})
	}

	// local refuses foreign Host names on a loopback bind.
	local := func(next http.Handler) http.Handler {
		if s.cfg.Remote {
			return next
		}
		return loopbackHostMiddleware(next, s.BoundAddr)
	}
	mux.Handle("/mcp", local(mcpMux))
	mux.Handle("GET "+openPath, local(http.HandlerFunc(s.owner.open)))
	mux.Handle("/", s.owner.onPageHost(s.BoundAddr, owner))

	rootHandler := authMiddleware(mux, s.cfg.AuthToken, s.cfg.Remote)

	var listeners []net.Listener
	if s.cfg.Remote {
		ln, err := net.Listen("tcp", s.cfg.Addr)
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		listeners = []net.Listener{ln}
	} else {
		var err error
		if listeners, err = listenLoopback(s.cfg.Addr); err != nil {
			return err
		}
	}
	boundAddr := listeners[0].Addr().String()
	_, port, err := net.SplitHostPort(boundAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	s.owner.port = port

	s.mu.Lock()
	s.httpServer = &http.Server{
		Handler:           rootHandler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.boundAddr = boundAddr
	httpSrv := s.httpServer
	s.mu.Unlock()

	listenErrCh := make(chan error, len(listeners))
	for _, ln := range listeners {
		go func() { listenErrCh <- httpSrv.Serve(ln) }()
	}

	close(s.listenerOK)

	// Drive the pairing state machine.
	if err := s.bootDriver(ctx); err != nil {
		_ = httpSrv.Shutdown(context.Background())
		return fmt.Errorf("boot driver: %w", err)
	}

	// Wait for cancellation or a listener failure.
	select {
	case <-ctx.Done():
	case err := <-listenErrCh:
		if err != nil && err != http.ErrServerClosed {
			s.cfg.Driver.Disconnect()
			return fmt.Errorf("http listen: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	s.cfg.Driver.Disconnect()
	return nil
}

// bootDriver inspects the driver's IsLoggedIn and either starts pairing
// or connects with the existing session. Safe to call only once per Run.
func (s *Server) bootDriver(ctx context.Context) error {
	onQR := func(code string) { s.cache.SetQR(code) }
	onPairSuccess := func() {
		s.cache.SetPaired()
		// Transition into Connect to install the LoggedOut handler.
		_ = s.cfg.Driver.Connect(ctx, s.onLoggedOut(ctx))
	}

	if s.cfg.Driver.IsLoggedIn() {
		s.cache.SetPaired()
		return s.cfg.Driver.Connect(ctx, s.onLoggedOut(ctx))
	}
	return s.cfg.Driver.StartPairing(ctx, onQR, onPairSuccess)
}

// onLoggedOut returns a callback the driver invokes when the remote device
// revokes the session. Flips the cache to unpaired and kicks the pairing
// flow back up.
func (s *Server) onLoggedOut(ctx context.Context) func() {
	return func() {
		s.cache.Reset()
		onQR := func(code string) { s.cache.SetQR(code) }
		onPairSuccess := func() {
			s.cache.SetPaired()
			_ = s.cfg.Driver.Connect(ctx, s.onLoggedOut(ctx))
		}
		_ = s.cfg.Driver.StartPairing(ctx, onQR, onPairSuccess)
	}
}

// loopbackHostMiddleware refuses requests whose Host header is not a loopback
// name for the bound port. On loopback the operator pages carry no bearer
// token, and a DNS-rebinding page (attacker.example resolving to 127.0.0.1)
// would otherwise be same-origin with /mcp, /approvals and /access. On a
// remote bind every one of those routes needs the token, which the browser
// cannot attach, so authMiddleware already covers this.
func loopbackHostMiddleware(next http.Handler, boundAddr func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, port, err := net.SplitHostPort(r.Host)
		if err != nil {
			http.Error(w, "host: must be a loopback address with port", http.StatusMisdirectedRequest)
			return
		}
		_, boundPort, err := net.SplitHostPort(boundAddr())
		if err != nil || port != boundPort {
			http.Error(w, "host: port does not match the daemon", http.StatusMisdirectedRequest)
			return
		}
		if !isLoopbackName(host) {
			http.Error(w, "host: must be 127.0.0.1, localhost or [::1]", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackName(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// authMiddleware requires `Authorization: Bearer <token>`, compared in constant
// time, on every path requiresAuth names for this bind.
func authMiddleware(next http.Handler, token string, remote bool) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiresAuth(r.URL.Path, remote) {
			got := r.Header.Get("Authorization")
			if subtle.ConstantTimeCompare([]byte(got), expected) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="whatsapp-mcp"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requiresAuth reports whether path needs the bearer token: /mcp always, the
// pairing and operator pages only on a remote bind (next to their sign-in).
func requiresAuth(path string, remote bool) bool {
	if path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return true
	}
	if !remote {
		return false
	}
	for _, prefix := range []string{"/pair", "/approvals", "/access"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}
