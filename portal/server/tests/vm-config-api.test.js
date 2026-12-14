const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const https = require('node:https');
const { spawn } = require('node:child_process');
const yaml = require('js-yaml');

const { certificate, freePort, request, waitForPortal } = require('./helpers');

const portalDir = path.resolve(__dirname, '..');

async function startPortal(t) {
    const temp = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-vm-config-test-'));
    t.after(() => fs.rmSync(temp, { recursive: true, force: true }));
    const vmsDir = path.join(temp, 'vms');
    fs.mkdirSync(vmsDir, { recursive: true });
    const vm = id => {
        const dir = path.join(vmsDir, id);
        fs.mkdirSync(dir, { recursive: true });
    };
    vm('11111111-1111-4111-8111-111111111111');
    vm('22222222-2222-4222-8222-222222222222');

    const configFile = path.join(temp, 'config', 'portal.yaml');
    fs.mkdirSync(path.dirname(configFile), { recursive: true });
    fs.writeFileSync(
        configFile,
        [
            'portal:',
            '  username: manager',
            '  password: manager-secret',
            'machines:',
            '  11111111-1111-4111-8111-111111111111:',
            '    name: first-vm',
            '    role: debugger',
            '    ip: dhcp',
            '    mac: 52:54:00:00:00:01',
            '    services:',
            '      watchdog:',
            '        username: watchdog',
            '        password: original-watchdog-password',
            '        port: 8444',
            '      winexecutor:',
            '        username: guest',
            '        password: original-win-password',
            '        port: 8443',
            '      windbgremote:',
            '        username: dbg',
            '        password: original-dbg-password',
            '        port: 5500',
            '        timeout_ms: 60000',
            '  22222222-2222-4222-8222-222222222222:',
            '    name: second-vm',
            '    role: default',
            '    ip: dhcp',
            '    mac: 52:54:00:00:00:02',
            '',
        ].join('\n'),
        { mode: 0o600 },
    );

    const port = await freePort();
    const child = spawn(process.execPath, [path.join(portalDir, 'server.js'), '--config', configFile], {
        cwd: portalDir,
        env: {
            ...process.env,
            PORT: String(port),
            NTPILOT_ROOT: temp,
            PORTAL_CERTS_DIR: path.join(temp, 'portal-certs'),
            DNSMASQ_LEASES_FILE: path.join(temp, 'dnsmasq.leases'),
            VM_INVENTORY_TTL_MS: '25',
        },
        stdio: ['ignore', 'pipe', 'pipe'],
    });
    t.after(() => child.kill('SIGKILL'));
    await waitForPortal(child);
    return { temp, vmsDir, configFile, port, vm };
}

test('machine config returns defaults and resolves stable id and display name', async t => {
    const { port } = await startPortal(t);
    const byId = await request(port, 'GET', '/api/vms/11111111-1111-4111-8111-111111111111/config');
    assert.equal(byId.status, 200);
    assert.equal(byId.body.config.id, '11111111-1111-4111-8111-111111111111');
    assert.equal(byId.body.config.name, 'first-vm');
    assert.equal(byId.body.config.ip, 'dhcp');
    assert.equal(byId.body.config.audioDevice, 'none');

    const byName = await request(port, 'GET', '/api/vms/first-vm/config');
    assert.equal(byName.status, 200);
    assert.deepEqual(byName.body.config, byId.body.config);
});

