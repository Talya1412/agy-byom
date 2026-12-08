package server

import (
	"os/exec"
	"testing"
)

// The sidecar must forward the new controls to the gateway rather than return
// an unregistered route; network I/O is replaced with a deterministic fixture.
func TestStudioSidecarUpdateRoutes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to exercise the Studio sidecar")
	}
	const script = `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
let source = fs.readFileSync(process.argv[1], 'utf8')
  .replace(/^import .*;\s*$/gm, '')
  .replace("new URL('./ui.html', import.meta.url)", "'unused'");
const routes = new Map(), calls = [];
class SidecarApp {
  page() {}
  api(path, handler, method) { routes.set(method + ' ' + path, handler); }
  run() {}
}
class Response { constructor(body, options) { this.body = body; this.status = options.status; } }
const ctx = { SidecarApp, Response, process: { env: {} }, AbortSignal: { timeout: ms => ({ ms }) },
  fetch: async (url, options) => { calls.push({ url, options }); return { status: 202, text: async () => '{"ok":true}' }; } };
vm.runInNewContext(source, ctx);
(async () => {
  for (const [method, path, target, timeout] of [
    ['GET','/api/update/status','/api/v1/update/status',5000],
    ['POST','/api/update/check','/api/v1/update/check',10000],
    ['POST','/api/update/apply','/api/v1/update/apply',120000],
  ]) {
    const handler = routes.get(method + ' ' + path);
    assert.strictEqual(typeof handler, 'function', 'missing route ' + method + ' ' + path);
    const result = await handler({ force: true, expectedRepository: 'owner/A' });
    const { url, options } = calls.pop();
    assert.strictEqual(url, 'http://127.0.0.1:24180' + target);
    assert.strictEqual(options.method || 'GET', method);
    assert.strictEqual(options.signal.ms, timeout);
    if (method === 'POST') assert.deepStrictEqual(JSON.parse(options.body), { force: true, expectedRepository: 'owner/A' });
    assert.strictEqual(result.status, 202);
    assert.deepStrictEqual(JSON.parse(result.body), { ok: true });
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`
	cmd := exec.Command(node, "-e", script, "../../plugin/sidecars/byom_studio/main.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Studio sidecar routes: %v\n%s", err, out)
	}
}

func runStudioScript(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to exercise the Studio script")
	}
	cmd := exec.Command(node, "-e", script, "../../plugin/sidecars/byom_studio/ui.html")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Studio behavior: %v\n%s", err, out)
	}
}

func TestStudioBrowserUpdateRoutes(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to exercise the Studio browser prelude")
	}
	const script = `
const vm = require('vm'), assert = require('assert');
const calls = [];
const window = { fetch: (path, opts) => calls.push({ path, opts }) };
vm.runInNewContext(process.argv[1].replace(/^<script>/, '').replace(/<\/script>$/, ''), { window });
for (const [method, path, target] of [
  ['GET','/api/update/status','/api/v1/update/status'],
  ['POST','/api/update/apply','/api/v1/update/apply'],
]) {
  const opts = { method, body: method === 'POST' ? '{"force":true}' : undefined };
  window.sidecar.fetch(path, opts);
  const actual = calls.pop();
  assert.strictEqual(actual.path, target);
  assert.strictEqual(actual.opts, opts);
}
`
	cmd := exec.Command(node, "-e", script, studioPrelude)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Studio browser routes: %v\n%s", err, out)
	}
}

