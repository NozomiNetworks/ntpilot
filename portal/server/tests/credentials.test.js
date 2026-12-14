const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const yaml = require('js-yaml');
const { spawn } = require('node:child_process');

const { freePort, request, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

// startPortal boots a portal against a scratch credential file and returns the
// port plus the file path, so a test can assert what the portal read and what
// it wrote back.
async function startPortal(t, configBody, prepare = async () => {}) {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-creds-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));

    const vmsDir = path.join(temp, 'vms');
    fs.mkdirSync(vmsDir, { recursive: true });

    const configFile = path.join(temp, 'config', 'portal.yaml');
    if (configBody !== null) {
        fs.mkdirSync(path.dirname(configFile), { recursive: true });
        fs.writeFileSync(configFile, configBody, { mode: 0o600 });
    }
    await prepare({ temp, configFile });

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
    return { port, configFile, temp };
}

// The defaults must work out of the box, and the file must exist afterwards so
// an operator has something concrete to edit.
test('a missing credential file is created with the documented defaults', async t => {
    const { port, configFile } = await startPortal(t, null);

    assert.equal(fs.existsSync(configFile), true, 'portal did not create the credential file');
    const cfg = yaml.load(fs.readFileSync(configFile, 'utf8'));
    assert.equal(cfg.portal.username, 'nozomi');
    assert.equal(cfg.portal.password, 'nozomi');
    assert.equal(Object.hasOwn(cfg, 'services'), false);
    assert.equal(cfg.paths.vms, path.join(path.dirname(path.dirname(configFile)), 'vms'));
    assert.equal(cfg.paths.isos, path.join(path.dirname(path.dirname(configFile)), 'ISOs'));

    // Written with the defaults it documents.
    const ok = await request(port, 'GET', '/api/vms', undefined, 'nozomi:nozomi');
    assert.equal(ok.status, 200);

    // The shared secres group can update the database; other users cannot read it.
    assert.equal(fs.statSync(configFile).mode & 0o777, 0o660);
});

test('the selected config file controls VM and ISO directories', async t => {
    const { port } = await startPortal(
        t,
        [
            'paths:',
            '  vms: state/vms',
            '  isos: media',
            'machines:',
            '  33333333-3333-4333-8333-333333333333:',
            '    name: configured-vm',
            '    role: default',
            '    ip: dhcp',
            '',
        ].join('\n'),
        async ({ configFile }) => {
            const base = path.dirname(configFile);
            const vmId = '33333333-3333-4333-8333-333333333333';
            const vmDir = path.join(base, 'state', 'vms', vmId);
            fs.mkdirSync(vmDir, { recursive: true });
            const isoDir = path.join(base, 'media');
            fs.mkdirSync(isoDir, { recursive: true });
            fs.writeFileSync(path.join(isoDir, 'configured.iso'), 'test');
        },
    );

    const vms = await request(port, 'GET', '/api/vms', undefined, 'nozomi:nozomi');
    assert.equal(vms.status, 200);
    assert.deepEqual(
        vms.body.vms.map(vm => vm.name),
        ['configured-vm'],
    );

    const isos = await request(port, 'GET', '/api/isos', undefined, 'nozomi:nozomi');
    assert.equal(isos.status, 200);
    assert.deepEqual(
        isos.body.isos.map(iso => iso.name),
        ['configured.iso'],
    );
});

// The whole point of unifying: the portal authenticates with what the file
// says, not with a compiled-in default or an env var.
test('portal access is governed by the credential file', async t => {
    const { port } = await startPortal(
        t,
        ['portal:', '  username: alice', '  password: s3cret-from-file', ''].join('\n'),
    );

    const wrong = await request(port, 'GET', '/api/vms', undefined, 'nozomi:nozomi');
    assert.equal(wrong.status, 401, 'the old default still worked after the file changed it');

    const right = await request(port, 'GET', '/api/vms', undefined, 'alice:s3cret-from-file');
    assert.equal(right.status, 200);
});

// Changing a guest credential from the UI has to land in the same file, or the
// file stops being the truth the moment anyone uses the settings modal.
test('changing a per-machine service setting rewrites the same database record', async t => {
    const vmId = '77777777-7777-4777-8777-777777777777';
    const { port, configFile } = await startPortal(
        t,
        [
            'portal:',
            '  username: alice',
            '  password: s3cret-from-file',
            'machines:',
            `  ${vmId}:`,
            '    name: credentials-test-vm',
            '    role: debugger',
            '    ip: dhcp',
            '    services:',
            '      watchdog:',
            '        username: watchdog',
            '        password: watchdog-secret',
            '        port: 8444',
            '      winexecutor:',
            '        username: guest',
            '        password: win-secret',
            '        port: 8443',
            '      windbgremote:',
            '        username: dbg',
            '        password: dbg-secret',
            '        port: 5500',
            '        timeout_ms: 60000',
            '',
        ].join('\n'),
        async ({ temp }) => fs.mkdirSync(path.join(temp, 'vms', vmId), { recursive: true }),
    );
    const auth = 'alice:s3cret-from-file';
    const route = `/api/vms/${vmId}/config/services`;

    const updated = await request(port, 'PATCH', route, { windbgremote: { timeoutMs: 90000 } }, auth);
    assert.equal(updated.status, 200);
    assert.equal(updated.body.success, true);

    const cfg = yaml.load(fs.readFileSync(configFile, 'utf8'));
    assert.equal(cfg.machines[vmId].services.windbgremote.timeout_ms, 90000);

    // The other service and the portal's own credentials survive the rewrite.
    assert.equal(cfg.machines[vmId].services.winexecutor.port, 8443);
    assert.equal(cfg.portal.username, 'alice');
    assert.equal(cfg.portal.password, 's3cret-from-file');

    // And the running portal serves the new value without a restart.
    const readBack = await request(port, 'GET', route, undefined, auth);
    assert.equal(readBack.body.services.windbgremote.timeoutMs, 90000);
});

