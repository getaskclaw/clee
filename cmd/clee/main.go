package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/getaskclaw/clee/internal/autopub"
	"github.com/getaskclaw/clee/internal/store"
)

func main() {
	home, _ := os.UserHomeDir()
	defaultData := filepath.Join(home, ".local", "share", "clee")

	apiURL := flag.String("url", "", "cleed HTTP base URL (auto-detects local agent.sock or ~/.config/clee/agent.env when omitted)")
	sockPath := flag.String("socket", "", "connect via local Agent Unix socket (read/search/propose/publish)")
	token := flag.String("token", os.Getenv("CLEE_TOKEN"), "human bearer token (/api/*)")
	agentToken := flag.String("agent-token", "", "restricted remote Agent bearer token (/agent/v1/*)")
	dataDir := flag.String("data-dir", defaultData, "local data dir (for offline backup command)")
	flag.Parse()

	explicitToken := false
	explicitAgentToken := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "token":
			explicitToken = true
		case "agent-token":
			explicitAgentToken = true
		}
	})

	args := flag.Args()
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}

	cmd := args[0]
	rest := args[1:]

	resolved := autopub.ResolveAgentTransport(*apiURL, *sockPath, *agentToken, "")
	effectiveURL := resolved.BaseURL
	effectiveSock := resolved.SocketPath
	hasHumanToken := strings.TrimSpace(*token) != ""
	// `capture` is strictly a human HTTP /api/notes endpoint (never /agent/v1 on agent.sock, even in --dev-insecure mode)
	if cmd == "capture" || ((explicitToken || hasHumanToken) && *sockPath == "" && !explicitAgentToken) {
		effectiveSock = ""
		if strings.TrimSpace(*apiURL) != "" {
			effectiveURL = strings.TrimRight(strings.TrimSpace(*apiURL), "/")
		} else if effectiveURL == "" {
			effectiveURL = "http://127.0.0.1:8765"
		}
	}

	client, base := buildClient(effectiveURL, effectiveSock)
	prefix := "/api"
	activeToken := strings.TrimSpace(*token)
	agentTok := resolved.AgentToken
	if cmd == "capture" {
		prefix = "/api"
	} else if effectiveSock != "" {
		prefix = "/agent/v1"
		activeToken = ""
	} else if (explicitAgentToken && !explicitToken) || (agentTok != "" && activeToken == "") {
		prefix = "/agent/v1"
		activeToken = agentTok
	}

	switch cmd {
	case "capture":
		text := strings.Join(rest, " ")
		if text == "" {
			b, _ := io.ReadAll(os.Stdin)
			text = strings.TrimSpace(string(b))
		}
		if text == "" {
			fatalf("usage: clee capture <markdown text>")
		}
		out := mustDoJSON(client, "POST", base+prefix+"/notes", activeToken, map[string]any{
			"md":     text,
			"origin": "human:cli",
		})
		fmt.Println(out)

	case "search":
		q := strings.Join(rest, " ")
		if q == "" {
			fatalf("usage: clee search <query>")
		}
		out := mustDoJSON(client, "GET", base+prefix+"/search?q="+url.QueryEscape(q), activeToken, nil)
		fmt.Println(out)

	case "read":
		if len(rest) < 1 {
			fatalf("usage: clee read <note_id>")
		}
		out := mustDoJSON(client, "GET", base+prefix+"/notes/"+url.PathEscape(rest[0]), activeToken, nil)
		fmt.Println(out)

	case "list":
		out := mustDoJSON(client, "GET", base+prefix+"/notes?limit=30", activeToken, nil)
		fmt.Println(out)

	case "propose":
		fs := flag.NewFlagSet("propose", flag.ExitOnError)
		origin := fs.String("origin", "agent:cli", "proposal origin")
		reason := fs.String("reason", "", "proposal reason")
		noteID := fs.String("note", "", "target note_id (empty to create new)")
		baseRev := fs.Int("base-rev", 0, "expected current rev (0 for new note)")
		mdFlag := fs.String("md", "", "after markdown (or stdin)")
		_ = fs.Parse(rest)

		md := *mdFlag
		if md == "" {
			b, _ := io.ReadAll(os.Stdin)
			md = string(b)
		}
		if *reason == "" || md == "" {
			fatalf("usage: clee propose --reason '...' [--note ID --base-rev N] --md '...'")
		}
		out := mustDoJSON(client, "POST", base+prefix+"/proposals", activeToken, map[string]any{
			"origin": *origin,
			"reason": *reason,
			"items": []map[string]any{{
				"note_id":  *noteID,
				"base_rev": *baseRev,
				"after_md": md,
			}},
		})
		fmt.Println(out)

	case "publish":
		fs := flag.NewFlagSet("publish", flag.ExitOnError)
		docID := fs.String("id", "", "optional deterministic doc-* id (auto-derived from host:path if empty)")
		hostFlag := fs.String("host", "", "source hostname label (default: Tailscale node name / os.Hostname)")
		originFlag := fs.String("origin", "", "agent origin tag (default: agent:cli@<host>)")
		_ = fs.Parse(rest)
		if fs.NArg() < 1 {
			fatalf("usage: clee publish [--id doc-...] [--host NAME] [--origin agent:...] <file.md>")
		}
		absPath, err := filepath.Abs(fs.Arg(0))
		if err != nil {
			fatalf("abs path: %v", err)
		}
		pubCfg := autopub.ResolveAgentTransport(*apiURL, *sockPath, *agentToken, *hostFlag)
		origin := strings.TrimSpace(*originFlag)
		if origin == "" {
			origin = "agent:cli@" + pubCfg.Host
		}
		res, err := autopub.PublishFile(context.Background(), pubCfg, absPath, strings.TrimSpace(*docID), origin)
		if err != nil {
			fatalf("%v", err)
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, []byte(res.Body), "", "  ") == nil {
			fmt.Println(pretty.String())
		} else {
			fmt.Println(res.Body)
		}

	case "hook":
		fs := flag.NewFlagSet("hook", flag.ContinueOnError)
		spoolDir := fs.String("spool-dir", autopub.DefaultSpoolDir(), "spool directory for debounced auto-publish")
		hostFlag := fs.String("host", "", "override source host name")
		_ = fs.Parse(rest)
		// Non-blocking <3ms enqueue; ALWAYS print valid empty JSON {} to stdout and exit 0 so agent loops never fail!
		_ = autopub.HandleHookStdin(os.Stdin, *spoolDir, *hostFlag)
		fmt.Println("{}")

	case "flush":
		fs := flag.NewFlagSet("flush", flag.ExitOnError)
		spoolDir := fs.String("spool-dir", autopub.DefaultSpoolDir(), "spool directory")
		debounce := fs.Duration("debounce", 5*time.Second, "silence debounce window")
		hostFlag := fs.String("host", "", "override source host name")
		_ = fs.Parse(rest)
		pubCfg := autopub.ResolveAgentTransport(*apiURL, *sockPath, *agentToken, *hostFlag)
		if err := autopub.RunOneShotFlush(context.Background(), *spoolDir, pubCfg, *debounce, os.Stderr); err != nil {
			fatalf("flush: %v", err)
		}

	case "watch":
		fs := flag.NewFlagSet("watch", flag.ExitOnError)
		rootDir := fs.String("root", home, "root directory to watch with pruned inotify")
		spoolDir := fs.String("spool-dir", autopub.DefaultSpoolDir(), "spool directory shared with clee hook")
		debounce := fs.Duration("debounce", 5*time.Second, "silence debounce before auto-publish")
		hostFlag := fs.String("host", "", "override source host name")
		_ = fs.Parse(rest)
		pubCfg := autopub.ResolveAgentTransport(*apiURL, *sockPath, *agentToken, *hostFlag)
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := autopub.RunWatch(ctx, autopub.WatchConfig{
			RootDir:   *rootDir,
			SpoolDir:  *spoolDir,
			Transport: pubCfg,
			Debounce:  *debounce,
			LogOut:    os.Stderr,
		}); err != nil {
			fatalf("watch: %v", err)
		}

	case "test-filter":
		fs := flag.NewFlagSet("test-filter", flag.ExitOnError)
		srcFlag := fs.String("source", "watch", "source kind: hook_write | hook_reply | watch")
		mentioned := fs.Bool("mentioned", false, "treat as mentioned in agent final reply")
		checkGit := fs.Bool("check-git", true, "run git lineage check")
		_ = fs.Parse(rest)
		if fs.NArg() < 1 {
			fatalf("usage: clee test-filter [--source watch|hook_write|hook_reply] [--mentioned] <file.md>")
		}
		dec := autopub.Evaluate(fs.Arg(0), autopub.FilterOptions{
			Source:           autopub.SourceKind(*srcFlag),
			MentionedInReply: *mentioned,
			CheckGit:         *checkGit,
		})
		b, _ := json.MarshalIndent(dec, "", "  ")
		fmt.Println(string(b))

	case "backup":
		if len(rest) < 1 {
			fatalf("usage: clee backup <dest_dir_or_file.db>")
		}
		srcDB := filepath.Join(*dataDir, "clee.db")
		if stInfo, err := os.Stat(srcDB); err != nil || stInfo.IsDir() {
			fatalf("source database not found at %s (refusing to back up empty/uninitialized data-dir)", srcDB)
		}
		st, err := store.Open(srcDB, filepath.Join(*dataDir, "assets"))
		if err != nil {
			fatalf("open store: %v", err)
		}
		defer st.Close()
		dest := rest[0]
		if strings.HasSuffix(dest, ".db") {
			if err := st.Backup(dest); err != nil {
				fatalf("backup failed: %v", err)
			}
			fmt.Printf("db-only backup written to %s (pass a directory path to back up clee.db + assets/)\n", dest)
		} else {
			nAssets, err := st.BackupBundle(dest)
			if err != nil {
				fatalf("bundle backup failed: %v", err)
			}
			fmt.Printf("full restore bundle written to %s (clee.db + %d asset(s))\n", dest, nAssets)
		}

	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `clee CLI — lean Go personal knowledge base client
Usage:
  clee [--url http://127.0.0.1:8765 | --socket /path/to/agent.sock] [--token T | --agent-token AT] <command>

Commands:
  capture <text>       Capture a new note immediately (human HTTP API)
  search <query>       CJK-spaced FTS5 search
  read <note_id>       Read a note with backlinks & revision history
  list                 List recent notes
  propose [flags]      Stage a proposal into Proposals Inbox (works over Agent socket or --agent-token!)
  publish <file.md>    Publish/update a deterministic doc-* report directly (auto-routes socket/HTTPS)
  hook                 Agent lifecycle hook handler (agy/hermes/claude stdin JSON -> <3ms spool enqueue)
  flush                One-shot debounced spool flush (Smart Filter -> /agent/v1/docs)
  watch                Zero-config pruned inotify + spool auto-publish daemon with burst circuit-breaker
  test-filter <file>   Test Smart Filter decision & score on a Markdown file
  backup <dest_dir>    Create atomic online restore bundle (clee.db + assets/)`)
}

func buildClient(apiURL, sockPath string) (*http.Client, string) {
	if sockPath != "" {
		return &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
				},
			},
		}, "http://unix"
	}
	return &http.Client{Timeout: 15 * time.Second}, strings.TrimRight(apiURL, "/")
}

func mustDoJSON(client *http.Client, method, u, token string, body any) string {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, u, r)
	if err != nil {
		fatalf("request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		fatalf("http: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		fatalf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	formatted, err := validateJSONResponse(resp.StatusCode, resp.Header.Get("Content-Type"), raw)
	if err != nil {
		fatalf("%v", err)
	}
	return formatted
}

func validateJSONResponse(statusCode int, contentType string, raw []byte) (string, error) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return "", fmt.Errorf("unexpected non-JSON response (HTTP %d, Content-Type: %q)", statusCode, contentType)
	}
	if !json.Valid(raw) {
		return "", fmt.Errorf("invalid JSON response body (HTTP %d)", statusCode)
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, raw, "", "  ") == nil {
		return pretty.String(), nil
	}
	return string(raw), nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
