const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const publicDir = path.resolve(__dirname, '..', 'public');
const html = fs.readFileSync(path.join(publicDir, 'index.html'), 'utf8');
const app = fs.readFileSync(path.join(publicDir, 'app.js'), 'utf8');
const css = fs.readFileSync(path.join(publicDir, 'style.css'), 'utf8');
const server = fs.readFileSync(path.resolve(__dirname, '..', 'server.js'), 'utf8');

test('frontend application body parses as JavaScript', () => {
    const scriptBody = app.replace(/^import RFB from .*;$/m, 'class RFB {}');
    assert.doesNotThrow(() => new vm.Script(scriptBody));
});

test('configuration UI has one machine/service panel and create-audio selector', () => {
    assert.equal((html.match(/id="config-modal"/g) || []).length, 1);
    assert.match(html, /id="config-tab-machine"/);
    assert.match(html, /id="config-tab-services"/);
    assert.match(html, /id="machine-config-debugger-ip"/);
    assert.match(html, /id="machine-config-audio"/);
    assert.match(html, /id="select-audio"/);
    assert.doesNotMatch(html, /id="winexec-settings-modal"/);
    assert.doesNotMatch(html, /id="windbg-settings-modal"/);
    assert.doesNotMatch(html, /id="(?:chip-port|active-vm-port)"/);
    assert.doesNotMatch(app, /activeVmPort|chipPort/);
});

test('settings entry points use per-machine configuration APIs', () => {
    assert.match(app, /fetch\(`\/api\/vms\/\$\{vmRoute\(oldVm\)\}\/config`/);
    assert.match(app, /fetch\(`\/api\/vms\/\$\{vmRoute\(configVm\)\}\/config\/services`/);
    assert.doesNotMatch(app, /\/api\/config\/services/);
    assert.match(app, /method: 'PATCH'/);
    assert.match(app, /fmBtnSettings\.addEventListener\('click', \(\) => openConfigPanel\('services'\)\)/);
    assert.match(app, /dbgBtnSettings\.addEventListener\('click', \(\) => openConfigPanel\('services'\)\)/);
    assert.match(app, /fetchServiceStates\(\);\s*closeConfigPanel\(\);/);
});

test('lifecycle progress is scoped to each VM identity', () => {
    assert.match(app, /const vmActions = new Map\(\)/);
    assert.match(app, /const action = vmAction\(vm\)/);
    assert.doesNotMatch(app, /isActionInProgress/);
    assert.match(app, /vmActions\.delete\(String\(name\)\);\s*refreshSelectedVmControls\(\);/);
});

test('closing the file manager releases its loading click blocker', () => {
    assert.match(app, /function closeFilesModal\(\) \{[\s\S]*?\+\+fmLoadSeq;[\s\S]*?setFmBusy\(false\);[\s\S]*?\}/);
    assert.match(css, /#fm-spinner\s*\{\s*pointer-events: none;/);
    assert.match(css, /#files-modal\.active #fm-spinner\s*\{\s*pointer-events: auto;/);
});

test('machine settings submit only changed fields writable in the current lifecycle state', () => {
    assert.match(app, /const guestWritable =\s*running &&/);
    assert.match(app, /if \(changingName\) hostPayload\.name = name;/);
    assert.match(app, /if \(movingNetwork\) guestPayload\.ip = ip;/);
    assert.match(app, /if \(movingDebugger\) guestPayload\.debuggerIp = debuggerIp;/);
    assert.doesNotMatch(app, /const payload = \{ name, ip, audioDevice:/);
});

test('service settings are gated by the selected machine watchdog and submit only changed values', () => {
    assert.doesNotMatch(html, /Credentials and ports are applied to every managed guest/);
    assert.match(app, /configVm\.status === 'RUNNING' && state\.watchdog === true/);
    assert.doesNotMatch(app, /function serviceTargetsReady/);
    assert.match(
        app,
        /if \(!serviceWxUser\.disabled && serviceWxUser\.value\.trim\(\) !== loadedServiceConfig\.winexecutor\.username\)/,
    );
    assert.match(app, /if \(timeoutMs !== loadedServiceConfig\.windbgremote\.timeoutMs\)/);
    assert.doesNotMatch(app, /body: JSON\.stringify\(\{ winexecutor: \{ username:/);
});

test('service rollout verification requires authenticated health', () => {
    assert.match(server, /function serviceAuthenticatedHealth\(response\)/);
    assert.match(server, /waitForServiceHealth[\s\S]*?serviceAuthenticatedHealth\(response\)/);
    assert.doesNotMatch(server, /waitForServiceHealth[\s\S]*?serviceAnsweredHealth\(response\)[\s\S]*?return false;/);
    assert.match(server, /catch \(rolloutError\)[\s\S]*?'PATCH', '\/api\/v1\/config', item\.rollback/);
});
