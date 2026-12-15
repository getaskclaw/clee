package autopub

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/getaskclaw/clee/internal/store"
)

// SourceKind identifies which ingestion lane discovered a candidate .md file.
type SourceKind string

const (
	SourceHookWrite SourceKind = "hook_write"
	SourceHookReply SourceKind = "hook_reply"
	SourceWatch     SourceKind = "watch"
)

// FilterOptions controls Smart Filter evaluation.
type FilterOptions struct {
	Source           SourceKind
	MentionedInReply bool
	CheckGit         bool
	ExcludeDirs      []string
}

// Decision is the deterministic Smart Filter verdict.
type Decision struct {
	Allow  bool
	Score  int
	Reason string
}

const (
	minReportBytes = 600
	maxReportBytes = 2 << 20
	maxOptInBytes  = 4 << 20
	minNonEmpty    = 12
)

var (
	blockedBaseExact = map[string]bool{
		"readme.md":                true,
		"changelog.md":             true,
		"history.md":               true,
		"changes.md":               true,
		"license.md":               true,
		"copying.md":               true,
		"security.md":              true,
		"contributing.md":          true,
		"code_of_conduct.md":       true,
		"issue_template.md":        true,
		"pull_request_template.md": true,
		"agents.md":                true,
		"claude.md":                true,
		"gemini.md":                true,
		"skill.md":                 true,
		"soul.md":                  true,
		"memory.md":                true,
		"handoff.md":               true,
		"local-seats.md":           true,
		"fleet-dispatch.md":        true,
		"break-contract.md":        true,
		"task.md":                  true,
		"requests.md":              true,
		"plan.md":                  true,
		"todo.md":                  true,
		"rollback.md":              true,
		"authors.md":               true,
		"maintainers.md":           true,
		"support.md":               true,
		"codeowners.md":            true,
	}

	blockedDirSegments = map[string]bool{
		".git":              true,
		".agents":           true,
		".agent":            true,
		"_agents":           true,
		"_agent":            true,
		".claude":           true,
		".hermes":           true,
		".cache":            true,
		".local":            true,
		".config":           true,
		".github":           true,
		".forgejo":          true,
		".gitlab":           true,
		".venv":             true,
		"venv":              true,
		"node_modules":      true,
		"vendor":            true,
		"dist":              true,
		"build":             true,
		"target":            true,
		"__pycache__":       true,
		"skills":            true,
		"plugins":           true,
		"tmp":               true,
		"scratch":           true,
		".system_generated": true,
		"drafts":            true,
		"testdata":          true,
		"fixtures":          true,
		"backups":           true,
		"site-packages":     true,
		"dist-packages":     true,
		"deps":              true,
		"quarantine":        true,
		"shots":             true,
		"screenshots":       true,
		"logs":              true,
		"cache":             true,
		"caches":            true,
	}

	reTempPrefix      = regexp.MustCompile(`(?i)^(tmp|temp|draft|wip|scratch|wo)[-_.]`)
	reReadmeOrLicense = regexp.MustCompile(`(?i)^(readme|license|changelog|deploy)[-_.]`)
	reDateStamp       = regexp.MustCompile(`20[2-9]\d[-_]?\d{2}[-_]?\d{2}`)
	reReportFileWord  = regexp.MustCompile(`(?i)(^|[-_./])(report|postmortem|verification|verify|audit|analysis|review|rca|teardown|plan|design|proposal|summary|benchmark|manual|runbook|investigation|findings|brief|dossier|diagnosis|telemetry|notes|research|comparison|roadmap|architecture|spec|walkthrough)($|[-_./])`)
	reHeadingLine     = regexp.MustCompile(`^\s*#{1,3}\s+\S`)
	reDeliverableZh   = regexp.MustCompile(`报告|复盘|分析|验证|排查|根因|方案|设计|审计|结论|总结|手册|评测|拆解|调研|架构|诊断|对比|路线图`)
	reDeliverableEn   = regexp.MustCompile(`(?i)\b(postmortem|verification|root cause|verdict|executive summary|architecture|audit|analysis|report|findings|benchmark|investigation|teardown|proposal|runbook|telemetry)\b`)
	reDocsSitePenalty = regexp.MustCompile(`(?i)(/website/docs/|/i18n/|/locales/|/examples/|/samples/)`)
	reAgyBrainTop     = regexp.MustCompile(`^(.+)/\.gemini/antigravity[^/]*/brain/[^/]+/[^/]+\.md$`)

	// High-confidence secret/credential hard-veto patterns (prevent accidental plaintext exfiltration)
	reSecretPEM        = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	reSecretPrefixKeys = regexp.MustCompile(`\b(?:sk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}|(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AKIA[0-9A-Z]{16}|xox[baprs]-[0-9A-Za-z-]{10,}|AIza[0-9A-Za-z_-]{35}|(?:syt|syd)_[A-Za-z0-9._-]{24,})\b`)
	reSecretCleeToken  = regexp.MustCompile(`(?i)\bCLEE_(?:AGENT_)?TOKEN\s*[:=]\s*["']?([A-Za-z0-9._~+/=-]{16,})`)
	reSecretBearer     = regexp.MustCompile(`(?i)\bBearer\s+([A-Za-z0-9._~+/=-]{28,})`)
	reSecretURICreds   = regexp.MustCompile(`(?i)(?:postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|redis|amqp|https?)://[^/\s:@"'` + "`" + `]{1,64}:([^/\s@"'` + "`" + `]{6,128})@`)
)

