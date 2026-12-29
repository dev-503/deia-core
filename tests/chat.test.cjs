// Run from the repository root with node --test tests/chat.test.cjs.
// The real inline scripts execute in a small DOM double. No network or browser required.
const { test } = require('node:test');
const assert = require('node:assert/strict');
const { readFileSync } = require('node:fs');
const vm = require('node:vm');
const html = readFileSync('index.html', 'utf8');
const scripts = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)].map(m => m[1]);

function element() {
  const classes = new Set();
  return {
    children: [], get childElementCount() { return this.children.length; }, style: { setProperty(k, v) { this[k] = v; } }, dataset: {},
    value: '', innerHTML: '', scrollHeight: 40, scrollTop: 0, clientHeight: 100,
    classList: {
      add: k => classes.add(k), remove: k => classes.delete(k),
      contains: k => classes.has(k),
      toggle(k, on) { on ? classes.add(k) : classes.delete(k); }
    },
    append(...items) { items.forEach(item => this.appendChild(item)); },
    appendChild(item) { this.children.push(item); item.parentElement = this; return item; },
    replaceChildren(...items) { this.children = []; this.append(...items); },
    addEventListener(name, fn) { this['on' + name] = fn; },
    setAttribute(k, v) { this[k] = v; }, toggleAttribute(k, v) { this[k] = v; },
    dispatchEvent(evt) { this['on' + evt.type]?.(evt); },
    closest() { return this; }, cloneNode: element, querySelectorAll: () => [],
    querySelector: () => null, remove() {}, focus() {}
  };
}

async function start({ready = true, settingsError = false} = {}) {
  const ids = [...html.matchAll(/\sid="([^"]+)"/g)].map(m => m[1]);
  assert.equal(ids.length, new Set(ids).size);
  const el = Object.fromEntries(ids.map(id => [id, element()]));
  const doc = Object.assign(element(), {
    cookie: 'visitor_id=11111111-1111-4111-8111-111111111111; csrf_token=test',
    body: element(), documentElement: element(), getElementById: id => el[id],
    createTextNode: element, createElement: element, createElementNS: element, createDocumentFragment: element,
    querySelector: selector => el[selector] ??= element()
  });
  const calls = [];
  const ctx = vm.createContext({
    document: doc, console, Headers, AbortController, Event, TextDecoder, performance,
    setTimeout: () => 1, clearTimeout() {}, addEventListener() {},
    localStorage: { getItem: () => null }, innerHeight: 844,
    matchMedia: () => ({ matches: true, addEventListener() {} }),
    visualViewport: Object.assign(element(), { height: 844, offsetTop: 0, scale: 1 }),
    fetch: async (url, opts = {}) => {
      calls.push({url, opts});
      if (url === '/api/admin/me') return Response.json({admin: false});
      if (url === '/api/settings') return settingsError ? Response.json({}, {status: 404}) : Response.json({model: 'demo', apikey_set: ready});
      if (url === '/api/sessions') return Response.json(opts.method === 'POST' ? {id: 'demo'} : []);
      if (url === '/api/sessions/demo/messages') return Response.json({ok: true});
      if (url === '/api/chat') return ctx.reply;
      throw new Error('unexpected URL ' + url);
    }
  });
  ctx.window = ctx;
  const run = code => vm.runInContext(code, ctx);
  scripts.forEach(run);
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(el.quickPrompts.children.length, 3);
  return {el, ctx, run, calls};
}

test('Persian stream survives split UTF-8 bytes and saves one pair of messages', async () => {
  const {el, ctx, run, calls} = await start();
  const data = 'data: ' + JSON.stringify({choices: [{delta: {content: 'سلام 👋'}}]}) + '\r\n\r\ndata: [DONE]\n';
  ctx.reply = new Response(new ReadableStream({
    start(controller) {
      for (const byte of new TextEncoder().encode(data)) controller.enqueue(Uint8Array.of(byte));
      controller.close();
    }
  }));
  el.inp.value = 'آزمایش';
  await run('sendMsg()');
  assert.equal(run('history[1]?.content'), 'سلام 👋');
  const saves = calls.filter(c => c.url.endsWith('/messages'));
  assert.equal(saves.length, 2);
  assert.equal(JSON.parse(saves[0].opts.body).model, 'demo');
  assert.equal(saves[0].opts.headers.get('X-CSRF-Token'), 'test');
  assert(!calls.some(c => c.opts.method === 'PATCH'));
  assert.equal(run('busy'), false);
});

