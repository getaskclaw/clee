package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getaskclaw/clee/internal/store"
)

type matrixWhoamiEntry struct {
	userID  string
	isGuest bool
	expires time.Time
}

const (
	matrixCacheTTL      = 60 * time.Second
	matrixCacheMaxItems = 256
	matrixTokenMaxLen   = 2048
)

var matrixHTTPClient = &http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *Server) matrixEnabled() bool {
	return strings.TrimSpace(s.MatrixHomeserver) != "" && strings.TrimSpace(s.MatrixOwner) != ""
}

func (s *Server) verifyMatrixOwner(ctx context.Context, r *http.Request) (string, int, string) {
	if !s.matrixEnabled() {
		return "", http.StatusNotFound, "matrix bridge not configured"
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return "", http.StatusUnauthorized, "missing matrix bearer token"
	}
	tok := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if tok == "" || len(tok) > matrixTokenMaxLen {
		return "", http.StatusUnauthorized, "invalid matrix token"
	}
	for i := 0; i < len(tok); i++ {
		if tok[i] < 0x20 || tok[i] == 0x7f {
			return "", http.StatusUnauthorized, "invalid matrix token"
		}
	}

	sum := sha256.Sum256([]byte(tok))
	cacheKey := hex.EncodeToString(sum[:])
	now := time.Now()

	s.matrixMu.Lock()
	if s.matrixCache != nil {
		if entry, ok := s.matrixCache[cacheKey]; ok && now.Before(entry.expires) {
			s.matrixMu.Unlock()
			if entry.isGuest || entry.userID != s.MatrixOwner {
				return "", http.StatusForbidden, "matrix user not authorized for this clee instance"
			}
			return entry.userID, 0, ""
		}
	}
	s.matrixMu.Unlock()

	whoamiURL := strings.TrimRight(s.MatrixHomeserver, "/") + "/_matrix/client/v3/account/whoami"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, whoamiURL, nil)
	if err != nil {
		return "", http.StatusBadGateway, "matrix auth unavailable"
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	client := s.MatrixHTTPClient
	if client == nil {
		client = matrixHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", http.StatusBadGateway, "matrix auth unavailable"
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", http.StatusUnauthorized, "invalid matrix token"
	}
	if resp.StatusCode != http.StatusOK {
		return "", http.StatusBadGateway, "matrix auth unavailable"
	}

	var whoami struct {
		UserID  string `json:"user_id"`
		IsGuest bool   `json:"is_guest"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&whoami); err != nil || whoami.UserID == "" {
		return "", http.StatusBadGateway, "invalid whoami response"
	}

	s.matrixMu.Lock()
	if s.matrixCache == nil {
		s.matrixCache = make(map[string]matrixWhoamiEntry)
	}
	if len(s.matrixCache) >= matrixCacheMaxItems {
		for k, v := range s.matrixCache {
			if !now.Before(v.expires) {
				delete(s.matrixCache, k)
			}
		}
		if len(s.matrixCache) >= matrixCacheMaxItems {
			s.matrixCache = make(map[string]matrixWhoamiEntry)
		}
	}
	s.matrixCache[cacheKey] = matrixWhoamiEntry{
		userID:  whoami.UserID,
		isGuest: whoami.IsGuest,
		expires: now.Add(matrixCacheTTL),
	}
	s.matrixMu.Unlock()

	if whoami.IsGuest || whoami.UserID != s.MatrixOwner {
		return "", http.StatusForbidden, "matrix user not authorized for this clee instance"
	}
	return whoami.UserID, 0, ""
}

// handleMatrixAuth exchanges a verified owner Matrix access token for Clee's standard
// HttpOnly SameSite=Strict session cookie so the owner never types a second password
// when opening Clee inside claw.
func (s *Server) handleMatrixAuth(w http.ResponseWriter, r *http.Request) {
	if code, msg := checkSameOriginCSRF(r, false, false); code != 0 {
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
	userID, code, msg := s.verifyMatrixOwner(r.Context(), r)
	if code != 0 {
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			s.clearHumanAuthCookie(w, r)
		}
		writeErr(w, code, msg)
		return
	}
	s.setHumanAuthCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"user_id": userID,
	})
}

// handleMatrixCapture lets the authenticated Matrix owner save a chat message or selected
// snippet directly into Clee in one click from claw without storing CLEE_TOKEN in browser JS.
func (s *Server) handleMatrixCapture(w http.ResponseWriter, r *http.Request) {
	if code, msg := checkSameOriginCSRF(r, true, false); code != 0 {
		writeErr(w, code, msg)
		return
	}
	_, code, msg := s.verifyMatrixOwner(r.Context(), r)
	if code != 0 {
		writeErr(w, code, msg)
		return
	}
	var body struct {
		OpID         string `json:"op_id"`
		MD           string `json:"md"`
		SourceRoom   string `json:"source_room"`
		SourceSender string `json:"source_sender"`
		SourceEvent  string `json:"source_event"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	md := strings.TrimSpace(body.MD)
	if md == "" {
		writeErr(w, http.StatusBadRequest, "empty markdown")
		return
	}

	finalMD := md
	_, _, hasFM := store.SplitFrontmatter(md)
	if !hasFM && (body.SourceRoom != "" || body.SourceSender != "" || body.SourceEvent != "") {
		var hdr strings.Builder
		hdr.WriteString("---\n")
		hdr.WriteString("source: \"claw\"\n")
		if v := store.SanitizeOrigin(body.SourceRoom); v != "" {
			hdr.WriteString("source_room: " + strconv.Quote(v) + "\n")
		}
		if v := store.SanitizeOrigin(body.SourceSender); v != "" {
			hdr.WriteString("source_sender: " + strconv.Quote(v) + "\n")
		}
		if v := store.SanitizeOrigin(body.SourceEvent); v != "" {
			hdr.WriteString("source_event: " + strconv.Quote(v) + "\n")
		}
		hdr.WriteString("---\n\n")
		hdr.WriteString(md)
		finalMD = hdr.String()
	}

	opID := strings.TrimSpace(body.OpID)
	noteID := ""
	baseRev := 0
	if opID != "" {
		sum := sha256.Sum256([]byte("claw-capture:" + opID))
		noteID = "claw-" + hex.EncodeToString(sum[:8])
		if info, err := s.Store.GetNoteHistoryInfo(noteID); err == nil && info.Exists {
			if !info.Deleted {
				// Deterministic note_id for this (op_id) is already live (including after room rename
				// or UndoCommit of a previous deletion) -> return 200 idempotent cleanly without 409!
				if existing, gErr := s.Store.GetNote(noteID); gErr == nil {
					writeJSON(w, http.StatusOK, map[string]any{
						"note":       existing,
						"idempotent": true,
					})
					return
				}
			} else {
				// Currently soft-deleted (tombstone): resurrect cleanly on next revision.
				baseRev = info.Head
				opID = opID + ":r" + strconv.Itoa(info.Head)
			}
		}
	}

	res, err := s.Store.SaveNote(store.SaveRequest{
		NoteID:  noteID,
		OpID:    opID,
		BaseRev: baseRev,
		MD:      finalMD,
		Origin:  "human:claw",
	})
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	status := http.StatusCreated
	if res.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"note":       res.Note,
		"idempotent": res.Idempotent,
	})
}

