'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const yaml = require('js-yaml');
const { execFileSync } = require('node:child_process');

const { PortalDatabase, VmManager } = require('../lib/vm-manager');

function fixture(t) {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-node-vm-manager-'));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    const vms = path.join(root, 'vms');
    const isos = path.join(root, 'isos');
    const bin = path.join(root, 'bin');
    fs.mkdirSync(vms);
    fs.mkdirSync(isos);
    fs.mkdirSync(bin);
    const id = '11111111-1111-4111-8111-111111111111';
    fs.mkdirSync(path.join(vms, id));
    fs.writeFileSync(path.join(vms, id, `${id}.qcow2`), 'disk');
    fs.writeFileSync(path.join(vms, id, 'asset.txt'), 'asset');
    const configFile = path.join(root, 'portal.yaml');
    fs.writeFileSync(
        configFile,
        yaml.dump({
            paths: { vms, isos },
            portal: { username: 'manager', password: 'secret' },
            machines: {
                [id]: {
                    name: 'fixture',
                    role: 'debuggee',
                    ip: 'dhcp',
                    debugger_ip: '192.168.100.100',
                    audio_device: 'none',
                    mac: '52:54:00:11:11:11',
                    ram_mb: 4096,
                    vcpus: 2,
                    services: {
                        watchdog: { username: 'machine', password: 'secret', port: 8444 },
                        winexecutor: { username: 'machine', password: 'secret', port: 8443 },
                    },
                },
            },
        }),
    );
    const qemuImg = path.join(bin, 'qemu-img');
    fs.writeFileSync(qemuImg, '#!/bin/sh\nprintf "%s\\n" "$*" >> "$QEMU_IMG_LOG"\n', { mode: 0o755 });
    const ps = path.join(bin, 'ps');
    fs.writeFileSync(ps, '#!/bin/sh\nexit 0\n', { mode: 0o755 });
    const env = {
        ...process.env,
        PATH: `${bin}${path.delimiter}${process.env.PATH}`,
        QEMU_IMG_BIN: qemuImg,
        QEMU_IMG_LOG: path.join(root, 'qemu-img.log'),
    };
    return { root, vms, isos, id, configFile, manager: new VmManager({ configFile, repoRoot: root, env }) };
}

test('portal.yaml is the only machine database', async t => {
    const f = fixture(t);
    assert.equal(f.manager.find('fixture').id, f.id);
    f.manager.update('fixture', { name: 'renamed', audioDevice: 'intel-hda' });
    const raw = yaml.load(fs.readFileSync(f.configFile, 'utf8'));
    assert.equal(raw.machines[f.id].name, 'renamed');
    assert.equal(raw.machines[f.id].audio_device, 'intel-hda');
    assert.equal(raw.machines[f.id].services.winexecutor.username, 'machine');
    const inventory = await f.manager.inventory();
    assert.equal(inventory[0].name, 'renamed');
    assert.equal(inventory[0].status, 'STOPPED');
});

test('clone copies assets and disk while publishing new metadata to portal.yaml', async t => {
    const f = fixture(t);
    const result = await f.manager.clone('fixture', 'copy');
    assert.notEqual(result.machine.id, f.id);
    assert.notEqual(result.machine.mac, f.manager.find('fixture').mac);
    assert.equal(fs.readFileSync(path.join(f.vms, result.machine.id, 'asset.txt'), 'utf8'), 'asset');
    assert.equal(fs.readFileSync(path.join(f.vms, result.machine.id, `${result.machine.id}.qcow2`), 'utf8'), 'disk');
    assert.equal(f.manager.find('copy').id, result.machine.id);
});

test('delete removes a stopped machine and its disk from inventory', async t => {
    const f = fixture(t);
    await f.manager.delete('fixture');
    assert.equal(fs.existsSync(path.join(f.vms, f.id)), false);
    assert.equal(f.manager.machines().length, 0);
});

test('delete stops a running machine before removing it', async t => {
    const f = fixture(t);
    let running = true;
    let stopped = false;
    f.manager.isRunning = async () => ({ running });
    f.manager.stop = async () => {
        stopped = true;
        running = false;
    };
    await f.manager.delete('fixture');
    assert.equal(stopped, true);
    assert.equal(fs.existsSync(path.join(f.vms, f.id)), false);
});

