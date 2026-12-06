import process from 'node:process';

const port = Number(process.argv[2] || 9222);
const targetURL = process.argv[3] || 'https://www.baidu.com/';

const list = await fetch(`http://127.0.0.1:${port}/json/list`).then(r => r.json());
const page = list.find(t => t.type === 'page');
if (!page) throw new Error('no page target');

const ws = new WebSocket(page.webSocketDebuggerUrl);
await new Promise((resolve, reject) => {
  ws.onopen = resolve;
  ws.onerror = reject;
});

let nextId = 0;
const pending = new Map();
const eventWaiters = new Map();

ws.onmessage = (ev) => {
  const msg = JSON.parse(ev.data);
  if (msg.id) {
    const p = pending.get(msg.id);
    if (!p) return;
    pending.delete(msg.id);
    if (msg.error) p.reject(new Error(JSON.stringify(msg.error)));
    else p.resolve(msg.result);
    return;
  }
  const waiters = eventWaiters.get(msg.method);
  if (waiters && waiters.length) {
    const w = waiters.shift();
    w.resolve(msg.params);
  }
};

function send(method, params = {}) {
  const id = ++nextId;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    ws.send(JSON.stringify({ id, method, params }));
  });
}

function waitEvent(method, timeoutMs = 20000) {
  return new Promise((resolve, reject) => {
    const arr = eventWaiters.get(method) || [];
    const entry = { resolve: (v) => { clearTimeout(timer); resolve(v); }, reject };
    arr.push(entry);
    eventWaiters.set(method, arr);
    const timer = setTimeout(() => reject(new Error(`timeout ${method}`)), timeoutMs);
  });
}

await send('Page.enable');
await send('Network.enable');
await send('Runtime.enable');

const loaded = waitEvent('Page.loadEventFired', 25000).catch(() => null);
await send('Page.navigate', { url: targetURL });
await loaded;
await new Promise(r => setTimeout(r, 1200));

const result = await send('Runtime.evaluate', {
  expression: `(() => {
    const n = performance.getEntriesByType('navigation')[0];
    if (!n) return null;
    return {
      url: location.href,
      ttfb_ms: Math.round(n.responseStart - n.startTime),
      dcl_ms: Math.round(n.domContentLoadedEventEnd - n.startTime),
      load_ms: Math.round(n.loadEventEnd - n.startTime),
      transferSize: n.transferSize,
      encodedBodySize: n.encodedBodySize,
      protocol: n.nextHopProtocol
    };
  })()`,
  returnByValue: true,
});
console.log(JSON.stringify(result.result?.value ?? null));
ws.close();
