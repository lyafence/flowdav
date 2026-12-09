// Package main — flowdav unified binary (client, server, encrypt, generate).
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v4"
	"github.com/things-go/go-socks5"
	"golang.org/x/term"

	"github.com/lyafence/flowdav/internal/config"
	"github.com/lyafence/flowdav/internal/logger"
	"github.com/lyafence/flowdav/internal/storage"
	"github.com/lyafence/flowdav/internal/transport"
)

var version = "dev"

func main() {
	password, askInteractive, cleanArgs := config.ResolvePassword(os.Args[1:])
	os.Args = append([]string{os.Args[0]}, cleanArgs...)

	var clientPath, serverPath string
	var genMode, encryptMode, removeSource, qrMode bool
	var showVersion bool
	var logLevel string

	flag.StringVar(&clientPath, "c", "", "Run as client (config path)")
	flag.StringVar(&clientPath, "client", "", "")
	flag.StringVar(&serverPath, "s", "", "Run as server (config path)")
	flag.StringVar(&serverPath, "server", "", "")
	flag.BoolVar(&genMode, "g", false, "Generate config interactively")
	flag.BoolVar(&genMode, "gen", false, "")
	flag.BoolVar(&encryptMode, "e", false, "Encrypt config file")
	flag.BoolVar(&encryptMode, "encrypt", false, "")
	flag.BoolVar(&removeSource, "remove-source", false, "Delete the plaintext config after -e encryption")
	flag.BoolVar(&qrMode, "qr", false, "Print a QR code of the encrypted config (with -e)")
	flag.BoolVar(&showVersion, "v", false, "Show version")
	flag.BoolVar(&showVersion, "version", false, "")
	flag.StringVar(&logLevel, "l", "", "Log level (debug|info|warn|error)")
	flag.StringVar(&logLevel, "log", "", "")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: flowdav [flags]\n\n")
		fmt.Fprintf(os.Stderr, "Modes (mutually exclusive):\n")
		fmt.Fprintf(os.Stderr, "  -c, --client <path>     Run as client\n")
		fmt.Fprintf(os.Stderr, "  -s, --server <path>     Run as server\n")
		fmt.Fprintf(os.Stderr, "  -e, --encrypt <path>    Encrypt config file\n")
		fmt.Fprintf(os.Stderr, "  -g, --gen   <path>      Generate config interactively\n")
		fmt.Fprintf(os.Stderr, "  -g -e <path>            Generate + encrypt\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		fmt.Fprintf(os.Stderr, "  -p, --password [value]  Master password (omit for prompt;\n")
		fmt.Fprintf(os.Stderr, "                          use --password=<value> if it starts with '-')\n")
		fmt.Fprintf(os.Stderr, "      --remove-source     Delete the plaintext config after -e encryption\n")
		fmt.Fprintf(os.Stderr, "      --qr               Print a QR code of the encrypted config (-e)\n")
		fmt.Fprintf(os.Stderr, "  -l, --log <level>       Log level (debug|info|warn|error)\n")
		fmt.Fprintf(os.Stderr, "  -v, --version           Show version\n")
	}
	flag.Parse()

	if showVersion {
		fmt.Println("flowdav", version)
		return
	}

	roles := 0
	if clientPath != "" {
		roles++
	}
	if serverPath != "" {
		roles++
	}
	if encryptMode {
		roles++
	}
	if genMode {
		roles++
	}
	if encryptMode && genMode {
		roles-- // -g -e counts as one combined mode
	}
	if roles != 1 {
		flag.Usage()
		os.Exit(1)
	}

	if genMode && encryptMode {
		path := flag.Arg(0)
		if path == "" {
			fmt.Fprintln(os.Stderr, "error: -g -e requires a config path")
			os.Exit(1)
		}
		runGenAndEncrypt(path, password, qrMode)
		return
	}

	switch {
	case clientPath != "":
		runClient(clientPath, password, logLevel, askInteractive)
	case serverPath != "":
		runServer(serverPath, password, logLevel, askInteractive)
	case encryptMode:
		path := flag.Arg(0)
		if path == "" {
			fmt.Fprintln(os.Stderr, "error: -e requires a config path")
			os.Exit(1)
		}
		runEncrypt(path, password, removeSource, qrMode)
	case genMode:
		path := flag.Arg(0)
		if path == "" {
			fmt.Fprintln(os.Stderr, "error: -g requires a config path")
			os.Exit(1)
		}
		runGen(path)
	}
}

func runClient(configPath, password, logLevel string, askInteractive bool) {
	logger.Info("Starting flowdav Client...")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	appCfg, err := config.LoadConfig(configPath, password, askInteractive)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	logger.SetLevel("info")
	logger.SetLevel(appCfg.LogLevel)
	if logLevel != "" {
		logger.SetLevel(logLevel)
	}

	backend, multiBackend, err := storage.NewBackendFromConfig(ctx, appCfg.WebDAV, appCfg.TLSFingerprint)
	if err != nil {
		log.Fatalf("Failed to init WebDAV storage: %v", err)
	}

	cryptoCfg := &transport.CryptoConfig{
		EncKey:  appCfg.EncKeyDecoded,
		HMacKey: appCfg.HMacKeyDecoded,
	}
	engine := transport.NewEngine(backend, true, cryptoCfg)
	transport.ApplyConfigToEngine(appCfg, engine)

	engine.OnSessionEnd = func(sessionID string) {
		logger.Info("Client session %s ended", sessionID)
	}
	engine.Start(ctx)

	if ln := startHealthServer(appCfg.HealthPort, engine); ln != nil {
		defer ln.Close()
	}

	listenAddr := appCfg.ListenAddr
	if listenAddr == "" {
		listenAddr = "127.0.0.1:1080"
	}

	serverOpts := transport.NewSocks5Options(transport.Socks5Config{
		ListenAddr:   listenAddr,
		User:         appCfg.SOCKS5User,
		Pass:         appCfg.SOCKS5Pass,
		MaxConns:     appCfg.MaxConnections,
		Engine:       engine,
		MultiBackend: multiBackend,
	})

	server := socks5.NewServer(serverOpts...)

	logger.Info("Listening for SOCKS5 on %s...", listenAddr)

	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatalf("Failed to listen on %s: %v", listenAddr, err)
	}

	serverErrCh := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil {
			if !errors.Is(err, net.ErrClosed) {
				logger.Error("SOCKS5 server failed: %v", err)
			}
			serverErrCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case <-sigCh:
		logger.Info("Received termination signal")
	case err := <-serverErrCh:
		logger.Error("SOCKS5 server stopped: %v", err)
	}
	logger.Info("Shutting down...")
	listener.Close()

	cancel()

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelDrain()
	if err := engine.Drain(drainCtx); err != nil {
		logger.Warn("Drain incomplete: %v", err)
	}

	engine.Stop()

	config.WipeBytes(appCfg.EncKeyDecoded)
	config.WipeBytes(appCfg.HMacKeyDecoded)
	appCfg.EncKey = ""
	appCfg.HMacKey = ""
}