// handlePublishAgentDoc lets authorized AI agents publish or update deterministic `doc-*`
// report notes directly (immediately readable & searchable with full revision history)
// while physically preventing agents from deleting notes, touching non-`doc-*` human notes,
// or overwriting any `doc-*` note that the human has manually edited (auto-routing to Proposals).
func (s *Server) handlePublishAgentDoc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		NoteID string `json:"note_id"`
		OpID   string `json:"op_id"`
		MD     string `json:"md"`
		Origin string `json:"origin"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json")
		return
	}
	noteID := strings.TrimSpace(body.NoteID)
	if !strings.HasPrefix(noteID, "doc-") || len(noteID) < 8 || len(noteID) > 64 {
		writeErr(w, http.StatusBadRequest, "agent doc note_id must start with 'doc-' (8..64 chars)")
		return
	}
	if strings.TrimSpace(body.MD) == "" {
		writeErr(w, http.StatusBadRequest, "empty markdown")
		return
	}
	origin := store.SanitizeOrigin(body.Origin)
	if origin == "" {
		origin = "agent:doc"
	} else if !strings.HasPrefix(origin, "agent:") {
		origin = "agent:" + origin
	}

	info, err := s.Store.GetNoteHistoryInfo(noteID)
	if err != nil {
		mapStoreErr(w, err)
		return
	}
	if info.Exists {
		// Human previously deleted this doc-* note (tombstone) -> NEVER resurrect directly or 409!
		if info.Deleted {
			reason := strings.TrimSpace(body.Reason)
			if reason == "" {
				reason = "Agent 重新发布已删除文档（需审批恢复）"
			}
			after := body.MD
			prop, pErr := s.Store.CreateProposal(origin, reason, []store.ProposalItem{{
				NoteID:  noteID,
				BaseRev: info.Head,
				AfterMD: &after,
			}})
			if pErr != nil {
				mapStoreErr(w, pErr)
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]any{
				"proposed": true,
				"proposal": prop,
			})
			return
		}

		existing, gErr := s.Store.GetNote(noteID)
		if gErr != nil {
			mapStoreErr(w, gErr)
			return
		}
		if existing.MD == body.MD {
			writeJSON(w, http.StatusOK, map[string]any{
				"note":      existing,
				"unchanged": true,
			})
			return
		}
		// Any human edit in this doc-* note's history -> permanently protect via Proposals (NEVER direct overwrite!)
		if info.HasHumanEdit || !strings.HasPrefix(existing.Origin, "agent:") {
			reason := strings.TrimSpace(body.Reason)
			if reason == "" {
				reason = "Agent 更新文档（检测到人工修改，已自动转为提案审批）"
			}
			after := body.MD
			prop, pErr := s.Store.CreateProposal(origin, reason, []store.ProposalItem{{
				NoteID:  noteID,
				BaseRev: existing.Rev,
				AfterMD: &after,
			}})
			if pErr != nil {
				mapStoreErr(w, pErr)
				return
			}
			writeJSON(w, http.StatusAccepted, map[string]any{
				"proposed": true,
				"proposal": prop,
			})
			return
		}
		// Pure agent-owned history -> update cleanly with optimistic concurrency
		res, sErr := s.Store.SaveNote(store.SaveRequest{
			NoteID:             noteID,
			OpID:               strings.TrimSpace(body.OpID),
			BaseRev:            existing.Rev,
			MD:                 body.MD,
			Origin:             origin,
			ConflictToProposal: true,
		})
		if sErr != nil {
			mapStoreErr(w, sErr)
			return
		}
		if res.Conflict {
			writeJSON(w, http.StatusAccepted, map[string]any{
				"proposed":    true,
				"proposal_id": res.ProposalID,
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"note":    res.Note,
			"updated": true,
		})
		return
	}

	// Brand-new doc-* note
	res, sErr := s.Store.SaveNote(store.SaveRequest{
		NoteID: noteID,
		OpID:   strings.TrimSpace(body.OpID),
		MD:     body.MD,
		Origin: origin,
	})
	if sErr != nil {
		mapStoreErr(w, sErr)
		return
	}
	status := http.StatusCreated
	if res.Idempotent {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"note":    res.Note,
		"created": !res.Idempotent,
	})
}
