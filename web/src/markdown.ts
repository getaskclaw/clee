import { marked } from "marked";
import { withBase } from "./base";

function escapeHTML(s: string): string {
  return s
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function decodeHTMLEntities(s: string): string {
  return s.replace(/&(#x[0-9a-fA-F]+|#\d+|amp|lt|gt|quot|apos|nbsp);/g, (m, ent: string) => {
    switch (ent) {
      case "amp":
        return "&";
      case "lt":
        return "<";
      case "gt":
        return ">";
      case "quot":
        return "\"";
      case "apos":
        return "'";
      case "nbsp":
        return " ";
      default: {
        const code =
          ent.startsWith("#x") || ent.startsWith("#X")
            ? parseInt(ent.slice(2), 16)
            : ent.startsWith("#")
              ? parseInt(ent.slice(1), 10)
              : NaN;
        if (!Number.isFinite(code) || code <= 0 || code > 0x10ffff) return m;
        try {
          return String.fromCodePoint(code);
        } catch {
          return m;
        }
      }
    }
  });
}

export interface NoteMeta {
  source?: string;
  source_room?: string;
  source_sender?: string;
  source_host?: string;
  source_path?: string;
}

export interface TocHeading {
  id: string;
  level: number;
  text: string;
}

function splitFrontmatterClient(md: string): { fm: string; body: string; hasFM: boolean } {
  const norm = md.replace(/\r\n/g, "\n");
  if (!norm.startsWith("---\n")) return { fm: "", body: norm, hasFM: false };
  const lines = norm.slice(4).split("\n");
  for (let i = 0; i < lines.length; i++) {
    const t = lines[i].trim();
    if (t === "---" || t === "...") {
      return {
        fm: lines.slice(0, i).join("\n"),
        body: lines.slice(i + 1).join("\n"),
        hasFM: true,
      };
    }
  }
  return { fm: "", body: norm, hasFM: false };
}

export function extractNoteMeta(md: string): NoteMeta {
  const { fm, hasFM } = splitFrontmatterClient(md);
  if (!hasFM || !fm) return {};
  const meta: Record<string, string> = {};
  for (const raw of fm.split("\n")) {
    if (!raw || raw[0] === " " || raw[0] === "\t" || raw[0] === "#") continue;
    const idx = raw.indexOf(":");
    if (idx <= 0) continue;
    const key = raw.slice(0, idx).trim().toLowerCase();
    if (key !== "source" && key !== "source_room" && key !== "source_sender" && key !== "source_host" && key !== "source_path") continue;
    let val = raw.slice(idx + 1).trim();
    if (val.startsWith('"') && val.endsWith('"') && val.length >= 2) {
      try {
        val = JSON.parse(val);
      } catch {
        val = val.slice(1, -1);
      }
    } else if (val.startsWith("'") && val.endsWith("'") && val.length >= 2) {
      val = val.slice(1, -1).replace(/''/g, "'");
    }
    if (val) meta[key] = val;
  }
  return meta as NoteMeta;
}

// Preprocess non-code lines safely for [[wikilinks]] before marked parses.
function preprocessMarkdown(md: string): string {
  const { body } = splitFrontmatterClient(md);
  const lines = body.split("\n");
  let inFence = false;
  return lines
    .map((line) => {
      if (/^\s*```/.test(line)) {
        inFence = !inFence;
        return line;
      }
      if (inFence) return line;
      const segments = line.split(/(`[^`]+`)/g);
      return segments
        .map((seg, i) => {
          if (i % 2 === 1) return seg; // inline code untouched
          return seg.replace(/\[\[([^\]|]+)(?:\|([^\]]+))?\]\]/g, (_m, target: string, label?: string) => {
            const cleanTarget = target.trim();
            const text = (label || cleanTarget).trim();
            return `[${text}](wikilink:${encodeURIComponent(cleanTarget)})`;
          });
        })
        .join("");
    })
    .join("\n");
}

// CommonMark flanking rules fail on CJK punctuation like **Go（单二进制）** or **「重要」**.
// This inline extension handles **...** cleanly without inserting zero-width characters.
const cjkStrongExtension = {
  name: "cjkStrong",
  level: "inline" as const,
  start(src: string) {
    return src.indexOf("**");
  },
  tokenizer(this: { lexer: { inlineTokens: (s: string) => unknown[] } }, src: string) {
    const match = /^\*\*([^\s*](?:[^\n*]*?[^\s*])?)\*\*/.exec(src);
    if (!match) return undefined;
    return {
      type: "cjkStrong",
      raw: match[0],
      text: match[1],
      tokens: this.lexer.inlineTokens(match[1]),
    };
  },
  renderer(this: { parser: { parseInline: (t: never) => string } }, token: { tokens?: unknown[] }) {
    return `<strong>${this.parser.parseInline((token.tokens ?? []) as never)}</strong>`;
  },
};

const renderer = new marked.Renderer();