func runServer(configPath, password, logLevel string, askInteractive bool) {
	logger.Info("Starting flowdav Server...")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	appCfg, err := config.LoadConfig(configPath, password, askInteractive)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	logger.SetLevel("info")
	logger.SetLevel(appCfg.LogLevel)
	if logLevel != "" {
		logger.SetLevel(logLevel)
	}

	backend, _, err := storage.NewBackendFromConfig(ctx, appCfg.WebDAV, appCfg.TLSFingerprint)
	if err != nil {
		log.Fatalf("Failed to init WebDAV storage: %v", err)
	}

	cryptoCfg := &transport.CryptoConfig{
		EncKey:  appCfg.EncKeyDecoded,
		HMacKey: appCfg.HMacKeyDecoded,
	}
	engine := transport.NewEngine(backend, false, cryptoCfg)
	transport.ApplyConfigToEngine(appCfg, engine)

	var serverWg sync.WaitGroup
	var serverMu sync.Mutex
	stopping := false

	engine.OnNewSession = func(sessionID, targetAddr string, session *transport.Session) {
		// Add must never race Wait: shutdown sets stopping under serverMu
		// before waiting, so a worker that discovers a session concurrently
		// either registers before Wait starts or is refused here.
		serverMu.Lock()
		if stopping {
			serverMu.Unlock()
			session.Close()
			return
		}
		serverWg.Add(1)
		serverMu.Unlock()
		logger.Info("Server received new session %s destined for %s", sessionID, targetAddr)
		go handleServerConn(ctx, &serverWg, sessionID, targetAddr, session)
	}

	engine.Start(ctx)
	logger.Info("Engine started, waiting for signal...")

	if ln := startHealthServer(appCfg.HealthPort, engine); ln != nil {
		defer ln.Close()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	logger.Info("Shutting down server...")

	serverMu.Lock()
	stopping = true
	serverMu.Unlock()
	cancel()
	serverWg.Wait()

	drainCtx, cancelDrain := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelDrain()
	if err := engine.Drain(drainCtx); err != nil {
		logger.Warn("Drain incomplete: %v", err)
	}

	engine.Stop()

	config.WipeBytes(appCfg.EncKeyDecoded)
	config.WipeBytes(appCfg.HMacKeyDecoded)
	appCfg.EncKey = ""
	appCfg.HMacKey = ""
}

func handleServerConn(ctx context.Context, wg *sync.WaitGroup, sessionID, targetAddr string, session *transport.Session) {
	defer wg.Done()
	defer session.Close()

	tcpAddr, err := net.ResolveTCPAddr("tcp", targetAddr)
	if err != nil {
		logger.Info("Resolve error to %s: %v", targetAddr, err)
		return
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", tcpAddr.String())
	if err != nil {
		logger.Info("Dial error to %s: %v", targetAddr, err)
		return
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(30 * time.Second)
	}
	defer conn.Close()

	done := make(chan struct{})
	closeOnce := sync.Once{}

	closeConn := func() {
		closeOnce.Do(func() {
			close(done)
			conn.Close()
		})
	}

	errCh := make(chan error, 2)

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Info("Session %s: panic in target reader: %v", sessionID, r)
			}
		}()
		buf := make([]byte, 4096)
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				conn.SetReadDeadline(time.Now())
				closeConn()
				return
			default:
			}

			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			n, err := conn.Read(buf)
			if n > 0 {
				logger.Debug("Session %s: read %d bytes from target", sessionID, n)
				if enqErr := session.EnqueueTxCtx(ctx, buf[:n]); enqErr != nil {
					// Data from the target could not be queued (session
					// closed or shutdown): stop reading instead of
					// silently discarding — the peer is gone anyway.
					logger.Info("Session %s: enqueue failed: %v", sessionID, enqErr)
					errCh <- enqErr
					closeConn()
					return
				}
			}
			if err != nil {
				select {
				case <-done:
					return
				default:
				}
				if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
					continue
				}
				if !errors.Is(err, net.ErrClosed) {
					logger.Info("Session %s: target read error: %v", sessionID, err)
				}
				errCh <- err
				closeConn()
				return
			}
		}
	}()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Info("Session %s: panic in target writer: %v", sessionID, r)
			}
		}()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				closeConn()
				return
			case data, ok := <-session.RxChan:
				if !ok {
					errCh <- fmt.Errorf("session closed by remote")
					closeConn()
					return
				}
				if len(data) > 0 {
					logger.Debug("Session %s: got %d bytes from client Rx, writing to target", sessionID, len(data))
					if err := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
						logger.Info("Session %s: set write deadline error: %v", sessionID, err)
					}
					if _, err := conn.Write(data); err != nil {
						logger.Info("Session %s: target write error: %v", sessionID, err)
						errCh <- err
						closeConn()
						return
					}
				}
			}
		}
	}()

	select {
	case connErr := <-errCh:
		logger.Info("Session %s: connection ended: %v", sessionID, connErr)
	case <-ctx.Done():
		logger.Info("Session %s: shutting down via context", sessionID)
	}
	closeConn()
}

