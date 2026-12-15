package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/getaskclaw/clee/internal/api"
	"github.com/getaskclaw/clee/internal/exporter"
	"github.com/getaskclaw/clee/internal/mirror"
	"github.com/getaskclaw/clee/internal/store"
	"github.com/getaskclaw/clee/internal/webembed"
)

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("socket dir %q is not a real directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		if int(st.Uid) != os.Getuid() {
			return fmt.Errorf("socket dir %q owned by uid %d (expected %d)", dir, st.Uid, os.Getuid())
		}
	}
	return os.Chmod(dir, 0o700)
}

func resolveSafeAgentSocket(dataDir string) (string, error) {
	candidate := filepath.Join(dataDir, "agent.sock")
	if len(candidate) <= 100 {
		if err := ensurePrivateDir(filepath.Dir(candidate)); err != nil {
			return "", err
		}
		return candidate, nil
	}

	// Guard against Linux UNIX_PATH_MAX (108 bytes) AND long TMPDIR values:
	// prefer user-private short dirs, verify ownership & mode 0700 (no symlink / shared-tmp hijack).
	sum := sha256.Sum256([]byte(dataDir))
	tag := hex.EncodeToString(sum[:6])
	uid := os.Getuid()

	var bases []string
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		bases = append(bases, filepath.Join(xdg, "clee-"+tag))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		bases = append(bases, filepath.Join(home, ".cache", "clee-"+tag))
	}
	// Fixed /tmp fallback (immune to overly long TMPDIR)
	bases = append(bases, filepath.Join("/tmp", fmt.Sprintf("clee-%d-%s", uid, tag)))

	var lastErr error
	for _, dir := range bases {
		sock := filepath.Join(dir, "agent.sock")
		if len(sock) > 100 {
			continue
		}
		if err := ensurePrivateDir(dir); err != nil {
			lastErr = err
			continue
		}
		return sock, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("unable to locate a safe unix socket path <= 100 bytes")
}