// IsPrunedDirName reports whether a directory basename should be pruned before descending
// in `clee watch` (never allocating kernel inotify watches for noise trees).
func IsPrunedDirName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	low := strings.ToLower(name)
	if blockedDirSegments[low] {
		return true
	}
	if strings.HasSuffix(low, ".dist-info") || strings.HasSuffix(low, ".egg-info") || strings.Contains(low, "retire") {
		return true
	}
	return false
}

// DefaultExcludeDirs returns Clee's own data, mirror, backup, and cache dirs to prevent loops.
func DefaultExcludeDirs() []string {
	home, _ := os.UserHomeDir()
	if home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, ".local", "share", "clee"),
		filepath.Join(home, ".local", "share", "clee-backups"),
		filepath.Join(home, ".cache", "clee"),
	}
}

// ContainsSensitiveSecret checks whether Markdown text contains high-confidence plaintext credentials.
func ContainsSensitiveSecret(md string) bool {
	if reSecretPEM.MatchString(md) || reSecretPrefixKeys.MatchString(md) {
		return true
	}
	for _, m := range reSecretCleeToken.FindAllStringSubmatch(md, 8) {
		if len(m) >= 2 && !isSecretPlaceholder(m[1]) {
			return true
		}
	}
	for _, m := range reSecretBearer.FindAllStringSubmatch(md, 8) {
		if len(m) >= 2 && !isSecretPlaceholder(m[1]) {
			return true
		}
	}
	for _, m := range reSecretURICreds.FindAllStringSubmatch(md, 8) {
		if len(m) >= 2 && !isSecretPlaceholder(m[1]) {
			return true
		}
	}
	return false
}

func isSecretPlaceholder(val string) bool {
	v := strings.TrimSpace(val)
	low := strings.ToLower(v)
	if v == "" || strings.HasPrefix(v, "<") || strings.HasPrefix(v, "${") || strings.HasPrefix(v, "$") || strings.HasPrefix(v, "{{") {
		return true
	}
	for _, marker := range []string{"placeholder", "example", "changeme", "redacted", "your_", "your-", "xxxx", "****", "password", "passwd", "secret_here", "token_here"} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	// Reject repeated single-character dummy strings like "aaaaaaaa..."
	if len(v) >= 6 {
		allSame := true
		for i := 1; i < len(v); i++ {
			if v[i] != v[0] {
				allSame = false
				break
			}
		}
		if allSame {
			return true
		}
	}
	return false
}

