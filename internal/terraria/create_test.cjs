const fs = require('node:fs');
const vm = require('node:vm');
const assert = require('node:assert/strict');

const html = fs.readFileSync(process.argv[2], 'utf8');
const expectedTypeId = process.argv[3];
const scriptMatch = /<script>([\s\S]*?)<\/script>/.exec(html);
assert.ok(scriptMatch, 'create.html must include an inline script');
const script = scriptMatch[1];

assert.doesNotMatch(html, /id="port"/);

class Element {
  id;
  value = '';
  hidden = false;
  checked = false;
  disabled = false;
  textContent = '';
  handlers = {};
  options = [];
  required = false;

  constructor(id) {
    this.id = id;
  }

  addEventListener(name, fn) {
    if (!this.handlers[name]) {
      this.handlers[name] = [];
    }
    this.handlers[name].push(fn);
  }

  replaceChildren(...options) {
    this.options = options;
    this.value = options[0]?.value || '';
  }

  checkValidity() {
    return this.elements
      .filter((element) => element.required && !element.disabled)
      .every((element) => Boolean(element.value));
  }
}

const elements = Object.fromEntries(
  [...html.matchAll(/id="([^"]+)"/g)].map((match) => [match[1], new Element(match[1])])
);
elements.name.value = 'MyTerraria';
elements.worldname.value = 'TerrariaWorld';
elements.autocreate.value = '2';
elements.difficulty.value = '0';
elements.worldevil.value = 'random';
elements.maxplayers.value = '8';
elements.seed.value = '';
elements.name.required = true;
elements.version.required = true;
elements.worldname.required = true;
elements.form.elements = Object.values(elements);

const sent = [];
const parent = {};
const listeners = {};
const timers = [];
const port = {
  postMessage(message) {
    sent.push(message);
  },
  start() {},
};

vm.runInNewContext(script, {
  document: {
    getElementById: (id) => elements[id],
    createElement: () => new Element('option'),
  },
  parent,
  window: {
    addEventListener(name, fn) {
      listeners[name] = fn;
    },
  },
  setTimeout(fn, delay) {
    timers.push({ fn, delay });
    return timers.length;
  },
});

const tick = () => new Promise((resolve) => setImmediate(resolve));

function requests() {
  return sent.filter((message) => message.type === 'naviserver:rpc');
}

function latestDraft() {
  return sent.findLast((message) => message.type === 'naviserver:draft');
}

async function respond(request, versions, error) {
  port.onmessage({
    data: {
      id: request.id,
      ...(error ? { error } : { result: { versions } }),
    },
  });
  await tick();
}

async function event(id, name = 'input') {
  for (const handler of elements[id].handlers[name] || []) {
    handler({ target: elements[id] });
  }
  if (id !== 'form' && name === 'input') {
    for (const handler of elements.form.handlers[name] || []) {
      handler({ target: elements[id] });
    }
  }
  await tick();
}

(async () => {
  listeners.message({ source: parent, data: { type: 'naviserver:init' }, ports: [port] });
  assert.equal(sent.find((message) => message.type === 'naviserver:ready').type, 'naviserver:ready');
  assert.equal(requests()[0].method, 'create.options');
  assert.equal(Object.hasOwn(requests()[0].params ?? {}, 'typeId'), false);
  await respond(requests().at(-1), ['1.4.6.2']);
  assert.equal(latestDraft().valid, true);
  assert.equal(latestDraft().data.version, '1.4.6.2');
  assert.equal(latestDraft().data.configuration.worldname, 'TerrariaWorld');
  assert.equal(latestDraft().data.configuration.autocreate, 2);
  assert.equal(latestDraft().data.configuration.difficulty, 0);
  assert.equal(latestDraft().data.configuration.worldevil, 'random');
  assert.equal(latestDraft().data.configuration.seed, '');
  assert.equal(Object.hasOwn(latestDraft().data.configuration, 'port'), false);

  elements.worldevil.value = 'crimson';
  await event('worldevil', 'change');
  assert.equal(latestDraft().data.configuration.worldevil, 'crimson');

  elements.seed.value = 'AwesomeSeed';
  await event('seed', 'input');
  assert.equal(latestDraft().data.configuration.seed, 'AwesomeSeed');

  elements.worldname.value = '../bad';
  await event('worldname', 'input');
  assert.equal(latestDraft().valid, false);

  elements.worldname.value = 'ValidWorld';
  await event('worldname', 'input');
  assert.equal(latestDraft().valid, true);

  port.onmessage({ data: { type: 'naviserver:busy', busy: true } });
  assert.equal(elements.name.disabled, true);
  console.log('PASS Terraria iframe test for ' + expectedTypeId);
})().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