test('networkArgs refuses to hand QEMU a TAP when the TUN device is inaccessible', async t => {
    const f = fixture(t);
    f.manager.tunDevice = path.join(f.root, 'missing-tun');
    f.manager.processes = async () => [];
    f.manager.run = async (command, args) => {
        if (command === 'ip' && args[0] === 'link') return '';
        throw new Error(`unexpected command ${command} ${args.join(' ')}`);
    };
    await assert.rejects(f.manager.networkArgs(f.manager.find('fixture')), { code: 'TUN_INACCESSIBLE' });
    // Without a bridge there is nothing to attach to, so user-mode networking
    // must not require the TUN device.
    f.manager.run = async () => {
        throw new Error('no interfaces');
    };
    const machine = f.manager.find('fixture');
    assert.deepEqual(await f.manager.networkArgs(machine), [
        '-netdev',
        'user,id=net0',
        '-device',
        `e1000,netdev=net0,mac=${machine.mac}`,
    ]);
});

test('networkArgs hands QEMU a TAP when the TUN device is accessible', async t => {
    const f = fixture(t);
    f.manager.tunDevice = f.configFile;
    f.manager.processes = async () => [];
    f.manager.run = async (command, args) => {
        if (command === 'ip' && args[0] === 'link') return '';
        throw new Error(`unexpected command ${command} ${args.join(' ')}`);
    };
    const machine = f.manager.find('fixture');
    assert.deepEqual(await f.manager.networkArgs(machine), [
        '-netdev',
        'tap,id=net0,ifname=tap-winlab0,script=no,downscript=no',
        '-device',
        `e1000,netdev=net0,mac=${machine.mac}`,
    ]);
});

test('VM start fails fast when the KVM device exists but is not accessible', async t => {
    const f = fixture(t);
    const kvm = path.join(f.root, 'kvm');
    fs.writeFileSync(kvm, '');
    f.manager.kvmDevice = kvm;
    f.manager.accessible = async () => false;
    f.manager.isRunning = async () => ({ running: false, process: null });
    f.manager.processes = async () => [];
    f.manager.networkArgs = async () => [
        '-netdev',
        'user,id=net0',
        '-device',
        'e1000,netdev=net0,mac=52:54:00:11:11:11',
    ];
    const spawned = [];
    f.manager.run = async command => {
        spawned.push(command);
        return { stdout: '', stderr: '' };
    };
    await assert.rejects(f.manager._start(f.id), error => {
        assert.equal(error.code, 'KVM_INACCESSIBLE');
        assert.match(error.message, /kvm group/);
        return true;
    });
    assert.deepEqual(spawned, []);
});

test('offline snapshots use qemu-img with the UUID disk', async t => {
    const f = fixture(t);
    let snapshots = [];
    f.manager._listSnapshots = async () => snapshots;
    await f.manager.snapshot('create', 'fixture', 'clean');
    snapshots = [{ id: '1', tag: 'clean', vmStateSize: 0 }];
    await f.manager.snapshot('restore', 'fixture', 'clean');
    await f.manager.snapshot('delete', 'fixture', 'clean');
    const log = fs.readFileSync(path.join(f.root, 'qemu-img.log'), 'utf8');
    assert.match(log, new RegExp(`snapshot -c clean .*${f.id}\\.qcow2`));
    assert.match(log, new RegExp(`snapshot -a clean .*${f.id}\\.qcow2`));
    assert.match(log, new RegExp(`snapshot -d clean .*${f.id}\\.qcow2`));
});

test('snapshot creation rejects duplicate tags before invoking qemu-img', async t => {
    const f = fixture(t);
    f.manager._listSnapshots = async () => [{ id: '1', tag: 'clean', vmStateSize: 0 }];
    await assert.rejects(f.manager.snapshot('create', 'fixture', 'clean'), { code: 'SNAPSHOT_EXISTS' });
    assert.equal(fs.existsSync(path.join(f.root, 'qemu-img.log')), false);
});

test('separate manager instances serialize snapshot creation for one VM', async t => {
    const f = fixture(t);
    const second = new VmManager({ configFile: f.configFile, repoRoot: f.root, env: f.manager.env });
    const snapshots = [];
    for (const manager of [f.manager, second]) {
        manager._listSnapshots = async () => snapshots;
        manager.run = async (command, args) => {
            if (!args.includes('-c')) return { stdout: '' };
            await new Promise(resolve => setTimeout(resolve, 30));
            snapshots.push({ id: '1', tag: 'clean', vmStateSize: 0 });
            return { stdout: '' };
        };
    }
    const results = await Promise.allSettled([
        f.manager.snapshot('create', 'fixture', 'clean'),
        second.snapshot('create', 'fixture', 'clean'),
    ]);
    assert.deepEqual(results.map(result => result.status).sort(), ['fulfilled', 'rejected']);
    assert.equal(snapshots.length, 1);
});

