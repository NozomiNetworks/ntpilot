'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const net = require('node:net');
const { spawn } = require('node:child_process');
const { PNG } = require('pngjs');

const { freePort, certificate, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

// A compact RFB 3.8 server (None security, one raw full-screen update) on a
// fixed port, so the portal's capture path can be driven end to end.
function startRfbServer(port, width, height, color) {
    return new Promise(resolve => {
        const server = net.createServer(socket => {
            let buffer = Buffer.alloc(0);
            let phase = 'version';
            // The inventory can probe the VNC port without starting an RFB handshake.
            socket.on('error', error => {
                if (phase !== 'version' || error.code !== 'ECONNRESET') throw error;
            });
            const need = n => buffer.length >= n;
            const take = n => {
                const out = buffer.subarray(0, n);
                buffer = buffer.subarray(n);
                return out;
            };
            const init = Buffer.alloc(24);
            init.writeUInt16BE(width, 0);
            init.writeUInt16BE(height, 2);
            init.writeUInt8(32, 4);
            init.writeUInt8(24, 5);
            init.writeUInt8(1, 7);
            init.writeUInt16BE(255, 8);
            init.writeUInt16BE(255, 10);
            init.writeUInt16BE(255, 12);
            init.writeUInt8(16, 14);
            init.writeUInt8(8, 15);
            init.writeUInt32BE(1, 20);

            const update = () => {
                const pixels = Buffer.alloc(width * height * 4);
                const value = ((color[0] << 16) | (color[1] << 8) | color[2]) >>> 0;
                for (let i = 0; i < width * height; i++) pixels.writeUInt32LE(value, i * 4);
                const rect = Buffer.alloc(12);
                rect.writeUInt16BE(width, 4);
                rect.writeUInt16BE(height, 6);
                const header = Buffer.alloc(4);
                header.writeUInt16BE(1, 2);
                socket.write(Buffer.concat([header, rect, pixels]));
            };

            socket.write('RFB 003.008\n');
            socket.on('data', chunk => {
                buffer = Buffer.concat([buffer, chunk]);
                for (;;) {
                    if (phase === 'version') {
                        if (!need(12)) return;
                        take(12);
                        phase = 'choice';
                        socket.write(Buffer.from([1, 1]));
                    } else if (phase === 'choice') {
                        if (!need(1)) return;
                        take(1);
                        phase = 'init';
                        socket.write(Buffer.from([0, 0, 0, 0]));
                    } else if (phase === 'init') {
                        if (!need(1)) return;
                        take(1);
                        phase = 'messages';
                        socket.write(Buffer.concat([init, Buffer.from('x')]));
                    } else {
                        if (!need(1)) return;
                        const type = buffer[0];
                        if (type === 0) {
                            if (!need(20)) return;
                            take(20);
                        } else if (type === 2) {
                            if (!need(4)) return;
                            const count = buffer.readUInt16BE(2);
                            if (!need(4 + count * 4)) return;
                            const message = take(4 + count * 4);
                            assert.equal(count, 1);
                            assert.equal(message.readInt32BE(4), 0);
                        } else if (type === 3) {
                            if (!need(10)) return;
                            take(10);
                            update();
                        } else {
                            return;
                        }
                    }
                }
            });
        });
        server.listen(port, '127.0.0.1', () => resolve(server));
    });
}

function requestBinary(port, requestPath) {
    return new Promise((resolve, reject) => {
        const req = https.request(
            {
                hostname: '127.0.0.1',
                port,
                method: 'GET',
                path: requestPath,
                rejectUnauthorized: false,
                headers: { Authorization: `Basic ${Buffer.from('manager:manager-secret').toString('base64')}` },
            },
            res => {
                const chunks = [];
                res.on('data', chunk => chunks.push(chunk));
                res.on('end', () =>
                    resolve({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks) }),
                );
            },
        );
        req.once('error', reject);
        req.end();
    });
}

