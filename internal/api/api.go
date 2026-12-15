package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getaskclaw/clee/internal/exporter"
	"github.com/getaskclaw/clee/internal/mirror"
	"github.com/getaskclaw/clee/internal/store"
)

type Server struct {
	Store                *store.Store
	Mirror               *mirror.Worker
	Exporter             *exporter.Worker
	Token                string       // human bearer/cookie token (required unless AllowInsecure is explicitly true)
	AgentToken           string       // optional separate restricted bearer token for remote /agent/v1/* access ONLY
	AllowInsecure        bool         // explicit loopback-only dev opt-in; production always fails closed
	SecureCookie         bool         // force Secure attribute on auth cookie (also auto-enabled on HTTPS)
	BasePath             string       // optional URL mount prefix (e.g. "/clee" when mounted under a host subpath)
	AllowSameOriginFrame bool         // allow same-origin iframe embedding (X-Frame-Options: SAMEORIGIN + frame-ancestors 'self')
	MatrixHomeserver     string       // optional Matrix homeserver URL for owner /api/auth/matrix & /api/matrix-capture
	MatrixOwner          string       // required exact owner MXID (e.g. @user:example.org) when MatrixHomeserver is set
	MatrixHTTPClient     *http.Client // optional custom HTTP client for tests
	WebFS                fs.FS        // embedded SPA dist/

	matrixMu    sync.Mutex
	matrixCache map[string]matrixWhoamiEntry
}

func (s *Server) cleanBasePath() string {
	bp := strings.TrimSpace(s.BasePath)
	if strings.Contains(bp, "..") || strings.Contains(bp, "//") {
		return ""
	}
	bp = strings.TrimRight(bp, "/")
	if bp == "" || bp == "/" {
		return ""
	}
	if !strings.HasPrefix(bp, "/") {
		bp = "/" + bp
	}
	for i := 0; i < len(bp); i++ {
		c := bp[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '/' || c == '-' || c == '_'
		if !ok {
			return ""
		}
	}
	return bp
}

func (s *Server) cookiePath() string {
	if bp := s.cleanBasePath(); bp != "" {
		return bp
	}
	return "/"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func mapStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, store.ErrInvalidInput):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrStaleRevision),
		errors.Is(err, store.ErrOpIDConflict),
		errors.Is(err, store.ErrProposalClosed),
		errors.Is(err, store.ErrAlreadyUndone):
		writeErr(w, http.StatusConflict, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func constantEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

type authKind int

const (
	authNone authKind = iota
	authBearer
	authCookie
	authDevInsecure
)

func (s *Server) checkHumanAuth(r *http.Request) authKind {
	if s.Token == "" {
		if s.AllowInsecure {
			return authDevInsecure
		}
		return authNone // Fail-closed when token is missing!
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		tok := strings.TrimPrefix(auth, "Bearer ")
		if constantEqual(tok, s.Token) {
			return authBearer
		}
		return authNone
	}
	if c, err := r.Cookie("clee_token"); err == nil {
		if constantEqual(c.Value, s.Token) {
			return authCookie
		}
	}
	return authNone
}

func (s *Server) checkAgentBearer(r *http.Request) bool {
	if s.AgentToken == "" || constantEqual(s.AgentToken, s.Token) {
		return false
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return false
	}
	return constantEqual(strings.TrimPrefix(auth, "Bearer "), s.AgentToken)
}

// checkSameOriginCSRF enforces strict same-origin and Content-Type guards on mutating
// requests so sibling subdomains (e.g. another app on *.example.com) or cross-site forms
// can NEVER silently approve proposals, upload assets, or delete notes using browser cookies.
func checkSameOriginCSRF(r *http.Request, expectJSON bool, requireHeader bool) (int, string) {
	sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
	origin := strings.TrimSpace(r.Header.Get("Origin"))

	if requireHeader && sfs == "" && origin == "" {
		return http.StatusForbidden, "missing Origin or Sec-Fetch-Site header on cookie write"
	}
	if sfs != "" && sfs != "same-origin" && sfs != "none" {
		return http.StatusForbidden, "cross-origin request blocked"
	}
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return http.StatusForbidden, "origin mismatch blocked"
		}
	}
	if expectJSON {
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if !strings.HasPrefix(ct, "application/json") {
			return http.StatusUnsupportedMediaType, "Content-Type must be application/json"
		}
	}
	return 0, ""
}

