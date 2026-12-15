package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getaskclaw/clee/internal/store"
)

func setupTestServer(t *testing.T, token, agentToken string, allowInsecure bool) *Server {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "clee.db"), filepath.Join(dir, "assets"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Server{
		Store:         st,
		Token:         token,
		AgentToken:    agentToken,
		AllowInsecure: allowInsecure,
	}
}

func TestFailClosedWhenTokenEmpty(t *testing.T) {
	srv := setupTestServer(t, "", "", false)
	h := srv.NewHumanHandler()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/notes", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected fail-closed 401 when token empty, got %d", w.Code)
	}
}

func TestAgentSocketAndRemoteAgentTokenAndCSRFProtection(t *testing.T) {
	srv := setupTestServer(t, "human-secret-123", "agent-secret-456", false)
	humanH := srv.NewHumanHandler()
	agentH := srv.NewAgentHandler()

	// 1. Human login over HTTPS sets Secure + HttpOnly + SameSite=Strict cookie
	loginReq := httptest.NewRequest("POST", "https://clee.example.com/api/auth/login", bytes.NewBufferString(`{"token":"human-secret-123"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Origin", "https://clee.example.com")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	wLogin := httptest.NewRecorder()
	humanH.ServeHTTP(wLogin, loginReq)
	if wLogin.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", wLogin.Code, wLogin.Body.String())
	}
	cookies := wLogin.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie flags not hardened: %+v", cookies)
	}
	authCookie := cookies[0]

	// 2. Human captures note with same-origin cookie + application/json
	capReq := httptest.NewRequest("POST", "https://clee.example.com/api/notes", bytes.NewBufferString(`{"note_id":"note1","op_id":"op1","md":"# 架构笔记\n\nGo 单二进制非常快。"}`))
	capReq.AddCookie(authCookie)
	capReq.Header.Set("Content-Type", "application/json")
	capReq.Header.Set("Origin", "https://clee.example.com")
	capReq.Header.Set("Sec-Fetch-Site", "same-origin")
	wCap := httptest.NewRecorder()
	humanH.ServeHTTP(wCap, capReq)
	if wCap.Code != http.StatusCreated {
		t.Fatalf("human capture status=%d body=%s", wCap.Code, wCap.Body.String())
	}

	// 3. Remote Agent CAN search and propose via CLEE_AGENT_TOKEN over HTTP /agent/v1/*
	rSearch := httptest.NewRequest("GET", "https://clee.example.com/agent/v1/search?q=单二进制", nil)
	rSearch.Header.Set("Authorization", "Bearer agent-secret-456")
	wSearch := httptest.NewRecorder()
	humanH.ServeHTTP(wSearch, rSearch)
	if wSearch.Code != http.StatusOK || !bytes.Contains(wSearch.Body.Bytes(), []byte("note1")) {
		t.Fatalf("remote agent search failed: %d %s", wSearch.Code, wSearch.Body.String())
	}

	propBody := `{"origin":"human","reason":"补充总结","items":[{"note_id":"note1","base_rev":1,"after_md":"# 架构笔记\n\nGo 单二进制非常快。\n\n## 总结\n极简。"}]}`
	rProp := httptest.NewRequest("POST", "https://clee.example.com/agent/v1/proposals", bytes.NewBufferString(propBody))
	rProp.Header.Set("Authorization", "Bearer agent-secret-456")
	rProp.Header.Set("Content-Type", "application/json")
	wProp := httptest.NewRecorder()
	humanH.ServeHTTP(wProp, rProp)
	if wProp.Code != http.StatusCreated {
		t.Fatalf("remote agent propose status=%d body=%s", wProp.Code, wProp.Body.String())
	}
	var propResp struct {
		Proposal store.Proposal `json:"proposal"`
	}
	_ = json.Unmarshal(wProp.Body.Bytes(), &propResp)
	if propResp.Proposal.Origin != "agent:human" {
		t.Fatalf("expected spoofed origin rewritten to agent:human, got %q", propResp.Proposal.Origin)
	}

	// 4. Remote Agent Token CANNOT approve or touch /api/*
	rEvilApp := httptest.NewRequest("POST", "https://clee.example.com/api/proposals/"+propResp.Proposal.ID+"/approve", bytes.NewBufferString(`{}`))
	rEvilApp.Header.Set("Authorization", "Bearer agent-secret-456")
	rEvilApp.Header.Set("Content-Type", "application/json")
	wEvilApp := httptest.NewRecorder()
	humanH.ServeHTTP(wEvilApp, rEvilApp)
	if wEvilApp.Code != http.StatusUnauthorized {
		t.Fatalf("SECURITY VIOLATION: agent token accepted on human approve endpoint: %d", wEvilApp.Code)
	}

	// 5. Sibling-subdomain CSRF (same-site cookie + foreign Origin or form-encoded Content-Type) BLOCKED!
	csrf1 := httptest.NewRequest("POST", "https://clee.example.com/api/proposals/"+propResp.Proposal.ID+"/approve", bytes.NewBufferString(`{}`))
	csrf1.AddCookie(authCookie)
	csrf1.Header.Set("Content-Type", "application/json")
	csrf1.Header.Set("Origin", "https://other.example.com")
	csrf1.Header.Set("Sec-Fetch-Site", "same-site")
	wCsrf1 := httptest.NewRecorder()
	humanH.ServeHTTP(wCsrf1, csrf1)
	if wCsrf1.Code != http.StatusForbidden {
		t.Fatalf("SECURITY VIOLATION: sibling subdomain CSRF not blocked: %d", wCsrf1.Code)
	}

	csrf2 := httptest.NewRequest("POST", "https://clee.example.com/api/proposals/"+propResp.Proposal.ID+"/approve", bytes.NewBufferString(`a=b`))
	csrf2.AddCookie(authCookie)
	csrf2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	csrf2.Header.Set("Origin", "https://clee.example.com")
	csrf2.Header.Set("Sec-Fetch-Site", "same-origin")
	wCsrf2 := httptest.NewRecorder()
	humanH.ServeHTTP(wCsrf2, csrf2)
	if wCsrf2.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("SECURITY VIOLATION: form-encoded POST not blocked: %d", wCsrf2.Code)
	}

	// 6. Local Agent Unix Socket physically blocks approve/delete/direct-write
	for _, f := range []struct{ method, path string }{
		{"POST", "/api/proposals/" + propResp.Proposal.ID + "/approve"},
		{"DELETE", "/agent/v1/notes/note1"},
		{"POST", "/agent/v1/notes"},
	} {
		wf := httptest.NewRecorder()
		agentH.ServeHTTP(wf, httptest.NewRequest(f.method, f.path, nil))
		if wf.Code != http.StatusNotFound && wf.Code != http.StatusMethodNotAllowed {
			t.Fatalf("SECURITY VIOLATION: agent socket allowed %s %s -> %d", f.method, f.path, wf.Code)
		}
	}

	// 7. Legitimate human approval succeeds
	rApp := httptest.NewRequest("POST", "https://clee.example.com/api/proposals/"+propResp.Proposal.ID+"/approve", bytes.NewBufferString(`{"op_id":"app1"}`))
	rApp.AddCookie(authCookie)
	rApp.Header.Set("Content-Type", "application/json")
	rApp.Header.Set("Origin", "https://clee.example.com")
	rApp.Header.Set("Sec-Fetch-Site", "same-origin")
	wApp := httptest.NewRecorder()
	humanH.ServeHTTP(wApp, rApp)
	if wApp.Code != http.StatusOK {
		t.Fatalf("human approve status=%d body=%s", wApp.Code, wApp.Body.String())
	}

	// 8. Regression: cookie-authed non-JSON write (DELETE /api/notes/{id}) WITHOUT Origin or Sec-Fetch-Site MUST be blocked!
	delNoHdr := httptest.NewRequest("DELETE", "https://clee.example.com/api/notes/note1?base_rev=2", nil)
	delNoHdr.AddCookie(authCookie)
	wDelNoHdr := httptest.NewRecorder()
	humanH.ServeHTTP(wDelNoHdr, delNoHdr)
	if wDelNoHdr.Code != http.StatusForbidden {
		t.Fatalf("SECURITY VIOLATION: cookie DELETE without Origin/Sec-Fetch-Site allowed: %d", wDelNoHdr.Code)
	}

	// 9. Regression: authenticated /media/{id} MUST use Cache-Control: private (never public!)
	asset, err := srv.Store.SaveAsset("image/png", "png", []byte("\x89PNG\r\n\x1a\nTEST"))
	if err != nil {
		t.Fatal(err)
	}
	mediaReq := httptest.NewRequest("GET", "https://clee.example.com/media/"+asset.ID, nil)
	mediaReq.AddCookie(authCookie)
	wMedia := httptest.NewRecorder()
	humanH.ServeHTTP(wMedia, mediaReq)
	if wMedia.Code != http.StatusOK {
		t.Fatalf("media fetch status=%d", wMedia.Code)
	}
	cc := wMedia.Header().Get("Cache-Control")
	if cc != "private, max-age=31536000, immutable" {
		t.Fatalf("expected private Cache-Control on /media/, got %q", cc)
	}

	// 10. Regression: POST /agent/v1/notes MUST return 405/404, NEVER 200 index.html even when WebFS is mounted!
	srvWithSPA := &Server{
		Store:      srv.Store,
		Token:      srv.Token,
		AgentToken: srv.AgentToken,
		WebFS:      os.DirFS(filepath.Join("..", "webembed", "dist")),
	}
	spaH := srvWithSPA.NewHumanHandler()
	badAgentPost := httptest.NewRequest("POST", "https://clee.example.com/agent/v1/notes", bytes.NewBufferString(`{"md":"x"}`))
	badAgentPost.Header.Set("Authorization", "Bearer agent-secret-456")
	badAgentPost.Header.Set("Content-Type", "application/json")
	wBad := httptest.NewRecorder()
	spaH.ServeHTTP(wBad, badAgentPost)
	if wBad.Code != http.StatusMethodNotAllowed && wBad.Code != http.StatusNotFound {
		t.Fatalf("SECURITY/CLI BUG: POST /agent/v1/notes returned %d (%s) instead of 405/404", wBad.Code, wBad.Body.String())
	}
	if !strings.HasPrefix(wBad.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("expected JSON error for HTTP POST /agent/v1/notes, got Content-Type=%q body=%s", wBad.Header().Get("Content-Type"), wBad.Body.String())
	}

	// 11. Regression: Unix socket AgentHandler MUST also return JSON 404/405 (never text/plain)
	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{"GET", "/agent/v1/unknown", http.StatusNotFound},
		{"POST", "/agent/v1/notes", http.StatusMethodNotAllowed},
	} {
		rec := httptest.NewRecorder()
		agentH.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.status {
			t.Fatalf("Unix agent %s %s: want %d, got %d (%s)", tc.method, tc.path, tc.status, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("Unix agent %s %s: expected application/json, got %q (body=%q)", tc.method, tc.path, ct, rec.Body.String())
		}
		var errObj map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &errObj); err != nil || errObj["error"] == "" {
			t.Fatalf("Unix agent %s %s: invalid JSON error body %q", tc.method, tc.path, rec.Body.String())
		}
	}
}

func TestSubpathMatrixBridgeAndAgentDirectDocsPublish(t *testing.T) {
	// Fake Matrix homeserver /_matrix/client/v3/account/whoami
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_matrix/client/v3/account/whoami" {
			http.NotFound(w, r)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer owner-matrix-tok":
			writeJSON(w, http.StatusOK, map[string]any{"user_id": "@owner:example.org", "is_guest": false})
		case "Bearer other-matrix-tok":
			writeJSON(w, http.StatusOK, map[string]any{"user_id": "@bot:example.org", "is_guest": false})
		case "Bearer guest-matrix-tok":
			writeJSON(w, http.StatusOK, map[string]any{"user_id": "@owner:example.org", "is_guest": true})
		default:
			writeErr(w, http.StatusUnauthorized, "M_UNKNOWN_TOKEN")
		}
	}))
	defer hs.Close()

	srv := setupTestServer(t, "human-tok-999", "agent-tok-888", false)
	srv.BasePath = "/clee"
	srv.AllowSameOriginFrame = true
	srv.MatrixHomeserver = hs.URL
	srv.MatrixOwner = "@owner:example.org"
	srv.MatrixHTTPClient = hs.Client()
	srv.WebFS = os.DirFS(filepath.Join("..", "webembed", "dist"))

	h := srv.NewHumanHandler()

	// 1. Subpath index.html injects clee-base meta + rewrites /assets/ + sets SAMEORIGIN framing
	recIdx := httptest.NewRecorder()
	h.ServeHTTP(recIdx, httptest.NewRequest("GET", "https://chat.example.org/", nil))
	if recIdx.Code != http.StatusOK {
		t.Fatalf("index status=%d", recIdx.Code)
	}
	if xfo := recIdx.Header().Get("X-Frame-Options"); xfo != "SAMEORIGIN" {
		t.Fatalf("expected X-Frame-Options SAMEORIGIN, got %q", xfo)
	}
	bodyIdx := recIdx.Body.String()
	if !strings.Contains(bodyIdx, `<meta name="clee-base" content="/clee" />`) || !strings.Contains(bodyIdx, `"/clee/assets/`) {
		t.Fatalf("expected subpath meta & rewritten assets in index.html:\n%s", bodyIdx)
	}

	// 2. Matrix auth rejects non-owner, guest, and invalid token; accepts exact owner with Path=/clee cookie
	for _, tc := range []struct {
		tok  string
		want int
	}{
		{"invalid-tok", http.StatusUnauthorized},
		{"other-matrix-tok", http.StatusForbidden},
		{"guest-matrix-tok", http.StatusForbidden},
		{"owner-matrix-tok", http.StatusOK},
	} {
		req := httptest.NewRequest("POST", "https://chat.example.org/api/auth/matrix", nil)
		req.Header.Set("Authorization", "Bearer "+tc.tok)
		req.Header.Set("Origin", "https://chat.example.org")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("matrix auth tok=%s: want %d got %d (%s)", tc.tok, tc.want, rec.Code, rec.Body.String())
		}
		if tc.want == http.StatusOK {
			var foundCookie *http.Cookie
			for _, c := range rec.Result().Cookies() {
				if c.Name == "clee_token" {
					foundCookie = c
				}
			}
			if foundCookie == nil || foundCookie.Path != "/clee" || !foundCookie.HttpOnly || !foundCookie.Secure {
				t.Fatalf("expected HttpOnly Secure Path=/clee cookie, got %+v", foundCookie)
			}
		}
	}

	// 3. Matrix capture -> YAML provenance + idempotent replay + CJK long room name + tombstone re-capture
	longCJKRoom := "产品研发与设计协作空间每周项目进度沟通和需求评审讨论群二十八字"
	capPayload := `{"op_id":"claw-evt1","md":"重要讨论结论","source_room":"` + longCJKRoom + `","source_sender":"Alice","source_event":"$evt1"}`
	reqCap := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(capPayload))
	reqCap.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap.Header.Set("Content-Type", "application/json")
	reqCap.Header.Set("Origin", "https://chat.example.org")
	recCap := httptest.NewRecorder()
	h.ServeHTTP(recCap, reqCap)
	if recCap.Code != http.StatusCreated {
		t.Fatalf("matrix capture status=%d body=%s", recCap.Code, recCap.Body.String())
	}
	var capRes struct {
		Note struct {
			ID  string `json:"id"`
			Rev int    `json:"rev"`
		} `json:"note"`
	}
	if err := json.Unmarshal(recCap.Body.Bytes(), &capRes); err != nil || capRes.Note.ID == "" {
		t.Fatalf("unmarshal capture response failed: %v %s", err, recCap.Body.String())
	}
	// Replay same op_id -> 200 idempotent!
	reqCap2 := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(capPayload))
	reqCap2.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap2.Header.Set("Content-Type", "application/json")
	reqCap2.Header.Set("Origin", "https://chat.example.org")
	recCap2 := httptest.NewRecorder()
	h.ServeHTTP(recCap2, reqCap2)
	if recCap2.Code != http.StatusOK || !strings.Contains(recCap2.Body.String(), `"idempotent":true`) {
		t.Fatalf("expected idempotent 200 replay, got %d %s", recCap2.Code, recCap2.Body.String())
	}
	// Delete captured note (tombstone), rename room, then re-capture same op_id -> resurrects cleanly (201), replay -> 200 idempotent!
	if _, err := srv.Store.DeleteNote(capRes.Note.ID, capRes.Note.Rev, "del-cap-1", "human:web"); err != nil {
		t.Fatalf("delete captured note: %v", err)
	}
	renamedPayload := strings.Replace(capPayload, longCJKRoom, "改名后的新房间", 1)
	reqCap3 := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(renamedPayload))
	reqCap3.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap3.Header.Set("Content-Type", "application/json")
	reqCap3.Header.Set("Origin", "https://chat.example.org")
	recCap3 := httptest.NewRecorder()
	h.ServeHTTP(recCap3, reqCap3)
	if recCap3.Code != http.StatusCreated {
		t.Fatalf("expected 201 resurrect after delete, got %d %s", recCap3.Code, recCap3.Body.String())
	}
	reqCap4 := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(renamedPayload))
	reqCap4.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap4.Header.Set("Content-Type", "application/json")
	reqCap4.Header.Set("Origin", "https://chat.example.org")
	recCap4 := httptest.NewRecorder()
	h.ServeHTTP(recCap4, reqCap4)
	if recCap4.Code != http.StatusOK || !strings.Contains(recCap4.Body.String(), `"idempotent":true`) {
		t.Fatalf("expected 200 idempotent replay after resurrect with renamed room, got %d %s", recCap4.Code, recCap4.Body.String())
	}
	// Rename room a SECOND time after resurrection -> replay MUST STILL return 200 idempotent (not 409!)
	renamedAgainPayload := strings.Replace(renamedPayload, "改名后的新房间", "再次改名的房间", 1)
	reqCap5 := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(renamedAgainPayload))
	reqCap5.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap5.Header.Set("Content-Type", "application/json")
	reqCap5.Header.Set("Origin", "https://chat.example.org")
	recCap5 := httptest.NewRecorder()
	h.ServeHTTP(recCap5, reqCap5)
	if recCap5.Code != http.StatusOK || !strings.Contains(recCap5.Body.String(), `"idempotent":true`) {
		t.Fatalf("expected 200 idempotent replay after second room rename, got %d %s", recCap5.Code, recCap5.Body.String())
	}
	// Delete note then UndoCommit -> replay original payload MUST STILL return 200 idempotent (not 409 stale revision!)
	curCap, err := srv.Store.GetNote(capRes.Note.ID)
	if err != nil {
		t.Fatalf("get resurrected note: %v", err)
	}
	delSeq, err := srv.Store.DeleteNote(curCap.ID, curCap.Rev, "del-cap-undo-test", "human:web")
	if err != nil {
		t.Fatalf("delete before undo: %v", err)
	}
	if _, err := srv.Store.UndoCommit(delSeq, "undo-del-cap-test"); err != nil {
		t.Fatalf("undo delete commit: %v", err)
	}
	reqCap6 := httptest.NewRequest("POST", "https://chat.example.org/api/matrix-capture", bytes.NewBufferString(capPayload))
	reqCap6.Header.Set("Authorization", "Bearer owner-matrix-tok")
	reqCap6.Header.Set("Content-Type", "application/json")
	reqCap6.Header.Set("Origin", "https://chat.example.org")
	recCap6 := httptest.NewRecorder()
	h.ServeHTTP(recCap6, reqCap6)
	if recCap6.Code != http.StatusOK || !strings.Contains(recCap6.Body.String(), `"idempotent":true`) {
		t.Fatalf("expected 200 idempotent replay after UndoCommit of deletion, got %d %s", recCap6.Code, recCap6.Body.String())
	}

	// 3b. Unauthorized Matrix auth MUST clear lingering cookie; /api/auth/logout clears cookie & blocks cross-origin CSRF
	reqOtherClear := httptest.NewRequest("POST", "https://chat.example.org/api/auth/matrix", nil)
	reqOtherClear.Header.Set("Authorization", "Bearer other-matrix-tok")
	reqOtherClear.Header.Set("Origin", "https://chat.example.org")
	recOtherClear := httptest.NewRecorder()
	h.ServeHTTP(recOtherClear, reqOtherClear)
	if recOtherClear.Code != http.StatusForbidden || !strings.Contains(recOtherClear.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("expected 403 + cleared cookie, got %d Set-Cookie=%q", recOtherClear.Code, recOtherClear.Header().Get("Set-Cookie"))
	}
	reqLogoutCross := httptest.NewRequest("POST", "https://chat.example.org/api/auth/logout", nil)
	reqLogoutCross.Header.Set("Origin", "https://evil.example.org")
	recLogoutCross := httptest.NewRecorder()
	h.ServeHTTP(recLogoutCross, reqLogoutCross)
	if recLogoutCross.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin logout, got %d", recLogoutCross.Code)
	}
	reqLogout := httptest.NewRequest("POST", "https://chat.example.org/api/auth/logout", nil)
	reqLogout.Header.Set("Origin", "https://chat.example.org")
	recLogout := httptest.NewRecorder()
	h.ServeHTTP(recLogout, reqLogout)
	if recLogout.Code != http.StatusOK || !strings.Contains(recLogout.Header().Get("Set-Cookie"), "Path=/clee") || !strings.Contains(recLogout.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Fatalf("expected 200 + cleared /clee cookie on logout, got %d Set-Cookie=%q", recLogout.Code, recLogout.Header().Get("Set-Cookie"))
	}

	// 3c. cleanBasePath rejects double slashes anywhere (leading, inner, or trailing)
	for _, bad := range []string{"//clee", "/clee//notes", "/clee//"} {
		srvBadPath := &Server{BasePath: bad}
		if got := srvBadPath.cleanBasePath(); got != "" {
			t.Fatalf("expected empty base path for %q, got %q", bad, got)
		}
	}

	// 4. Agent direct docs publish (/agent/v1/docs):
	//    - rejects non-doc-* IDs (400)
	//    - creates doc-* directly (201) & updates agent-owned doc-* directly (200 rev 2)
	//    - once human edits doc-*, subsequent agent publishes PERMANENTLY auto-stage a Proposal (202) even after approval!
	//    - if human deletes doc-* (tombstone), agent publish stages a 202 restore Proposal instead of 409!
	reqBadDoc := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"human123","md":"hack"}`))
	reqBadDoc.Header.Set("Authorization", "Bearer agent-tok-888")
	recBadDoc := httptest.NewRecorder()
	h.ServeHTTP(recBadDoc, reqBadDoc)
	if recBadDoc.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-doc-* note_id, got %d", recBadDoc.Code)
	}

	reqDoc1 := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-report01","md":"# 研报 v1\n\n初始","origin":"agent:agy@node-a"}`))
	reqDoc1.Header.Set("Authorization", "Bearer agent-tok-888")
	recDoc1 := httptest.NewRecorder()
	h.ServeHTTP(recDoc1, reqDoc1)
	if recDoc1.Code != http.StatusCreated {
		t.Fatalf("doc create status=%d body=%s", recDoc1.Code, recDoc1.Body.String())
	}

	reqDoc2 := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-report01","md":"# 研报 v2\n\n更新","origin":"agent:agy@node-a"}`))
	reqDoc2.Header.Set("Authorization", "Bearer agent-tok-888")
	recDoc2 := httptest.NewRecorder()
	h.ServeHTTP(recDoc2, reqDoc2)
	if recDoc2.Code != http.StatusOK || !strings.Contains(recDoc2.Body.String(), `"rev":2`) {
		t.Fatalf("doc update status=%d body=%s", recDoc2.Code, recDoc2.Body.String())
	}

	// Human manually edits doc-report01 -> origin becomes "human:web"
	if _, err := srv.Store.SaveNote(store.SaveRequest{
		NoteID:  "doc-report01",
		BaseRev: 2,
		MD:      "# 研报 v2\n\n人类批注",
		Origin:  "human:web",
	}); err != nil {
		t.Fatal(err)
	}
	// Agent tries to publish v3 -> MUST return 202 Proposed and NOT overwrite human edits!
	reqDoc3 := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-report01","md":"# 研报 v3","origin":"agent:agy@node-a"}`))
	reqDoc3.Header.Set("Authorization", "Bearer agent-tok-888")
	recDoc3 := httptest.NewRecorder()
	h.ServeHTTP(recDoc3, reqDoc3)
	if recDoc3.Code != http.StatusAccepted || !strings.Contains(recDoc3.Body.String(), `"proposed":true`) {
		t.Fatalf("expected 202 proposed when human edited doc-*, got %d %s", recDoc3.Code, recDoc3.Body.String())
	}
	var prop3Res struct {
		Proposal struct {
			ID string `json:"id"`
		} `json:"proposal"`
	}
	if err := json.Unmarshal(recDoc3.Body.Bytes(), &prop3Res); err != nil || prop3Res.Proposal.ID == "" {
		t.Fatalf("expected proposal id in 202 response: %s", recDoc3.Body.String())
	}
	curNote, err := srv.Store.GetNote("doc-report01")
	if err != nil || !strings.Contains(curNote.MD, "人类批注") {
		t.Fatalf("human edits were overwritten! note=%+v", curNote)
	}
	// Human approves v3 proposal -> rev 4 has origin agent:agy@node-a,
	// YET future v4 agent publish MUST STILL return 202 Proposed because note has human edit history!
	if _, _, err := srv.Store.ApproveProposal(prop3Res.Proposal.ID, "approve-doc-v3"); err != nil {
		t.Fatalf("approve proposal v3: %v", err)
	}
	reqDoc4 := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-report01","md":"# 研报 v4","origin":"agent:agy@node-a"}`))
	reqDoc4.Header.Set("Authorization", "Bearer agent-tok-888")
	recDoc4 := httptest.NewRecorder()
	h.ServeHTTP(recDoc4, reqDoc4)
	if recDoc4.Code != http.StatusAccepted || !strings.Contains(recDoc4.Body.String(), `"proposed":true`) {
		t.Fatalf("expected persistent 202 protection after proposal approval, got %d %s", recDoc4.Code, recDoc4.Body.String())
	}

	// Human deletes a doc-* note (tombstone) -> agent re-publish MUST stage 202 Proposal (NOT 409!) and approving restores it!
	reqDocDelInit := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-tomb01","md":"# 临时报告","origin":"agent:agy@node-a"}`))
	reqDocDelInit.Header.Set("Authorization", "Bearer agent-tok-888")
	recDocDelInit := httptest.NewRecorder()
	h.ServeHTTP(recDocDelInit, reqDocDelInit)
	if recDocDelInit.Code != http.StatusCreated {
		t.Fatalf("doc-tomb01 create status=%d", recDocDelInit.Code)
	}
	if _, err := srv.Store.DeleteNote("doc-tomb01", 1, "del-doc-tomb01", "human:web"); err != nil {
		t.Fatalf("delete doc-tomb01: %v", err)
	}
	reqDocResurrect := httptest.NewRequest("POST", "https://chat.example.org/agent/v1/docs", bytes.NewBufferString(`{"note_id":"doc-tomb01","md":"# 临时报告 v2","origin":"agent:agy@node-a"}`))
	reqDocResurrect.Header.Set("Authorization", "Bearer agent-tok-888")
	recDocResurrect := httptest.NewRecorder()
	h.ServeHTTP(recDocResurrect, reqDocResurrect)
	if recDocResurrect.Code != http.StatusAccepted || !strings.Contains(recDocResurrect.Body.String(), `"proposed":true`) {
		t.Fatalf("expected 202 proposal on tombstoned doc-*, got %d %s", recDocResurrect.Code, recDocResurrect.Body.String())
	}
	var propTomb struct {
		Proposal struct {
			ID string `json:"id"`
		} `json:"proposal"`
	}
	if err := json.Unmarshal(recDocResurrect.Body.Bytes(), &propTomb); err != nil || propTomb.Proposal.ID == "" {
		t.Fatalf("missing tombstone proposal id: %s", recDocResurrect.Body.String())
	}
	if _, _, err := srv.Store.ApproveProposal(propTomb.Proposal.ID, "approve-tomb-restore"); err != nil {
		t.Fatalf("approve tombstone restore proposal: %v", err)
	}
	restored, err := srv.Store.GetNote("doc-tomb01")
	if err != nil || !strings.Contains(restored.MD, "v2") {
		t.Fatalf("expected restored doc-tomb01, got err=%v note=%+v", err, restored)
	}
}