// Evaluate applies Clee's deterministic Smart Filter (Hard Vetoes + Secret Veto + Signal Score).
func Evaluate(filePath string, opts FilterOptions) Decision {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return Decision{Allow: false, Reason: "veto:abs_path"}
	}
	clean := filepath.Clean(abs)
	if !strings.EqualFold(filepath.Ext(clean), ".md") {
		return Decision{Allow: false, Reason: "veto:not_markdown"}
	}

	fi, err := os.Stat(clean)
	if err != nil || !fi.Mode().IsRegular() {
		return Decision{Allow: false, Reason: "veto:not_regular_file"}
	}
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		resolved = clean
	} else {
		resolved = filepath.Clean(resolved)
	}
	if !strings.EqualFold(filepath.Ext(resolved), ".md") {
		return Decision{Allow: false, Reason: "veto:symlink_not_markdown"}
	}

	// Quick size guard before reading file
	if fi.Size() == 0 || fi.Size() > maxOptInBytes {
		return Decision{Allow: false, Reason: "veto:size_limit"}
	}

	raw, err := os.ReadFile(clean)
	if err != nil {
		return Decision{Allow: false, Reason: "veto:read_err"}
	}
	if !utf8.Valid(raw) {
		return Decision{Allow: false, Reason: "veto:invalid_utf8"}
	}
	md := strings.TrimPrefix(string(raw), "\uFEFF")
	fm, body, hasFM := store.SplitFrontmatter(md)

	// Hard Veto A: Explicit frontmatter loop marker & opt-out (always checked first)
	optIn := false
	if hasFM {
		if store.ExtractFrontmatterValue(fm, "clee_id") != "" {
			return Decision{Allow: false, Reason: "veto:clee_mirror_loop"}
		}
		cleeFlag := strings.ToLower(strings.TrimSpace(store.ExtractFrontmatterValue(fm, "clee")))
		if cleeFlag == "false" || cleeFlag == "no" || cleeFlag == "0" {
			return Decision{Allow: false, Reason: "veto:frontmatter_opt_out"}
		}
		if cleeFlag == "true" || cleeFlag == "yes" || cleeFlag == "1" {
			optIn = true
		}
	}

	// Hard Veto S: Plaintext private keys / API keys / tokens / embedded URI credentials
	if ContainsSensitiveSecret(md) {
		return Decision{Allow: false, Reason: "veto:secret_detected"}
	}

	// Hard Vetoes B & C: Self-dir loop, /tmp, filenames, and hidden/blocked directory segments
	// MUST pass for BOTH clean path AND EvalSymlinks target so symlinks can never bypass vetoes.
	excludes := append(DefaultExcludeDirs(), opts.ExcludeDirs...)
	cleanIsAgy, reason := checkPathHardVetoes(clean, excludes)
	if reason != "" {
		return Decision{Allow: false, Reason: reason}
	}
	resolvedIsAgy := cleanIsAgy
	if resolved != clean {
		resolvedIsAgy, reason = checkPathHardVetoes(resolved, excludes)
		if reason != "" {
			return Decision{Allow: false, Reason: reason}
		}
	}
	isAgyArtifact := cleanIsAgy && resolvedIsAgy

	// Hard Veto D: Git lineage check on BOTH clean and resolved paths — block old committed repo docs
	if opts.CheckGit && !isAgyArtifact {
		if ok, greason := checkGitLineage(clean); !ok {
			return Decision{Allow: false, Reason: greason}
		}
		if resolved != clean {
			if ok, greason := checkGitLineage(resolved); !ok {
				return Decision{Allow: false, Reason: greason}
			}
		}
	}

	// Explicit `clee: true` opt-in ONLY overrides size/structure floor and Signal Score,
	// NEVER secret scanning, /tmp, symlinks, blocked paths/filenames, or clean tracked git docs.
	if optIn {
		return Decision{Allow: true, Score: 100, Reason: "allow:frontmatter_opt_in"}
	}

	// Size & structure floor
	if int64(len(raw)) < minReportBytes || int64(len(raw)) > maxReportBytes {
		return Decision{Allow: false, Reason: "veto:size_bounds"}
	}
	nonEmpty, headings, hasTableOrCode, listLines := inspectStructure(body)
	if nonEmpty < minNonEmpty || headings < 1 {
		return Decision{Allow: false, Reason: "veto:too_short_or_no_heading"}
	}
	if headings < 2 && !hasTableOrCode && listLines < 3 {
		return Decision{Allow: false, Reason: "veto:weak_structure"}
	}

	// Signal Score
	base := strings.ToLower(filepath.Base(clean))
	slashPath := filepath.ToSlash(clean)
	fileSignal := reDateStamp.MatchString(base) || reReportFileWord.MatchString(base)
	bodySignal := hasDeliverableSemantics(body)

	score := 0
	if fileSignal {
		score += 2
	}
	if bodySignal {
		score += 2
	}
	if isAgyArtifact {
		score += 2
	}
	if opts.MentionedInReply || opts.Source == SourceHookReply {
		// Mentioning a file in a reply boosts a genuine deliverable,
		// but NEVER alone qualifies a 0-signal ordinary .md file.
		if !fileSignal && !bodySignal && !isAgyArtifact {
			return Decision{Allow: false, Score: 0, Reason: "deny:reply_mention_without_deliverable_signal"}
		}
		score += 2
	}
	if reDocsSitePenalty.MatchString(slashPath) {
		score -= 3
	}

	threshold := 2
	switch opts.Source {
	case SourceWatch:
		threshold = 3
	case SourceHookReply:
		threshold = 4
	}
	if score < threshold {
		return Decision{Allow: false, Score: score, Reason: "deny:low_score"}
	}
	return Decision{Allow: true, Score: score, Reason: "allow:score"}
}

