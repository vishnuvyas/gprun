// usage: node native.mjs <jobId>...  : run fake jobs natively (bin/gpurun) and print stdout/stderr/outputs.
import { native } from './lib.mjs';
for (const id of process.argv.slice(2)) {
  const r = native(id);
  console.log(`===== ${id}: exit ${r.code}, ${r.ms} ms`);
  console.log('--- stdout\n' + r.stdout.trimEnd());
  if (r.stderr.trim()) console.log('--- stderr\n' + r.stderr.trimEnd());
  for (const [p, f] of Object.entries(r.files)) console.log(`--- out ${p} ${f.size} ${f.sha256.slice(0, 16)}${f.text ? '\n' + f.text.trimEnd() : ''}`);
}
