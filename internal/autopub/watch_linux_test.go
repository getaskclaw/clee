//go:build linux

package autopub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWatchDaemonInstantSubdirRenameAndBurstBreakers(t *testing.T) {
	baseDir, err := os.MkdirTemp(".", "autopub-watch-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(baseDir)
	absBase, _ := filepath.Abs(baseDir)
	spoolDir := filepath.Join(absBase, ".spool")

	var mu sync.Mutex
	seenIDs := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seenIDs[body["note_id"].(string)] = body["md"].(string)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"created":true,"note":{"id":"` + body["note_id"].(string) + `"}}`))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- RunWatch(ctx, WatchConfig{
			RootDir:   absBase,
			SpoolDir:  spoolDir,
			Transport: TransportConfig{BaseURL: srv.URL, AgentToken: "t", Host: "node-a"},
			Debounce:  350 * time.Millisecond,
			LogOut:    &logBuf,
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !IsWatchDaemonAlive(spoolDir) {
		time.Sleep(30 * time.Millisecond)
	}
	if !IsWatchDaemonAlive(spoolDir) {
		t.Fatalf("watch daemon did not acquire lock")
	}

	// 1. P1-2: Instant `mkdir -p` + immediate write with ZERO sleep MUST NOT be missed!
	instantDir := filepath.Join(absBase, "instant_analysis")
	if err := os.MkdirAll(instantDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goodFile := filepath.Join(instantDir, "telemetry_verification_report_20261215.md")
	// P2-1: Repeated writes (5x) to the SAME report file within 100ms MUST NOT falsely trip burst breaker!
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(goodFile, []byte(sampleReportMD()+fmt.Sprintf("\n<!-- rev %d -->\n", i)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 2. P1-2: Renamed directory (`mv dir_a dir_b`) MUST stay watched (no IN_MOVE_SELF self-destruction!)
	dirA := filepath.Join(absBase, "dir_a")
	dirB := filepath.Join(absBase, "dir_b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.Rename(dirA, dirB); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	renamedFile := filepath.Join(dirB, "post_rename_audit_report_20261215.md")
	if err := os.WriteFile(renamedFile, []byte(sampleReportMD()), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Burst of 5 .md files in a cloned repo -> MUST trip .md burst breaker and drop all 5!
	burstDir := filepath.Join(absBase, "cloned_repo")
	if err := os.MkdirAll(filepath.Join(burstDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		f := filepath.Join(burstDir, fmt.Sprintf("batch_report_2026121%d.md", i))
		_ = os.WriteFile(f, []byte(sampleReportMD()), 0o644)
	}

	// 4. P2-3: Mixed scp/rsync burst (5 non-.md + 2 .md = 7 files in 50ms) -> MUST trip all-file >=6 breaker!
	scpDir := filepath.Join(absBase, "scp_batch_dir")
	if err := os.MkdirAll(filepath.Join(scpDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 5; i++ {
		_ = os.WriteFile(filepath.Join(scpDir, fmt.Sprintf("data_%d.json", i)), []byte(`{"ok":true}`), 0o644)
	}
	for i := 0; i < 2; i++ {
		_ = os.WriteFile(filepath.Join(scpDir, fmt.Sprintf("synced_report_2026121%d.md", i)), []byte(sampleReportMD()), 0o644)
	}

	// Wait for debounce + worker tick
	time.Sleep(2000 * time.Millisecond)
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	goodID := DeterministicDocID("node-a", goodFile)
	renamedID := DeterministicDocID("node-a", renamedFile)
	if _, ok := seenIDs[goodID]; !ok {
		t.Fatalf("P1-2: expected instant-subdir report %s to be published, seen=%d log=%s", goodID, len(seenIDs), logBuf.String())
	}
	if _, ok := seenIDs[renamedID]; !ok {
		t.Fatalf("P1-2: expected post-rename report %s to be published, seen=%d log=%s", renamedID, len(seenIDs), logBuf.String())
	}
	if len(seenIDs) != 2 {
		t.Fatalf("P2-3: expected strictly 2 genuine reports (both bursts dropped), got %d log=%s", len(seenIDs), logBuf.String())
	}
}