func checkPathHardVetoes(clean string, excludes []string) (isAgyArtifact bool, vetoReason string) {
	for _, ex := range excludes {
		if ex == "" {
			continue
		}
		if isUnderDir(clean, filepath.Clean(ex)) {
			return false, "veto:clee_self_dir"
		}
	}
	if isUnderDir(clean, "/tmp") || isUnderDir(clean, "/var/tmp") {
		return false, "veto:tmp_dir"
	}

	base := strings.ToLower(filepath.Base(clean))
	if blockedBaseExact[base] || reReadmeOrLicense.MatchString(base) {
		return false, "veto:repo_boilerplate_name"
	}
	if reTempPrefix.MatchString(base) || strings.Contains(base, ".bak") || strings.HasSuffix(base, "~") {
		return false, "veto:temp_filename"
	}

	slashPath := filepath.ToSlash(clean)
	if m := reAgyBrainTop.FindStringSubmatch(slashPath); len(m) == 2 {
		// Allow top-level agy brain artifacts ONLY if no parent segment before /.gemini is hidden or blocked
		parentSegs := strings.Split(strings.TrimPrefix(m[1], "/"), "/")
		for _, seg := range parentSegs {
			if seg == "" {
				continue
			}
			low := strings.ToLower(seg)
			if strings.HasPrefix(seg, ".") || blockedDirSegments[low] {
				return false, "veto:blocked_path_segment:" + low
			}
		}
		return true, ""
	}

	segs := strings.Split(strings.TrimPrefix(slashPath, "/"), "/")
	for _, seg := range segs[:max(0, len(segs)-1)] {
		if seg == "" {
			continue
		}
		low := strings.ToLower(seg)
		if strings.HasPrefix(seg, ".") || blockedDirSegments[low] || strings.HasSuffix(low, ".dist-info") || strings.HasSuffix(low, ".egg-info") {
			return false, "veto:blocked_path_segment:" + low
		}
	}
	return false, ""
}

func isUnderDir(target, dir string) bool {
	if target == dir {
		return true
	}
	return strings.HasPrefix(target, dir+string(filepath.Separator))
}

