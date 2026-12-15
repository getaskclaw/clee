package autopub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getaskclaw/clee/internal/store"
)

// TransportConfig describes how clee CLI / hook / watch connects to cleed.
type TransportConfig struct {
	SocketPath string
	BaseURL    string
	AgentToken string
	Host       string
}

// LoadEnvFile parses simple KEY=VALUE lines (supporting optional quotes and # comments).
func LoadEnvFile(path string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		} else if idx := strings.Index(v, " #"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		} else if idx := strings.Index(v, "\t#"); idx >= 0 {
			v = strings.TrimSpace(v[:idx])
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// DetectHost resolves the canonical fleet node name:
// 1. CLEE_HOST env var or ~/.config/clee/agent.env
// 2. Cached/fresh `tailscale status --json` Self.DNSName first label (e.g. "node-a", "node-b")
// 3. os.Hostname() fallback -> "local".
func DetectHost() string {
	if h := strings.TrimSpace(os.Getenv("CLEE_HOST")); h != "" {
		return h
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		envMap := LoadEnvFile(filepath.Join(home, ".config", "clee", "agent.env"))
		if h := strings.TrimSpace(envMap["CLEE_HOST"]); h != "" {
			return h
		}
		cacheFile := filepath.Join(home, ".cache", "clee", "host.txt")
		var staleCached string
		if fi, err := os.Stat(cacheFile); err == nil {
			if b, err := os.ReadFile(cacheFile); err == nil {
				staleCached = strings.TrimSpace(string(b))
				if staleCached != "" && time.Since(fi.ModTime()) < 5*time.Minute {
					return staleCached
				}
			}
		}
		if tsHost := detectTailscaleHost(); tsHost != "" {
			_ = os.MkdirAll(filepath.Dir(cacheFile), 0o700)
			_ = os.WriteFile(cacheFile, []byte(tsHost+"\n"), 0o600)
			return tsHost
		}
		// Prefer stale cached Tailscale node name over os.Hostname() on boot/timeout to prevent doc-* ID splits
		if staleCached != "" {
			return staleCached
		}
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "local"
}

func detectTailscaleHost() string {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "status", "--json").Output()
	if err != nil {
		return ""
	}
	var st struct {
		Self struct {
			DNSName  string `json:"DNSName"`
			HostName string `json:"HostName"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return ""
	}
	dns := strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), ".")
	if dns != "" {
		first, _, _ := strings.Cut(dns, ".")
		if first != "" {
			return first
		}
	}
	return strings.TrimSpace(st.Self.HostName)
}

// ResolveAgentTransport auto-discovers the best transport to cleed:
// - Explicit socket -> Unix socket
// - Explicit URL + agent token -> HTTPS
// - Local ~/.local/share/clee/agent.sock exists -> Unix socket (zero-config on cleed host)
// - Otherwise ~/.config/clee/agent.env (CLEE_URL + CLEE_AGENT_TOKEN) -> remote HTTPS.
func ResolveAgentTransport(explicitURL, explicitSock, explicitAgentToken, explicitHost string) TransportConfig {
	home, _ := os.UserHomeDir()
	envMap := map[string]string{}
	if home != "" {
		envMap = LoadEnvFile(filepath.Join(home, ".config", "clee", "agent.env"))
	}

	host := strings.TrimSpace(explicitHost)
	if host == "" {
		host = DetectHost()
	}

	sock := strings.TrimSpace(explicitSock)
	baseURL := strings.TrimSpace(explicitURL)
	// When caller explicitly passes --url without --socket, do NOT let CLEE_AGENT_SOCKET override it.
	if sock == "" && baseURL == "" {
		sock = strings.TrimSpace(os.Getenv("CLEE_AGENT_SOCKET"))
		if sock == "" {
			sock = strings.TrimSpace(envMap["CLEE_AGENT_SOCKET"])
		}
	}

	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("CLEE_URL"))
	}
	if baseURL == "" {
		baseURL = strings.TrimSpace(envMap["CLEE_URL"])
	}

	agentTok := strings.TrimSpace(explicitAgentToken)
	if agentTok == "" {
		agentTok = strings.TrimSpace(os.Getenv("CLEE_AGENT_TOKEN"))
	}
	if agentTok == "" {
		agentTok = strings.TrimSpace(envMap["CLEE_AGENT_TOKEN"])
	}

	// Zero-config local Unix socket auto-detection when no remote URL was explicitly configured
	if sock == "" && baseURL == "" && home != "" {
		defSock := filepath.Join(home, ".local", "share", "clee", "agent.sock")
		if fi, err := os.Stat(defSock); err == nil && fi.Mode()&os.ModeSocket != 0 {
			sock = defSock
		}
	}
	if sock == "" && baseURL == "" {
		baseURL = "http://127.0.0.1:8765"
	}

	return TransportConfig{
		SocketPath: sock,
		BaseURL:    strings.TrimRight(baseURL, "/"),
		AgentToken: agentTok,
		Host:       host,
	}
}

// DeterministicDocID computes the stable `doc-<12hex>` ID from canonical host + absolute path.
func DeterministicDocID(host, absPath string) string {
	sum := sha256.Sum256([]byte(host + ":" + absPath))
	return "doc-" + hex.EncodeToString(sum[:6])
}

// InjectProvenanceFrontmatter ensures source_host and source_path appear in YAML frontmatter
// without breaking existing frontmatter keys.
func InjectProvenanceFrontmatter(md, host, absPath string) string {
	md = strings.TrimPrefix(md, "\uFEFF")
	fm, body, hasFM := store.SplitFrontmatter(md)
	if !hasFM {
		return "---\nsource_host: " + strconv.Quote(host) + "\nsource_path: " + strconv.Quote(absPath) + "\n---\n\n" + md
	}
	hasHost := store.ExtractFrontmatterValue(fm, "source_host") != ""
	hasPath := store.ExtractFrontmatterValue(fm, "source_path") != ""
	if hasHost && hasPath {
		return md
	}
	var add strings.Builder
	if !hasHost {
		add.WriteString("source_host: " + strconv.Quote(host) + "\n")
	}
	if !hasPath {
		add.WriteString("source_path: " + strconv.Quote(absPath) + "\n")
	}
	fmTrim := strings.TrimRight(fm, "\n")
	if fmTrim != "" {
		fmTrim += "\n"
	}
	return "---\n" + fmTrim + add.String() + "---\n" + body
}

// PublishResult captures the cleed response for a published doc-* file.
type PublishResult struct {
	DocID      string
	StatusCode int
	Body       string
	Unchanged  bool
	Proposed   bool
}

// PublishFile reads absPath, attaches provenance frontmatter, and posts it to /agent/v1/docs.
func PublishFile(ctx context.Context, cfg TransportConfig, absPath, docID, origin string) (PublishResult, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return PublishResult{}, fmt.Errorf("read %s: %w", absPath, err)
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		host = DetectHost()
	}
	id := strings.TrimSpace(docID)
	if id == "" {
		id = DeterministicDocID(host, absPath)
	}
	if !strings.HasPrefix(id, "doc-") {
		return PublishResult{}, errors.New("doc_id must start with 'doc-'")
	}
	orig := strings.TrimSpace(origin)
	if orig == "" {
		orig = "agent:auto@" + host
	}
	md := InjectProvenanceFrontmatter(string(raw), host, absPath)

	var client *http.Client
	var endpoint string
	var authTok string
	if cfg.SocketPath != "" {
		client = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(dctx, "unix", cfg.SocketPath)
				},
			},
		}
		endpoint = "http://unix/agent/v1/docs"
	} else {
		client = &http.Client{Timeout: 15 * time.Second}
		endpoint = strings.TrimRight(cfg.BaseURL, "/") + "/agent/v1/docs"
		authTok = cfg.AgentToken
	}

	payload, _ := json.Marshal(map[string]any{
		"note_id": id,
		"md":      md,
		"origin":  orig,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return PublishResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if authTok != "" {
		req.Header.Set("Authorization", "Bearer "+authTok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return PublishResult{}, err
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	bodyStr := strings.TrimSpace(string(bodyBytes))
	if resp.StatusCode >= 400 {
		return PublishResult{DocID: id, StatusCode: resp.StatusCode, Body: bodyStr}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, bodyStr)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return PublishResult{DocID: id, StatusCode: resp.StatusCode, Body: bodyStr}, fmt.Errorf("unexpected non-JSON response (HTTP %d, Content-Type: %q)", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var parsed map[string]any
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil || parsed == nil {
		return PublishResult{DocID: id, StatusCode: resp.StatusCode, Body: bodyStr}, fmt.Errorf("invalid JSON response body (HTTP %d)", resp.StatusCode)
	}
	_, hasNote := parsed["note"]
	unchanged, hasUnchanged := parsed["unchanged"].(bool)
	proposed, hasProposed := parsed["proposed"].(bool)
	_, hasCreated := parsed["created"]
	if !hasNote && !hasUnchanged && !hasProposed && !hasCreated {
		return PublishResult{DocID: id, StatusCode: resp.StatusCode, Body: bodyStr}, fmt.Errorf("unexpected JSON payload from /agent/v1/docs (HTTP %d)", resp.StatusCode)
	}
	return PublishResult{
		DocID:      id,
		StatusCode: resp.StatusCode,
		Body:       bodyStr,
		Unchanged:  unchanged,
		Proposed:   proposed,
	}, nil
}