test('clone and delete APIs update inventory and disk assets', async t => {
    const { port, vmsDir } = await startPortal(t);
    const sourceId = '22222222-2222-4222-8222-222222222222';
    fs.writeFileSync(path.join(vmsDir, sourceId, `${sourceId}.qcow2`), 'disk');
    fs.writeFileSync(path.join(vmsDir, sourceId, 'asset.txt'), 'asset');

    const invalid = await request(port, 'POST', '/api/vms/second-vm/clone', { name: '../bad' });
    assert.equal(invalid.status, 400);
    const cloned = await request(port, 'POST', '/api/vms/second-vm/clone', { name: 'second-copy' });
    assert.equal(cloned.status, 200);
    const cloneId = cloned.body.vm.id;
    assert.equal(cloned.body.vm.name, 'second-copy');
    assert.equal(fs.readFileSync(path.join(vmsDir, cloneId, `${cloneId}.qcow2`), 'utf8'), 'disk');
    assert.equal(fs.readFileSync(path.join(vmsDir, cloneId, 'asset.txt'), 'utf8'), 'asset');

    const duplicate = await request(port, 'POST', '/api/vms/second-vm/clone', { name: 'second-copy' });
    assert.equal(duplicate.status, 409);
    const listed = await request(port, 'GET', '/api/vms');
    assert.equal(
        listed.body.vms.some(vm => vm.id === cloneId),
        true,
    );

    const deleted = await request(port, 'DELETE', `/api/vms/${cloneId}`);
    assert.equal(deleted.status, 200);
    assert.equal(fs.existsSync(path.join(vmsDir, cloneId)), false);
    const after = await request(port, 'GET', '/api/vms');
    assert.equal(
        after.body.vms.some(vm => vm.id === cloneId),
        false,
    );
});

test('rename is stopped-only, globally unique, and updates inventory identity', async t => {
    const { port, vmsDir } = await startPortal(t);
    const renamed = await request(port, 'PATCH', '/api/vms/11111111-1111-4111-8111-111111111111/config', {
        name: 'renamed-vm',
    });
    assert.equal(renamed.status, 200);
    assert.equal(renamed.body.config.id, '11111111-1111-4111-8111-111111111111');
    assert.equal(renamed.body.config.name, 'renamed-vm');
    assert.equal(fs.existsSync(path.join(vmsDir, '11111111-1111-4111-8111-111111111111')), true);
    const persisted = require('js-yaml').load(
        fs.readFileSync(path.join(path.dirname(vmsDir), 'config', 'portal.yaml'), 'utf8'),
    );
    assert.equal(persisted.machines['11111111-1111-4111-8111-111111111111'].name, 'renamed-vm');

    const inventory = await request(port, 'GET', '/api/vms');
    assert.equal(inventory.status, 200);
    const item = inventory.body.vms.find(vm => vm.id === '11111111-1111-4111-8111-111111111111');
    assert.equal(item.name, 'renamed-vm');

    const collision = await request(port, 'PATCH', '/api/vms/11111111-1111-4111-8111-111111111111/config', {
        name: 'second-vm',
    });
    assert.equal(collision.status, 409);

    const running = spawn('bash', ['-c', 'exec -a "qemu-system-x86_64 -name renamed-vm" sleep 30'], {
        stdio: 'ignore',
    });
    t.after(() => running.kill('SIGKILL'));
    await new Promise(resolve => setTimeout(resolve, 100));
    const denied = await request(port, 'PATCH', '/api/vms/11111111-1111-4111-8111-111111111111/config', {
        name: 'while-running',
    });
    assert.equal(denied.status, 409);
});

test('partial machine patch preserves omitted values and persists audio', async t => {
    const { port } = await startPortal(t);
    const changed = await request(port, 'PATCH', '/api/vms/11111111-1111-4111-8111-111111111111/config', {
        audioDevice: 'intel-hda',
    });
    assert.equal(changed.status, 200);
    assert.equal(changed.body.restartRequired, false);
    assert.equal(changed.body.config.name, 'first-vm');
    assert.equal(changed.body.config.ip, 'dhcp');
    assert.equal(changed.body.config.audioDevice, 'intel-hda');

    const readBack = await request(port, 'GET', '/api/vms/11111111-1111-4111-8111-111111111111/config');
    assert.equal(readBack.body.config.audioDevice, 'intel-hda');
    assert.equal(readBack.body.config.ip, 'dhcp');

    const running = spawn('bash', ['-c', 'exec -a "qemu-system-x86_64 -name first-vm" sleep 30'], { stdio: 'ignore' });
    t.after(() => running.kill('SIGKILL'));
    await new Promise(resolve => setTimeout(resolve, 100));
    // A no-op stopped-only field must not block an unrelated live-safe change.
    const runningChange = await request(port, 'PATCH', '/api/vms/first-vm/config', {
        name: 'first-vm',
        audioDevice: 'none',
    });
    assert.equal(runningChange.status, 200);
    assert.equal(runningChange.body.restartRequired, true);
});

