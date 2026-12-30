// Number/time formatting with units in text. Never returns markup.
const nf = new Intl.NumberFormat(undefined);
const nf1 = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });

export const num = (n) => (n == null || Number.isNaN(n) ? "n/a" : nf.format(n));

export function bytes(n) {
  if (n == null) return "n/a";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let v = Number(n), i = 0;
  while (Math.abs(v) >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return `${i === 0 ? nf.format(v) : nf1.format(v)} ${units[i]}`;
}

export function pct(f) { return f == null ? "n/a" : `${Math.round(f * 100)} %`; }

export function duration(s) {
  if (s == null || Number.isNaN(s)) return "n/a";
  s = Math.max(0, s);
  if (s < 1) return `${Math.round(s * 1000)} ms`;
  if (s < 60) return `${nf1.format(s)} s`;
  const t = Math.floor(s);
  const d = Math.floor(t / 86400), hh = Math.floor((t % 86400) / 3600), mm = Math.floor((t % 3600) / 60), ss = t % 60;
  const parts = [];
  if (d) parts.push(`${d} d`);
  if (hh) parts.push(`${hh} h`);
  if (mm || (!d && !hh)) parts.push(`${mm} min`);
  if (!d && !hh) parts.push(`${ss} s`);
  return parts.join(" ");
}

export function clock(sec) {
  sec = Math.max(0, Math.floor(sec));
  const m = Math.floor(sec / 60), s = sec % 60;
  return `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
}

export function absTime(iso) {
  if (!iso) return "n/a";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return String(iso);
  return d.toISOString().replace("T", " ").replace(/\.\d+Z$/, " UTC").replace(/Z$/, " UTC");
}

export function relTime(iso, now = Date.now()) {
  if (!iso) return "n/a";
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return String(iso);
  const diff = Math.round((now - t) / 1000);
  const a = Math.abs(diff);
  let txt;
  if (a < 5) return "just now";
  if (a < 60) txt = `${a} s`;
  else if (a < 3600) txt = `${Math.round(a / 60)} min`;
  else if (a < 86400) txt = `${nf1.format(a / 3600)} h`;
  else txt = `${nf1.format(a / 86400)} d`;
  return diff >= 0 ? `${txt} ago` : `in ${txt}`;
}

export function eta(seconds) { return seconds == null ? "n/a" : duration(seconds); }
// Remaining time of a running job. The server clamps at 0 once a job has run longer than its estimate: say so instead of "0 ms left".
export function etaLeft(seconds) { return seconds == null ? null : seconds < 1 ? "past its estimate" : `${duration(seconds)} left`; }
export function plural(n, one, many) { return `${num(n)} ${n === 1 ? one : many || one + "s"}`; }

// Strip ANSI escape sequences and other control characters (shown as a visible symbol, never executed).
const ANSI = /\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)/g;
// eslint-disable-next-line no-control-regex
const CTRL = /[\x00-\x08\x0b\x0c\x0e-\x1f\x7f]/g;
export function cleanLogText(s) {
  s = String(s ?? "");
  if (s.indexOf("\x1b") >= 0) s = s.replace(ANSI, "");
  return s.replace(CTRL, "␀");
}
