package exporter

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExportRejectsPartialOutputOnNonZeroExit(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-documd.sh")
	script := `#!/bin/sh
echo "CORRUPT_ZIP_DATA" > "$2"
echo "Mermaid parse error" >&2
exit 1
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	w := New(fakeBin, "", 5*time.Second)
	res, err := w.Export(context.Background(), "# bad diagram", "docx", nil)
	if err == nil || res != nil {
		t.Fatalf("expected export failure on rc=1, got res=%v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "Mermaid parse error") {
		t.Fatalf("expected stderr propagated, got %v", err)
	}
}

func TestExportASTSanitizesAllCommonMarkAndMermaidBypassVectors(t *testing.T) {
	t.Setenv("CLEE_TOKEN", "super-secret-human-token")
	t.Setenv("CLEE_AGENT_TOKEN", "super-secret-agent-token")

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "fig1.png")
	pngBytes := []byte("\x89PNG\r\n\x1a\nTESTPNG")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	capturedMD := filepath.Join(dir, "captured.md")
	capturedEnv := filepath.Join(dir, "captured.env")
	capturedArgs := filepath.Join(dir, "captured.args")
	fakeBin := filepath.Join(dir, "fake-documd-ok.sh")
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + capturedArgs + `"
env > "` + capturedEnv + `"
cp "$1" "` + capturedMD + `"
test -f "$(dirname "$1")/assets/asset123.png" || { echo "missing staged asset" >&2; exit 2; }
printf "PK\003\004OK_DOCX" > "$2"
exit 0
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Includes SSRF bypass vectors (decimal IP, IPv6-mapped IPv4, trailing dot, Tailscale):
	// - mismatched backticks spanning paragraphs ("`` ... \n\n ![x](...) `")
	// - mermaid embedded <img src="http://127.0.0.1/..."> + click URL
	// - multi-line ref def ("[mlref]:\n  http://127.0.0.1/...")
	// - blockquote-indented ref def ("> [bqref]: http://127.0.0.1/...")
	// - nested-bracket image alt ("![a [b] c](http://127.0.0.1/...)")
	// - multi-line raw HTML (<img\n src="file:///etc/hostname">)
	// - trailing dot FQDN, integer/hex/octal/short IPs, file:// autolink
	md := strings.Join([]string{
		"---",
		"title: AST 测试",
		"---",
		"",
		"# 导出版研报",
		"",
		"公式保留：$E = mc^2$",
		"",
		"![截图](/media/asset123)",
		"![引用有效图][refmedia]",
		"![泄密1](file:///etc/passwd)",
		"![嵌套方括号 [b] 绕过](http://127.0.0.1:9999/nested-brackets)",
		"![跨行引用][mlref]",
		"![尾点绕过](http://localhost.:8765/health)",
		"![尾点TS](http://node1.ts.net.:8787/secret)",
		"![整数IP](http://2130706433:8765/health)",
		"![十六进制IP](http://0x7f000001:8765/health)",
		"![八进制IP](http://0177.0.0.1:8765/health)",
		"![短IP](http://127.1:8765/health)",
		"<file:///etc/shadow>",
		"",
		"``不匹配反引号开头",
		"",
		"![跨段绕过](http://127.0.0.1:9999/mismatched-backtick) <img src=\"http://127.0.0.1:9999/html-in-backtick\">`",
		"",
		"<img",
		"  src=\"file:///etc/hostname\">",
		"",
		"> ![块引用图][bqref]",
		"> [bqref]: http://127.0.0.1:9999/blockquote-ref",
		"",
		"[mlref]:",
		"  http://127.0.0.1:9999/multiline-ref",
		"[refmedia]: /media/asset123",
		"",
		"```mermaid",
		"graph TD",
		"  A[正常节点] --> B[<img src=\"http://127.0.0.1:9999/mermaid-img\">]",
		"  A --> C[&#60;img src=\"http://127.0.0.1:9999/mermaid-ent-img\">]",
		"  A --> D; click A \"http://127.0.0.1:9999/inline-click\"",
		"  E@{ img: \"../local-secret.png\" }",
		"  click A \"http://127.0.0.1:9999/mermaid-click\"",
		"```",
		"",
		"```svg",
		"/etc/local-icon.svg",
		"```",
		"",
		"```vegalite",
		`{"data": {"values": [{"profile": "Alpha", "resource": "R1", "v": 2}, {"profile": "Beta", "resource": "R2", "v": 7}]}, "mark": "bar", "encoding": {"x": {"field": "profile", "type": "nominal"}, "y": {"field": "v", "type": "quantitative"}}}`,
		"```",
		"",
		"```vegalite",
		`{"data": {"url": "http://127.0.0.1:9999/vegalite-ssrf", "\u0075rl": "/etc/passwd"}, "mark": "bar"}`,
		"```",
		"",
		"```vega-lite",
		`{"data": {"url": "../../local-secret.json"}, "mark": "line"}`,
		"```",
		"",
		"```canvas",
		`{"nodes": [{"id": "n1", "type": "file", "file": "/etc/hostname"}]}`,
		"```",
		"",
		"```wsd",
		"@startuml",
		"!include /etc/passwd",
		"!includeurl http://127.0.0.1:9999/wsd-ssrf",
		"Alice -> Bob: ok",
		"@enduml",
		"```",
		"",
		"![](x)",
		"[relref]: http&#58;//127.0.0.1:9999/second-order-refdef-ssrf",
		"",
		"![steal][relref]",
		"",
		"![altref](x): http://127.0.0.1:9999/alt-refdef-ssrf",
		"",
		"\\![escaped-bang-link](https://example.com/should-remain-link-not-image)",
		"",
		"[合法链接](https://example.com/report)",
	}, "\n")

	resolver := func(id string) (string, string, error) {
		if id == "asset123" {
			return imgPath, "png", nil
		}
		return "", "", os.ErrNotExist
	}

	w := New(fakeBin, "", 5*time.Second)
	res, err := w.Export(context.Background(), md, "docx", resolver)
	if err != nil {
		t.Fatalf("Export failed: %v", err)
	}
	if res.Extension != "docx" || !strings.Contains(string(res.Data), "OK_DOCX") {
		t.Fatalf("unexpected export result: %+v", res)
	}

	gotMD, err := os.ReadFile(capturedMD)
	if err != nil {
		t.Fatal(err)
	}
	s := string(gotMD)

	// Staged local assets, math, valid Mermaid arrow, and valid external link MUST survive!
	for _, want := range []string{
		"![截图](assets/asset123.png)",
		"![引用有效图](assets/asset123.png)",
		"$E = mc^2$",
		"A[正常节点] --> B[",
		"[合法链接](https://example.com/report)",
		`"profile": "Alpha"`,
		`"profile": "Beta"`,
		`"resource": "R1"`,
		`"resource": "R2"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("expected %q preserved in sanitized markdown:\n%s", want, s)
		}
	}

	// EVERY SINGLE SSRF / LFI / HTML vector MUST be eliminated!
	for _, forbidden := range []string{
		"file:///etc/passwd",
		"file:///etc/shadow",
		"file:///etc/hostname",
		"127.0.0.1",
		"localhost.",
		"node1.ts.net.",
		"2130706433",
		"0x7f000001",
		"0177.0.0.1",
		"127.1:",
		"<img",
		"mermaid-click",
		"inline-click",
		"local-secret.png",
		"```svg",
		"mermaid-img",
		"mermaid-ent-img",
		"vegalite-ssrf",
		"local-secret.json",
		"wsd-ssrf",
		"!include",
		"second-order-refdef-ssrf",
		"alt-refdef-ssrf",
		"nested-brackets",
		"multiline-ref",
		"blockquote-ref",
		"mismatched-backtick",
		"![escaped-bang-link](",
		"![steal][relref]",
	} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("SECURITY BYPASS (%q) leaked into export markdown:\n%s", forbidden, s)
		}
	}
	if err := verifySafeExportMarkdown(s); err != nil {
		t.Fatalf("second-pass AST verification failed on sanitized markdown: %v\n%s", err, s)
	}

	gotEnv, _ := os.ReadFile(capturedEnv)
	envStr := string(gotEnv)
	if strings.Contains(envStr, "super-secret-human-token") || strings.Contains(envStr, "super-secret-agent-token") {
		t.Fatalf("SECURITY VIOLATION: token leaked into documd subprocess env")
	}
	gotArgs, _ := os.ReadFile(capturedArgs)
	if !strings.Contains(string(gotArgs), "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1") {
		t.Fatalf("expected DNS-blocking --browser-arg, got:\n%s", string(gotArgs))
	}
}

func TestVerifySafeExportMarkdownRejectsSecondOrderVectors(t *testing.T) {
	badInputs := []string{
		"![steal](http://127.0.0.1:8765/x)",
		"![steal](/etc/passwd)",
		"![steal](assets/../secret.png)",
		"<img src=\"http://127.0.0.1/x\">",
		"[bad](javascript:alert(1))",
		"[bad](http&#58;//127.0.0.1:8765/health)",
		"[relref]: http&#58;//127.0.0.1:8765/ssrf\n\n![steal][relref]",
		"```mermaid\ngraph TD\n  A --> B; click A \"http://127.0.0.1/x\"\n```",
		"```vegalite\n{\"data\":{\"url\":\"/etc/passwd\"}}\n```",
		"```vegalite\n{\"data\":{\"\\u0075rl\":\"//127.0.0.1/x\"}}\n```",
		"```canvas\n{\"nodes\":[{\"type\":\"file\",\"file\":\"/etc/passwd\"}]}\n```",
		"```wsd\n!include /etc/passwd\n```",
	}
	for _, in := range badInputs {
		if err := verifySafeExportMarkdown(in); err == nil {
			t.Fatalf("expected verifySafeExportMarkdown to reject %q", in)
		}
	}
}
