// Base path support so the exact same embedded Clee bundle runs identically at `/`
// AND when reverse-proxied under a subpath such as `/clee`.
export const BASE: string = (() => {
  if (typeof document === "undefined") return "";
  const raw = document.querySelector('meta[name="clee-base"]')?.getAttribute("content") ?? "";
  const clean = raw.trim().replace(/\/+$/, "");
  if (!clean || clean === "/") return "";
  return clean.startsWith("/") ? clean : `/${clean}`;
})();

export function withBase(path: string): string {
  if (!path) return BASE || "/";
  if (!path.startsWith("/")) return path;
  if (BASE && (path === BASE || path.startsWith(BASE + "/"))) return path;
  return BASE + path;
}

export function stripBase(pathname: string): string {
  if (BASE && (pathname === BASE || pathname.startsWith(BASE + "/"))) {
    const rest = pathname.slice(BASE.length);
    return rest.startsWith("/") ? rest : `/${rest}`;
  }
  return pathname || "/";
}
