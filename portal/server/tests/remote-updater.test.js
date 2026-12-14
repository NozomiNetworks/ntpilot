'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { RemoteUpdater, buildArtifacts } = require('../lib/remote-updater');

// A stand-in `go` that records each invocation and writes the -o target.
function fakeGo(t) {
    const bin = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-fake-go-'));
    t.after(() => fs.rmSync(bin, { recursive: true, force: true }));
    const log = path.join(bin, 'calls.jsonl');
    const go = path.join(bin, 'go');
    fs.writeFileSync(
        go,
        `#!/usr/bin/env node
const fs = require('node:fs'), path = require('node:path');
const args = process.argv.slice(2);
fs.appendFileSync(${JSON.stringify(log)}, JSON.stringify({ args, cwd: process.cwd() }) + '\\n');
const out = path.resolve(args[args.indexOf('-o') + 1]);
fs.mkdirSync(path.dirname(out), { recursive: true });
fs.writeFileSync(out, 'exe');
`,
        { mode: 0o755 },
    );
    const calls = () =>
        fs
            .readFileSync(log, 'utf8')
            .trim()
            .split('\n')
            .map(line => JSON.parse(line));
    return { go, calls };
}

test('buildArtifacts puts every binary in a relative build directory resolved against the caller', async t => {
    const { go } = fakeGo(t);
    const work = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-build-cwd-'));
    const tools = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-build-tools-'));
    t.after(() => {
        fs.rmSync(work, { recursive: true, force: true });
        fs.rmSync(tools, { recursive: true, force: true });
    });
    const previous = process.cwd();
    process.chdir(work);
    t.after(() => process.chdir(previous));
    await buildArtifacts('out', ['debuggee'], { toolsDir: tools, env: { ...process.env, GO: go } });
    assert.deepEqual(fs.readdirSync(path.join(work, 'out')).sort(), ['watchdog.exe', 'winexecutor.exe']);
    assert.equal(fs.existsSync(path.join(tools, 'out')), false);
});

test('buildArtifacts builds without VCS stamping, like tools/Makefile', async t => {
    const { go, calls } = fakeGo(t);
    const out = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-build-out-'));
    t.after(() => fs.rmSync(out, { recursive: true, force: true }));
    await buildArtifacts(out, ['debuggee'], { toolsDir: out, env: { ...process.env, GO: go } });
    const builds = calls();
    assert.equal(builds.length, 2);
    for (const { args } of builds) assert.ok(args.includes('-buildvcs=false'), args.join(' '));
});

test('remote updater uses direct watchdog maintenance and manager guest proxies', async t => {
    const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-update-'));
    t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
    for (const name of ['watchdog.exe', 'winexecutor.exe', 'windbgremote.exe', 'dbgeng-rest.exe'])
        fs.writeFileSync(path.join(directory, name), name);
    const machine = { id: '11111111-1111-4111-8111-111111111111', name: 'debugger', role: 'debugger', services: {} };
    const manager = { config: () => ({ portal: { username: 'manager', password: 'secret' } }) };
    const updater = new RemoteUpdater(manager, { pollMs: 1, confirmBudgetMs: 1000 });
    const watchdogCalls = [],
        portalCalls = [];
    let statePoll = 0;
    updater.watchdog = async (_machine, requestPath, body) => {
        watchdogCalls.push({ requestPath, body });
        if (requestPath === '/api/v1/updates') return { id: 'update-1' };
        if (requestPath === '/api/v1/binaries') {
            const hashes = updater.artifacts(directory, 'debugger').hashes;
            return { binaries: Object.fromEntries(Object.entries(hashes).map(([name, sha256]) => [name, { sha256 }])) };
        }
        if (requestPath === '/api/v1/updates/update-1')
            return { state: statePoll++ ? 'complete' : 'awaiting_confirmation' };
        return {};
    };
    updater.portal = async (_machine, service, requestPath, body) => {
        portalCalls.push({ service, requestPath, body });
        if (requestPath === '/target/status') return { session_state: 'attached', target_state: 'running' };
        return {};
    };
    const result = await updater.deploy(machine, directory);
    assert.equal(result.state, 'complete');
    assert.ok(watchdogCalls.some(call => call.requestPath === '/api/v1/updates/update-1/confirm'));
    assert.ok(portalCalls.some(call => call.service === 'windbgremote' && call.requestPath === '/detach'));
    assert.ok(portalCalls.some(call => call.service === 'winexecutor' && call.requestPath === '/health'));
    assert.equal(
        portalCalls.some(call => call.service === 'watchdog'),
        false,
    );
});

test('failed guest update is not polled over', async t => {
    const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-update-fail-'));
    t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
    for (const name of ['watchdog.exe', 'winexecutor.exe']) fs.writeFileSync(path.join(directory, name), name);
    const machine = { id: '22222222-2222-4222-8222-222222222222', name: 'debuggee', role: 'debuggee', services: {} };
    const updater = new RemoteUpdater({ config: () => ({}) }, { pollMs: 1, confirmBudgetMs: 100 });
    updater.portal = async () => ({});
    updater.watchdog = async (_machine, requestPath) =>
        requestPath === '/api/v1/updates'
            ? { id: 'bad' }
            : requestPath === '/api/v1/updates/bad'
              ? { state: 'failed', error: 'replacement failed' }
              : {};
    await assert.rejects(updater.deploy(machine, directory), /replacement failed/);
});
