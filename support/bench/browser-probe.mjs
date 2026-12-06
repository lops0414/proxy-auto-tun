import process from 'node:process';

const port = Number(process.argv[2] || 9222);
const targetURL = process.argv[3] || 'https://www.baidu.com/';

const list = await fetch(`http://127.0.0.1:${port}/json/list`).then(r => r.json());
const page = list.find(t => t.type === 'page');
if (!page) throw new Error('no page target');

const ws = new WebSocket(page.webSocketDebuggerUrl);
await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });

let nextId = 0;
const pending = new Map();
const events = [];
ws.onmessage = (ev) => {
  const msg = JSON.parse(ev.data);
  if (msg.id) {
    const p = pending.get(msg.id);
    if (!p) return;
    pending.delete(msg.id);
    msg.error ? p.reject(new Error(JSON.stringify(msg.error))) : p.resolve(msg.result);
  } else {
    events.push(msg);
  }
};
function send(method, params = {}) {
  const id = ++nextId;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    ws.send(JSON.stringify({ id, method, params }));
  });
}

await send('Page.enable');
await send('Network.enable');
await send('Runtime.enable');
await send('Page.navigate', { url: targetURL });
await new Promise(r => setTimeout(r, 6000));

const responses = events.filter(e => e.method === 'Network.responseReceived').map(e => e.params.response);
const failures = events.filter(e => e.method === 'Network.loadingFailed').map(e => ({
  requestId: e.params.requestId,
  errorText: e.params.errorText,
  blockedReason: e.params.blockedReason,
}));
const docs = responses.filter(r => r.type === 'Document');
const result = await send('Runtime.evaluate', {
  expression: `(() => {
    const n = performance.getEntriesByType('navigation')[0];
    if (!n) return null;
    return {
      url: location.href,
      ttfb_ms: Math.round(n.responseStart - n.startTime),
      dcl_ms: Math.round(n.domContentLoadedEventEnd - n.startTime),
      load_ms: Math.round(n.loadEventEnd - n.startTime),
      protocol: n.nextHopProtocol
    };
  })()`,
  returnByValue: true,
});
console.log(JSON.stringify({
  timing: result.result?.value ?? null,
  doc: docs.map(r => ({ url: r.url, status: r.status, ip: r.remoteIPAddress, fromCache: r.fromDiskCache })),
  failures: failures.slice(0, 10),
  responseCount: responses.length,
}, null, 2));
ws.close();