// startHealthServer starts the optional loopback-only /health endpoint shared
// by both roles. It returns the listener (for the caller to close) or nil when
// the port is not configured or could not be bound.
func startHealthServer(addr string, engine *transport.Engine) net.Listener {
	if addr == "" {
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(engine.Stats())
	})
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Info("Health server failed to listen on %s: %v", addr, err)
		return nil
	}
	logger.Info("Health server listening on %s", addr)
	go func() {
		srv := &http.Server{
			Handler:      mux,
			ReadTimeout:  5 * time.Second,
			WriteTimeout: 5 * time.Second,
		}
		if err := srv.Serve(ln); err != nil && !errors.Is(err, net.ErrClosed) {
			logger.Info("Health server error: %v", err)
		}
	}()
	return ln
}

func runEncrypt(configPath, password string, removeSource, qrMode bool) {
	if password == "" {
		fmt.Print("Master password: ")
		pass, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			log.Fatalf("failed to read password: %v", err)
		}
		password = string(pass)
	}

	plaintext, err := os.ReadFile(configPath)
	if err != nil {
		log.Fatalf("failed to read config: %v", err)
	}

	// Encrypt only configs that will actually load: strict parsing rejects
	// unknown fields, typos, and invalid key material before we write .enc.
	if _, err := config.ParseAppConfig(plaintext); err != nil {
		log.Fatalf("invalid config: %v", err)
	}

	encrypted, err := config.EncryptConfig(plaintext, password)
	if err != nil {
		log.Fatalf("encryption failed: %v", err)
	}

	encPath := configPath + ".enc"
	data := config.MarshalEncrypted(encrypted)
	if err := writeFile0600(encPath, data); err != nil {
		log.Fatalf("failed to write %s: %v", encPath, err)
	}
	fmt.Printf("Encrypted: %s\n", encPath)
	if removeSource {
		if err := os.Remove(configPath); err != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to remove plaintext %s: %v\n", configPath, err)
		} else {
			fmt.Printf("Removed plaintext: %s\n", configPath)
		}
	}
	if qrMode {
		printImportQR(data)
	}
}