test('GET /api/vms/:name/screenshot captures over VNC with small defaults', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-screenshot-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));

    const vmsDir = path.join(temp, 'vms');
    const display = 9;
    for (const id of ['66666666-6666-4666-8666-666666666666', '77777777-7777-4777-8777-777777777777']) {
        fs.mkdirSync(path.join(vmsDir, id), { recursive: true });
    }

    const rfb = await startRfbServer(5900 + display, 4, 4, [10, 20, 30]);
    t.after(() => rfb.close());

    // A running VM whose command line carries the VNC display, and a second VM
    // that is configured but not running.
    const qemu = spawn('bash', [
        '-c',
        `exec -a "qemu-system-x86_64 -name shot-test-vm -vnc 127.0.0.1:${display}" sleep 300`,
    ]);
    t.after(() => qemu.kill('SIGKILL'));

    const configFile = path.join(temp, 'portal.yaml');
    fs.writeFileSync(
        configFile,
        [
            'portal:',
            '  username: manager',
            '  password: manager-secret',
            'machines:',
            '  66666666-6666-4666-8666-666666666666:',
            '    name: shot-test-vm',
            '    role: debuggee',
            '    ip: 127.0.0.1',
            '    services:',
            '      watchdog:',
            '        username: machine-user',
            '        password: machine-secret',
            '        port: 1',
            '      winexecutor:',
            '        username: machine-user',
            '        password: machine-secret',
            '        port: 1',
            '  77777777-7777-4777-8777-777777777777:',
            '    name: idle-test-vm',
            '    role: debuggee',
            '    ip: 127.0.0.1',
            '    services:',
            '      watchdog:',
            '        username: machine-user',
            '        password: machine-secret',
            '        port: 1',
            '      winexecutor:',
            '        username: machine-user',
            '        password: machine-secret',
            '        port: 1',
            '',
        ].join('\n'),
        { mode: 0o600 },
    );

    const portalPort = await freePort();
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(portalPort),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));
    await waitForPortal(portal);

    // Defaults: half resolution, RGB PNG, dimensions in the headers.
    const small = await requestBinary(portalPort, '/api/vms/shot-test-vm/screenshot');
    assert.equal(small.status, 200);
    assert.equal(small.headers['content-type'], 'image/png');
    assert.equal(small.headers['cache-control'], 'no-store');
    assert.equal(small.headers['x-screenshot-width'], '2');
    assert.equal(small.headers['x-screenshot-height'], '2');
    const decoded = PNG.sync.read(small.body);
    assert.deepEqual([decoded.width, decoded.height], [2, 2]);
    assert.deepEqual([...decoded.data.subarray(0, 4)], [10, 20, 30, 255]);

    // scale=1 delivers native pixels.
    const native = await requestBinary(portalPort, '/api/vms/shot-test-vm/screenshot?scale=1');
    assert.equal(native.status, 200);
    assert.equal(native.headers['x-screenshot-width'], '4');
    assert.deepEqual([PNG.sync.read(native.body).width, PNG.sync.read(native.body).height], [4, 4]);

    // Bad options are rejected before any VNC work.
    const bad = await requestBinary(portalPort, '/api/vms/shot-test-vm/screenshot?scale=2');
    assert.equal(bad.status, 400);
    assert.equal(JSON.parse(bad.body.toString()).code, 'INVALID_SCREENSHOT_OPTION');

    // Unknown VM is a 404, a configured but stopped VM is a 409.
    const missing = await requestBinary(portalPort, '/api/vms/no-such-vm/screenshot');
    assert.equal(missing.status, 404);
    assert.equal(JSON.parse(missing.body.toString()).code, 'VM_NOT_FOUND');
    const stopped = await requestBinary(portalPort, '/api/vms/idle-test-vm/screenshot');
    assert.equal(stopped.status, 409);
    assert.equal(JSON.parse(stopped.body.toString()).code, 'VM_NOT_RUNNING');
});
