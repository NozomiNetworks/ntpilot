const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const { spawn } = require('node:child_process');

const { freePort, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');
const AUTH = `Basic ${Buffer.from('manager:manager-secret').toString('base64')}`;

async function startPortal(t) {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-xsite-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));
    fs.mkdirSync(path.join(temp, 'vms'));
    const configFile = path.join(temp, 'portal.yaml');
    fs.writeFileSync(configFile, 'portal:\n  username: manager\n  password: manager-secret\nmachines: {}\n', {
        mode: 0o600,
    });
    const port = await freePort();
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(port),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));
    await waitForPortal(portal);
    return port;
}

// A raw request with chosen headers; resolves the status and response headers.
function send(port, method, requestPath, headers = {}, body) {
    return new Promise((resolve, reject) => {
        const req = https.request(
            { hostname: '127.0.0.1', port, method, path: requestPath, rejectUnauthorized: false, headers },
            res => {
                res.resume();
                res.on('end', () => resolve({ status: res.statusCode, headers: res.headers }));
            },
        );
        req.once('error', reject);
        if (body) req.write(body);
        req.end();
    });
}

test('the portal grants no cross-origin access', async t => {
    const port = await startPortal(t);
    const evil = 'https://attacker.example';
    const read = await send(port, 'GET', '/api/vms', { Authorization: AUTH, Origin: evil });
    assert.equal(read.headers['access-control-allow-origin'], undefined);
    const preflight = await send(port, 'OPTIONS', '/api/vms/x/stop', {
        Origin: evil,
        'Access-Control-Request-Method': 'POST',
        'Access-Control-Request-Headers': 'content-type',
    });
    assert.equal(preflight.headers['access-control-allow-origin'], undefined);
    assert.equal(preflight.headers['access-control-allow-methods'], undefined);
});

// Open a WebSocket handshake by hand; resolves the HTTP status the portal sent.
function upgrade(port, headers) {
    return new Promise((resolve, reject) => {
        const req = https.request({
            hostname: '127.0.0.1',
            port,
            path: '/ws/vnc/no-such-vm',
            rejectUnauthorized: false,
            headers: {
                Authorization: AUTH,
                Connection: 'Upgrade',
                Upgrade: 'websocket',
                'Sec-WebSocket-Version': '13',
                'Sec-WebSocket-Key': Buffer.from('0123456789abcdef').toString('base64'),
                ...headers,
            },
        });
        req.once('upgrade', (res, socket) => {
            socket.destroy();
            resolve(res.statusCode);
        });
        req.once('response', res => {
            res.resume();
            resolve(res.statusCode);
        });
        req.once('error', error => (error.code === 'ECONNRESET' ? resolve('reset') : reject(error)));
        req.end();
    });
}

test('state-changing requests from another site are refused before authentication', async t => {
    const port = await startPortal(t);
    const post = headers => send(port, 'POST', '/api/vms/no-such-vm/stop', { Authorization: AUTH, ...headers });

    for (const headers of [
        { Origin: 'https://attacker.example' },
        // Another app on the same host is same-site but not same-origin.
        { Origin: `https://127.0.0.1:${port + 1}` },
        { Origin: 'null' },
        { 'Sec-Fetch-Site': 'cross-site' },
        { 'Sec-Fetch-Site': 'same-site', Origin: `https://127.0.0.1:${port}` },
    ]) {
        assert.equal((await post(headers)).status, 403, JSON.stringify(headers));
    }
    // Refused before the credential check: no login prompt for a foreign page.
    assert.equal((await send(port, 'POST', '/api/vms/x/stop', { Origin: 'https://attacker.example' })).status, 403);

    // The portal's own page, by any host name or SSH-forwarded local port: the
    // browser derives Host and Origin from the same address bar.
    for (const headers of [
        { Origin: `https://127.0.0.1:${port}`, 'Sec-Fetch-Site': 'same-origin' },
        { Host: 'localhost:9443', Origin: 'https://localhost:9443' },
        { Host: 'LabHost:8443', Origin: 'https://labhost:8443' },
        {}, // MCP, CLIs, curl
    ]) {
        assert.notEqual((await post(headers)).status, 403, JSON.stringify(headers));
    }
    // A cross-site link to the portal still opens it.
    const navigation = await send(port, 'GET', '/api/vms', {
        Authorization: AUTH,
        Origin: 'https://attacker.example',
        'Sec-Fetch-Site': 'cross-site',
    });
    assert.equal(navigation.status, 200);
});

test('VNC WebSocket handshakes from another site are refused', async t => {
    const port = await startPortal(t);
    assert.equal(await upgrade(port, { Origin: 'https://attacker.example' }), 403);
    assert.equal(await upgrade(port, { Host: 'localhost:9443', Origin: 'https://localhost:9443' }), 101);
    assert.equal(await upgrade(port, {}), 101);
});
