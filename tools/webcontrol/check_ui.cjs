// Functional UI contract checks using an inert DOM and fetch; no browser/network.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

class Element {
  constructor(tag) { this.tag = tag; this.children = []; this.dataset = {}; this.textContent = ''; }
  appendChild(child) { this.children.push(child); return child; }
  replaceChildren(...children) { this.children = children; }
  set innerHTML(_) { throw new Error('Dynamic HTML injection is forbidden'); }
}
const elements = Object.fromEntries(['rooms', 'status-msg', 'grp-source', 'grp-session', 'grp-takeover']
  .map(id => [id, new Element('div')]));
elements.rooms.dataset.csrf = 'synthetic-csrf';
elements['grp-source'].value = 'airplay';
elements['grp-session'].value = 'synthetic-session';
elements['grp-takeover'].checked = true;
function flatten(element) { return [element, ...element.children.flatMap(flatten)]; }
const posts = [];
let rejectPost = false;
const rooms = [
  { device_id: 'offline', name: 'Offline', fingerprint: 'test', error: { code: 'room_unavailable' } },
  { device_id: 'healthy', name: '<img src=x onerror=alert(1)>', fingerprint: 'test',
    state: { revision: 1, source: { reported: 'none', arbitration: 'simulated' },
      settings: { bass: { desired: 0, reported: 0, fresh: true } } } },
];
const context = vm.createContext({
  document: {
    getElementById: id => elements[id],
    createElement: tag => new Element(tag),
    querySelectorAll: () => flatten(elements.rooms).filter(e => e.className === 'room-select' && e.checked),
  },
  crypto: { randomUUID: () => '00000000-0000-4000-8000-000000000001' },
  fetch: async (url, options = {}) => {
    if (!options.method) return { ok: true, json: async () => ({ rooms, partial: true }) };
    posts.push(JSON.parse(options.body));
    assert.equal(options.headers['X-CSRF-Token'], 'synthetic-csrf');
    if (rejectPost) return { ok: false, json: async () => ({ error: 'invalid operation' }) };
    return { ok: true, json: async () => ({ partial: true, results: [
      { device_id: 'healthy', source_command: { status: 'confirmed' } },
      { device_id: 'other', error: { code: 'deadline_exceeded', outcome: 'submission_unknown' } },
    ] }) };
  },
});
const source = fs.readFileSync(path.join(__dirname, '../../internal/webcontrol/ui.go'), 'utf8');
vm.runInContext(source.split('<script>')[1].split('</script>')[0], context);
(async () => {
  await context.loadRooms();
  assert.equal(elements.rooms.children.length, 2, 'unavailable room hides healthy cards');
  const all = flatten(elements.rooms);
  assert(all.some(e => e.textContent === 'Unavailable'));
  assert(all.some(e => String(e.textContent).includes('<img src=x onerror=alert(1)>')));
  assert(!all.some(e => e.tag === 'img'), 'room name created active markup');
  for (const op of ['reconcile', 'release', 'select']) await context.groupSource(op);
  assert.deepEqual(Object.keys(posts[0]).sort(), ['devices', 'id_prefix', 'operation', 'wait']);
  assert.deepEqual(Object.keys(posts[1]).sort(), ['devices', 'id_prefix', 'operation', 'wait']);
  assert.equal(posts[2].source, 'airplay');
  assert.equal(posts[2].session_id, 'synthetic-session');
  assert.equal(posts[2].takeover, true);
  assert.deepEqual(posts[2].devices, ['healthy']);
  assert(elements['status-msg'].textContent.includes('submission_unknown'), 'partial result hidden');
  rejectPost = true;
  await context.groupSource('reconcile');
  assert(elements['status-msg'].textContent.includes('invalid operation'), 'HTTP rejection hidden');
  console.log('UI contracts passed: failed/healthy cards, inert names, operation-specific payloads, partial outcomes and HTTP errors.');
})().catch(error => { console.error(error); process.exitCode = 1; });
