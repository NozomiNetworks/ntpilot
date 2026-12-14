const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const net = require('node:net');
const { spawn, execFileSync } = require('node:child_process');

const { freePort, certificate, request, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

// Longer than the 5s socket timeout that Node >= 19 puts on https.globalAgent,
// so a route meant to be unbounded is actually exercised past that threshold.
const SLOW_GUEST_MS = 6500;

test('MCP service routes proxy through vm-manager with manager-owned discovery and credentials', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-proxy-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));

    const certDir = path.join(temp, 'certs');
    const vmsDir = path.join(temp, 'vms');
    const fakeBinDir = path.join(temp, 'bin');
    const psCountFile = path.join(temp, 'ps-count');
    const psDelayFile = path.join(temp, 'delay-ps');
    fs.mkdirSync(certDir, { recursive: true });
    fs.mkdirSync(fakeBinDir, { recursive: true });
    fs.writeFileSync(
        path.join(fakeBinDir, 'ps'),
        [
            '#!/bin/sh',
            'printf "x\\n" >> "$TEST_PS_COUNT"',
            'if [ -e "$TEST_PS_DELAY" ]; then sleep 0.4; fi',
            'exec "$REAL_PS" "$@"',
            '',
        ].join('\n'),
        { mode: 0o755 },
    );
    for (const [id, name, role] of [
        ['44444444-4444-4444-8444-444444444444', 'proxy-test-vm', 'debugger'],
        ['55555555-5555-4555-8555-555555555555', 'stopped-test-vm', 'debuggee'],
    ]) {
        const vmDir = path.join(vmsDir, id);
        fs.mkdirSync(vmDir, { recursive: true });
    }

    const guestPort = await freePort();
    const seen = [];
    const acceptedAuth = new Set([
        `Basic ${Buffer.from('guest:guest-secret').toString('base64')}`,
        `Basic ${Buffer.from('machine-user:machine-secret').toString('base64')}`,
    ]);
    const watchdogPatches = [];
    const guest = https.createServer(certificate(certDir), (req, res) => {
        let raw = '';
        req.on('data', chunk => {
            raw += chunk;
        });
        req.on('end', () => {
            seen.push({
                method: req.method,
                path: req.url,
                auth: req.headers.authorization,
                body: raw ? JSON.parse(raw) : null,
            });
            res.setHeader('Content-Type', 'application/json');
            if (!acceptedAuth.has(req.headers.authorization)) {
                res.statusCode = 401;
                res.end(JSON.stringify({ ok: false, error: { code: 'AUTH_FAILED', message: 'bad credentials' } }));
                return;
            }
            if (req.url === '/command') {
                if (raw && JSON.parse(raw).slow) {
                    setTimeout(() => {
                        res.statusCode = 409;
                        res.end(
                            JSON.stringify({
                                ok: false,
                                error: { code: 'WORKER_UNRESPONSIVE', message: 'inner worker expired' },
                            }),
                        );
                    }, SLOW_GUEST_MS);
                    return;
                }
                setTimeout(() => res.end(JSON.stringify({ ok: true, result: { output: 'delayed result' } })), 150);
                return;
            }
            if (req.url === '/reset' && raw && JSON.parse(raw).slow) {
                setTimeout(() => res.end(JSON.stringify({ ok: true, result: { slow: true } })), SLOW_GUEST_MS);
                return;
            }
            // Guest service settings are applied through the watchdog's own
            // management API, which owns the configuration file and publishes
            // the patch atomically. The portal never rewrites watchdog.yaml
            // over WinExecutor, so there is no upload to observe here.
            if (req.url === '/api/v1/config' && req.method === 'PATCH') {
                const patch = raw ? JSON.parse(raw) : {};
                watchdogPatches.push(patch);
                for (const service of Object.values(patch)) {
                    if (service && service.username) {
                        acceptedAuth.add(
                            `Basic ${Buffer.from(`${service.username}:machine-secret`).toString('base64')}`,
                        );
                    }
                }
                res.end(JSON.stringify({ ok: true, result: { services: [] } }));
                return;
            }
            if (req.url === '/process/run') res.statusCode = 202;
            res.end(JSON.stringify({ ok: true, result: { path: req.url, payload: raw ? JSON.parse(raw) : null } }));
        });
    });
    await new Promise((resolve, reject) =>
        guest.listen(guestPort, '127.0.0.1', err => (err ? reject(err) : resolve())),
    );
    t.after(() => guest.close());

    const qemu = spawn('bash', ['-c', 'exec -a "qemu-system-x86_64 -name proxy-test-vm" sleep 300'], {
        stdio: 'ignore',
    });
    t.after(() => qemu.kill('SIGKILL'));

    // Every credential the portal uses comes from this one file; there is no
    // env-var path any more, and setting one is a startup error.
    const portalConfigFile = path.join(temp, 'portal.yaml');
    fs.writeFileSync(
        portalConfigFile,
        [
            'portal:',
            '  username: manager',
            '  password: manager-secret',
            'machines:',
            '  44444444-4444-4444-8444-444444444444:',
            '    name: proxy-test-vm',
            '    role: debugger',
            '    ip: 127.0.0.1',
            '    services:',
            '      watchdog:',
            '        username: machine-user',
            '        password: machine-secret',
            `        port: ${guestPort}`,
            '      winexecutor:',
            '        username: machine-user',
            '        password: machine-secret',
            `        port: ${guestPort}`,
            '      windbgremote:',
            '        username: machine-user',
            '        password: machine-secret',
            `        port: ${guestPort}`,
            '        timeout_ms: 60000',
            '  55555555-5555-4555-8555-555555555555:',
            '    name: stopped-test-vm',
            '    role: debuggee',
            '    ip: 127.0.0.1',
            '    services:',
            '      watchdog:',
            '        username: machine-user',
            '        password: machine-secret',
            `        port: ${guestPort}`,
            '      winexecutor:',
            '        username: machine-user',
            '        password: machine-secret',
            `        port: ${guestPort}`,
            '',
        ].join('\n'),
        { mode: 0o600 },
    );

    const portalPort = await freePort();
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', portalConfigFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(portalPort),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
            VM_INVENTORY_TTL_MS: '200',
            PATH: `${fakeBinDir}${path.delimiter}${process.env.PATH}`,
            REAL_PS: execFileSync('which', ['ps'], { encoding: 'utf8' }).trim(),
            TEST_PS_COUNT: psCountFile,
            TEST_PS_DELAY: psDelayFile,
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));
    await waitForPortal(portal);

    // A lifecycle action that lands during an inventory build invalidates that
    // build too. Delay ps so the failed start below deterministically occurs
    // after the scan began; the awaiting /api/vms call must follow a retry.
    await new Promise(resolve => setTimeout(resolve, 250));
    fs.writeFileSync(psDelayFile, '');
    const inventoryRequest = request(portalPort, 'GET', '/api/vms');
    const scanDeadline = Date.now() + 3000;
    while (Date.now() < scanDeadline) {
        const scans = fs.existsSync(psCountFile) ? fs.readFileSync(psCountFile, 'utf8').trim().split('\n').length : 0;
        if (scans >= 2) break;
        await new Promise(resolve => setTimeout(resolve, 10));
    }
    const failedStart = await request(portalPort, 'POST', '/api/vms/missing-vm/start');
    assert.equal(failedStart.status, 404);
    fs.rmSync(psDelayFile, { force: true });
    await inventoryRequest;
    const scansAfterInvalidation = fs.readFileSync(psCountFile, 'utf8').trim().split('\n').length;
    assert.ok(scansAfterInvalidation >= 3, 'an inventory invalidated in flight was not rebuilt');

    const run = await request(portalPort, 'POST', '/api/vms/proxy-test-vm/services/winexecutor/process/run', {
        command: 'whoami',
    });
    assert.equal(run.status, 202);
    assert.equal(run.body.ok, true);
    assert.deepEqual(run.body.result.payload, { command: 'whoami' });

    // The guest operation owns its timeout. The proxy adds transport margin
    // and must not cut off a response merely because timeout_ms is small.
    const command = await request(portalPort, 'POST', '/api/vms/proxy-test-vm/services/windbgremote/command', {
        command: 'g',
        timeout_ms: 25,
    });
    assert.equal(command.status, 200);
    assert.deepEqual(command.body, { ok: true, result: { output: 'delayed result' } });

    assert.equal(seen[0].auth, `Basic ${Buffer.from('machine-user:machine-secret').toString('base64')}`);
    assert.equal(seen[0].path, '/process/run');
    assert.equal(seen[1].path, '/command');

    const readiness = await request(portalPort, 'GET', '/api/service-states');
    assert.equal(readiness.status, 200);
    assert.equal(readiness.body.services['proxy-test-vm'].watchdog, true);

    const routedCalls = [
        ['GET', 'winexecutor', '/health'],
        ['POST', 'winexecutor', '/files/upload'],
        ['POST', 'winexecutor', '/files/download'],
        ['POST', 'winexecutor', '/files/delete'],
        ['GET', 'winexecutor', '/process/list'],
        ['GET', 'winexecutor', '/process/status/job-1'],
        ['GET', 'winexecutor', '/process/by-request/retry-key'],
        ['POST', 'winexecutor', '/process/stop/job-1'],
        ['POST', 'winexecutor', '/process/kill/job-1'],
        ['POST', 'winexecutor', '/reset'],
        ['GET', 'windbgremote', '/health'],
        ['POST', 'windbgremote', '/attach'],
        ['POST', 'windbgremote', '/detach'],
        ['GET', 'windbgremote', '/target/status'],
        ['POST', 'windbgremote', '/target/interrupt'],
        ['POST', 'windbgremote', '/target/resume'],
        ['POST', 'windbgremote', '/step'],
        ['POST', 'windbgremote', '/reset'],
    ];
    for (const [method, service, guestPath] of routedCalls) {
        const body = method === 'POST' ? { timeout_ms: 25 } : undefined;
        const response = await request(
            portalPort,
            method,
            `/api/vms/proxy-test-vm/services/${service}${guestPath}`,
            body,
        );
        assert.equal(response.status, 200, `${method} ${service}${guestPath}`);
        assert.equal(response.body.ok, true, `${method} ${service}${guestPath}`);
        assert.equal(seen.at(-1).path, guestPath);
    }

    // Routes registered with no proxy timeout must be unbounded: the
    // guest operation and caller cancellation are the only bounds. Inheriting
    // https.globalAgent (keepAlive with a 5s socket timeout on Node >= 19)
    // would instead fail this at 5s with SERVICE_UNREACHABLE, cutting off a
    // long WinExecutor /reset, an /attach after reboot, or a large upload.
    const slowReset = await request(portalPort, 'POST', '/api/vms/proxy-test-vm/services/winexecutor/reset', {
        slow: true,
    });
    assert.equal(slowReset.status, 200);
    assert.deepEqual(slowReset.body, { ok: true, result: { slow: true } });

    // A wedged debugger worker is reported by windbgremote as a typed
    // WORKER_UNRESPONSIVE only after its own helper watchdog margin (30s,
    // internal/windbgremote/backend_proxy.go) past timeout_ms. The proxy must
    // outlast that margin, or it replaces a typed, recoverable error with a
    // transport-level SERVICE_UNREACHABLE and hides managed recovery.
    const wedged = await request(portalPort, 'POST', '/api/vms/proxy-test-vm/services/windbgremote/command', {
        command: '.reload /f',
        timeout_ms: 25,
        slow: true,
    });
    assert.equal(wedged.status, 409);
    assert.equal(wedged.body.error.code, 'WORKER_UNRESPONSIVE');

    const stopped = await request(portalPort, 'GET', '/api/vms/stopped-test-vm/services/winexecutor/health');
    assert.equal(stopped.status, 409);
    assert.equal(stopped.body.error.code, 'VM_NOT_RUNNING');

    const unknown = await request(portalPort, 'GET', '/api/vms/missing-vm/services/winexecutor/health');
    assert.equal(unknown.status, 404);
    assert.equal(unknown.body.error.code, 'VM_NOT_FOUND');

    const unauthorized = await request(
        portalPort,
        'GET',
        '/api/vms/proxy-test-vm/services/winexecutor/health',
        undefined,
        'wrong:credentials',
    );
    assert.equal(unauthorized.status, 401);

    const liveSettings = await request(portalPort, 'PATCH', '/api/vms/proxy-test-vm/config/services', {
        windbgremote: { username: 'new-debug-user' },
    });
    assert.equal(liveSettings.status, 200);
    assert.equal(liveSettings.body.remoteUpdated, true);
    assert.ok(
        watchdogPatches.some(patch => patch.windbgremote && patch.windbgremote.username === 'new-debug-user'),
        'the portal did not send the changed username to a guest watchdog',
    );

    // The inventory cache exists to keep getVMs() off the hot path, but it must
    // expire on its own: VMs also stop by routes other than the portal's own
    // lifecycle handlers (a guest shutdown, a crash, vm-manager run directly),
    // and a cache that pinned RUNNING forever would proxy into a dead VM.
    const qemuExited = new Promise(resolve => qemu.once('exit', resolve));
    qemu.kill('SIGKILL');
    await qemuExited;
    await new Promise(resolve => setTimeout(resolve, 250));
    const gone = await request(portalPort, 'GET', '/api/vms/proxy-test-vm/services/winexecutor/health');
    assert.equal(gone.status, 409, 'the first request after expiry used stale VM state');
    assert.equal(gone.body.error.code, 'VM_NOT_RUNNING');
});
