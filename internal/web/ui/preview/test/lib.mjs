// Shared helpers of the Playwright driver: server + browser launch, native reference runs, process RSS.
import { spawn, spawnSync } from 'node:child_process';
import { createRequire } from 'node:module';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import crypto from 'node:crypto';
import { fileURLToPath } from 'node:url';

export const here = path.dirname(fileURLToPath(import.meta.url));
export const repo = path.resolve(here, '../../../../..');
export const OUT = process.env.PREVIEW_OUT || '/tmp/gpurun-preview-test';
export const PW_DIR = process.env.PW_DIR || '';
export const CHROME = process.env.CHROME || '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome';

export function loadPlaywright() {
  if (!PW_DIR) throw new Error('set PW_DIR to the scratch directory where `npm install playwright-core` was run');
  return createRequire(path.join(PW_DIR, 'x.js'))('playwright-core');
}

export async function startServer(port, extra = []) {
  const bin = path.join(OUT, 'server');
  const p = spawn(bin, ['-dir', OUT, '-addr', `127.0.0.1:${port}`, '-preview', path.join(repo, 'internal/web/ui/preview'), ...extra], { stdio: ['ignore', 'pipe', 'pipe'] });
  await new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error('server did not start')), 15000);
    p.stderr.on('data', (d) => {
      if (String(d).includes('serving')) {
        clearTimeout(t);
        resolve();
      }
    });
    p.on('exit', (c) => reject(new Error(`server exited ${c}`)));
  });
  return p;
}

export function sha256(buf) {
  return crypto.createHash('sha256').update(buf).digest('hex');
}

/** Run the package natively with bin/gpurun (wazero + wgpu-native). Returns stdout/stderr/code and /out files. */
export function native(jobId, { timeoutMs = 600000 } = {}) {
  const jobs = JSON.parse(fs.readFileSync(path.join(OUT, 'jobs.json'), 'utf8'));
  const j = jobs[jobId];
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), `native-${jobId}-`));
  const inDir = path.join(tmp, 'in');
  const outDir = path.join(tmp, 'out');
  fs.mkdirSync(inDir, { recursive: true });
  for (const i of j.inputs || []) {
    const dst = path.join(inDir, i.path);
    fs.mkdirSync(path.dirname(dst), { recursive: true });
    fs.copyFileSync(path.join(OUT, i.file), dst);
  }
  const args = ['run', '--no-log', '--in', inDir, '--out', outDir];
  for (const [k, v] of Object.entries(j.params || {})) args.push('--param', `${k}=${v}`);
  args.push(path.join(OUT, j.package)); // flags must precede the package
  if ((j.args || []).length) args.push('--', ...j.args);
  const t0 = Date.now();
  const r = spawnSync(path.join(repo, 'bin/gpurun'), args, { encoding: 'utf8', timeout: timeoutMs, maxBuffer: 1 << 28 });
  const files = {};
  const walk = (d, pre) => {
    if (!fs.existsSync(d)) return;
    for (const e of fs.readdirSync(d, { withFileTypes: true })) {
      if (e.isDirectory()) walk(path.join(d, e.name), `${pre}${e.name}/`);
      else {
        const buf = fs.readFileSync(path.join(d, e.name));
        files[pre + e.name] = { size: buf.length, sha256: sha256(buf), text: buf.length <= 65536 ? buf.toString('utf8') : undefined };
      }
    }
  };
  walk(outDir, '');
  fs.rmSync(tmp, { recursive: true, force: true });
  return { code: r.status, stdout: r.stdout || '', stderr: r.stderr || '', files, ms: Date.now() - t0 };
}

/** Sum of RSS (MiB) of a process and all its descendants. */
export function treeRssMiB(pid) {
  const out = spawnSync('ps', ['-axo', 'pid=,ppid=,rss='], { encoding: 'utf8' }).stdout.trim().split('\n');
  const kids = new Map();
  const rss = new Map();
  for (const line of out) {
    const [p, pp, r] = line.trim().split(/\s+/).map(Number);
    rss.set(p, r);
    if (!kids.has(pp)) kids.set(pp, []);
    kids.get(pp).push(p);
  }
  let total = 0;
  const stack = [pid];
  const seen = new Set();
  while (stack.length) {
    const p = stack.pop();
    if (seen.has(p)) continue;
    seen.add(p);
    total += rss.get(p) || 0;
    for (const k of kids.get(p) || []) stack.push(k);
  }
  return total / 1024;
}

/** Pid of the main (browser) process of the Chrome launched with the unknown flag --gpurun-preview-test=<marker>. */
export function findChromePid(marker) {
  const out = spawnSync('ps', ['-axo', 'pid=,command='], { encoding: 'utf8', maxBuffer: 1 << 26 }).stdout.split('\n');
  for (const line of out) {
    if (line.includes(`--gpurun-preview-test=${marker}`) && !line.includes('--type=')) return Number(line.trim().split(/\s+/)[0]);
  }
  return 0;
}