// Security invariant #7: NEVER render raw HTML blocks or inline HTML (prevents XSS & prompt injection)
renderer.html = ({ text }) => `<span class="raw-html-escaped">${escapeHTML(text)}</span>`;

let currentRenderHeadings: TocHeading[] = [];
let currentHeadingSeq = 0;

renderer.heading = function ({ depth, tokens }) {
  const html = this.parser.parseInline(tokens);
  const plain = decodeHTMLEntities(html.replace(/<[^>]+>/g, "")).trim();
  const id = `clee-h-${currentHeadingSeq++}`;
  if (depth >= 1 && depth <= 3 && plain) {
    currentRenderHeadings.push({ id, level: depth, text: plain });
  }
  return `<h${depth} id="${id}">${html}</h${depth}>\n`;
};

renderer.link = function ({ href, title, tokens }) {
  const label = this.parser.parseInline(tokens);
  const safeHref = href || "";
  if (safeHref.startsWith("wikilink:")) {
    const target = decodeURIComponent(safeHref.slice("wikilink:".length));
    return `<a href="#wiki" class="wikilink" data-wikilink="${escapeHTML(target)}">${label}</a>`;
  }
  if (/^(https?:\/\/|\/media\/|mailto:)/i.test(safeHref)) {
    const resolved = safeHref.startsWith("/media/") ? withBase(safeHref) : safeHref;
    const t = title ? ` title="${escapeHTML(title)}"` : "";
    const targetAttr = safeHref.startsWith("http") ? ` target="_blank" rel="noopener noreferrer"` : "";
    return `<a href="${escapeHTML(resolved)}"${t}${targetAttr}>${label}</a>`;
  }
  return `<span>${label}</span>`;
};

renderer.image = ({ href, title, text }) => {
  const safeHref = href || "";
  if (!/^(https?:\/\/|\/media\/)/i.test(safeHref)) {
    return `<span>[${escapeHTML(text || "image")}]</span>`;
  }
  const resolved = safeHref.startsWith("/media/") ? withBase(safeHref) : safeHref;
  const t = title ? ` title="${escapeHTML(title)}"` : "";
  return `<img src="${escapeHTML(resolved)}" alt="${escapeHTML(text || "")}"${t} loading="lazy" class="md-img" />`;
};

marked.use({
  gfm: true,
  breaks: true,
  renderer,
  extensions: [cjkStrongExtension],
});

export function renderMarkdownWithToc(md: string): { html: string; headings: TocHeading[] } {
  currentRenderHeadings = [];
  currentHeadingSeq = 0;
  const prepared = preprocessMarkdown(md);
  const html = marked.parse(prepared, { async: false });
  return {
    html: typeof html === "string" ? html : "",
    headings: currentRenderHeadings,
  };
}

export function renderMarkdown(md: string): string {
  return renderMarkdownWithToc(md).html;
}

export interface DiffLine {
  kind: "ctx" | "add" | "del";
  text: string;
}

// Simple LCS line diff for crisp Proposals Inbox review
export function computeLineDiff(before: string | null, after: string | null): DiffLine[] {
  const a = before == null ? [] : before.split("\n");
  const b = after == null ? [] : after.split("\n");

  if (a.length === 0) return b.map((text) => ({ kind: "add", text }));
  if (b.length === 0) return a.map((text) => ({ kind: "del", text }));

  // Cap matrix for giant notes to keep UI 60fps
  if (a.length * b.length > 40000) {
    return [
      ...a.map((text): DiffLine => ({ kind: "del", text })),
      ...b.map((text): DiffLine => ({ kind: "add", text })),
    ];
  }

  const m = a.length;
  const n = b.length;
  const dp: number[][] = Array.from({ length: m + 1 }, () => new Array<number>(n + 1).fill(0));
  for (let i = m - 1; i >= 0; i--) {
    for (let j = n - 1; j >= 0; j--) {
      dp[i][j] = a[i] === b[j] ? dp[i + 1][j + 1] + 1 : Math.max(dp[i + 1][j], dp[i][j + 1]);
    }
  }

  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < m && j < n) {
    if (a[i] === b[j]) {
      out.push({ kind: "ctx", text: a[i] });
      i++;
      j++;
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      out.push({ kind: "del", text: a[i] });
      i++;
    } else {
      out.push({ kind: "add", text: b[j] });
      j++;
    }
  }
  while (i < m) out.push({ kind: "del", text: a[i++] });
  while (j < n) out.push({ kind: "add", text: b[j++] });
  return out;
}

export function formatRelativeTime(unixSec: number): string {
  if (!unixSec) return "";
  const diff = Math.floor(Date.now() / 1000) - unixSec;
  if (diff < 60) return "刚刚";
  if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`;
  if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`;
  const d = new Date(unixSec * 1000);
  const mm = String(d.getMonth() + 1).padStart(2, "0");
  const dd = String(d.getDate()).padStart(2, "0");
  return `${mm}-${dd}`;
}