func main() {
	home, _ := os.UserHomeDir()
	defaultData := filepath.Join(home, ".local", "share", "clee")

	listen := flag.String("listen", "127.0.0.1:8765", "HTTP listen address (human API + embedded PWA)")
	dataDir := flag.String("data-dir", defaultData, "data directory for clee.db, assets, mirror")
	agentSocket := flag.String("agent-socket", "", "optional restricted Unix socket for local AI agents (search/read/propose only)")
	token := flag.String("token", os.Getenv("CLEE_TOKEN"), "human bearer/cookie token (REQUIRED unless --dev-insecure is passed)")
	agentToken := flag.String("agent-token", os.Getenv("CLEE_AGENT_TOKEN"), "optional separate restricted bearer token for remote /agent/v1/* access")
	devInsecure := flag.Bool("dev-insecure", false, "allow empty CLEE_TOKEN for local loopback development ONLY")
	secureCookie := flag.Bool("secure-cookie", false, "force Secure flag on auth cookie (also auto-enabled behind HTTPS/X-Forwarded-Proto)")
	basePath := flag.String("base-path", os.Getenv("CLEE_BASE_PATH"), "optional subpath mount prefix (e.g. /clee when reverse-proxied under another domain)")
	allowSameOriginFrame := flag.Bool("allow-same-origin-frame", os.Getenv("CLEE_ALLOW_SAME_ORIGIN_FRAME") == "1", "allow same-origin iframe embedding (X-Frame-Options: SAMEORIGIN)")
	matrixHomeserver := flag.String("matrix-homeserver", os.Getenv("CLEE_MATRIX_HOMESERVER"), "optional Matrix homeserver URL for /api/auth/matrix and /api/matrix-capture")
	matrixOwner := flag.String("matrix-owner", os.Getenv("CLEE_MATRIX_OWNER"), "exact authorized Matrix user_id (e.g. @user:example.org) for Matrix bridge auth")
	mirrorDir := flag.String("mirror-dir", "", "optional read-only .md mirror directory (default: <data-dir>/mirror)")
	mirrorGit := flag.Bool("mirror-git", true, "commit debounced mirror updates into a local git repo")
	mirrorPush := flag.Bool("mirror-push", false, "push mirror git commits to origin")
	mirrorDebounce := flag.Duration("mirror-debounce", 60*time.Second, "debounce window before projecting .md mirror")
	documdBin := flag.String("documd-bin", os.Getenv("DOCUMD_BIN"), "optional path to @markdown-viewer/documd CLI binary")
	documdChrome := flag.String("documd-chrome", os.Getenv("DOCUMD_CHROME"), "optional Chromium executable path passed via --chrome to documd")
	rebuildIndex := flag.Bool("rebuild-index", false, "rebuild derived FTS5/items/links indexes from live notes and exit")
	flag.Parse()

	if *rebuildIndex {
		dbPath := filepath.Join(*dataDir, "clee.db")
		assetsDir := filepath.Join(*dataDir, "assets")
		st, err := store.Open(dbPath, assetsDir)
		if err != nil {
			log.Fatalf("open store: %v", err)
		}
		if err := st.RebuildDerivedIndexes(); err != nil {
			_ = st.Close()
			log.Fatalf("rebuild derived indexes: %v", err)
		}
		_ = st.Close()
		log.Printf("cleed: derived indexes rebuilt cleanly for %s", dbPath)
		return
	}

	*token = strings.TrimSpace(*token)
	*agentToken = strings.TrimSpace(*agentToken)

	// Fail-Closed auth enforcement: prevent accidental public exposure if EnvironmentFile fails to load
	if *token == "" {
		if !*devInsecure {
			log.Fatalf("cleed: refusing to start with empty CLEE_TOKEN (pass --token / set CLEE_TOKEN, or --dev-insecure on loopback only)")
		}
		if !isLoopbackAddr(*listen) {
			log.Fatalf("cleed: --dev-insecure is only permitted on loopback addresses (got %q)", *listen)
		}
	}
	if *agentToken != "" && *agentToken == *token {
		log.Fatalf("cleed: CLEE_AGENT_TOKEN must be distinct from human CLEE_TOKEN")
	}

	dbPath := filepath.Join(*dataDir, "clee.db")
	assetsDir := filepath.Join(*dataDir, "assets")
	if *mirrorDir == "" {
		*mirrorDir = filepath.Join(*dataDir, "mirror")
	}
	explicitAgentSocket := *agentSocket != ""
	if !explicitAgentSocket {
		resolved, err := resolveSafeAgentSocket(*dataDir)
		if err != nil {
			log.Fatalf("resolve agent socket path: %v", err)
		}
		*agentSocket = resolved
	}

	st, err := store.Open(dbPath, assetsDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()

	ver, _ := st.SQLiteVersion()
	log.Printf("cleed: SQLite %s | db=%s | auth=%v | remote_agent=%v", ver, dbPath, !*devInsecure, *agentToken != "")

	mw := mirror.New(st, mirror.Config{
		Dir:       *mirrorDir,
		Debounce:  *mirrorDebounce,
		GitCommit: *mirrorGit,
		GitPush:   *mirrorPush,
	})
	mw.Start()
	defer mw.Stop()
	st.SetOnChange(mw.Notify)

	exp := exporter.New(*documdBin, *documdChrome, 60*time.Second)
	webFS, err := webembed.DistFS()
	if err != nil {
		log.Fatalf("webembed: %v", err)
	}

	srv := &api.Server{
		Store:                st,
		Mirror:               mw,
		Exporter:             exp,
		Token:                *token,
		AgentToken:           *agentToken,
		AllowInsecure:        *devInsecure,
		SecureCookie:         *secureCookie,
		BasePath:             strings.TrimSpace(*basePath),
		AllowSameOriginFrame: *allowSameOriginFrame,
		MatrixHomeserver:     strings.TrimSpace(*matrixHomeserver),
		MatrixOwner:          strings.TrimSpace(*matrixOwner),
		WebFS:                webFS,
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.NewHumanHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	var agentServer *http.Server
	if *agentSocket != "" && *agentSocket != "none" {
		sockParent := filepath.Dir(*agentSocket)
		if explicitAgentSocket {
			// Respect pre-existing parent directory permissions when caller explicitly chose --agent-socket;
			// only create missing parent directories with 0700 without chmod'ing shared existing dirs.
			if _, err := os.Stat(sockParent); os.IsNotExist(err) {
				if err := os.MkdirAll(sockParent, 0o700); err != nil {
					log.Fatalf("create explicit agent socket dir: %v", err)
				}
			}
		} else {
			if err := ensurePrivateDir(sockParent); err != nil {
				log.Fatalf("verify agent socket dir: %v", err)
			}
		}
		_ = os.Remove(*agentSocket)
		ln, err := net.Listen("unix", *agentSocket)
		if err != nil {
			log.Fatalf("listen agent unix socket %s: %v", *agentSocket, err)
		}
		_ = os.Chmod(*agentSocket, 0o660)
		agentServer = &http.Server{
			Handler:           srv.NewAgentHandler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			log.Printf("cleed: local agent Unix socket (read/search/propose ONLY) listening on %s", *agentSocket)
			if err := agentServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("agent socket server error: %v", err)
			}
		}()
	}

	go func() {
		log.Printf("cleed: human HTTP + PWA listening on http://%s (exporter=%v)", *listen, exp.Available())
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http serve: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	fmt.Fprintf(os.Stderr, "\ncleed: received %v, shutting down cleanly...\n", sig)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	if agentServer != nil {
		_ = agentServer.Shutdown(ctx)
		_ = os.Remove(*agentSocket)
	}
}
