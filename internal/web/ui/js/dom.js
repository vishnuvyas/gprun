// Tiny DOM helpers. All server-provided text goes through createTextNode/textContent: never as markup.
const SVG_NS = "http://www.w3.org/2000/svg";
const PROPS = new Set(["value", "checked", "disabled", "hidden", "open", "selected", "indeterminate"]);

export function h(tag, props, ...kids) {
  const el = document.createElement(tag);
  if (props) applyProps(el, props);
  append(el, kids);
  return el;
}

export function applyProps(el, props) {
  for (const [k, v] of Object.entries(props)) {
    if (v === null || v === undefined || v === false) continue;
    if (k === "class") el.className = v;
    else if (k === "text") el.textContent = v;
    else if (k === "dataset") for (const [dk, dv] of Object.entries(v)) { if (dv != null) el.dataset[dk] = dv; }
    else if (k.startsWith("on") && typeof v === "function") el.addEventListener(k.slice(2).toLowerCase(), v);
    else if (PROPS.has(k)) el[k] = v;
    else el.setAttribute(k, v === true ? "" : String(v));
  }
}

export function append(el, kids) {
  for (const k of kids) {
    if (k === null || k === undefined || k === false) continue;
    if (Array.isArray(k)) append(el, k);
    else if (k instanceof Node) el.appendChild(k);
    else el.appendChild(document.createTextNode(String(k)));
  }
  return el;
}

export function svg(tag, attrs, ...kids) {
  const el = document.createElementNS(SVG_NS, tag);
  if (attrs) for (const [k, v] of Object.entries(attrs)) if (v != null) el.setAttribute(k, String(v));
  for (const k of kids) if (k) el.appendChild(k);
  return el;
}

export function clear(el) { el.replaceChildren(); return el; }
export function $(sel, root = document) { return root.querySelector(sel); }
export function $$(sel, root = document) { return Array.from(root.querySelectorAll(sel)); }

let idSeq = 0;
export function uid(prefix = "id") { return `${prefix}-${++idSeq}`; }

export function debounce(fn, ms) {
  let t = null;
  const d = (...a) => { clearTimeout(t); t = setTimeout(() => fn(...a), ms); };
  d.cancel = () => clearTimeout(t);
  d.flush = (...a) => { clearTimeout(t); fn(...a); };
  return d;
}

// Field/typeahead style: is the event target something the user types into?
export function isTyping(target) {
  if (!(target instanceof Element)) return false;
  const t = target.closest("input, textarea, select, [contenteditable='true']");
  if (!t) return false;
  if (t instanceof HTMLInputElement && ["checkbox", "radio", "button", "submit"].includes(t.type)) return false;
  return true;
}