// Silently ignoring a legacy env var would downgrade a configured installation
// back to the defaults, which is exactly the failure this refactor must not
// introduce.
test('a legacy credential env var refuses to start', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-creds-legacy-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));

    const configFile = path.join(temp, 'portal.yaml');
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(await freePort()),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
            PORTAL_PASS: 'from-the-environment',
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });

    const { code, output } = await new Promise(resolve => {
        let output = '';
        portal.stdout.on('data', c => {
            output += c;
        });
        portal.stderr.on('data', c => {
            output += c;
        });
        portal.once('exit', code => resolve({ code, output }));
    });

    assert.notEqual(code, 0, 'portal started despite a legacy credential env var');
    assert.match(output, /PORTAL_PASS is no longer read/);
    assert.match(output, /portal\.yaml/);
});

// winexec-cli and windbg-cli read WINEXEC_PASS / WINDBG_PASS, so those are
// routinely exported in a working shell. Refusing to start on them would make
// "use the CLI, then restart the portal" impossible from one terminal.
test('an env var shared with the CLIs warns but does not block startup', async t => {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-creds-shared-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));
    const vmsDir = path.join(temp, 'vms');
    fs.mkdirSync(vmsDir, { recursive: true });

    const port = await freePort();
    const configFile = path.join(temp, 'portal.yaml');
    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(port),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
            WINEXEC_PASS: 'for-the-cli',
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));

    let output = '';
    portal.stdout.on('data', c => {
        output += c;
    });
    portal.stderr.on('data', c => {
        output += c;
    });
    await waitForPortal(portal);

    assert.match(output, /WINEXEC_PASS is set but the portal no longer reads it/);
    const ok = await request(port, 'GET', '/api/vms', undefined, 'nozomi:nozomi');
    assert.equal(ok.status, 200, 'portal did not serve after warning about a CLI env var');
});

// Falling back to the defaults when a credential file exists but cannot be used
// would leave the portal reachable with nozomi:nozomi while the operator
// believes their own password is in force. Observed for real: the file was
// created by a different uid than the portal runs as, and the portal silently
// served on defaults.
async function expectStartupFailure(t, writeConfig) {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-creds-bad-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));
    const configFile = path.join(temp, 'portal.yaml');
    writeConfig(configFile);

    const portal = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(await freePort()),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => portal.kill('SIGKILL'));

    return new Promise(resolve => {
        let output = '';
        portal.stdout.on('data', c => {
            output += c;
        });
        portal.stderr.on('data', c => {
            output += c;
        });
        portal.once('exit', code => resolve({ code, output }));
    });
}

test('a malformed credential file refuses to start rather than using defaults', async t => {
    const { code, output } = await expectStartupFailure(t, f =>
        fs.writeFileSync(f, 'portal:\n  username: alice\n   password: "unclosed\n', { mode: 0o600 }),
    );

    assert.notEqual(code, 0, 'portal started on defaults despite a malformed credential file');
    assert.match(output, /is not valid YAML/);
    assert.match(output, /refusing to run with default credentials/);
});

test('an invalid configured data path refuses to start', async t => {
    const { code, output } = await expectStartupFailure(t, f => fs.writeFileSync(f, 'paths:\n  vms: 42\n'));

    assert.notEqual(code, 0, 'portal started despite an invalid VM directory');
    assert.match(output, /paths\.vms must be a non-empty string/);
});

test('an unreadable credential file names the real problem, not YAML', async t => {
    if (process.getuid && process.getuid() === 0) {
        t.skip('root bypasses file permissions');
        return;
    }
    const { code, output } = await expectStartupFailure(t, f => {
        fs.writeFileSync(f, 'portal:\n  username: alice\n  password: secret\n');
        fs.chmodSync(f, 0o000);
    });

    assert.notEqual(code, 0, 'portal started on defaults despite an unreadable credential file');
    assert.match(output, /cannot be read/);
    assert.doesNotMatch(output, /is not valid YAML/, 'an unreadable file must not be reported as a YAML error');
});
