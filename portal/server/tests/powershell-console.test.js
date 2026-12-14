const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const { spawn } = require('node:child_process');

const { freePort, certificate, request, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

// What powershell.exe puts on stderr once winexecutor redirects it: the error
// stream arrives serialised as CLIXML, not as the text the user typed at.
const CLIXML_STDERR =
    '#< CLIXML\n<Objs Version="1.1.0.1" xmlns="http://schemas.microsoft.com/powershell/2004/04">' +
    '<S S="Error">Get-Foo : The term \'Get-Foo\' is not recognized._x000D__x000A_</S>' +
    '<S S="Error">+ Get-Foo -Path &lt;C:\\temp&gt;_x000D__x000A_</S></Objs>';

test('the PowerShell console starts, polls and stops a command on a lab VM', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-ps-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));

    const certDir = path.join(temp, 'certs');
    const vmsDir = path.join(temp, 'vms');
    fs.mkdirSync(certDir, { recursive: true });
    // A debuggee: the PowerShell console is offered on every winexecutor
    // machine, not only on debuggers.
    const vmId = '66666666-6666-4666-8666-666666666666';
    const vmDir = path.join(vmsDir, vmId);
    fs.mkdirSync(vmDir, { recursive: true });

    // Fake winexecutor. The job reports `running` until it is polled twice, so
    // the console's poll loop is exercised, and can be killed early.
    const guestPort = await freePort();
    const jobs = new Map();
    let started = null;
    const guest = https.createServer(certificate(certDir), (req, res) => {
        let raw = '';
        req.on('data', chunk => {
            raw += chunk;
        });
        req.on('end', () => {
            const body = raw ? JSON.parse(raw) : null;
            res.setHeader('Content-Type', 'application/json');
            const reply = result => res.end(JSON.stringify({ ok: true, result }));

            if (req.url === '/health') return reply({ uptime_seconds: 12 });

            if (req.url === '/process/run') {
                started = body;
                const id = `job-${jobs.size + 1}`;
                jobs.set(id, { id, polls: 0, state: 'running' });
                return reply({ job_id: id });
            }

            const statusMatch = req.url.match(/^\/process\/status\/(.+)$/);
            if (statusMatch) {
                const job = jobs.get(statusMatch[1]);
                if (!job) {
                    res.statusCode = 404;
                    return res.end(
                        JSON.stringify({ ok: false, error: { code: 'JOB_NOT_FOUND', message: 'job not found' } }),
                    );
                }
                job.polls++;
                if (job.state === 'killed') {
                    return reply({ job_id: job.id, state: 'killed', stdout: 'tick\ntick\n', stderr: '' });
                }
                if (job.polls < 2) {
                    return reply({ job_id: job.id, state: 'running', stdout: '', stderr: '' });
                }
                return reply({
                    job_id: job.id,
                    state: 'exited',
                    exit_code: 1,
                    stdout: 'partial output\n',
                    stderr: CLIXML_STDERR,
                    stdout_truncated: true,
                });
            }

            const stopMatch = req.url.match(/^\/process\/stop\/(.+)$/);
            if (stopMatch) {
                const job = jobs.get(stopMatch[1]);
                job.state = 'killed';
                return reply({ job_id: job.id, state: 'killed', stdout: 'tick\ntick\n', stderr: '' });
            }

            res.statusCode = 404;
            res.end(JSON.stringify({ ok: false, error: { code: 'NOT_FOUND', message: req.url } }));
        });
    });
    await new Promise((resolve, reject) =>
        guest.listen(guestPort, '127.0.0.1', err => (err ? reject(err) : resolve())),
    );
    t.after(() => guest.close());

    const portalConfigFile = path.join(temp, 'portal.yaml');
    fs.writeFileSync(
        portalConfigFile,
        [
            'portal:',
            '  username: manager',
            '  password: manager-secret',
            'machines:',
            `  ${vmId}:`,
            '    name: ps-test-vm',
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
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', portalConfigFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(portalPort),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
            VM_INVENTORY_TTL_MS: '200',
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));
    await waitForPortal(portal);

    // The status pill reads winexecutor's own health, like the debugger
    // console reads windbgremote's.
    const status = await request(portalPort, 'GET', '/api/vms/ps-test-vm/powershell/status');
    assert.equal(status.status, 200);
    assert.equal(status.body.success, true);

    const empty = await request(portalPort, 'POST', '/api/vms/ps-test-vm/powershell/start', { command: '   ' });
    assert.equal(empty.status, 400);
    assert.equal(empty.body.success, false);

    const start = await request(portalPort, 'POST', '/api/vms/ps-test-vm/powershell/start', {
        command: 'Get-ChildItem C:\\',
    });
    assert.equal(start.status, 200);
    assert.equal(start.body.success, true);
    assert.equal(start.body.job_id, 'job-1');

    // The guest is asked to run the command as typed, wrapped only to keep
    // progress records off stderr, and encoded the way powershell.exe expects.
    assert.deepEqual(started.command.slice(0, 4), ['powershell', '-NoProfile', '-NonInteractive', '-EncodedCommand']);
    const script = Buffer.from(started.command[4], 'base64').toString('utf16le');
    assert.match(script, /\$ProgressPreference = 'SilentlyContinue'/);
    assert.match(script, /Get-ChildItem C:\\/);
    assert.equal(started.stdout_mode, 'capture');
    assert.equal(started.stderr_mode, 'capture');

    // First poll: still running, so the console keeps the Stop button live.
    const first = await request(portalPort, 'GET', '/api/vms/ps-test-vm/powershell/job/job-1');
    assert.equal(first.body.success, true);
    assert.equal(first.body.result.running, true);
    assert.equal(first.body.result.state, 'running');

    // Second poll: finished. A failing command is still a successful call, and
    // the CLIXML error stream is unwrapped into plain text for display.
    const done = await request(portalPort, 'GET', '/api/vms/ps-test-vm/powershell/job/job-1');
    assert.equal(done.body.success, true);
    assert.equal(done.body.result.running, false);
    assert.equal(done.body.result.state, 'exited');
    assert.equal(done.body.result.exit_code, 1);
    assert.equal(done.body.result.stdout, 'partial output\n');
    assert.equal(done.body.result.truncated, true);
    // _x000D__x000A_ is CRLF: the guest's own line endings are preserved.
    assert.equal(
        done.body.result.stderr,
        "Get-Foo : The term 'Get-Foo' is not recognized.\r\n+ Get-Foo -Path <C:\\temp>\r\n",
    );
    assert.doesNotMatch(done.body.result.stderr, /CLIXML|<S /);

    // A command that would never end is the user's to stop; what it printed
    // before being killed still comes back.
    const runaway = await request(portalPort, 'POST', '/api/vms/ps-test-vm/powershell/start', {
        command: 'while ($true) { "tick"; Start-Sleep 1 }',
    });
    assert.equal(runaway.body.job_id, 'job-2');

    const stopped = await request(portalPort, 'POST', '/api/vms/ps-test-vm/powershell/stop/job-2');
    assert.equal(stopped.status, 200);
    assert.equal(stopped.body.success, true);
    assert.equal(stopped.body.result.state, 'killed');
    assert.equal(stopped.body.result.running, false);
    assert.equal(stopped.body.result.stdout, 'tick\ntick\n');

    // The next poll agrees, which is what ends the console's poll loop.
    const afterStop = await request(portalPort, 'GET', '/api/vms/ps-test-vm/powershell/job/job-2');
    assert.equal(afterStop.body.result.running, false);
    assert.equal(afterStop.body.result.state, 'killed');

    // An unknown VM never reaches a guest.
    const unknown = await request(portalPort, 'GET', '/api/vms/no-such-vm/powershell/status');
    assert.equal(unknown.status, 404);
    assert.equal(unknown.body.success, false);
});
