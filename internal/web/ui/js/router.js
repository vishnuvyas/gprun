// Hash router: #/ , #/workers/ID , #/jobs , #/jobs/ID , #/login ; query string after '?' carries table state.
export function parseHash(hash = location.hash) {
  const raw = hash.startsWith("#/") ? hash.slice(1) : "/";
  const [path, query = ""] = raw.split("?");
  const parts = path.split("/").filter(Boolean).map((p) => decodeURIComponent(p));
  return { parts, params: new URLSearchParams(query), path };
}
export function routeHref(path, params) {
  const q = params instanceof URLSearchParams ? params.toString() : new URLSearchParams(params || {}).toString();
  return `#${path}${q ? "?" + q : ""}`;
}
export const href = {
  dashboard: () => "#/",
  jobs: () => "#/jobs",
  worker: (id) => `#/workers/${encodeURIComponent(id)}`,
  job: (id) => `#/jobs/${encodeURIComponent(id)}`,
};
// Update the query string without re-rendering the view (state changes inside a view).
export function replaceQuery(params, push = false) {
  const { path } = parseHash();
  const q = params.toString();
  const url = `#${path}${q ? "?" + q : ""}`;
  if (url === location.hash) return;
  if (push) history.pushState(null, "", url); else history.replaceState(null, "", url);
}