// NewHumanHandler serves the full human-authenticated API, optional Bearer-authenticated
// remote Agent endpoints (/agent/v1/*), and the embedded SPA.
func (s *Server) NewHumanHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("POST /api/auth/matrix", s.handleMatrixAuth)
	mux.HandleFunc("POST /api/matrix-capture", s.handleMatrixCapture)

	authedRead := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s.checkHumanAuth(r) == authNone {
				writeErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			fn(w, r)
		}
	}

	authedWrite := func(expectJSON bool, fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			kind := s.checkHumanAuth(r)
			if kind == authNone {
				writeErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			// Always enforce CSRF/Origin on browser cookie requests (and dev-insecure browser requests)
			if kind == authCookie || kind == authDevInsecure {
				if code, msg := checkSameOriginCSRF(r, expectJSON, kind == authCookie); code != 0 {
					writeErr(w, code, msg)
					return
				}
			}
			fn(w, r)
		}
	}

	mux.HandleFunc("GET /api/notes", authedRead(s.handleListNotes))
	mux.HandleFunc("POST /api/notes", authedWrite(true, s.handleCreateNote))
	mux.HandleFunc("GET /api/notes/{id}", authedRead(s.handleGetNote))
	mux.HandleFunc("PUT /api/notes/{id}", authedWrite(true, s.handleUpdateNote))
	mux.HandleFunc("DELETE /api/notes/{id}", authedWrite(false, s.handleDeleteNote))
	mux.HandleFunc("POST /api/notes/{id}/pin", authedWrite(true, s.handlePinNote))
	mux.HandleFunc("POST /api/notes/{id}/items/{lineNo}/toggle", authedWrite(true, s.handleToggleTodo))
	mux.HandleFunc("GET /api/notes/{id}/export", authedRead(s.handleExportNote))

	mux.HandleFunc("GET /api/search", authedRead(s.handleSearch))
	mux.HandleFunc("GET /api/items", authedRead(s.handleListItems))
	mux.HandleFunc("GET /api/changes", authedRead(s.handleChanges))

	mux.HandleFunc("GET /api/proposals", authedRead(s.handleListProposals))
	mux.HandleFunc("POST /api/proposals", authedWrite(true, s.handleCreateProposalHuman))
	mux.HandleFunc("GET /api/proposals/{id}", authedRead(s.handleGetProposal))
	mux.HandleFunc("POST /api/proposals/{id}/approve", authedWrite(true, s.handleApproveProposal))
	mux.HandleFunc("POST /api/proposals/{id}/reject", authedWrite(true, s.handleRejectProposal))
	mux.HandleFunc("POST /api/commits/{seq}/undo", authedWrite(true, s.handleUndoCommit))

	mux.HandleFunc("POST /api/assets", authedWrite(false, s.handleUploadAsset))
	mux.HandleFunc("GET /media/{id}", authedRead(s.handleGetAsset))
	mux.HandleFunc("POST /api/admin/mirror-sync", authedWrite(true, s.handleMirrorSync))

	// Optional remote Agent HTTP endpoints using a strictly separate CLEE_AGENT_TOKEN.
	// Physically limited to read/search/propose — NEVER approve, reject, undo, delete, or direct write.
	agentAuthed := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.checkAgentBearer(r) {
				writeErr(w, http.StatusUnauthorized, "agent unauthorized")
				return
			}
			fn(w, r)
		}
	}
	mux.HandleFunc("GET /agent/v1/search", agentAuthed(s.handleSearch))
	mux.HandleFunc("GET /agent/v1/notes", agentAuthed(s.handleListNotes))
	mux.HandleFunc("GET /agent/v1/notes/{id}", agentAuthed(s.handleGetNote))
	mux.HandleFunc("GET /agent/v1/items", agentAuthed(s.handleListItems))
	mux.HandleFunc("POST /agent/v1/proposals", agentAuthed(s.handleCreateProposalAgent))
	mux.HandleFunc("POST /agent/v1/docs", agentAuthed(s.handlePublishAgentDoc))

	// Explicit JSON 404 catch-alls for unknown /api/* and /agent/* routes so SPA never masks them with 200 HTML
	notFoundAPI := func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusNotFound, "not found")
	}
	mux.HandleFunc("/api/", notFoundAPI)
	mux.HandleFunc("/agent/", notFoundAPI)

	if s.WebFS != nil {
		mux.Handle("/", s.spaHandler(s.WebFS))
	}

	return s.withSecurityHeaders(withJSONMuxErrors(mux))
}