test('moving a debugger address does not contact or rewrite its debuggees', async t => {
    const { port, temp, configFile } = await startPortal(t);
    const guestPort = await freePort();
    const guest = https.createServer(certificate(temp), (req, res) => {
        res.setHeader('Content-Type', 'application/json');
        if (req.url === '/health') {
            res.end(JSON.stringify({ ok: true }));
        } else if (req.url === '/process/run') {
            res.statusCode = 500;
            res.end(JSON.stringify({ ok: false, error: { code: 'RUN_FAILED', message: 'migration rejected' } }));
        } else {
            res.statusCode = 404;
            res.end('{}');
        }
    });
    await new Promise(resolve => guest.listen(guestPort, '127.0.0.1', resolve));
    t.after(() => guest.close());

    const config = yaml.load(fs.readFileSync(configFile, 'utf8'));
    const debuggerId = '11111111-1111-4111-8111-111111111111';
    const debuggeeId = '22222222-2222-4222-8222-222222222222';
    config.machines[debuggerId].ip = '127.0.0.1';
    config.machines[debuggerId].services.winexecutor.port = guestPort;
    config.machines[debuggeeId].role = 'debuggee';
    config.machines[debuggeeId].debugger_ip = '127.0.0.1';
    config.machines[debuggeeId].services = {
        watchdog: { username: 'watchdog', password: 'secret', port: 8444 },
        winexecutor: { username: 'guest', password: 'secret', port: 8443 },
    };
    fs.writeFileSync(configFile, yaml.dump(config));
    const later = new Date(Date.now() + 1000);
    fs.utimesSync(configFile, later, later);

    const running = spawn('bash', ['-c', 'exec -a "qemu-system-x86_64 -name first-vm" sleep 30'], { stdio: 'ignore' });
    t.after(() => running.kill('SIGKILL'));
    await new Promise(resolve => setTimeout(resolve, 100));
    const response = await request(port, 'PATCH', `/api/vms/${debuggerId}/config`, { ip: '192.168.100.101' });
    assert.equal(response.status, 502);
    assert.match(response.body.error, /migration rejected/);
    const after = yaml.load(fs.readFileSync(configFile, 'utf8'));
    assert.equal(after.machines[debuggeeId].debugger_ip, '127.0.0.1');
    assert.equal(after.machines[debuggerId].ip, '127.0.0.1');
});