func TestStudioModelPricingEditor(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
let focused = null;
const node = (value = '') => ({ value, checked: false, validity: { badInput: false }, listeners: {}, matches: () => false, focus() { focused = this; }, addEventListener(k, fn) { this.listeners[k] = fn; } });
const controls = {};
for (const [key, value] of Object.entries({'.m-id':'model', '.m-alias':'model', '.m-name':'Model', '.m-ctx':'64000', '.m-max':'8000', '.m-think-mode':'off', '.m-effort':'high', '.m-budget':'0', '.m-efforts':'low, high', '.m-system-prompt':'', '.m-compaction-effort':'', '.m-price-in':'', '.m-price-out':'', '.m-price-cache':'', '.m-price-cache-create':''})) controls[key] = node(value);
for (const key of ['.m-in-text', '.m-in-img', '.m-in-vid', '.m-tools', '.m-preserve-reasoning', '.m-role-orch', '.m-role-exec']) controls[key] = node();
const errorClasses = new Set();
controls['.m-price-err'] = node();
controls['.m-price-err'].classList = {
  toggle(name, force) { const on = force === undefined ? !errorClasses.has(name) : !!force; if (on) errorClasses.add(name); else errorClasses.delete(name); return on; },
  contains(name) { return errorClasses.has(name); },
  add(name) { errorClasses.add(name); }, remove(name) { errorClasses.delete(name); },
};
controls['.m-in-text'].checked = controls['.m-tools'].checked = controls['.m-preserve-reasoning'].checked = controls['.m-role-orch'].checked = controls['.m-role-exec'].checked = true;
const adv = { dataset: { mi: '0' }, querySelector: s => controls[s] || null, querySelectorAll: () => Object.entries(controls).filter(([key]) => key !== '.m-price-err').map(([, value]) => value) };
const itemNodes = { '.m-en': node(), '.model-adv': adv, '.m-test': node(), '.m-del': node() };
const item = { dataset: { mi: '0' }, querySelector: s => itemNodes[s] || adv.querySelector(s) };
const providerFields = {};
for (const [key, value] of Object.entries({'.p-id':'p', '.p-name':'Provider', '.p-url':'https://example.test', '.p-api':'openai-compatible', '.p-auth':'none', '.p-key':''})) providerFields[key] = node(value);
const body = { querySelector: s => providerFields[s] || null, querySelectorAll: () => [] };
const cardNodes = { '.p-en': node(), '.prov-body': body, '.p-toggle': node(), '.p-probe': node(), '.p-test-tools': node(), '.p-fetch-models': node(), '.p-del': node(), '.m-quick-id': node(), '.m-quick-add': node() };
const card = { dataset: { pi: '0', pid: 'p' }, querySelector: s => cardNodes[s] || item.querySelector(s), querySelectorAll: s => s === '.model-item' ? [item] : (s === '.prov-body input, .prov-body select' ? Object.values(providerFields) : []) };
const document = { documentElement: { dataset: {} }, activeElement: null, querySelector: () => null, querySelectorAll: s => (s === '.prov-card' || s === '#providers-list .prov-card') ? [card] : [] };
const ctx = { console, document, window: { confirm: () => true }, setInterval: () => {} };
vm.runInNewContext(source + '\nrenderProviders = () => {}; rerenderRoutingFormPreservingDrafts = () => {}; markDirty = () => {}; toast = msg => { globalThis.message = msg; }; setTab = tab => { globalThis.selectedTab = tab; }; globalThis.test = { state, bindProviderEvents, renderModelRow, setLang, saveConfig };', ctx);
const { state, bindProviderEvents, renderModelRow, setLang, saveConfig } = ctx.test;
const model = { id: 'model', enabled: true, tags: ['fast', 'special'], inputs: ['text'], supportsTools: true };
const provider = { id: 'p', models: [model] }; state.config = { providers: [provider] };
const rendered = renderModelRow(provider, model, 0);
const errorTag = html => { const tag = html.match(/<div class="(m-price-err[^"]*)" role="alert"([^>]*)>/); assert.ok(tag); return { classes: tag[1].split(/\s+/), attrs: tag[2] }; };
const initialError = errorTag(rendered);
assert.ok(initialError.classes.includes('hidden'), 'valid render must include hidden class');
assert.match(initialError.attrs, /\bhidden\b/, 'valid render must include hidden attribute');
initialError.classes.forEach(name => errorClasses.add(name));
controls['.m-price-err'].hidden = true;
assert.match(rendered, /class="m-price-in"/);
assert.match(rendered, /class="m-price-cache-create"/);
for (const name of ['in', 'out', 'cache', 'cache-create']) assert.match(rendered, new RegExp('type="text" inputmode="decimal" class="m-price-' + name + '"'));
assert.match(rendered, /class="m-preserve-reasoning"/);
state.lang = 'vi';
const viRendered = renderModelRow(provider, model, 0);
assert.match(viRendered, /Giá ghi bộ đệm/);
assert.match(viRendered, /Giữ reasoning_content/);
state.lang = 'en';
bindProviderEvents();
const priceKeys = ['.m-price-in', '.m-price-out', '.m-price-cache', '.m-price-cache-create'];
const setPrices = values => priceKeys.forEach((key, i) => { controls[key].value = values[i]; controls[key].validity.badInput = false; });
const sync = () => controls['.m-price-in'].listeners.input();
for (const [values, expected] of [
  [['1','','',''], '{"inputPerM":1,"outputPerM":0,"cacheReadPerM":0}'],
  [['','1','',''], '{"inputPerM":0,"outputPerM":1,"cacheReadPerM":0}'],
  [['','','0.2',''], '{"inputPerM":0,"outputPerM":0,"cacheReadPerM":0.2}'],
  [['','','','0.5'], '{"inputPerM":0,"outputPerM":0,"cacheReadPerM":0,"cacheCreatePerM":0.5}'],
]) {
  setPrices(values); sync();
  assert.strictEqual(JSON.stringify(model.pricing), expected, 'valid partial price must be retained');
}
setPrices(['1.2','3.4','','0.5']); sync();
assert.strictEqual(model.preserveReasoning, true);
const lastValid = '{"inputPerM":1.2,"outputPerM":3.4,"cacheReadPerM":0,"cacheCreatePerM":0.5}';
assert.strictEqual(JSON.stringify(model.pricing), lastValid);
for (const invalid of ['-1', '-', '1e', 'NaN', '0x10', '0b10', '0o10', 'badInput']) {
  setPrices([invalid === 'badInput' ? '' : invalid, '3.4', '', '0.5']);
  controls['.m-price-in'].validity.badInput = invalid === 'badInput'; sync();
  assert.strictEqual(JSON.stringify(model.pricing), lastValid, 'invalid draft must retain last valid price');
  assert.ok(state.pricingDrafts['p::model'], 'invalid draft must be tracked');
  if (invalid !== 'badInput') assert.strictEqual(state.pricingDrafts['p::model'].values[0], invalid, 'invalid raw text must be retained');
  const invalidError = errorTag(renderModelRow(provider, model, 0));
  assert.ok(!invalidError.classes.includes('hidden'), 'invalid render must not have hidden class');
  assert.doesNotMatch(invalidError.attrs, /\bhidden\b/, 'invalid render must not have hidden attribute');
  assert.strictEqual(controls['.m-price-err'].hidden, false);
  assert.strictEqual(controls['.m-price-err'].classList.contains('hidden'), false);
  assert.ok(controls['.m-price-err'].textContent);
}
setPrices(['-1','3.4','','0.5']); sync();
assert.match(renderModelRow(provider, model, 0), /class="m-price-in"[^>]*value="-1"/);
setLang('vi');
assert.ok(state.pricingDrafts['p::model'], 'language change must retain invalid draft');
assert.match(renderModelRow(provider, model, 0), /giá/i);
(async () => {
  let sends = 0; ctx.api = async () => { sends++; throw Error('invalid pricing must not save'); };
  assert.strictEqual(await saveConfig(), false);
  assert.strictEqual(sends, 0); assert.strictEqual(ctx.selectedTab, 'connect');
  assert.ok(state.openSettings.p && state.openModel['p::model']);
  assert.strictEqual(focused, controls['.m-price-in']); assert.match(ctx.message, /giá/i);
  controls['.m-id'].value = 'renamed'; controls['.m-id'].listeners.input();
  assert.ok(state.pricingDrafts['p::renamed']); assert.strictEqual(state.pricingDrafts['p::model'], undefined);
  providerFields['.p-id'].value = 'renamed-provider'; providerFields['.p-id'].listeners.input();
  assert.ok(state.pricingDrafts['renamed-provider::renamed']); assert.strictEqual(state.pricingDrafts['p::renamed'], undefined);
  setPrices(['1.2','3.4','','']); sync();
  assert.strictEqual(controls['.m-price-err'].hidden, true);
  assert.strictEqual(controls['.m-price-err'].classList.contains('hidden'), true);
  assert.strictEqual(controls['.m-price-err'].textContent, '');
  assert.strictEqual(state.pricingDrafts['renamed-provider::renamed'], undefined, 'fixed draft must clear');
  assert.strictEqual(JSON.stringify(model.pricing), '{"inputPerM":1.2,"outputPerM":3.4,"cacheReadPerM":0}');
  setPrices(['','','','']); sync(); assert.strictEqual(model.pricing, undefined);
  setPrices(['-1','','','']); sync(); itemNodes['.m-del'].onclick();
  assert.strictEqual(state.pricingDrafts['renamed-provider::renamed'], undefined, 'deleted model must clear draft');
  provider.models.push(model); setPrices(['-1','','','']); sync(); cardNodes['.p-del'].onclick();
  assert.strictEqual(state.pricingDrafts['renamed-provider::renamed'], undefined, 'deleted provider must clear draft');
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioPricingDraftsResetOnCleanReloadAndImport(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = { '#transfer-data': { value: '{"providers":[]}' }, '#transfer-mode': { value: 'merge' } };
const ctx = { console, document: { querySelector: s => nodes[s] || null, querySelectorAll: () => [] }, window: { confirm: () => true }, setInterval() {} };
vm.runInNewContext(source + '\nrenderAll = () => {}; renderModelCatalog = () => {}; renderProviders = () => {}; renderRoutingForm = () => {}; renderHeaderAndAlerts = () => {}; refreshKiroStatus = () => {}; toast = () => {}; markDirty = dirty => { state.dirty = dirty; }; globalThis.test = { state, loadAll, importConfigFromTransfer };', ctx);
const { state, loadAll, importConfigFromTransfer } = ctx.test;
const draft = () => ({ 'p::m': { values: ['-1','','',''], invalidIndex: 0 } });
state.config = { providers: [] }; state.pricingDrafts = draft(); state.dirty = false;
ctx.api = async path => path === '/api/config' ? { config: { providers: [{ id:'fresh', models:[] }] } } : (path === '/api/presets' ? { presets:{} } : {});
(async () => {
  await loadAll();
  assert.deepStrictEqual(Object.keys(state.pricingDrafts), [], 'clean reload clears old invalid drafts');
  state.pricingDrafts = draft(); state.dirty = true;
  await loadAll(true);
  assert.ok(state.pricingDrafts['p::m'], 'polling must preserve an unsaved invalid draft');
  ctx.api = async path => path === '/api/config/import' ? { config: { providers: [] } } : {};
  ctx.loadAll = async () => {};
  await importConfigFromTransfer();
  assert.deepStrictEqual(Object.keys(state.pricingDrafts), [], 'completed import clears discarded invalid drafts');
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateDraftBindings(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const ids = ['rt-default','rt-flash','rt-flash-lite','rt-pro','rt-bg-model','rt-mm-model','rt-bg-guard','rt-bg-effort','rt-compaction-effort','rt-mm-route','rt-fallback-enabled','rt-fallback-order','rt-prompt-cache','rt-subagent-enabled','gd-rpm','gd-concurrent','gd-breaker-limit','gd-breaker-cooldown','gd-retries','srv-port','srv-allow-lan','agy-settings-path','agy-prefix','agy-ide-settings-path','agy-unlock-orch','agy-enable-trim','upd-mode','upd-interval','upd-repo','upd-force'];
for (const id of ['upd-mode','upd-interval','upd-repo','upd-force']) assert.ok(html.includes('id="' + id + '"'), 'missing ' + id);
const elements = {};
for (const id of ids) elements['#' + id] = { id, value: '', checked: false, type: id === 'upd-force' || id.startsWith('agy-') ? 'checkbox' : 'text', closest: s => id === 'upd-force' && s === '#upd-actions' ? {} : null };
elements['#sub-routing'] = { querySelectorAll: () => [] };
elements['#sub-integration'] = { querySelectorAll: () => [] };
elements['#panel-advanced'] = { querySelectorAll: () => ['upd-mode','upd-interval','upd-repo','upd-force'].map(id => elements['#' + id]) };
const ctx = { console, setInterval: () => {}, document: { activeElement: null, querySelector: s => elements[s] || null } };
vm.runInNewContext(source + '\nfillSelect = (el, value) => { el.value = value; }; renderSubagentRoutingForm = () => {}; globalThis.test = { state, renderRoutingForm, collectRoutingAndSync, captureRoutingFormValues };', ctx);
const { state, renderRoutingForm, collectRoutingAndSync, captureRoutingFormValues } = ctx.test;
state.config = { providers: [], routing: {}, guardrails: {}, server: {}, antigravity: {}, update: { mode: 'auto-stage', checkIntervalHours: 24, repository: 'owner/repo' } };
renderRoutingForm();
assert.strictEqual(elements['#upd-mode'].value, 'auto-stage'); assert.strictEqual(elements['#upd-interval'].value, 24); assert.strictEqual(elements['#upd-repo'].value, 'owner/repo');
elements['#upd-mode'].value = 'off'; elements['#upd-interval'].value = '12'; elements['#upd-repo'].value = 'other/repo';
const captured = captureRoutingFormValues().values;
assert.strictEqual(captured['upd-mode'].value, 'off'); assert.strictEqual(captured['upd-force'], undefined);
collectRoutingAndSync();
assert.strictEqual(JSON.stringify(state.config.update), '{"mode":"off","checkIntervalHours":12,"repository":"other/repo"}');
`)
}

func TestStudioUpdateSettingsRefreshFormOnPoll(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {};
const generic = () => ({ textContent: '', contains: () => false, querySelector: () => null });
const document = { activeElement: null, querySelector: s => nodes[s] || (nodes[s] = generic()) };
const ctx = { console, document, setInterval: () => {} };
vm.runInNewContext(source + '\nrenderHeaderAndAlerts = () => {}; renderPresetOptions = () => {}; renderModelCatalog = () => {}; renderUsage = () => {}; renderActivity = () => {}; renderSubagentStats = () => {}; renderIntegration = () => {}; renderChatGPTAccounts = () => {}; renderProviders = () => {}; globalThis.test = { state, renderAll };', ctx);
let renders = 0; ctx.renderRoutingForm = () => { renders++; };
ctx.test.state.overview = {}; ctx.test.state.config = { providers: [], routing: {}, guardrails: {}, server: {}, antigravity: {}, update: { mode: 'notify', checkIntervalHours: 6, repository: 'owner/repo' } };
ctx.test.renderAll(true); assert.strictEqual(renders, 1);
ctx.test.state.config.update.mode = 'off'; ctx.test.renderAll(true);
assert.strictEqual(renders, 2, 'external update settings changes must refresh the form');
`)
}

const studioUpdateRepositoryFixture = `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const source = fs.readFileSync(process.argv[1], 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {}, copied = [], confirms = [], messages = [], calls = [];
function node(id) {
  const classes = new Set();
  return { id, value: '', textContent: '', innerHTML: '', hidden: false, disabled: false, checked: false, dataset: {}, listeners: {}, type: 'text', tagName: 'INPUT', options: [],
    classList: { add: x => classes.add(x), remove: x => classes.delete(x), toggle(x, on) { if (on) classes.add(x); else classes.delete(x); }, contains: x => classes.has(x) },
    addEventListener(k, fn) { this.listeners[k] = fn; }, setAttribute() {}, closest: () => null, contains: () => false, querySelector: () => null, querySelectorAll: () => [], appendChild() {} };
}
const document = { documentElement: { dataset: {} }, body: {}, activeElement: null,
  querySelector(s) { return nodes[s] || (nodes[s] = node(s.slice(1))); }, querySelectorAll: () => [], getElementById(id) { return this.querySelector('#' + id); } };
const repoInput = document.querySelector('#upd-repo');
document.querySelector('#panel-advanced').querySelectorAll = () => [repoInput];
const navigator = { clipboard: { async writeText(text) { copied.push(text); } } };
const ctx = { console, document, navigator, window: { navigator: { platform: 'Win32' }, confirm: text => { confirms.push(text); return true; } }, setInterval() {} };
vm.runInNewContext(source + '\nfillSelect = (el, value) => { el.value = value; }; renderSubagentRoutingForm = () => {}; renderSubagentDiagnostics = () => {}; renderSubagentStats = () => {}; updateSubagentGridEnabled = () => {}; renderProviders = () => {}; refreshKiroStatus = () => {}; renderHeaderAndAlerts = () => {}; renderModelCatalog = () => {}; renderUsage = () => {}; renderActivity = () => {}; renderIntegration = () => {}; renderChatGPTAccounts = () => {}; updateThemeButton = () => {}; validateSubagentEffortSelections = () => null; collectRoutingAndSync = () => { state.config.update.repository = $("#upd-repo").value; }; markDirty = dirty => { state.dirty = dirty; }; renderAll = () => { if (!state.dirty && state.config) renderRoutingForm(); renderUpdateStatusPanel(); renderUpdateBanner(); }; globalThis.test = { state, loadAll, loadUpdateStatus, checkForUpdates, applyUpdate, saveConfig, importConfigFromTransfer, toggleCatalogModel, renderUpdateBanner, renderUpdateStatusPanel, copyUpdateCommand, setLang };', ctx);
const { state, loadAll, loadUpdateStatus, checkForUpdates, applyUpdate, saveConfig, importConfigFromTransfer, toggleCatalogModel, renderUpdateBanner, copyUpdateCommand, setLang } = ctx.test;
ctx.toast = (msg, kind) => messages.push({ msg, kind });
const config = repository => ({ providers: [], routing: {}, guardrails: {}, server: {}, antigravity: {}, update: { mode: 'notify', repository } });
const status = repository => ({ settings: { mode: 'notify', repository }, update: { currentVersion: '1.0.0' } });
const update = { currentVersion: '1.0.0', latestVersion: '9.9.9', updateAvailable: true };
const deferred = () => { let resolve, reject; const promise = new Promise((a, b) => { resolve = a; reject = b; }); return { promise, resolve, reject }; };
async function initialize(repository = 'owner/A') {
  ctx.api = async (path, method, body) => {
    if (path === '/api/config') return { config: config(repository) };
    if (path === '/api/overview') return { version: '1.0.0', update: null };
    if (path === '/api/presets') return { presets: {} };
    throw Error('unexpected initialization request ' + path);
  };
  await loadAll(false);
}
function edit(value) { repoInput.value = value; repoInput.dataset.edited = '1'; }
`

func TestStudioUpdateUnknownOrOfflineFailsClosedENAndVI(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    for (const offline of [false, true]) {
      state.lang = lang; state.offline = offline; state.savedUpdateRepo = offline ? 'owner/A' : '';
      state.config = null; state.updateStatus = null; state.overview = { version: '1.0.0', update }; edit('owner/A');
      calls.length = confirms.length = messages.length = copied.length = 0;
      ctx.api = async path => { calls.push(path); return {}; };
      renderUpdateBanner();
      await checkForUpdates(); await applyUpdate();
      assert.deepStrictEqual(calls, [], 'unknown or offline must not send requests');
      assert.deepStrictEqual(confirms, [], 'unknown or offline must not prompt');
      assert.strictEqual(messages.length, 2); for (const message of messages) assert.strictEqual(message.kind, 'err');
      const copy = document.querySelector('#btn-update-copy'), row = document.querySelector('#update-banner-cmd-row');
      assert.ok(copy.disabled || row.hidden || row.classList.contains('hidden'), 'unsafe copy is unavailable');
    }
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateFailedSaveKeepsCommittedRepository(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A'); state.updateStatus = null; edit('owner/B');
  calls.length = 0; ctx.api = async (path, method, body) => {
    calls.push({ path, method, body });
    if (path === '/api/config' && method === 'PUT') throw Error('save rejected');
    if (path === '/api/update/check') return update;
    if (path === '/api/update/status') return status('owner/A');
    if (path === '/api/update/apply') return { result: { applied: true, repository: 'owner/A' } };
    throw Error('unexpected request ' + path);
  };
  assert.strictEqual(await saveConfig(), false); assert.strictEqual(state.savedUpdateRepo, 'owner/A');
  calls.length = confirms.length = messages.length = 0;
  await checkForUpdates(); await applyUpdate();
  assert.strictEqual(calls.length, 0, 'failed save must not make draft authoritative'); assert.strictEqual(confirms.length, 0);
  edit('owner/A'); await checkForUpdates(); await applyUpdate();
  assert.ok(calls.some(c => c.path === '/api/update/check'));
  const apply = calls.find(c => c.path === '/api/update/apply'); assert.ok(apply); assert.strictEqual(apply.body.repository, 'owner/A');
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateExternalRepositoryChangeInvalidatesOldResults(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A'); state.updateStatus = { ...status('owner/A'), update }; state.overview.update = update;
  calls.length = 0;
  ctx.api = async (path, method) => {
    calls.push({ path, method });
    if (path === '/api/config') return { config: config('owner/B') };
    if (path === '/api/overview') return { version: '1.0.0', update };
    if (path === '/api/presets') return { presets: {} };
    if (path === '/api/update/status') return status('owner/B');
    throw Error('unexpected request ' + path);
  };
  await loadAll(true); await Promise.resolve(); await Promise.resolve();
  assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(repoInput.value, 'owner/B');
  assert.ok(!state.overview.update || !state.overview.update.latestVersion);
  assert.ok(!state.updateStatus.update || !state.updateStatus.update.latestVersion);
  assert.ok(calls.some(c => c.path === '/api/update/status'), 'loaded status must refresh');
  edit('owner/A'); calls.length = confirms.length = 0;
  await checkForUpdates(); await applyUpdate();
  assert.strictEqual(calls.length, 0); assert.strictEqual(confirms.length, 0);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateBlocksWhileSaveOrUpdateActionsArePending(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A'); state.updateStatus = status('owner/A');
  const saving = deferred(), checking = deferred(), applying = deferred();
  let checkPending = false, applyPending = false;
  ctx.api = async (path, method, body) => {
    calls.push({ path, method, body });
    if (path === '/api/config' && method === 'PUT') return saving.promise;
    if (path === '/api/config') return { config: config('owner/B') };
    if (path === '/api/overview') return { version: '1.0.0', update: null };
    if (path === '/api/presets') return { presets: {} };
    if (path === '/api/update/status') return status(state.savedUpdateRepo || 'owner/A');
    if (path === '/api/update/check') return checkPending ? checking.promise : update;
    if (path === '/api/update/apply') return applyPending ? applying.promise : { result: { applied: true } };
    throw Error('unexpected request ' + path);
  };
  edit('owner/B'); state.dirty = true;
  const save = saveConfig(); await Promise.resolve(); edit('owner/A'); state.draftSeq++;
  const before = calls.length; confirms.length = 0;
  await checkForUpdates(); await applyUpdate();
  assert.strictEqual(calls.length, before, 'pending save blocks update requests'); assert.strictEqual(confirms.length, 0);
  saving.resolve({ config: config('owner/B') }); assert.strictEqual(await save, true);
  edit('owner/B'); state.dirty = false;
  checkPending = true; const check = checkForUpdates(); await Promise.resolve();
  assert.strictEqual(document.querySelector('#btn-apply-update').disabled, true, 'pending check disables apply');
  const beforeApply = calls.length; confirms.length = 0; await applyUpdate();
  assert.strictEqual(calls.length, beforeApply); assert.strictEqual(confirms.length, 0);
  checking.resolve(update); await check;
  checkPending = false; applyPending = true; const apply = applyUpdate(); await Promise.resolve();
  assert.strictEqual(document.querySelector('#btn-check-update').disabled, true); assert.strictEqual(document.querySelector('#btn-update-check').disabled, true);
  const beforeCheck = calls.length; await checkForUpdates(); assert.strictEqual(calls.length, beforeCheck);
  applying.resolve({ result: { applied: true, repository: 'owner/B' } }); await apply;
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateDiscardsOldCheckAndStatusAfterSaveAndImport(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A'); state.updateStatus = { ...status('owner/A'), update }; state.overview.update = update;
  const oldCheck = deferred(), oldStatus = deferred(); let statusCalls = 0, persisted = 'owner/A';
  ctx.api = async (path, method, body) => {
    calls.push({ path, method, body });
    if (path === '/api/update/check') return oldCheck.promise;
    if (path === '/api/update/status') return ++statusCalls === 1 ? oldStatus.promise : status(persisted);
    if (path === '/api/config' && method === 'PUT') { persisted = body.update.repository; return { config: config(persisted) }; }
    if (path === '/api/config/import') { persisted = 'owner/C'; return { config: config(persisted) }; }
    if (path === '/api/config') return { config: config(persisted) };
    if (path === '/api/overview') return { version: '1.0.0', update: null };
    if (path === '/api/presets') return { presets: {} };
    throw Error('unexpected request ' + path);
  };
  const checking = checkForUpdates(); const loading = loadUpdateStatus(); await Promise.resolve();
  edit('owner/B'); assert.strictEqual(await saveConfig(), true); assert.strictEqual(state.savedUpdateRepo, 'owner/B');
  oldCheck.resolve(update); await checking;
  assert.ok(!state.overview.update || !state.overview.update.latestVersion, 'old A check must not reappear under B');
  document.querySelector('#transfer-data').value = '{}'; document.querySelector('#transfer-mode').value = 'merge';
  await importConfigFromTransfer(); assert.strictEqual(state.savedUpdateRepo, 'owner/C');
  oldStatus.resolve({ ...status('owner/A'), update }); await loading;
  assert.strictEqual(state.updateStatus.settings.repository, 'owner/C', 'old A status must not replace C');
  assert.ok(!state.overview.update || !state.overview.update.latestVersion);
  assert.doesNotMatch(document.querySelector('#update-banner-title').textContent + document.querySelector('#update-banner-text').textContent, /9\.9\.9/);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateBannerCommandFollowsSavedRepositoryENAndVI(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.dirty = false; state.offline = false;
    await initialize('minhdevtry/agy-byom'); state.overview.update = update;
    for (const [platform, pattern] of [['Win32', /get\.ps1/], ['Linux', /get\.sh/]]) {
      ctx.window.navigator.platform = platform; copied.length = 0; renderUpdateBanner();
      assert.match(document.querySelector('#update-banner-cmd').textContent, pattern);
      assert.strictEqual(document.querySelector('#btn-update-copy').disabled, false);
      await copyUpdateCommand(); assert.strictEqual(copied.length, 1); assert.match(copied[0], pattern);
    }
    await initialize('owner/B'); state.overview.update = update; copied.length = 0; renderUpdateBanner();
    assert.strictEqual(document.querySelector('#update-banner-cmd').textContent, 'agy-byom update --repo owner/B');
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, false);
    await copyUpdateCommand(); assert.deepStrictEqual(copied, ['agy-byom update --repo owner/B']);
    edit('owner/C'); copied.length = 0; renderUpdateBanner();
    const row = document.querySelector('#update-banner-cmd-row');
    assert.strictEqual(document.querySelector('#update-banner-cmd').textContent, '');
    assert.strictEqual(row.hidden, true); assert.strictEqual(row.classList.contains('hidden'), true);
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, true);
    await copyUpdateCommand(); assert.deepStrictEqual(copied, []);
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateEmptyRepositoryDraftSurvivesLanguageSwitch(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A'); state.updateStatus = { ...status('owner/A'), update }; state.overview.update = update;
  edit(''); state.dirty = true; setLang('vi');
  assert.strictEqual(repoInput.value, ''); assert.strictEqual(repoInput.dataset.edited, '1');
  assert.match(document.querySelector('#update-detail-box').textContent, /chưa lưu/i);
  assert.match(document.querySelector('#update-banner-title').textContent + document.querySelector('#update-banner-text').textContent, /chưa lưu/i);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateToggleCatalogModelUpdatesSavedRepository(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  await initialize('owner/A');
  state.config.providers = [{ id: 'p', models: [{ id: 'm', enabled: false }] }];
  state.updateStatus = { ...status('owner/A'), update }; state.overview.update = update;
  const remote = config('owner/B'); remote.providers = [{ id: 'p', models: [{ id: 'm', enabled: false }] }];
  ctx.api = async (path, method, body) => {
    calls.push({ path, method, body });
    if (path === '/api/config' && method === 'PUT') return { config: body };
    if (path === '/api/config') return { config: remote };
    if (path === '/api/overview') return { version: '1.0.0', update: null };
    if (path === '/api/presets') return { presets: {} };
    if (path === '/api/update/status') return status('owner/B');
    throw Error('unexpected request ' + path);
  };
  await toggleCatalogModel('p', 'm', { checked: true, disabled: false });
  assert.ok(calls.some(c => c.path === '/api/config' && c.method === 'PUT'), 'model toggle must save');
  assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(state.savingConfig, false);
  assert.ok(!state.overview.update || !state.overview.update.latestVersion);
  assert.ok(!state.updateStatus.update || !state.updateStatus.update.latestVersion);
  edit('owner/A'); calls.length = confirms.length = 0;
  await checkForUpdates(); await applyUpdate();
  assert.strictEqual(calls.length, 0); assert.strictEqual(confirms.length, 0);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdatePollTracksRepositoryWithDirtyAndCleanDrafts(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.dirty = false; state.savedUpdateRepo = ''; state.updateStatus = null;
    await initialize('owner/A'); edit('owner/A'); state.dirty = true;
    calls.length = confirms.length = copied.length = messages.length = 0;
    ctx.api = async (path, method, body) => {
      calls.push({ path, method, body });
      if (path === '/api/overview') return { version: '1.0.0', updateRepository: 'owner/B', update };
      if (path === '/api/config') return { config: config('owner/B') };
      if (path === '/api/presets') return { presets: {} };
      if (path === '/api/update/status') return { ...status('owner/B'), update };
      throw Error('unexpected request ' + path);
    };
    await loadAll(true); await Promise.resolve(); await Promise.resolve();
    assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(repoInput.value, 'owner/A');
    assert.match(document.querySelector('#update-banner-title').textContent + document.querySelector('#update-banner-text').textContent, lang === 'en' ? /unsaved/i : /chưa lưu/i);
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, true);
    const before = calls.length; await checkForUpdates(); await applyUpdate(); await copyUpdateCommand();
    assert.strictEqual(calls.length, before); assert.strictEqual(confirms.length, 0); assert.deepStrictEqual(copied, []);
    state.dirty = false; await loadAll(true); await Promise.resolve();
    assert.strictEqual(repoInput.value, 'owner/B'); assert.strictEqual(state.savedUpdateRepo, 'owner/B');
    renderUpdateBanner();
    assert.strictEqual(document.querySelector('#update-banner-cmd').textContent, 'agy-byom update --repo owner/B');
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, false);
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdatePollHandlesSkewedOverviewAndConfig(t *testing.T) {
	t.Run("known repository", func(t *testing.T) {
		runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.dirty = false; state.savingConfig = false; state.savedUpdateRepo = ''; state.updateStatus = null;
    await initialize('owner/A'); state.updateStatus = status('owner/A');
    const pending = deferred(); let configRepo = 'owner/A';
    ctx.api = async path => {
      if (path === '/api/config') return { config: config(configRepo) };
      if (path === '/api/overview') return { version: '1.0.0', updateRepository: 'owner/B', update };
      if (path === '/api/presets') return { presets: {} };
      if (path === '/api/update/status') return pending.promise;
      throw Error('unexpected request ' + path);
    };
    await loadAll(false);
    assert.strictEqual(state.overview.update, null, 'skewed overview must not be attributed to A');
    const banner = document.querySelector('#update-banner');
    const title = document.querySelector('#update-banner-title'), text = document.querySelector('#update-banner-text'), cmd = document.querySelector('#update-banner-cmd');
    assert.ok(banner.hidden || !/9\.9\.9/.test(title.textContent + text.textContent) || cmd.textContent !== 'agy-byom update --repo owner/A');
    pending.resolve({ ...status('owner/B'), update }); await new Promise(resolve => setImmediate(resolve));
    assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(repoInput.value, 'owner/A');
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, true);
    assert.match(title.textContent + text.textContent, lang === 'en' ? /unsaved/i : /chưa lưu/i);
    assert.doesNotMatch(title.textContent + text.textContent, /9\.9\.9/);
    configRepo = 'owner/B'; await loadAll(true); await new Promise(resolve => setImmediate(resolve));
    assert.strictEqual(repoInput.value, 'owner/B');
    assert.match(title.textContent + text.textContent, /9\.9\.9/);
    assert.strictEqual(cmd.textContent, 'agy-byom update --repo owner/B');
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, false);
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
	})
	t.Run("first load", func(t *testing.T) {
		runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.dirty = false; state.savingConfig = false; state.config = null; state.savedUpdateRepo = ''; state.updateStatus = null;
    const pending = deferred();
    ctx.api = async path => {
      if (path === '/api/config') return { config: config('owner/A') };
      if (path === '/api/overview') return { version: '1.0.0', updateRepository: 'owner/B', update };
      if (path === '/api/presets') return { presets: {} };
      if (path === '/api/update/status') return pending.promise;
      throw Error('unexpected request ' + path);
    };
    await loadAll(false);
    assert.strictEqual(state.overview.update, null, 'first load must not attribute B to A');
    const banner = document.querySelector('#update-banner');
    const content = document.querySelector('#update-banner-title').textContent + document.querySelector('#update-banner-text').textContent;
    assert.ok(banner.hidden || !/9\.9\.9/.test(content) || document.querySelector('#update-banner-cmd').textContent !== 'agy-byom update --repo owner/A');
    pending.resolve({ ...status('owner/B'), update }); await new Promise(resolve => setImmediate(resolve));
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
	})
	t.Run("save in flight", func(t *testing.T) {
		runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.dirty = false; state.savingConfig = false; state.savedUpdateRepo = ''; state.updateStatus = null;
    await initialize('owner/A'); state.savingConfig = true;
    ctx.api = async path => {
      if (path === '/api/overview') return { version: '1.0.0', updateRepository: 'owner/B', update };
      if (path === '/api/presets') return { presets: {} };
      throw Error('unexpected request ' + path);
    };
    await loadAll(true);
    assert.strictEqual(state.savedUpdateRepo, 'owner/A');
    assert.strictEqual(state.overview.update, null, 'poll during save must not attribute B to A');
    state.savingConfig = false;
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
	})
}

func TestStudioUpdateConflictsSyncRepositoryBetweenPolls(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  for (const action of ['check', 'apply']) {
    state.dirty = false; state.savedUpdateRepo = ''; state.updateStatus = null; await initialize('owner/A');
    state.updateStatus = status('owner/A'); calls.length = messages.length = 0;
    ctx.api = async (path, method, body) => {
      calls.push({ path, method, body });
      if (path === '/api/update/' + action) throw Object.assign(Error('Repository changed'), { status: 409, data: { repository: 'owner/B' } });
      if (path === '/api/update/status') return status('owner/B');
      throw Error('unexpected request ' + path);
    };
    if (action === 'check') await checkForUpdates(); else await applyUpdate();
    const request = calls.find(c => c.path === '/api/update/' + action);
    assert.ok(request); assert.strictEqual(request.body.expectedRepository, 'owner/A');
    assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(repoInput.value, 'owner/A');
    assert.match(document.querySelector('#update-banner-title').textContent + document.querySelector('#update-banner-text').textContent, /unsaved/i);
    assert.strictEqual(document.querySelector('#btn-update-copy').disabled, true);
    assert.ok(messages.some(m => m.kind === 'err' && /Repository changed/.test(m.msg)));
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateApplyResultSurvivesConcurrentConfigChanges(t *testing.T) {
	runStudioScript(t, studioUpdateRepositoryFixture+`
(async () => {
  state.lang = 'en';
  for (const change of ['save', 'import', 'toggle']) for (const applied of [true, false]) {
    state.dirty = false; state.savedUpdateRepo = ''; state.updateStatus = null;
    await initialize('owner/A'); state.updateStatus = status('owner/A');
    state.config.providers = [{ id: 'p', models: [{ id: 'm', enabled: false }] }];
    const remote = config('owner/B'); remote.providers = [{ id: 'p', models: [{ id: 'm', enabled: false }] }];
    const pending = deferred(); let resultCommitted = false, statusCalls = 0;
    const result = applied ? { repository: 'owner/A', applied: true, restartRequired: true } : { repository: 'owner/A', upToDate: true };
    calls.length = messages.length = 0;
    ctx.api = async (path, method, body) => {
      calls.push({ path, method, body });
      if (path === '/api/update/apply') return pending.promise;
      if (path === '/api/update/status') {
        statusCalls++;
        return { ...status('owner/B'), lastResult: resultCommitted ? result : null, restartRequired: resultCommitted && applied };
      }
      if (path === '/api/config/import') return { config: remote };
      if (path === '/api/config' && method === 'PUT') return { config: body };
      if (path === '/api/config') return { config: remote };
      if (path === '/api/overview') return { version: '1.0.0', updateRepository: 'owner/B', update: null };
      if (path === '/api/presets') return { presets: {} };
      throw Error('unexpected request ' + path);
    };
    const applying = applyUpdate(); await Promise.resolve();
    assert.ok(calls.some(c => c.path === '/api/update/apply'));
    if (change === 'save') { edit('owner/B'); state.dirty = true; assert.strictEqual(await saveConfig(), true); }
    if (change === 'import') { document.querySelector('#transfer-data').value = '{}'; document.querySelector('#transfer-mode').value = 'merge'; await importConfigFromTransfer(); }
    if (change === 'toggle') await toggleCatalogModel('p', 'm', { checked: true, disabled: false });
    assert.strictEqual(state.savedUpdateRepo, 'owner/B'); assert.strictEqual(state.updateStatus.settings.repository, 'owner/B');
    const before = statusCalls; resultCommitted = true; pending.resolve({ result }); await applying;
    assert.ok(statusCalls > before, change + ': status refreshed after apply');
    assert.strictEqual(state.updateStatus.settings.repository, 'owner/B');
    const text = document.querySelector('#update-detail-box').textContent;
    if (applied) { assert.strictEqual(state.updateStatus.lastResult.applied, true); assert.match(text, /applied[\s\S]*restart/i); }
    else assert.doesNotMatch(text, /up to date/i, change + ': A must not imply B is current');
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateRepositoryDraftConsistencyENAndVI(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const source = fs.readFileSync(process.argv[1], 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {};
const node = () => ({ value: '', textContent: '', hidden: false, dataset: {}, listeners: {}, classList: { toggle() {}, add() {}, remove() {} }, addEventListener(k, fn) { this.listeners[k] = fn; } });
const document = { documentElement: {}, querySelector: s => nodes[s] || (nodes[s] = node()), querySelectorAll: () => [] };
const confirms = [], calls = [], messages = [];
const ctx = { console, document, window: { navigator: { platform: 'Win32' }, confirm: text => { confirms.push(text); return true; } }, setInterval() {}, requestAnimationFrame() {}, MutationObserver: class { observe() {} } };
vm.runInNewContext(source + '\nsyncTheme = () => {}; loadAll = async () => {}; globalThis.test = { state, init, renderUpdateBanner, renderUpdateStatusPanel, checkForUpdates, applyUpdate };', ctx);
ctx.test.init();
const { state, renderUpdateBanner, renderUpdateStatusPanel, checkForUpdates, applyUpdate } = ctx.test;
const repo = document.querySelector('#upd-repo'), details = document.querySelector('#update-detail-box'), line = document.querySelector('#update-status-line');
const banner = document.querySelector('#update-banner'), title = document.querySelector('#update-banner-title'), text = document.querySelector('#update-banner-text');
const info = { currentVersion: '1.0.0', latestVersion: '9.9.9', updateAvailable: true };
ctx.toast = (msg, kind) => messages.push({ msg, kind });
ctx.api = async (path, method, body) => {
  calls.push({ path, method, body });
  if (path === '/api/update/check') return info;
  if (path === '/api/update/apply') return { result: { applied: true, repository: 'owner/A' } };
  if (path === '/api/update/status') return { settings: { repository: 'owner/A', mode: 'notify' }, update: info };
  throw Error('unexpected API path ' + path);
};
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang; state.config = { update: { repository: 'owner/A' } }; state.savedUpdateRepo = 'owner/A';
    state.updateStatus = { settings: { repository: 'owner/A', mode: 'notify' }, update: info };
    state.overview = { version: '1.0.0', update: info };
    repo.value = ''; delete repo.dataset.edited;
    renderUpdateStatusPanel(); renderUpdateBanner();
    assert.match(details.textContent, /9\.9\.9/, 'untouched blank input must not conceal saved result');
    assert.match(line.textContent, /9\.9\.9/); assert.strictEqual(banner.hidden, false);
    for (const draft of ['owner/B', '']) {
      repo.value = draft;
      assert.strictEqual(typeof repo.listeners.input, 'function', 'repo input listener');
      repo.listeners.input({ target: repo });
      assert.doesNotMatch(details.textContent, /9\.9\.9/, 'stale saved-repo version hidden from panel');
      assert.doesNotMatch(line.textContent, /9\.9\.9/, 'stale version hidden from status line');
      assert.doesNotMatch(title.textContent + text.textContent, /9\.9\.9/, 'stale version hidden from banner');
      assert.strictEqual(banner.hidden, false, 'unsaved repo notice visible in banner');
      for (const content of [details.textContent, line.textContent, title.textContent + text.textContent]) {
        assert.match(content, lang === 'en' ? /unsaved/i : /chưa lưu/i, 'localized unsaved notice');
      }
      assert.match(details.textContent, /owner\/A/);
      if (draft) assert.match(details.textContent, /owner\/B/);
      calls.length = confirms.length = messages.length = 0;
      await checkForUpdates(); await applyUpdate();
      assert.strictEqual(calls.length, 0, 'draft must block both requests');
      assert.strictEqual(confirms.length, 0, 'draft must block confirmation');
      assert.strictEqual(messages.length, 2);
      for (const m of messages) { assert.strictEqual(m.kind, 'err'); assert.match(m.msg, lang === 'en' ? /save/i : /lưu/i); }
    }
    repo.value = 'owner/A';
    assert.strictEqual(typeof repo.listeners.change, 'function', 'repo change listener');
    repo.listeners.change({ target: repo });
    calls.length = confirms.length = messages.length = 0;
    await checkForUpdates(); await applyUpdate();
    const check = calls.find(c => c.path === '/api/update/check' && c.method === 'POST');
    assert.ok(check); assert.strictEqual(check.body.expectedRepository, 'owner/A');
    const apply = calls.find(c => c.path === '/api/update/apply');
    assert.ok(apply); assert.strictEqual(apply.body.repository, 'owner/A'); assert.strictEqual(apply.body.expectedRepository, 'owner/A');
    assert.strictEqual(confirms.length, 1); assert.match(confirms[0], /owner\/A/); assert.match(confirms[0], /9\.9\.9/);
    assert.match(confirms[0], lang === 'en' ? /update/i : /cập nhật/i);
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateRepositorySaveInvalidatesOldResults(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const source = fs.readFileSync(process.argv[1], 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {};
const node = () => ({ value: '', textContent: '', dataset: {}, classList: { toggle() {}, add() {}, remove() {} } });
const document = { querySelector: s => nodes[s] || (nodes[s] = node()), querySelectorAll: () => [] };
const ctx = { console, document, window: { navigator: { platform: 'Win32' } }, setInterval() {} };
vm.runInNewContext(source + '\nvalidateSubagentEffortSelections = () => null; collectRoutingAndSync = () => { state.config.update.repository = $("#upd-repo").value; }; renderHeaderAndAlerts = () => {}; renderModelCatalog = () => {}; loadAll = async () => {}; markDirty = dirty => { state.dirty = dirty; }; toast = () => {}; globalThis.test = { state, saveConfig };', ctx);
const { state, saveConfig } = ctx.test, repo = document.querySelector('#upd-repo');
(async () => {
  for (const newerDraft of [false, true]) {
    state.config = { providers: [], update: { repository: 'owner/A' } }; state.pricingDrafts = {}; state.savedUpdateRepo = 'owner/A';
    state.updateStatus = { settings: { repository: 'owner/A' }, update: { latestVersion: '9.9.9', updateAvailable: true } };
    state.overview = { version: '1.0.0', update: { latestVersion: '9.9.9', updateAvailable: true } };
    state.savingConfig = false; state.draftSeq = 0; repo.value = 'owner/B'; repo.dataset.edited = '1';
    let refreshed = false, inspectionError;
    ctx.api = async (path, method, body) => {
      if (path === '/api/config') {
        try { assert.strictEqual(method, 'PUT'); assert.strictEqual(body.update.repository, 'owner/B'); } catch (err) { inspectionError = err; }
        if (newerDraft) { repo.value = 'owner/C'; state.config.update.repository = 'owner/C'; state.draftSeq++; }
        return { config: { providers: [], update: { repository: 'owner/B' } } };
      }
      if (path === '/api/update/status') {
        refreshed = true;
        try { assert.ok(!state.updateStatus || !state.updateStatus.update?.latestVersion, 'saved-repo status cleared before refresh'); assert.ok(!state.overview.update, 'saved-repo overview cleared before refresh'); } catch (err) { inspectionError = err; }
        return { settings: { repository: 'owner/B' }, update: { currentVersion: '1.0.0' } };
      }
      throw Error('unexpected API path ' + path);
    };
    assert.strictEqual(await saveConfig(), true);
    if (inspectionError) throw inspectionError;
    assert.ok(refreshed, 'changed saved repo refreshes previously loaded update status');
    assert.strictEqual(state.updateStatus.settings.repository, 'owner/B');
    assert.ok(!state.overview.update || !state.overview.update.latestVersion);
    if (newerDraft) { assert.strictEqual(repo.value, 'owner/C'); assert.strictEqual(state.dirty, true); }
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateStatusAndManualAction(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = { '#update-detail-box': { textContent: '' }, '#upd-force': { checked: true }, '#upd-repo': { value: 'owner/repo' }, '#btn-apply-update': { disabled: false } };
let confirms = 0;
const ctx = { console, setInterval: () => {}, window: { confirm: () => { confirms++; return true; } }, document: { querySelector: s => nodes[s] || null } };
vm.runInNewContext(source + '\nglobalThis.test = { state, load: typeof loadUpdateStatus === "function" ? loadUpdateStatus : null, apply: typeof applyUpdate === "function" ? applyUpdate : null };', ctx);
const { state, load, apply } = ctx.test;
assert.strictEqual(typeof load, 'function'); assert.strictEqual(typeof apply, 'function');
const calls = [];
ctx.toast = () => {}; ctx.api = async (path, method, body) => {
  calls.push({ path, method, body });
  if (path === '/api/update/status') return { ok: true, update: { currentVersion: '1.0', latestVersion: '2.0', updateAvailable: true }, settings: { mode: 'notify', repository: 'owner/repo' }, buildOrigin: 'release', staged: true, stagedPath: 'C:/app/agy-byom.exe.new', restartRequired: true, lastError: '' };
  if (path === '/api/update/apply') return { ok: true, result: { applied: false, staged: true, stagedPath: 'C:/app/agy-byom.exe.new', restartRequired: true } };
  throw Error('unexpected request ' + path);
};
(async () => {
  state.dirty = false; await load();
  assert.strictEqual(calls[0].path, '/api/update/status'); assert.strictEqual(calls[0].method, 'GET');
  assert.match(nodes['#update-detail-box'].textContent, /C:\/app\/agy-byom\.exe\.new/);
  assert.match(nodes['#update-detail-box'].textContent, /close[\s\S]*replace[\s\S]*restart/i);
  await apply();
  const request = calls.find(c => c.path === '/api/update/apply');
  assert.strictEqual(request.method, 'POST'); assert.strictEqual(JSON.stringify(request.body), '{"force":true,"repository":"owner/repo","expectedRepository":"owner/repo"}');
  assert.ok(confirms > 0); assert.strictEqual(state.dirty, false);
  assert.match(nodes['#update-detail-box'].textContent, /close[\s\S]*replace[\s\S]*restart/i);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioUpdateSafetyGuidanceENAndVI(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const details = { textContent: '', set innerHTML(value) { throw Error('update status must use textContent'); } };
const nodes = { '#update-detail-box': details, '#upd-force': { checked: false }, '#upd-repo': { value: '' }, '#btn-apply-update': { disabled: false } };
const ctx = { console, setInterval() {}, window: { confirm: () => true }, document: { querySelector: s => nodes[s] || null } };
vm.runInNewContext(source + '\n globalThis.test = { state, renderUpdateStatusPanel, applyUpdate };', ctx);
const { state, renderUpdateStatusPanel, applyUpdate } = ctx.test;
const stagePath = 'C:/app/agy-byom.exe.new';
(async () => {
  for (const lang of ['en', 'vi']) {
    state.lang = lang;
    state.updateStatus = { staged: true, stagedVersion: '1.6.0', stagedPath: stagePath };
    renderUpdateStatusPanel();
    assert.ok(details.textContent.includes(stagePath) && details.textContent.includes('1.6.0'));
    assert.match(details.textContent, lang === 'en' ? /back up[\s\S]*close[\s\S]*replace[\s\S]*verified[\s\S]*agy-byom install-plugin[\s\S]*restart[\s\S]*Antigravity/i : /sao lưu[\s\S]*đóng[\s\S]*thay thế[\s\S]*đã xác minh[\s\S]*agy-byom install-plugin[\s\S]*khởi động lại[\s\S]*Antigravity/i);
    assert.match(details.textContent, lang === 'en' ? /if the Studio plugin is installed/i : /nếu đã cài plugin Studio/i);

    state.updateStatus = { staged: false, unverifiedStagedPath: stagePath, stagedWarning: 'hash_mismatch', restartRequired: true, lastResult: { staged: true, stagedPath: stagePath, restartRequired: true } };
    renderUpdateStatusPanel();
    assert.ok(details.textContent.includes(stagePath) && details.textContent.includes('hash_mismatch'));
    assert.match(details.textContent, lang === 'en' ? /do not replace[\s\S]*unverified[\s\S]*fresh verified update/i : /không thay thế[\s\S]*chưa xác minh[\s\S]*cập nhật mới đã xác minh/i);
    assert.doesNotMatch(details.textContent, lang === 'en' ? /back up[\s\S]*close[\s\S]*replace/i : /sao lưu[\s\S]*đóng[\s\S]*thay thế/i);
    state.updateStatus.unverifiedStagedPath = '<script>alert(1)</script>';
    state.updateStatus.stagedWarning = '<script>reason</script>';
    renderUpdateStatusPanel();
    assert.ok(details.textContent.includes('<script>alert(1)</script>') && details.textContent.includes('<script>reason</script>'));

    state.updateStatus = { staged: false, restartRequired: false, lastResult: { staged: true, stagedPath: stagePath, restartRequired: true } };
    renderUpdateStatusPanel();
    assert.doesNotMatch(details.textContent, lang === 'en' ? /back up[\s\S]*close[\s\S]*replace/i : /sao lưu[\s\S]*đóng[\s\S]*thay thế/i);

    state.updateStatus = { staged: false, restartRequired: true, lastResult: { applied: true, restartRequired: true } };
    renderUpdateStatusPanel();
    assert.match(details.textContent, lang === 'en' ? /if the Studio plugin is installed[\s\S]*new binary[\s\S]*agy-byom install-plugin[\s\S]*restart[\s\S]*Antigravity[\s\S]*agy-byom manually/i : /nếu đã cài plugin Studio[\s\S]*agy-byom install-plugin[\s\S]*tệp thực thi mới[\s\S]*khởi động lại[\s\S]*Antigravity[\s\S]*agy-byom/i);

    state.updateStatus = { staged: false, unverifiedStagedPath: 'old.new', stagedWarning: 'hash_mismatch' };
    state.savedUpdateRepo = 'owner/repo';
    let inspected = false, inspectionError;
    ctx.api = async path => {
      if (path === '/api/update/apply') return { result: { staged: true, stagedPath: stagePath, stagedVersion: '1.6.0', latestVersion: '1.6.0', restartRequired: true } };
      if (path === '/api/update/status') {
        inspected = true;
        try {
          assert.strictEqual(state.updateStatus.unverifiedStagedPath, '');
          assert.strictEqual(state.updateStatus.stagedWarning, '');
          assert.strictEqual(state.updateStatus.staged, true);
          assert.ok(details.textContent.includes(stagePath) && details.textContent.includes('1.6.0'));
        } catch (err) { inspectionError = err; }
        return { staged: true, stagedPath: stagePath, stagedVersion: '1.6.0', restartRequired: true };
      }
      throw Error('unexpected API path ' + path);
    };
    await applyUpdate();
    if (inspectionError) throw inspectionError;
    assert.ok(inspected, 'apply result should render before refreshing status');
  }
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}

func TestStudioShowsOneOffStagedRepositoryENAndVI(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const details={textContent:''}, nodes={'#update-detail-box':details,'#upd-force':{checked:false},'#upd-repo':{value:'other/repo'},'#btn-apply-update':{disabled:false}};
const ctx={console,window:{confirm:()=>true},document:{querySelector:s=>nodes[s]||null},setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,applyUpdate,loadUpdateStatus};',ctx);
const {state,applyUpdate,loadUpdateStatus}=ctx.test;
(async()=>{
  for (const lang of ['en','vi']) {
    state.lang=lang; state.updateStatus={}; state.savedUpdateRepo='other/repo'; let sawImmediate=false, inspectionError;
    ctx.api=async path=>{
      if(path==='/api/update/apply') return {result:{staged:true,repository:'other/repo',stagedPath:'app.new',stagedVersion:'2.0.0',restartRequired:true}};
      if(path==='/api/update/status') {
        sawImmediate=true;
        try {
          assert.strictEqual(state.updateStatus.stagedRepository,'other/repo');
          assert.match(details.textContent,/other\/repo/);
          assert.match(details.textContent,lang==='en'?/staged repository/i:/kho.*chờ/i);
        } catch (err) { inspectionError=err; }
        return {staged:true,stagedRepository:'other/repo',stagedPath:'app.new',stagedVersion:'2.0.0'};
      }
      throw Error('unexpected request '+path);
    };
    await applyUpdate(); assert.ok(sawImmediate); if (inspectionError) throw inspectionError; assert.match(details.textContent,/other\/repo/);
    await loadUpdateStatus(); assert.match(details.textContent,/other\/repo/);
  }
})().catch(err=>{console.error(err);process.exitCode=1});
`)
}

func TestStudioActionsDiscloseChecksumAndPricingENAndVI(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const html=fs.readFileSync(process.argv[1],'utf8');
const source=html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const ctx={console,setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,renderModelRow,dict:I18N};',ctx);
const {state,renderModelRow,dict}=ctx.test;
for(const lang of ['en','vi']) {
  state.lang=lang;
  const disclosure=dict[lang]['static.b7a768c830ef'];
  assert.match(disclosure,/SHA256SUMS\.txt/);
  assert.match(disclosure,lang==='en'?/same release/i:/cùng bản phát hành/i);
  assert.match(disclosure,lang==='en'?/integrity/i:/toàn vẹn/i);
  assert.match(disclosure,lang==='en'?/not an independent signature/i:/không phải chữ ký độc lập/i);
  const hint=dict[lang]['editor.pricingHint']; assert.ok(hint);
  assert.match(hint,lang==='en'?/all.*blank.*(omit|remove)/i:/để trống.*(bỏ|xóa)/i);
  assert.match(hint,lang==='en'?/blank.*\$0/i:/trống.*\$0/i);
  const row=renderModelRow({id:'p'},{id:'m'},0); assert.ok(row.includes(hint),'visible model pricing hint');
}
`)
}

func TestStudioUpdateActionsDoNotMarkDraftDirty(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {};
const node = () => ({ value: '', listeners: {}, classList: { toggle() {}, add() {}, remove() {} }, addEventListener(k, fn) { this.listeners[k] = fn; } });
const document = { documentElement: {}, querySelector: s => nodes[s] || (nodes[s] = node()), querySelectorAll: () => [] };
const ctx = { console, document, window: {}, setInterval: () => {}, requestAnimationFrame: () => {}, MutationObserver: class { observe() {} } };
vm.runInNewContext(source + '\nsyncTheme = () => {}; loadAll = async () => {}; globalThis.test = { state, init };', ctx);
let dirties = 0; ctx.markDirty = () => { dirties++; }; ctx.test.init();
assert.ok(nodes['#upd-actions'], 'update action group must exist');
for (const eventType of ['input','change']) {
  const event = { stopped: false, stopPropagation() { this.stopped = true; } };
  assert.strictEqual(typeof nodes['#upd-actions'].listeners[eventType], 'function');
  nodes['#upd-actions'].listeners[eventType](event);
  if (!event.stopped) nodes['#panel-advanced'].listeners[eventType](event);
}
assert.strictEqual(dirties, 0);
nodes['#panel-advanced'].listeners.change({});
assert.strictEqual(dirties, 1, 'config field changes mark the draft dirty');
`)
}

func TestStudioAutoUpdateDisclosureENAndVI(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const ctx = {console, setInterval() {}};
vm.runInNewContext(source + '\n globalThis.dictionary=I18N;', ctx);
const d = ctx.dictionary;
const option = html.match(/<option value="auto-stage"[^>]*>([^<]*)<\/option>/);
const help = html.match(/<span data-i18n="static\.b7a768c830ef">([^<]*)<\/span>/);
const button = html.match(/<span data-i18n="static\.b12dd2cd53d7">([^<]*)<\/span>/);
assert.ok(option && help && button, 'auto-update controls must be present');
const decode = s => s.replace(/&amp;/g, '&');
assert.strictEqual(decode(option[1]), d.en['static.5a302729eac5']);
assert.strictEqual(decode(help[1]), d.en['static.b7a768c830ef']);
assert.strictEqual(decode(button[1]), d.en['static.b12dd2cd53d7']);
for (const [lang, replace, immediate, unlocked, locked, backup, restart, apply] of [
  ['en', /replac/i, /immediately/i, /unlocked/i, /locked/i, /backup/i, /never restarted automatically/i, /apply/i],
  ['vi', /thay/i, /ngay/i, /không bị khóa/i, /bị khóa/i, /sao lưu/i, /không bao giờ tự khởi động lại/i, /áp dụng/i],
]) {
  const label = d[lang]['static.5a302729eac5'];
  const description = d[lang]['static.b7a768c830ef'];
  const action = d[lang]['static.b12dd2cd53d7'];
  assert.match(label, replace); assert.match(label, /\.new/); assert.match(action, apply);
  for (const pattern of [/release/i, replace, immediate, unlocked, locked, /\.new/, /\.bak/, backup, restart]) assert.match(description, pattern, lang);
}
`)
}

func TestStudioLanguageDictionaryParity(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const ctx = { console, setInterval: () => {} };
vm.runInNewContext(source + '\nglobalThis.dictionary = typeof I18N === "object" ? I18N : null;', ctx);
const d = ctx.dictionary; assert.ok(d && d.en && d.vi, 'both languages must exist');
const keys = Object.keys(d.en).sort(); assert.ok(keys.length > 0);
for (const key of ['trim.label', 'trim.description', 'editor.cacheWritePrice', 'editor.preserveReasoning']) assert.ok(keys.includes(key), 'missing new translation: ' + key);
assert.deepStrictEqual(Object.keys(d.vi).sort(), keys);
for (const key of keys) {
  assert.ok(typeof d.en[key] === 'string' && d.en[key].trim());
  assert.ok(typeof d.vi[key] === 'string' && d.vi[key].trim());
  const vars = text => [...text.matchAll(/\{([a-zA-Z0-9_]+)\}/g)].map(m => m[1]).sort();
  assert.deepStrictEqual(vars(d.vi[key]), vars(d.en[key]), 'placeholder mismatch: ' + key);
}
for (const match of html.matchAll(/data-i18n(?:-html|-ph|-title|-aria)?="([^"]+)"/g)) assert.ok(Object.hasOwn(d.en, match[1]), 'missing translation: ' + match[1]);
`)
}

func TestStudioLanguageSwitchPreservesDraftAndFocus(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const storage = { value: 'invalid', getItem() { return this.value; }, setItem(k,v) { assert.strictEqual(k, 'agy-byom-studio-lang'); this.value = v; } };
const heading = { textContent: 'Models', getAttribute: name => name === 'data-i18n' ? 'nav.models' : null };
const button = { textContent: '', setAttribute() {} }, language = { value: '' }, transfer = { id:'transfer-data', value:'unsaved JSON' };
let currentCard, oldInput, nextInput;
const document = { documentElement: {}, body: {}, activeElement: null,
  querySelector: s => ({ '#btn-lang':button, '#studio-lang':language, '#transfer-data':transfer }[s] || null),
  querySelectorAll: s => s === '[data-i18n]' ? [heading] : (s === '#providers-list .prov-card' || s === '.prov-card' ? [currentCard] : []),
  getElementById: id => id === 'transfer-data' ? transfer : null,
};
function makeCard(value) {
  const card = { dataset: { pid:'p' }, querySelector: s => s === '.m-quick-id' ? card.input : null, querySelectorAll: () => [card.input, card.price] };
  const input = { id:'', value, selectionStart:1, selectionEnd:3, selectionDirection:'forward', closest: s => s === '.prov-card' ? card : null,
    focus() { document.activeElement = this; }, setSelectionRange(a,b,c) { this.selectionStart=a; this.selectionEnd=b; this.selectionDirection=c; } };
  card.input = input; card.price = { type:'number', value:'', checked:false }; return card;
}
currentCard = makeCard('partially typed'); currentCard.price.value = '1.25'; oldInput = currentCard.input; document.activeElement = oldInput;
const ctx = { console, document, localStorage: storage, setInterval: () => {} };
vm.runInNewContext(source + '\nglobalThis.test = { state, read: typeof loadSavedLang === "function" ? loadSavedLang : null, set: typeof setLang === "function" ? setLang : null };', ctx);
const { state, read, set } = ctx.test;
assert.strictEqual(typeof read, 'function'); assert.strictEqual(typeof set, 'function');
assert.strictEqual(read(), 'en'); storage.value = 'vi'; assert.strictEqual(read(), 'vi');
state.config = { providers:[{ id:'p', name:'Model Name', models:[{id:'model-id',name:'Model Name'}] }], routing:{ defaultModel:'draft' } };
state.dirty = true; state.openSettings = {p:true}; state.openModel = {'p::model-id':true}; state.openUsageProv = {p:true};
const before = JSON.stringify(state.config);
ctx.renderProviders = () => { currentCard = makeCard(''); nextInput = currentCard.input; document.activeElement = document.body; };
ctx.rerenderRoutingFormPreservingDrafts = () => {}; ctx.renderHeaderAndAlerts = () => {};
set('vi');
assert.strictEqual(storage.value, 'vi'); assert.strictEqual(language.value, 'vi'); assert.strictEqual(button.textContent, 'VI');
assert.strictEqual(document.documentElement.lang, 'vi'); assert.strictEqual(heading.textContent, 'Mô hình');
assert.strictEqual(JSON.stringify(state.config), before); assert.strictEqual(state.dirty, true); assert.strictEqual(transfer.value, 'unsaved JSON');
assert.strictEqual(state.openSettings.p, true); assert.strictEqual(state.openModel['p::model-id'], true); assert.strictEqual(state.openUsageProv.p, true);
assert.strictEqual(nextInput.value, 'partially typed'); assert.strictEqual(currentCard.price.value, '1.25', 'incomplete model pricing remains a draft'); assert.strictEqual(document.activeElement, nextInput); assert.strictEqual(nextInput.selectionStart, 1); assert.strictEqual(nextInput.selectionEnd, 3);
set('en'); assert.strictEqual(storage.value, 'en'); assert.strictEqual(language.value, 'en'); assert.strictEqual(button.textContent, 'EN'); assert.strictEqual(heading.textContent, 'Models');
assert.strictEqual(JSON.stringify(state.config), before); assert.strictEqual(state.dirty, true); assert.strictEqual(document.activeElement, nextInput);
`)
}

func TestStudioLanguageSwitchKeepsSemanticDraftsWhenAccountFieldChanges(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const source = fs.readFileSync(process.argv[1], 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
let card;
const document = { documentElement: {dataset:{}}, body: {}, activeElement: null,
  querySelector: () => null,
  querySelectorAll: s => s === '#providers-list .prov-card' ? [card] : [],
  getElementById: () => null,
};
function makeCard(withAccount) {
  const card = { dataset:{pid:'p'}, controls:[], querySelectorAll: () => card.controls };
  const header = { dataset:{hi:'0'} }, model = {dataset:{mi:'0', mkey:'p::model'}};
  function add(cls, tag='INPUT', owner='', opts=null) {
    const el = { className:cls, tagName:tag, type:tag === 'INPUT' ? 'text' : tag.toLowerCase(), id:'', checked:false, dataset:{},
      selectionStart:0, selectionEnd:0, selectionDirection:'none',
      closest: selector => selector === '.prov-card' ? card : (selector === '.hdr-row' && owner === 'header' ? header : (selector === '.model-item' && owner === 'model' ? model : null)),
      focus() { document.activeElement = this; },
      setSelectionRange(a,b,d) { this.selectionStart=a; this.selectionEnd=b; this.selectionDirection=d; },
    };
    let value = '';
    Object.defineProperty(el, 'value', {get() { return value; }, set(v) { value = opts && !opts.includes(v) ? '' : v; }});
    card.controls.push(el); return el;
  }
  add('p-name'); add('p-url'); add('p-key');
  if (withAccount) add('p-account-id');
  add('p-id'); add('p-api', 'SELECT', '', ['', 'openai-compatible', 'openai-responses']);
  add('p-auth', 'SELECT', '', ['', 'apiKey', 'bearer', 'none']);
  add('p-account', 'SELECT', '', ['', 'acct']);
  add('h-k', 'INPUT', 'header'); add('h-v', 'INPUT', 'header');
  add('m-quick-id'); add('m-id', 'INPUT', 'model');
  add('m-en', 'INPUT', 'model').type = 'checkbox';
  add('m-system-prompt', 'TEXTAREA', 'model');
  return card;
}
const get = cls => card.controls.find(el => el.className === cls);
const ctx = {console, document, localStorage:{getItem(){return null},setItem(){}}, setInterval(){}};
vm.runInNewContext(source + '\n globalThis.test={state,setLang};',ctx);
const {state,setLang} = ctx.test;
state.config = {providers:[{id:'p',baseUrl:'https://example.test',models:[{id:'model'}]}]};
ctx.renderProviders = () => { card = makeCard(state.config.providers[0].baseUrl.includes('{accountId}')); document.activeElement=document.body; };
ctx.rerenderRoutingFormPreservingDrafts = () => {};
card = makeCard(false);
const values = {'p-name':'typed name','p-url':'https://example.test/{accountId}','p-key':'draft key','p-id':'draft-id','p-api':'openai-responses','p-auth':'bearer','p-account':'acct','h-k':'X-Draft','h-v':'unsaved header','m-quick-id':'draft-model','m-id':'edited-model','m-system-prompt':'draft prompt'};
for (const [cls,value] of Object.entries(values)) get(cls).value=value;
get('m-en').checked=true;
state.config.providers[0].baseUrl = values['p-url'];
document.activeElement=get('p-id'); document.activeElement.selectionStart=1; document.activeElement.selectionEnd=4; document.activeElement.selectionDirection='backward';
setLang('vi');
for (const [cls,value] of Object.entries(values)) assert.strictEqual(get(cls).value,value,'insert account preserves '+cls);
assert.strictEqual(get('m-en').checked,true);
assert.strictEqual(document.activeElement,get('p-id')); assert.strictEqual(get('p-id').selectionStart,1); assert.strictEqual(get('p-id').selectionEnd,4); assert.strictEqual(get('p-id').selectionDirection,'backward');
get('p-account-id').value='unsaved account';
get('p-url').value='https://example.test'; state.config.providers[0].baseUrl=get('p-url').value; values['p-url']=get('p-url').value;
document.activeElement=get('h-v'); document.activeElement.selectionStart=2; document.activeElement.selectionEnd=7; document.activeElement.selectionDirection='forward';
setLang('en');
for (const [cls,value] of Object.entries(values)) assert.strictEqual(get(cls).value,value,'remove account preserves '+cls);
assert.strictEqual(get('m-en').checked,true);
assert.strictEqual(document.activeElement,get('h-v')); assert.strictEqual(get('h-v').selectionStart,2); assert.strictEqual(get('h-v').selectionEnd,7); assert.strictEqual(get('h-v').selectionDirection,'forward');
`)
}

func TestStudioLanguageDynamicTextAndToast(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const node = () => ({ value: '', checked: true, addEventListener() {} }), controls = {};
for (const key of ['.p-en','.p-toggle','.p-probe','.p-test-tools','.p-fetch-models','.p-del','.m-quick-id','.m-quick-add']) controls[key] = node();
const card = { dataset: { pi: '0' }, querySelector: s => controls[s] || null, querySelectorAll: () => [] };
const ctx = { console, setInterval: () => {}, document: { querySelectorAll: s => s === '.prov-card' ? [card] : [] } };
vm.runInNewContext(source + '\nrenderProviders = () => {}; rerenderRoutingFormPreservingDrafts = () => {}; markDirty = () => {}; toast = msg => { globalThis.message = msg; }; globalThis.test = { state, renderModelRow, bindProviderEvents };', ctx);
const { state, renderModelRow, bindProviderEvents } = ctx.test;
state.config = { providers: [{ id: 'provider-id', models: [] }] }; state.lang = 'vi';
const model = { id:'model-id', name:'Model Name', inputs:['text'] };
let row = renderModelRow({id:'provider-id'}, model, 0);
assert.match(row, /Tham số mô hình/); assert.match(row, /Giá đầu vào/); assert.match(row, /model-id/);
bindProviderEvents(); controls['.m-quick-add'].onclick(); assert.match(ctx.message, /Hãy nhập ID mô hình trước/);
state.lang = 'en'; row = renderModelRow({id:'provider-id'}, model, 0); assert.match(row, /Model parameters/);
`)
}

func TestStudioLanguageDynamicUpdateInstructions(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const details = { textContent: '' };
const ctx = { console, setInterval: () => {}, document: { querySelector: s => s === '#update-detail-box' ? details : null, querySelectorAll: () => [] } };
vm.runInNewContext(source + '\nglobalThis.test = { state, renderUpdateStatusPanel };', ctx);
const { state, renderUpdateStatusPanel } = ctx.test;
state.lang = 'vi'; state.config = { providers: [] };
state.updateStatus = { buildOrigin:'release', staged:true, stagedPath:'C:\\app\\agy-byom.exe.new', restartRequired:true };
renderUpdateStatusPanel(); assert.match(details.textContent, /đóng[\s\S]*thay thế[\s\S]*khởi động lại/i); assert.match(details.textContent, /agy-byom\.exe\.new/);
`)
}

// These exercises catch dynamic English text remaining after switching to Vietnamese.
func TestStudioVietnameseStatusAndRestartHint(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const source = fs.readFileSync(process.argv[1], 'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {}, element = () => ({textContent:'', innerHTML:'', title:'', className:'', hidden:false, classList:{add(){},remove(){},toggle(){},contains(){return false}}, setAttribute(){}});
const document = {querySelector:s => nodes[s] || (nodes[s] = element()), querySelectorAll:()=>[]};
const ctx = {console, document, window:{navigator:{}}, localStorage:{getItem(){return null}}, setInterval(){}};
vm.runInNewContext(source + '\n globalThis.test={state,renderUpdateStatusLine,getPendingSyncSummary,showRestartHint,renderHeaderAndAlerts};', ctx);
const {state,renderUpdateStatusLine,getPendingSyncSummary,showRestartHint,renderHeaderAndAlerts}=ctx.test;
state.lang='vi'; state.config={providers:[{enabled:true,models:[{enabled:true}]}]};
state.overview={version:'1.0',antigravity:{pendingKeys:['a'],desktopHook:{installed:false}}};
renderUpdateStatusLine({updateAvailable:true,latestVersion:'2.0'});
assert.match(nodes['#update-status-line'].textContent,/Phiên bản đã cài.*1\.0.*2\.0/);
assert.match(getPendingSyncSummary().detail,/đồng bộ/i);
showRestartHint('restart.updated'); assert.match(nodes['#alert-restart-text'].textContent,/khởi động lại/i);
state.lang='en'; renderHeaderAndAlerts(); assert.match(nodes['#alert-restart-text'].textContent,/restart Antigravity/i);
`)
}

func TestStudioVietnameseUsageAndRoutingLabels(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const document={createElement:()=>({dataset:{}}),querySelector:()=>null,querySelectorAll:()=>[]};
const ctx={console,document,setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,fmtResetIn,fmtRelativeTime,fmtWindowLabel,fmtWindowShort,fillSelect,setSubagentEffortSelect,renderChatGPTQuotaSection};',ctx);
const {state,fmtResetIn,fmtRelativeTime,fmtWindowLabel,fmtWindowShort,fillSelect,setSubagentEffortSelect,renderChatGPTQuotaSection}=ctx.test;
state.lang='vi'; state.config={providers:[{id:'p',enabled:false,models:[{id:'m',enabled:true}]}]};
assert.match(fmtResetIn('2000-01-01T00:00:00Z'),/sắp đặt lại/i);
assert.match(fmtRelativeTime(''),/chưa bao giờ/i);
assert.match(fmtWindowLabel('x',{windowSeconds:604800}),/hàng tuần/i);
assert.match(fmtWindowShort({}),/hạn mức/i);
const sel={innerHTML:'',appendChild(x){this.added=x}}; fillSelect(sel,'p/m'); assert.match(sel.innerHTML,/Chưa chọn/); assert.match(sel.innerHTML,/đã tắt/); assert.match(sel.innerHTML,/p\/m/);
setSubagentEffortSelect(sel,'legacy'); assert.match(sel.innerHTML,/Mặc định của Antigravity/); assert.match(sel.added.textContent,/không được hỗ trợ/i); assert.strictEqual(sel.added.value,'legacy');
state.overview={chatgptAccounts:[{id:'acct',email:'user@example.test',cooldownUntil:Date.now()+30000}],chatgptPool:{strategy:'fill-first'},summary:{}};
const quota=renderChatGPTQuotaSection(''); assert.match(quota,/Tài khoản ChatGPT/); assert.match(quota,/user@example\.test/); assert.match(quota,/chờ/i);
`)
}

func TestStudioLanguageSwitchPreservesFocusAndCachedStatus(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const cls={toggle(){},add(){},remove(){},contains(){return true}};
const nodes={'#btn-lang':{setAttribute(){}},'#studio-lang':{},'#btn-theme':{classList:cls,setAttribute(){}},'#update-status-line':{},'#kiro-signin-badge':{},'#kiro-status':{},'#btn-kiro-signout':{classList:cls}};
const document={documentElement:{dataset:{theme:'dark'}},body:{},activeElement:null,querySelector:s=>nodes[s]||null,querySelectorAll:()=>[],getElementById:id=>nodes['#'+id]||null};
for (const id of ['studio-lang','btn-theme']) { nodes['#'+id].id=id; nodes['#'+id].closest=()=>null; nodes['#'+id].focus=function(){document.activeElement=this}; }
document.activeElement=nodes['#studio-lang'];
const ctx={console,document,window:{navigator:{}},localStorage:{getItem(){return null},setItem(){}},setInterval(){}};
vm.runInNewContext(source+'\n api=async()=>{throw Error("unexpected network")}; globalThis.test={state,setLang};',ctx);
const {state,setLang}=ctx.test; state.kiroStatus={signedIn:false,state:'waiting'};
setLang('vi');
assert.strictEqual(document.activeElement,nodes['#studio-lang'],'language control retains focus');
assert.match(nodes['#kiro-signin-badge'].textContent,/chưa đăng nhập/i);
assert.match(nodes['#kiro-status'].textContent,/đang chờ/i);
assert.match(nodes['#update-status-line'].textContent,/Phiên bản đã cài/);
assert.match(nodes['#btn-theme'].title,/giao diện/i);
document.activeElement=nodes['#btn-theme'];
setLang('en'); assert.strictEqual(document.activeElement,nodes['#btn-theme'],'theme control retains focus');
`)
}

func TestStudioVietnameseImportConfirmation(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
let warning=''; const nodes={'#transfer-data':{value:'{}'},'#transfer-mode':{value:'replace'}};
const ctx={console,document:{querySelector:s=>nodes[s]||null,querySelectorAll:()=>[]},window:{confirm:s=>{warning=s;return false}},setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,importConfigFromTransfer};',ctx);
const {state,importConfigFromTransfer}=ctx.test; state.config={providers:[]};state.dirty=true;state.lang='vi';
(async()=>{await importConfigFromTransfer();assert.match(warning,/bản nháp/i);assert.match(warning,/thay thế/i);assert.match(warning,/tiếp tục/i)})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestStudioVietnameseEditorAccessibilityAndStats(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const nodes={'#providers-list':{innerHTML:''},'#rt-subagent-browser-model':{value:'p/m'},'#rt-subagent-browser-effort':{value:'high',options:[]},'#rt-subagent-browser-status':{},'#rt-subagent-browser-note':{},'#rt-subagent-browser-stats':{}};
const ctx={console,document:{querySelector:s=>nodes[s]||null,querySelectorAll:()=>[]},setInterval(){}};
vm.runInNewContext(source+'\n bindProviderEvents=()=>{}; globalThis.test={state,renderProviders,renderSubagentDiagnostics,renderSubagentStats};',ctx);
const {state,renderProviders,renderSubagentDiagnostics,renderSubagentStats}=ctx.test;
state.lang='vi';state.config={providers:[{id:'p',name:'P <X>',enabled:true,models:[{id:'m',enabled:true,inputs:['text']}]}]};
state.overview={summary:{bySubagent:[{mode:'browser',requests:3,errors:1,avgLatencyMs:42}]}};
renderProviders();assert.match(nodes['#providers-list'].innerHTML,/aria-label="Bật nhà cung cấp P &lt;X&gt;"/);assert.match(nodes['#providers-list'].innerHTML,/aria-label="Bật mô hình m"/);
renderSubagentDiagnostics();assert.match(nodes['#rt-subagent-browser-status'].textContent,/kiểm tra/i);assert.match(nodes['#rt-subagent-browser-note'].textContent,/ảnh chụp/i);
renderSubagentStats();assert.match(nodes['#rt-subagent-browser-stats'].textContent,/3 yêu cầu/);assert.match(nodes['#rt-subagent-browser-stats'].textContent,/1 lỗi/);
`)
}

func TestStudioVietnameseUsageAndIntegration(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const nodes={};const element=()=>({textContent:'',innerHTML:'',style:{},classList:{toggle(){}},querySelector:()=>null,querySelectorAll:()=>[]});
const ctx={console,document:{querySelector:s=>nodes[s]||(nodes[s]=element())},setInterval(){}};
vm.runInNewContext(source+'\n renderChart=()=>{}; globalThis.test={state,renderUsage,renderIntegration,renderActivity};',ctx);
const {state,renderUsage,renderIntegration,renderActivity}=ctx.test;
state.lang='vi';state.config={providers:[{id:'p',enabled:true,models:[{id:'m',enabled:true}]}]};
state.overview={summary:{totalRequests:2,totalErrors:1,estimatedCostUsd:0.0056,savings:{totalEquivUsd:2.3},byProvider:[],byModel:[],recentRequests:[{timestamp:'2020-01-01T00:00:00Z',requestedModel:'m',modelRef:'p/m',routeReason:'direct',subagentMode:'browser'}]},antigravity:{settingsPath:'C:/user/path',pendingKeys:['x'],desktopHook:{installed:false},hub:{settingsPath:'C:/hub/path',inSync:false,pendingKeys:['x']}}};
renderUsage();assert.match(nodes['#k-err'].textContent,/1 lỗi/);assert.match(nodes['#k-est-cost'].textContent,/Chi phí ước tính/);assert.match(nodes['#k-est-cost'].textContent,/0\.0056/);
renderIntegration();assert.match(nodes['#sync-status-box'].innerHTML,/chờ đồng bộ/i);assert.match(nodes['#sync-status-box'].innerHTML,/C:\/hub\/path/);
renderActivity();assert.match(nodes['#feed-list'].innerHTML,/Chế độ: browser/);assert.match(nodes['#feed-list'].innerHTML,/p\/m/);assert.match(nodes['#feed-list'].innerHTML,/Vào 0.*Ra 0/);
`)
}

func TestStudioQuotaRefreshResetUsesCurrentLanguage(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const btn={disabled:false,textContent:''},pending={};pending.promise=new Promise(resolve=>pending.resolve=resolve);
const ctx={console,document:{querySelector:s=>s==='#btn-refresh-quota'?btn:null,querySelectorAll:()=>[]},pending,setInterval(){}};
vm.runInNewContext(source+'\n api=()=>pending.promise;renderProviderUsageCards=()=>{};toast=()=>{};globalThis.test={state,loadChatGPTUsage};',ctx);
const {state,loadChatGPTUsage}=ctx.test;
(async()=>{state.lang='en';const task=loadChatGPTUsage(false);assert.strictEqual(btn.textContent,'Refreshing…');state.lang='vi';pending.resolve({accounts:[]});await task;assert.strictEqual(btn.disabled,false);assert.match(btn.textContent,/Làm mới hạn mức/);})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestStudioVietnameseDetailedUsageAndQuota(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const nodes={};const element=()=>({innerHTML:'',textContent:'',classList:{toggle(){}},querySelector:()=>null,querySelectorAll:()=>[]});
const ctx={console,document:{querySelector:s=>nodes[s]||(nodes[s]=element()),querySelectorAll:()=>[]},setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,renderProviderUsageCards,renderChatGPTQuotaSection,renderKiroQuotaSection};',ctx);
const {state,renderProviderUsageCards,renderChatGPTQuotaSection,renderKiroQuotaSection}=ctx.test;
state.lang='vi';state.config={providers:[{id:'kiro',api:'kiro',enabled:true,models:[]}]};
state.overview={health:[],summary:{byProvider:[{providerId:'kiro',requests:2,cacheUnknown:true,equivUsd:2.3,estimatedCostUsd:0.0056}],byModel:[]},chatgptAccounts:[]};
state.kiroUsage={creditsUsed:2,creditsLimit:10};renderProviderUsageCards();
assert.match(nodes['#usage-providers'].innerHTML,/Tham chiếu ~\$2\.30/);assert.match(nodes['#usage-providers'].innerHTML,/Ước tính \$0\.0056/);assert.match(nodes['#usage-providers'].innerHTML,/tín dụng.*20%.*đã dùng/i);assert.match(nodes['#usage-providers'].innerHTML,/nhà cung cấp không báo cáo/i);
let k=renderKiroQuotaSection();assert.match(k,/tài khoản Kiro/i);assert.match(k,/đã dùng/i);assert.match(k,/Làm mới/i);
state.overview.chatgptAccounts=[{id:'a',email:'a@example.test',cooldownUntil:Date.now()+10000}];state.chatgptUsage={a:{status:'ok',resetCredits:2,quotas:{session:{remainingPct:50,usedPct:50},review_session:{remainingPct:20,windowSeconds:3600}}}};
let q=renderChatGPTQuotaSection('');assert.match(q,/Phiên/);assert.match(q,/đánh giá mã/i);assert.match(q,/2.*lượt đặt lại/i);assert.match(q,/a@example\.test/);
`)
}

func TestStudioVietnameseCatalogAndAccountAccessibility(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const cls={add(){},remove(){},toggle(){}};const host={innerHTML:'',classList:cls,contains(){return false},querySelectorAll(){return []}};
const nodes={'#models-catalog':host,'#catalog-count':{},'#chatgpt-accounts':{innerHTML:'',querySelectorAll:()=>[]}};
const ctx={console,document:{activeElement:null,querySelector:s=>nodes[s]||null,querySelectorAll:()=>[]},setInterval(){}};
vm.runInNewContext(source+'\n globalThis.test={state,renderModelCatalog,renderChatGPTAccounts};',ctx);
const {state,renderModelCatalog,renderChatGPTAccounts}=ctx.test;
state.lang='vi';state.config={providers:[{id:'p',name:'P <X>',api:'kiro',enabled:true,models:[{id:'m',name:'M',enabled:true}]}]};state.overview={summary:{},antigravity:{syncedKeys:[]},chatgptAccounts:[{id:'acct',email:'a@example.test',status:'connected'}]};
renderModelCatalog();assert.match(nodes['#catalog-count'].textContent,/1 mô hình/);assert.match(host.innerHTML,/Bật M trên P &lt;X&gt;/);assert.match(host.innerHTML,/gói Kiro/i);
renderChatGPTAccounts();assert.match(nodes['#chatgpt-accounts'].innerHTML,/Bật tài khoản a@example\.test/);assert.match(nodes['#chatgpt-accounts'].innerHTML,/Đăng xuất/);
`)
}

func TestStudioVietnameseEditorQuickAddToasts(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const node=()=>({value:'',checked:true,addEventListener(){}}), controls={};
for(const s of ['.p-en','.p-toggle','.p-probe','.p-test-tools','.p-fetch-models','.p-del','.m-quick-id','.m-quick-add']) controls[s]=node();
const card={dataset:{pi:'0'},querySelector:s=>controls[s]||null,querySelectorAll:()=>[]};let message='';
const ctx={console,document:{querySelectorAll:s=>s==='.prov-card'?[card]:[]},setInterval(){}};
vm.runInNewContext(source+'\n renderProviders=()=>{};rerenderRoutingFormPreservingDrafts=()=>{};markDirty=()=>{};toast=msg=>{globalThis.message=msg};globalThis.test={state,bindProviderEvents};',ctx);
const {state,bindProviderEvents}=ctx.test;state.lang='vi';state.config={providers:[{id:'p',models:[]}]};bindProviderEvents();
controls['.m-quick-id'].value='custom-model';controls['.m-quick-add'].onclick();assert.match(ctx.message,/Đã thêm custom-model/);assert.strictEqual(state.config.providers[0].models[0].id,'custom-model');
controls['.m-quick-id'].value='custom-model';controls['.m-quick-add'].onclick();assert.match(ctx.message,/đã tồn tại/);
`)
}

func TestStudioAsyncButtonsResetInSelectedLanguage(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const source=fs.readFileSync(process.argv[1],'utf8').match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const nodes={};const node=()=>({value:'',disabled:false,textContent:'',classList:{toggle(){},add(){},remove(){}},addEventListener(){},querySelectorAll(){return []}});
const document={documentElement:{},querySelector:s=>nodes[s]||(nodes[s]=node()),querySelectorAll:()=>[]};
const pending={};const ctx={console,document,pending,window:{},setInterval(){},requestAnimationFrame(){},MutationObserver:class{observe(){}}};
vm.runInNewContext(source+'\n syncTheme=()=>{};loadAll=()=>pending.promise||Promise.resolve();toast=()=>{};globalThis.test={state,init};',ctx);
const {state,init}=ctx.test;init();state.lang='en';pending.promise=new Promise(resolve=>pending.resolve=resolve);
(async()=>{const btn=nodes['#btn-retry-offline'];const task=btn.onclick({currentTarget:btn});state.lang='vi';pending.resolve();await task;assert.match(btn.textContent,/Thử lại/);})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestStudioQuotaButtonTranslatesAfterRefresh(t *testing.T) {
	runStudioScript(t, `
const fs=require('fs'),vm=require('vm'),assert=require('assert');
const html=fs.readFileSync(process.argv[1],'utf8'),source=html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/,'');
const tag=html.match(/<button\b[^>]*id="btn-refresh-quota"[^>]*>/)[0],key=tag.match(/data-i18n="([^"]+)"/)?.[1];
const btn={textContent:'',disabled:false,getAttribute:()=>key};const document={documentElement:{},activeElement:null,querySelector:s=>s==='#btn-refresh-quota'?btn:null,querySelectorAll:s=>s==='[data-i18n]'&&key?[btn]:[],getElementById:()=>null};
const ctx={console,document,localStorage:{getItem(){return null},setItem(){}},setInterval(){}};
vm.runInNewContext(source+'\n api=async()=>({accounts:[]});renderProviderUsageCards=()=>{};toast=()=>{};globalThis.test={state,loadChatGPTUsage,setLang};',ctx);
const {state,loadChatGPTUsage,setLang}=ctx.test;
(async()=>{state.lang='en';await loadChatGPTUsage(false);setLang('vi');assert.match(btn.textContent,/Làm mới hạn mức/);setLang('en');assert.strictEqual(btn.textContent,'Refresh quota')})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestStudioChatGPTRolesAndTagsSurviveRefresh(t *testing.T) {
	runStudioScript(t, `
const fs = require('fs'), vm = require('vm'), assert = require('assert');
const html = fs.readFileSync(process.argv[1], 'utf8');
const source = html.match(/<script>([\s\S]*?)<\/script>/)[1].replace(/\binit\(\);\s*$/, '');
const nodes = {};
const node = () => ({ value: '', disabled: false, textContent: '', classList: { toggle() {}, add() {}, remove() {} }, addEventListener() {} });
const document = { documentElement: {}, querySelector: s => nodes[s] || (nodes[s] = node()), querySelectorAll: () => [] };
const ctx = { console, document, window: {}, setInterval: () => {}, requestAnimationFrame: () => {}, MutationObserver: class { observe() {} } };
vm.runInNewContext(source + '\nsyncTheme = () => {}; loadAll = async () => {}; renderProviders = () => {}; rerenderRoutingFormPreservingDrafts = () => {}; markDirty = () => {}; toast = () => {}; api = async () => ({ ok: true, authMode: "codex", models: [{ id: "m" }] }); globalThis.test = { state, init };', ctx);
const { state, init } = ctx.test;
state.config = { providers: [{ id: 'chatgpt-sub', models: [{ id: 'm', roles: ['executor'], tags: ['fast'] }] }] };
init();
(async () => {
  await nodes['#btn-chatgpt-models'].onclick({ currentTarget: nodes['#btn-chatgpt-models'] });
  const m = state.config.providers[0].models[0];
  assert.deepStrictEqual(Array.from(m.roles), ['executor']);
  assert.deepStrictEqual(Array.from(m.tags), ['fast']);
})().catch(err => { console.error(err); process.exitCode = 1; });
`)
}
