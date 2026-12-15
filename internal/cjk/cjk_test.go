package cjk

import "testing"

func TestSpaceAndIndexText(t *testing.T) {
	got := Space("个人知识库架构评审")
	want := "个 人 知 识 库 架 构 评 审"
	if got != want {
		t.Fatalf("Space zh: got %q want %q", got, want)
	}

	gotMix := IndexText("使用 **SQLite**架构 与 [[知识卡片|卡片]] 导出 `docu.md`")
	wantMix := "使 用 SQLite 架 构 与 知 识 卡 片 卡 片 导 出 docu.md"
	if gotMix != wantMix {
		t.Fatalf("IndexText mixed: got %q want %q", gotMix, wantMix)
	}

	// Preserve underscores inside snake_case filenames & identifiers so FTS5 unicode61 tokenizes them identically to queries
	gotSnake := IndexText("source_path: \"/dir/service_latency_verification_report_20261215.md\"")
	if !contains(gotSnake, "service_latency_verification_report_20261215.md") {
		t.Fatalf("IndexText stripped underscores in snake_case filename: %q", gotSnake)
	}
}

func TestBuildFTSQuery(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"知", `"知"`},
		{"知识", `"知 识"`},
		{"知识库", `"知 识 库"`},
		{"SQLite架构", `"SQLite 架 构"`},
		{"知识库 评审", `"知 识 库" "评 审"`},
		{"docu.md", `"docu.md"`},
		{`NOT "broken" OR -foo`, `"NOT" """broken""" "OR" "-foo"`},
		{"   ", ""},
	}
	for _, tc := range cases {
		if got := BuildFTSQuery(tc.in); got != tc.want {
			t.Errorf("BuildFTSQuery(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSnippet(t *testing.T) {
	body := "这是一段非常长的前导内容用来测试摘要裁剪位置是否会自动居中显示目标关键词个人知识库架构评审以及后面更多的说明文字。"
	s := Snippet(body, "知识库", 24)
	if len([]rune(s)) > 26 {
		t.Fatalf("snippet too long: %q", s)
	}
	if !contains(s, "知识库") {
		t.Fatalf("snippet missing target term: %q", s)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