func inspectStructure(body string) (nonEmpty int, headings int, hasTableOrCode bool, listLines int) {
	var fenceChar byte
	fenceLen := 0
	for _, rawLine := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		nonEmpty++
		if ch, n := parseFenceRun(line); n >= 3 {
			if fenceLen == 0 {
				fenceChar = ch
				fenceLen = n
				hasTableOrCode = true
				continue
			}
			if ch == fenceChar && n >= fenceLen && strings.TrimSpace(line[n:]) == "" {
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if fenceLen > 0 {
			continue
		}
		if reHeadingLine.MatchString(line) {
			headings++
		}
		if strings.HasPrefix(line, "|") && strings.Contains(line, "---") {
			hasTableOrCode = true
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || (len(line) >= 3 && line[0] >= '0' && line[0] <= '9' && (line[1] == '.' || line[2] == '.')) {
			listLines++
		}
	}
	return
}

func parseFenceRun(trimmedLine string) (byte, int) {
	if len(trimmedLine) < 3 {
		return 0, 0
	}
	ch := trimmedLine[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmedLine) && trimmedLine[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	return ch, n
}

func hasDeliverableSemantics(body string) bool {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	limit := 45
	if len(lines) < limit {
		limit = len(lines)
	}
	head := strings.Join(lines[:limit], "\n")
	return reDeliverableZh.MatchString(head) || reDeliverableEn.MatchString(head)
}

func findGitRoot(filePath string) string {
	dir := filepath.Dir(filePath)
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// ResolveGitDir returns the actual .git metadata directory for a repo root,
// handling both standard `.git/` dirs and worktree/submodule `.git` files (`gitdir: ...`).
func ResolveGitDir(repoRoot string) string {
	dotGit := filepath.Join(repoRoot, ".git")
	fi, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if fi.IsDir() {
		return dotGit
	}
	b, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(strings.ToLower(line), "gitdir:") {
			target := strings.TrimSpace(line[len("gitdir:"):])
			if target == "" {
				return ""
			}
			if !filepath.IsAbs(target) {
				target = filepath.Clean(filepath.Join(repoRoot, target))
			}
			return target
		}
	}
	return ""
}

func checkGitLineage(absPath string) (bool, string) {
	root := findGitRoot(absPath)
	if root == "" {
		return true, ""
	}
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return true, ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	stOut, err := exec.CommandContext(ctx, "git", "-C", root, "status", "--porcelain", "--", rel).Output()
	if err != nil {
		// Fail open on git errors rather than silently dropping genuine reports
		return true, ""
	}
	if strings.TrimSpace(string(stOut)) != "" {
		// Untracked, added, or modified right now
		return true, ""
	}
	// Empty `git status --porcelain` can mean EITHER tracked+clean OR .gitignore-ignored!
	// Distinguish via `git ls-files --error-unmatch`: non-zero exit means NOT tracked by Git (.gitignore local report -> allow).
	if err := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "--error-unmatch", "--", rel).Run(); err != nil {
		return true, ""
	}
	// Tracked and clean: allow ONLY if its latest commit was < 180s ago and non-merge
	logOut, err := exec.CommandContext(ctx, "git", "-C", root, "log", "-n", "1", "--format=%ct:%P", "--", rel).Output()
	if err != nil {
		return false, "veto:git_clean_tracked"
	}
	parts := strings.SplitN(strings.TrimSpace(string(logOut)), ":", 2)
	if len(parts) < 1 {
		return false, "veto:git_clean_tracked"
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil {
		return false, "veto:git_clean_tracked"
	}
	parents := []string{}
	if len(parts) == 2 {
		parents = strings.Fields(parts[1])
	}
	if len(parents) > 1 {
		return false, "veto:git_merge_commit"
	}
	if time.Since(time.Unix(ts, 0)) <= 180*time.Second {
		return true, ""
	}
	return false, "veto:git_clean_tracked"
}