test('out-of-order responses cannot replace a newer conversation', async () => {
  const {ctx, run} = await start();
  const requests = [];
  ctx.fetch = () => new Promise(resolve => requests.push(resolve));
  const first = run("loadSession('first')");
  const next = run("loadSession('second')");
  requests[1](Response.json([{role: 'user', content: 'دو'}]));
  await next;
  requests[0](Response.json([{role: 'user', content: 'یک'}]));
  await first;
  assert.equal(run('currentSessionId'), 'second');
  assert.equal(run('history[0].content'), 'دو');
});

test('draft and attachment survive a failed save', async () => {
  const {ctx, run, el} = await start();
  ctx.fetch = async () => Response.json({detail: 'error'}, {status: 500});
  el.inp.value = 'پیش‌نویس';
  await run("pendingFiles=[{name:'a.txt',size:1,data:'a'}]; sendMsg()");
  assert.equal(el.inp.value, 'پیش‌نویس');
  assert.equal(run('pendingFiles.length'), 1);
  assert.equal(run('history.length'), 0);
  assert.equal(run('busy'), false);
});

test('touch Return, IME input, keyboard resizing and pinch zoom', async () => {
  const {ctx, run, el} = await start();
  for (const extra of [{}, {isComposing:true, ctrlKey:true}, {shiftKey:true}]) {
    el.inp.onkeydown({key:'Enter', preventDefault:assert.fail, ...extra});
  }
  Object.assign(ctx.visualViewport, {height:410, offsetTop:14});
  run('fitChatViewport()');
  const style = ctx.document.documentElement.style;
  assert.equal(style['--keyboard-inset'], '420px');
  Object.assign(ctx.visualViewport, {height:205, scale:2});
  run('fitChatViewport()');
  assert.equal(style['--app-height'], '410px');
});

test('a stream error preserves the partial response and releases the input', async () => {
  const {ctx, el, run} = await start();
  let first = true;
  ctx.reply = new Response(new ReadableStream({
    pull(controller) {
      if (!first) return controller.error(new Error('offline'));
      first = false;
      const line = JSON.stringify({choices: [{delta: {content: 'بخش اول'}}]});
      controller.enqueue(new TextEncoder().encode('data: ' + line + '\n\n'));
    }
  }));
  el.inp.value = 'آزمایش';
  await run('sendMsg()');
  assert.equal(run("history[1]?.content"), 'بخش اول');
  assert.equal(run("busy"), false);
  assert(el.cancelbtn.classList.contains('hidden'));
});

test('JSON response, request error and user cancellation all release the input', async () => {
  for (const mode of ['json', 'http', 'cancel']) {
    const {ctx, el, run} = await start();
    run('appSettings.stream=false');
    ctx.reply = mode === 'json'
      ? Response.json({choices:[{message:{content:'پاسخ'}}]})
      : Response.json({detail:'test error'}, {status:503});
    if (mode === 'cancel') {
      const original = ctx.fetch;
      ctx.fetch = (url, opts) => url !== '/api/chat' ? original(url, opts) :
        new Promise((resolve, reject) => {
          opts.signal.addEventListener('abort', () => reject(opts.signal.reason));
          run('cancelResponse()');
        });
    }
    el.inp.value = 'آزمایش';
    await run('sendMsg()');
    assert.equal(run('history.length'), mode === 'json' ? 2 : 1);
    assert.equal(run('busy'), false);
    assert.equal(el.sendbtn.disabled, false);
    assert(el.cancelbtn.classList.contains('hidden'));
  }
});


test('missing API setup keeps the welcome suggestions and draft available', async () => {
  const {el, run, calls} = await start({ready:false});
  assert.equal(el.connectionNote.hidden, false);
  assert.equal(el.quickPrompts.children.length, 3);
  assert.match(el.connectionAction.textContent, /ورود مدیر/);
  el.inp.value = 'سلام';
  await run('sendMsg()');
  assert.equal(el.inp.value, 'سلام');
  assert.equal(run('history.length'), 0);
  assert.equal(calls.some(c => c.url === '/api/chat'), false);
  run('appSettings.apikey_set = true; updateWelcome()');
  assert.equal(el.connectionNote.hidden, true);
  assert.equal(el.quickPrompts.children.length, 3);
});

test('server connection failure is separate from missing API configuration', async () => {
  const {el} = await start({settingsError:true});
  assert.equal(el.connectionNote.hidden, false);
  assert.match(el.connectionAction.textContent, /تلاش مجدد/);
});
