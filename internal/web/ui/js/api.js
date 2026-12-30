// Read-only JSON API client (WEB.md section 4). Same-origin; cookie session or no auth on loopback.
export const API = "/api/v1";

export class ApiError extends Error {
  constructor(status, code, message) { super(message); this.status = status; this.code = code; }
}

export function qs(params) {
  const u = new URLSearchParams();
  for (const [k, v] of Object.entries(params || {})) if (v !== undefined && v !== null && v !== "") u.set(k, v);
  const s = u.toString();
  return s ? `?${s}` : "";
}

export async function getJSON(path, params, opts = {}) {
  let res;
  try {
    res = await fetch(`${API}${path}${qs(params)}`, { credentials: "same-origin", headers: { Accept: "application/json" }, signal: opts.signal });
  } catch (e) {
    if (e.name === "AbortError") throw e;
    throw new ApiError(0, "network", "Cannot reach the server. Check that gpurun serve is running.");
  }
  if (res.status === 401) {
    if (!opts.noRedirect) { location.hash = "#/login"; }
    throw new ApiError(401, "unauthorized", "Login required.");
  }
  let body = null;
  try { body = await res.json(); } catch { /* non-JSON error body */ }
  if (!res.ok) {
    const e = body && body.error;
    throw new ApiError(res.status, e?.code || "http_" + res.status, e?.message || `Request failed: HTTP ${res.status}`);
  }
  return body;
}

export async function login(token) {
  const res = await fetch("/login", {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token }),
  });
  if (res.ok) return;
  let msg = `Login failed (HTTP ${res.status}).`;
  try { const b = await res.json(); if (b?.error?.message) msg = b.error.message; } catch { /* keep default */ }
  throw new ApiError(res.status, "login", msg);
}
export async function logout() { try { await fetch("/logout", { method: "POST", credentials: "same-origin" }); } catch { /* ignore */ } }
