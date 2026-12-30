// gpu-worker.js: worker entry of the GPU service (see gpu-service.js). Messages in: {type:'init', sab},
// {type:'destroy'}. Messages out: ready{info,limits} | init-error{text} | fatal{text} | log{level,text} |
// destroyed. This worker never fetches anything and never sees the wasm guest.
import { GpuService } from './gpu-service.js';

let svc = null;

self.onmessage = async (ev) => {
  const m = ev.data;
  if (m.type === 'init') {
    svc = new GpuService(m.sab, {
      onFatal: (text) => self.postMessage({ type: 'fatal', text }),
      onLog: (level, text) => self.postMessage({ type: 'log', level, text }),
    });
    try {
      const r = await svc.init();
      self.postMessage({ type: 'ready', info: r.info, limits: r.limits });
    } catch (e) {
      self.postMessage({ type: 'init-error', text: String((e && e.message) || e) });
      return;
    }
    svc.run().catch((e) => self.postMessage({ type: 'fatal', text: `gpu service crashed: ${(e && e.stack) || e}` }));
  } else if (m.type === 'destroy') {
    if (svc) svc.destroy();
    self.postMessage({ type: 'destroyed', stats: svc ? svc.stats : null });
  }
};