test('debugger host change waits for a slow BCDEdit job and verifies the guest value', async t => {
    const { port, temp, configFile } = await startPortal(t);
    const guestPort = await freePort();
    const commands = [];
    const jobs = new Map();
    let guestHostIp = '192.168.100.100';
    let setDelayMs = 13000;
    const guest = https.createServer(certificate(temp), (req, res) => {
        let raw = '';
        req.on('data', chunk => (raw += chunk));
        req.on('end', () => {
            res.setHeader('Content-Type', 'application/json');
            if (req.url === '/health') return res.end(JSON.stringify({ ok: true }));
            if (req.url === '/process/run') {
                const command = JSON.parse(raw).command;
                commands.push(command);
                const jobId = `job-${commands.length}`;
                jobs.set(jobId, { command, started: Date.now() });
                return res.end(JSON.stringify({ ok: true, result: { job_id: jobId } }));
            }
            const jobId = req.url.match(/^\/process\/status\/(job-\d+)$/)?.[1];
            if (jobId && jobs.has(jobId)) {
                const job = jobs.get(jobId);
                const changing = job.command.includes('net');
                const state = changing && Date.now() - job.started < setDelayMs ? 'running' : 'exited';
                if (changing && state === 'exited') guestHostIp = '192.168.100.101';
                return res.end(
                    JSON.stringify({
                        ok: true,
                        result: {
                            state,
                            exit_code: state === 'exited' ? 0 : null,
                            stdout: changing ? '' : `hostip    ${guestHostIp}`,
                        },
                    }),
                );
            }
            res.statusCode = 404;
            return res.end('{}');
        });
    });
    await new Promise(resolve => guest.listen(guestPort, '127.0.0.1', resolve));
    t.after(() => guest.close());

    const config = yaml.load(fs.readFileSync(configFile, 'utf8'));
    const debuggeeId = '22222222-2222-4222-8222-222222222222';
    config.machines[debuggeeId].role = 'debuggee';
    config.machines[debuggeeId].ip = 'dhcp';
    config.machines[debuggeeId].debugger_ip = '192.168.100.100';
    config.machines[debuggeeId].services = {
        watchdog: { username: 'watchdog', password: 'secret', port: 8444 },
        winexecutor: { username: 'guest', password: 'secret', port: guestPort },
    };
    fs.writeFileSync(configFile, yaml.dump(config));
    fs.writeFileSync(path.join(temp, 'dnsmasq.leases'), '0 52:54:00:00:00:02 127.0.0.1 second-vm *\n');
    const later = new Date(Date.now() + 1000);
    fs.utimesSync(configFile, later, later);

    const running = spawn('bash', ['-c', 'exec -a "qemu-system-x86_64 -name second-vm" sleep 30'], {
        stdio: 'ignore',
    });
    t.after(() => running.kill('SIGKILL'));
    await new Promise(resolve => setTimeout(resolve, 100));
    const response = await request(port, 'PATCH', `/api/vms/${debuggeeId}/config`, {
        debuggerIp: '192.168.100.101',
    });
    assert.equal(response.status, 200);
    assert.equal(response.body.config.debuggerIp, '192.168.100.101');
    assert.equal(response.body.debuggerRebootRequired, true);
    assert.deepEqual(
        commands.map(command => command.slice(0, 2)),
        [
            ['bcdedit.exe', '/dbgsettings'],
            ['bcdedit.exe', '/dbgsettings'],
        ],
    );
    assert.equal(yaml.load(fs.readFileSync(configFile, 'utf8')).machines[debuggeeId].debugger_ip, '192.168.100.101');

    // A later reboot or snapshot restore can leave the guest at its old
    // address while portal.yaml still records the requested one.
    guestHostIp = '192.168.100.100';
    setDelayMs = 0;
    const verified = await request(port, 'GET', `/api/vms/${debuggeeId}/config?verifyGuest=1`);
    assert.equal(verified.status, 200);
    assert.equal(verified.body.config.debuggerIp, '192.168.100.101');
    assert.equal(verified.body.guestDebuggerIp, '192.168.100.100');
    const reapplied = await request(port, 'PATCH', `/api/vms/${debuggeeId}/config`, {
        debuggerIp: '192.168.100.101',
        forceDebuggerIp: true,
    });
    assert.equal(reapplied.status, 200);
    assert.equal(reapplied.body.debuggerRebootRequired, true);
    assert.equal(commands.filter(command => command.includes('net')).length, 2);
    assert.equal(yaml.load(fs.readFileSync(configFile, 'utf8')).machines[debuggeeId].debugger_ip, '192.168.100.101');
});

test('per-machine service settings keep local-only updates independent and gate guest changes', async t => {
    const { port, configFile } = await startPortal(t);
    const route = '/api/vms/11111111-1111-4111-8111-111111111111/config/services';
    const initial = await request(port, 'GET', route);
    assert.equal(initial.status, 200);
    assert.equal(initial.body.services.winexecutor.hasPassword, true);
    assert.equal(initial.body.services.windbgremote.hasPassword, true);
    assert.doesNotMatch(JSON.stringify(initial.body), /original-(win|dbg)-password/);

    const updated = await request(port, 'PATCH', route, {
        windbgremote: { timeoutMs: 90000 },
    });
    assert.equal(updated.status, 200);
    assert.equal(updated.body.remoteUpdated, false);
    assert.equal(updated.body.services.winexecutor.username, 'guest');
    assert.equal(updated.body.services.windbgremote.timeoutMs, 90000);
    assert.doesNotMatch(JSON.stringify(updated.body), /original-(win|dbg)-password/);

    const denied = await request(port, 'PATCH', route, {
        winexecutor: { username: 'new-user', password: '' },
    });
    assert.equal(denied.status, 409);
    assert.match(denied.body.error, /must be running/);
    const raw = fs.readFileSync(configFile, 'utf8');
    assert.match(raw, /username: guest/);
    assert.match(raw, /password: original-win-password/);
    assert.match(raw, /password: original-dbg-password/);
});
