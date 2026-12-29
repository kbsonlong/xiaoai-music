const test = require('node:test');
const assert = require('node:assert/strict');
const vm = require('node:vm');
const html = require('node:fs').readFileSync(__dirname + '/../web/index.html', 'utf8');
const script = html.split('<script>')[1].split('</script>')[0];
const flush = () => new Promise(resolve => setImmediate(resolve));

for (const first of ['status', 'qr']) {
  test('login via ' + first + ' and select online speaker', async () => {
    const element = () => ({
      style: {}, children: [], classList: { add() {}, toggle() {} },
      addEventListener() {}, scrollIntoView() {},
      append(...items) { this.children.push(...items); },
      replaceChildren() { this.children = []; },
    });
    const elements = {};
    const get = id => elements[id] ??= element();
    const speaker = { deviceId: '1', name: '客厅', presence: 'ONLINE' };
    let session = 'none', tick, resolveQR, loads = 0, selected;
    const qr = new Promise(resolve => { resolveQR = resolve; });
    async function fetch(path, opts) {
      const json = () => {
        switch (path) {
          case '/api/status': return { mina: session };
          case '/api/login/qr/start': return { qrImage: 'image' };
          case '/api/login/qr/status': return qr;
          case '/api/devices':
            loads++;
            return { devices: [{ deviceId: '2', presence: 'OFFLINE' }, speaker] };
          case '/api/device/select':
            selected = JSON.parse(opts.body).deviceId;
            return { device: speaker };
          default: throw Error(path);
        }
      };
      return { ok: true, json: async () => json() };
    }
    vm.runInNewContext(script, {
      document: { getElementById: get, createElement: element }, fetch,
      setInterval(fn) { tick = fn; }, setTimeout() {}, clearTimeout() {},
    });
    await flush();
    await get('btnQRStart').onclick();
    assert.equal(get('qrImg').style.display, 'block');
    session = 'ok';
    if (first === 'status') await tick();
    resolveQR({ state: first === 'status' ? 'expired' : 'done' });
    await flush();
    assert.equal(get('loginCard').style.display, 'none');
    assert.equal(get('deviceCard').style.display, 'block');
    assert.equal(loads, 1);
    const button = get('deviceList').children[0];
    assert.equal(button.disabled, false);
    await button.onclick();
    assert.equal(selected, '1');
    assert.match(get('deviceList').children[0].className, /selected/);
    session = 'none';
    await tick();
    assert.equal(get('loginCard').style.display, 'block');
    assert.equal(get('deviceList').children.length, 0);
  });
}