// importQRURI encodes an encrypted config as a flowdav:// import URI for the
// Android app (base64url without padding, matching android.util.Base64.URL_SAFE).
func importQRURI(encrypted []byte) string {
	return "flowdav://import?data=" + base64.RawURLEncoding.EncodeToString(encrypted)
}

// printImportQR renders the import URI as a terminal QR code (half blocks).
func printImportQR(encrypted []byte) {
	fmt.Println()
	fmt.Println("Scan this QR code with the flowdav Android app to import the encrypted config:")
	qrterminal.GenerateWithConfig(importQRURI(encrypted), qrterminal.Config{
		HalfBlocks: true,
		Level:      qrterminal.L,
		Writer:     os.Stdout,
	})
	fmt.Println()
}

// writeFile0600 writes data with 0600 permissions. os.WriteFile only applies
// the mode when creating the file, so an existing file is tightened explicitly.
func writeFile0600(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

func runGen(configPath string) {
	data, err := generateConfig()
	if err != nil {
		log.Fatalf("failed to generate config: %v", err)
	}
	if err := writeFile0600(configPath, data); err != nil {
		log.Fatalf("failed to write config: %v", err)
	}
	fmt.Printf("Generated: %s\n", configPath)
}

func runGenAndEncrypt(configPath, password string, qrMode bool) {
	if password == "" {
		fmt.Print("Master password: ")
		pass, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			log.Fatalf("failed to read password: %v", err)
		}
		password = string(pass)
	}

	data, err := generateConfig()
	if err != nil {
		log.Fatalf("failed to generate config: %v", err)
	}

	encrypted, err := config.EncryptConfig(data, password)
	if err != nil {
		log.Fatalf("encryption failed: %v", err)
	}

	encPath := configPath + ".enc"
	out := config.MarshalEncrypted(encrypted)
	if err := writeFile0600(encPath, out); err != nil {
		log.Fatalf("failed to write %s: %v", encPath, err)
	}
	fmt.Printf("Generated and encrypted: %s\n", encPath)
	if qrMode {
		printImportQR(out)
	}
}