// NewAgentHandler serves ONLY read/search/propose/doc-publish routes on the restricted local Unix Socket.
// It physically omits approve, reject, undo, delete, and direct human note mutation endpoints.
func (s *Server) NewAgentHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /agent/v1/search", s.handleSearch)
	mux.HandleFunc("GET /agent/v1/notes", s.handleListNotes)
	mux.HandleFunc("GET /agent/v1/notes/{id}", s.handleGetNote)
	mux.HandleFunc("GET /agent/v1/items", s.handleListItems)
	mux.HandleFunc("POST /agent/v1/proposals", s.handleCreateProposalAgent)
	mux.HandleFunc("POST /agent/v1/docs", s.handlePublishAgentDoc)
	return s.withSecurityHeaders(withJSONMuxErrors(mux))
}

// withJSONMuxErrors converts Go ServeMux's built-in text/plain 404/405 responses into
// consistent JSON error responses while preserving Allow headers.
func withJSONMuxErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &jsonMuxErrorWriter{ResponseWriter: w, method: r.Method}
		next.ServeHTTP(rw, r)
	})
}

type jsonMuxErrorWriter struct {
	http.ResponseWriter
	method      string
	intercepted bool
	wroteHeader bool
}

func (w *jsonMuxErrorWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *jsonMuxErrorWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	if (code == http.StatusNotFound || code == http.StatusMethodNotAllowed) && strings.HasPrefix(ct, "text/plain") {
		w.intercepted = true
		msg := "not found"
		if code == http.StatusMethodNotAllowed {
			msg = "method not allowed"
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Del("Content-Length")
		w.ResponseWriter.WriteHeader(code)
		if w.method != http.MethodHead {
			_ = json.NewEncoder(w.ResponseWriter).Encode(map[string]string{"error": msg})
		}
		return
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *jsonMuxErrorWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.intercepted {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if s.AllowSameOriginFrame {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		} else {
			w.Header().Set("X-Frame-Options", "DENY")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) setHumanAuthCookie(w http.ResponseWriter, r *http.Request) {
	isHTTPS := s.SecureCookie || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     "clee_token",
		Value:    s.Token,
		Path:     s.cookiePath(),
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   86400 * 30,
	})
}

func (s *Server) clearHumanAuthCookie(w http.ResponseWriter, r *http.Request) {
	isHTTPS := s.SecureCookie || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     "clee_token",
		Value:    "",
		Path:     s.cookiePath(),
		HttpOnly: true,
		Secure:   isHTTPS,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if code, msg := checkSameOriginCSRF(r, false, false); code != 0 {
		writeErr(w, code, msg)
		return
	}
	s.clearHumanAuthCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ver, _ := s.Store.SQLiteVersion()
	ch, _ := s.Store.Changes(0, "", 1)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"sqlite_version":     ver,
		"exporter_available": s.Exporter != nil && s.Exporter.Available(),
		"latest_seq":         ch.LatestSeq,
		"auth_required":      !s.AllowInsecure,
		"remote_agent":       s.AgentToken != "",
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if code, msg := checkSameOriginCSRF(r, true, false); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if s.Token == "" {
		if s.AllowInsecure {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		writeErr(w, http.StatusServiceUnavailable, "server token not configured")
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if !constantEqual(body.Token, s.Token) {
		writeErr(w, http.StatusUnauthorized, "invalid token")
		return
	}
	s.setHumanAuthCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func parseIntQuery(r *http.Request, name string, def int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func decodeOptionalJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (s *Server) handleListNotes(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 50)
	offset := parseIntQuery(r, "offset", 0)
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "human" && kind != "doc" {
		kind = ""
	}
	notes, err := s.Store.ListNotesFiltered(kind, limit, offset)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": notes})
}

func (s *Server) handleCreateNote(w http.ResponseWriter, r *http.Request) {
	var req store.SaveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if req.Origin == "" {
		req.Origin = "human:web"
	}
	res, err := s.Store.SaveNote(req)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	if res.Conflict {
		writeJSON(w, http.StatusConflict, res)
		return
	}
	status := http.StatusCreated
	if res.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (s *Server) handleGetNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	note, err := s.Store.GetNote(id)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	backlinks, _ := s.Store.GetBacklinks(note.ID, note.Title)
	revisions, _ := s.Store.ListRevisions(note.ID, 25)
	writeJSON(w, http.StatusOK, map[string]any{
		"note":      note,
		"backlinks": backlinks,
		"revisions": revisions,
	})
}

func (s *Server) handleUpdateNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req store.SaveRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	req.NoteID = id
	if req.Origin == "" {
		req.Origin = "human:web"
	}
	res, err := s.Store.SaveNote(req)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	if res.Conflict {
		writeJSON(w, http.StatusConflict, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	baseRev := parseIntQuery(r, "base_rev", 0)
	opID := r.URL.Query().Get("op_id")
	seq, err := s.Store.DeleteNote(id, baseRev, opID, "human:web")
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "seq": seq})
}

func (s *Server) handlePinNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Pinned bool `json:"pinned"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if err := s.Store.TogglePin(id, body.Pinned); err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pinned": body.Pinned})
}

func (s *Server) handleToggleTodo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	lineNo, err := strconv.Atoi(r.PathValue("lineNo"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid line number")
		return
	}
	note, err := s.Store.ToggleTodo(id, lineNo, "")
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"note": note})
}

func sanitizeFilename(title, fallback string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(title) {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', '\n', '\r', '\t':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " ._")
	if out == "" {
		return fallback
	}
	runes := []rune(out)
	if len(runes) > 64 {
		out = string(runes[:64])
	}
	return out
}

func (s *Server) handleExportNote(w http.ResponseWriter, r *http.Request) {
	if s.Exporter == nil || !s.Exporter.Available() {
		writeErr(w, http.StatusServiceUnavailable, "documd exporter not configured on server")
		return
	}
	id := r.PathValue("id")
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "docx"
	}
	note, err := s.Store.GetNote(id)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	resolver := func(assetID string) (string, string, error) {
		a, diskPath, err := s.Store.GetAssetPath(assetID)
		if err != nil {
			return "", "", err
		}
		return diskPath, a.Ext, nil
	}
	res, err := s.Exporter.Export(r.Context(), note.MD, format, resolver)
	if err != nil {
		if errors.Is(err, exporter.ErrUnsupportedFormat) {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	niceName := sanitizeFilename(note.Title, note.ID) + "." + res.Extension
	asciiFallback := note.ID + "." + res.Extension
	w.Header().Set("Content-Type", res.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, asciiFallback, url.PathEscape(niceName)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.Data)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	limit := parseIntQuery(r, "limit", 30)
	hits, err := s.Store.Search(q, limit)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q, "hits": hits})
}

func (s *Server) handleListItems(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	limit := parseIntQuery(r, "limit", 50)
	items, err := s.Store.ListItems(kind, limit)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleChanges(w http.ResponseWriter, r *http.Request) {
	sinceRaw := r.URL.Query().Get("since_seq")
	sinceSeq, _ := strconv.ParseInt(sinceRaw, 10, 64)
	afterID := r.URL.Query().Get("after_id")
	limit := parseIntQuery(r, "limit", 200)
	resp, err := s.Store.Changes(sinceSeq, afterID, limit)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListProposals(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit := parseIntQuery(r, "limit", 50)
	props, err := s.Store.ListProposals(status, limit)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposals": props})
}

func (s *Server) handleGetProposal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	prop, err := s.Store.GetProposal(id)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposal": prop})
}

type createProposalBody struct {
	Origin string               `json:"origin"`
	Reason string               `json:"reason"`
	Items  []store.ProposalItem `json:"items"`
}

func (s *Server) handleCreateProposalHuman(w http.ResponseWriter, r *http.Request) {
	var body createProposalBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	if body.Origin == "" {
		body.Origin = "human:staged"
	}
	prop, err := s.Store.CreateProposal(body.Origin, body.Reason, body.Items)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"proposal": prop})
}

func (s *Server) handleCreateProposalAgent(w http.ResponseWriter, r *http.Request) {
	var body createProposalBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	origin := store.SanitizeOrigin(body.Origin)
	if !strings.HasPrefix(origin, "agent:") && !strings.HasPrefix(origin, "clip:") {
		if origin == "" {
			origin = "agent:unknown"
		} else {
			origin = "agent:" + origin
		}
	}
	prop, err := s.Store.CreateProposal(origin, body.Reason, body.Items)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"proposal": prop})
}

func (s *Server) handleApproveProposal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		OpID string `json:"op_id"`
	}
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	seq, idem, err := s.Store.ApproveProposal(id, body.OpID)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approved": true, "seq": seq, "idempotent": idem})
}

func (s *Server) handleRejectProposal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.Store.RejectProposal(id); err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rejected": true})
}

func (s *Server) handleUndoCommit(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid commit seq")
		return
	}
	var body struct {
		OpID string `json:"op_id"`
	}
	if err := decodeOptionalJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	res, err := s.Store.UndoCommit(seq, body.OpID)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(20 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid multipart upload")
		return
	}
	file, _, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing file field")
		return
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, 20<<20+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read upload failed")
		return
	}
	if len(data) == 0 || len(data) > 20<<20 {
		writeErr(w, http.StatusBadRequest, "file size must be between 1B and 20MB")
		return
	}

	detected := http.DetectContentType(data)
	var ext string
	switch detected {
	case "image/png":
		ext = "png"
	case "image/jpeg":
		ext = "jpg"
	case "image/webp":
		ext = "webp"
	case "image/gif":
		ext = "gif"
	default:
		writeErr(w, http.StatusBadRequest, "only png/jpeg/webp/gif images are allowed")
		return
	}

	asset, err := s.Store.SaveAsset(detected, ext, data)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"asset": asset,
		"url":   "/media/" + asset.ID,
	})
}

func (s *Server) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	asset, diskPath, err := s.Store.GetAssetPath(id)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	w.Header().Set("Content-Type", asset.MIME)
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeFile(w, r, diskPath)
}

func (s *Server) handleMirrorSync(w http.ResponseWriter, r *http.Request) {
	if s.Mirror == nil {
		writeJSON(w, http.StatusOK, map[string]any{"synced": 0, "enabled": false})
		return
	}
	n, err := s.Mirror.SyncNow(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"synced": n, "enabled": true})
}

func (s *Server) spaHandler(dist fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		clean := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if clean == "" || clean == "." {
			s.serveIndex(w, dist)
			return
		}
		if f, err := dist.Open(clean); err == nil {
			st, statErr := f.Stat()
			_ = f.Close()
			if statErr == nil && !st.IsDir() {
				if strings.HasPrefix(clean, "assets/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else if clean == "sw.js" {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		s.serveIndex(w, dist)
	})
}

func (s *Server) serveIndex(w http.ResponseWriter, dist fs.FS) {
	b, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		http.Error(w, "UI bundle not built", http.StatusNotFound)
		return
	}
	out := string(b)
	if bp := s.cleanBasePath(); bp != "" {
		meta := `<meta name="clee-base" content="` + bp + `" />`
		out = strings.Replace(out, "<head>", "<head>\n    "+meta, 1)
		out = strings.ReplaceAll(out, `href="/manifest.webmanifest"`, `href="`+bp+`/manifest.webmanifest"`)
		out = strings.ReplaceAll(out, `href="/icon.svg"`, `href="`+bp+`/icon.svg"`)
		out = strings.ReplaceAll(out, `src="/assets/`, `src="`+bp+`/assets/`)
		out = strings.ReplaceAll(out, `href="/assets/`, `href="`+bp+`/assets/`)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, out)
}