test('ambiguous tags cannot be restored or deleted by name', async t => {
    const f = fixture(t);
    f.manager._listSnapshots = async () => [
        { id: '1', tag: 'clean', vmStateSize: 0 },
        { id: '2', tag: 'clean', vmStateSize: 0 },
    ];
    await assert.rejects(f.manager.snapshot('restore', 'fixture', 'clean'), { code: 'SNAPSHOT_AMBIGUOUS' });
    await assert.rejects(f.manager.snapshot('delete', 'fixture', 'clean'), { code: 'SNAPSHOT_AMBIGUOUS' });
});

test('restoring a saved VM state on a stopped VM starts with loadvm', async t => {
    const f = fixture(t);
    f.manager._listSnapshots = async () => [{ id: '1', tag: 'clean', vmStateSize: 1024 }];
    let startOptions;
    f.manager._start = async (_id, options) => {
        startOptions = options;
    };
    await f.manager.snapshot('restore', 'fixture', 'clean');
    assert.deepEqual(startOptions, { loadvm: 'clean' });
    assert.equal(fs.existsSync(path.join(f.root, 'qemu-img.log')), false);
});

test('real qemu-img metadata and duplicate guard agree', async t => {
    let binary;
    try {
        binary = execFileSync('which', ['qemu-img'], { encoding: 'utf8' }).trim();
    } catch (_) {
        t.skip('qemu-img is unavailable');
        return;
    }
    const f = fixture(t);
    const disk = f.manager.disk(f.id);
    fs.unlinkSync(disk);
    execFileSync(binary, ['create', '-f', 'qcow2', disk, '1M']);
    f.manager.env.QEMU_IMG_BIN = binary;
    await f.manager.snapshot('create', 'fixture', 'clean');
    const snapshots = await f.manager.listSnapshots('fixture');
    assert.equal(snapshots.length, 1);
    assert.equal(snapshots[0].tag, 'clean');
    assert.equal(snapshots[0].vmStateSize, 0);
    await assert.rejects(f.manager.snapshot('create', 'fixture', 'clean'), { code: 'SNAPSHOT_EXISTS' });
    assert.equal((await f.manager.listSnapshots('fixture')).length, 1);
});

test('duplicate recovery removes only the selected first entry', async t => {
    let binary;
    try {
        binary = execFileSync('which', ['qemu-img'], { encoding: 'utf8' }).trim();
    } catch (_) {
        t.skip('qemu-img is unavailable');
        return;
    }
    const f = fixture(t);
    const disk = f.manager.disk(f.id);
    fs.unlinkSync(disk);
    execFileSync(binary, ['create', '-f', 'qcow2', disk, '1M']);
    execFileSync(binary, ['snapshot', '-c', 'clean', disk]);
    execFileSync(binary, ['snapshot', '-c', 'clean', disk]);
    f.manager.env.QEMU_IMG_BIN = binary;
    const before = await f.manager.listSnapshots('fixture');
    assert.equal(before.length, 2);
    await assert.rejects(f.manager.deleteSnapshotById('fixture', before[1].id), { code: 'SNAPSHOT_AMBIGUOUS' });
    await f.manager.deleteSnapshotById('fixture', before[0].id);
    assert.deepEqual(
        (await f.manager.listSnapshots('fixture')).map(snapshot => snapshot.id),
        [before[1].id],
    );
});

test('database writes atomically without persisting resolved relative paths', t => {
    const f = fixture(t);
    const db = new PortalDatabase(f.configFile, { repoRoot: f.root });
    const config = db.read();
    db.write(config);
    const raw = yaml.load(fs.readFileSync(f.configFile, 'utf8'));
    assert.equal(raw.paths.vms, 'vms');
    assert.equal(raw.paths.isos, 'isos');
    assert.equal(fs.statSync(f.configFile).mode & 0o777, 0o660);
});

test('database rejects the removed global service configuration', t => {
    const f = fixture(t);
    const raw = yaml.load(fs.readFileSync(f.configFile, 'utf8'));
    raw.services = { winexecutor: { username: 'legacy', password: 'legacy', port: 8443 } };
    fs.writeFileSync(f.configFile, yaml.dump(raw));
    assert.throws(() => f.manager.config(), /Top-level 'services' is no longer supported/);
});

test('operator CLI is a thin client of the same YAML backend', t => {
    const f = fixture(t);
    const cli = path.resolve(__dirname, '../../bin/vm-manager');
    const shown = JSON.parse(
        execFileSync(cli, ['--config', f.configFile, 'config', 'show', 'fixture', '--json'], { encoding: 'utf8' }),
    );
    assert.equal(shown.id, f.id);
    assert.equal(shown.name, 'fixture');
    const inventory = JSON.parse(
        execFileSync(cli, ['--config', f.configFile, 'status', '--json'], { encoding: 'utf8', env: f.manager.env }),
    );
    assert.equal(inventory.length, 1);
    assert.equal(inventory[0].id, f.id);
});
