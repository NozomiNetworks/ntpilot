const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const { spawn } = require('node:child_process');

const { freePort, certificate, request, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

// PowerShell ends a single-quoted literal at ' and at the typographic quotes
// U+2018-U+201B. A guest can name a folder like this; the file manager sends
// that path back when the user opens or deletes it.
const HOSTILE_PATH = "C:\\x\u2019; Start-Process calc; \u2018'\u201a\u201b";

test('file manager paths reach PowerShell as data, never as script text', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-fm-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));
    const certDir = path.join(temp, 'certs');
    fs.mkdirSync(certDir, { recursive: true });
    const vmId = '77777777-7777-4777-8777-777777777777';
    fs.mkdirSync(path.join(temp, 'vms', vmId), { recursive: true });

    // Fake winexecutor: every job exits at once with a successful JSON reply,
    // and the scripts it was asked to run are kept for inspection.
    const scripts = [];
    const guestPort = await freePort();
    const guest = https.createServer(certificate(certDir), (req, res) => {
        let raw = '';
        req.on('data', chunk => {
            raw += chunk;
        });
        req.on('end', () => {
            res.setHeader('Content-Type', 'application/json');
            const reply = result => res.end(JSON.stringify({ ok: true, result }));
            if (req.url === '/process/run') {
                const { command } = JSON.parse(raw);
                assert.equal(command[3], '-EncodedCommand');
                scripts.push(Buffer.from(command[4], 'base64').toString('utf16le'));
                return reply({ job_id: `job-${scripts.length}` });
            }
            if (req.url.startsWith('/process/status/')) {
                return reply({ state: 'exited', exit_code: 0, stdout: '{"ok":true,"entries":[]}', stderr: '' });
            }
            res.statusCode = 404;
            res.end(JSON.stringify({ ok: false, error: { code: 'NOT_FOUND', message: req.url } }));
        });
    });
    await new Promise((resolve, reject) =>
        guest.listen(guestPort, '127.0.0.1', err => (err ? reject(err) : resolve())),
    );
    t.after(() => guest.close());

    const configFile = path.join(temp, 'portal.yaml');
    fs.writeFileSync(
        configFile,
        [
            'portal:',
            '  username: manager',
            '  password: manager-secret',
            'machines:',
            `  ${vmId}:`,
            '    name: fm-test-vm',
            '    role: debuggee',
            '    ip: 127.0.0.1',
            '    services:',
            '      watchdog:',
            '        username: guest',
            '        password: guest-secret',
            `        port: ${guestPort}`,
            '      winexecutor:',
            '        username: guest',
            '        password: guest-secret',
            `        port: ${guestPort}`,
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

    const list = await request(
        portalPort,
        'GET',
        `/api/vms/fm-test-vm/files/list?path=${encodeURIComponent(HOSTILE_PATH)}`,
    );
    assert.equal(list.body.success, true, JSON.stringify(list.body));
    const del = await request(portalPort, 'POST', '/api/vms/fm-test-vm/files/delete', { path: HOSTILE_PATH });
    assert.equal(del.body.success, true, JSON.stringify(del.body));

    assert.equal(scripts.length, 2);
    const encoded = Buffer.from(HOSTILE_PATH, 'utf8').toString('base64');
    for (const script of scripts) {
        assert.ok(
            script.includes(`$path = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${encoded}'))`),
        );
        assert.ok(!script.includes('Start-Process calc'), 'the path must not appear as script text');
    }
});
