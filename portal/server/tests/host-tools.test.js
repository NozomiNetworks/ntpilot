'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');

const { PortalSupervisor, NetworkManager, deviceStats, leasesFile, DEFAULT_LEASES_FILE } = require('../lib/host-tools');

test('device stats returns the portal response shape without a helper process', async () => {
    const stats = await deviceStats();
    assert.equal(typeof stats.hostname, 'string');
    assert.ok(stats.cpu.cores > 0);
    assert.equal(typeof stats.cpu.usage_pct, 'number');
    assert.ok(Array.isArray(stats.disks));
    assert.ok(Array.isArray(stats.temperatures));
});

test('network status is read-only and reports every managed TAP', async () => {
    const status = await new NetworkManager().status();
    assert.equal(typeof status.bridge.active, 'boolean');
    assert.equal(Object.keys(status.taps).length, 8);
    assert.ok(typeof status.nat === 'boolean' || status.nat === null);
    if (status.nat === null) assert.equal(typeof status.nat_error, 'string');
});

test('network status separates a missing NAT rule from one it cannot check', async () => {
    for (const [message, nat] of [
        ['iptables: Bad rule (does a matching rule exist in that chain?).', false],
        ['sudo: a password is required', null],
        [
            'iptables v1.8.7 (nf_tables): Could not fetch rule set generation id: Permission denied (you must be root)',
            null,
        ],
    ]) {
        const manager = new NetworkManager();
        manager.exists = async () => false;
        manager.run = async () => '0\n';
        manager.labDnsmasqPids = () => [];
        manager.privileged = async () => {
            throw new Error(message);
        };
        const status = await manager.status();
        assert.equal(status.nat, nat, message);
        assert.equal(status.nat_error, nat === null ? message : undefined);
    }
});

test('network commands include system sbin directories when the caller PATH omits them', async t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-network-path-'));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    // Exercise the actual child-process environment without changing the host network.
    fs.writeFileSync(
        path.join(root, 'which'),
        `#!${process.execPath}\n` +
            `const dirs = process.env.PATH.split(require('node:path').delimiter);\n` +
            `if (!['/usr/local/sbin', '/usr/sbin', '/sbin'].every(dir => dirs.includes(dir))) process.exit(1);\n` +
            `process.stdout.write(process.argv[2]);\n`,
        { mode: 0o755 },
    );
    const manager = new NetworkManager({ PATH: root });
    const checked = [];
    const run = manager.run.bind(manager);
    manager.run = async (command, args, options) => {
        checked.push(args[0]);
        return run(command, args, options);
    };
    manager.accessible = async () => true;
    const preflightDone = new Error('dependency check passed');
    manager.isolateForwarding = async () => {
        throw preflightDone;
    };
    await assert.rejects(manager.create(), error => error === preflightDone);
    assert.deepEqual(checked, ['ip', 'dnsmasq', 'iptables', 'ip6tables']);
    assert.equal(manager.commandEnv.PATH.split(path.delimiter)[0], root);
});

test('network creation still reports a missing dependency before changing interfaces', async () => {
    const manager = new NetworkManager();
    manager.run = async (command, args) => {
        assert.equal(command, 'which');
        if (args[0] === 'dnsmasq') throw new Error('not found');
        return '/usr/bin/ip';
    };
    manager.exists = async () => assert.fail('must not change interfaces with a missing dependency');
    await assert.rejects(manager.create(), /Required command is missing: dnsmasq/);
});

test('network creation refuses to start when the TUN control device is inaccessible', async () => {
    const manager = new NetworkManager();
    manager.run = async (command, args) => {
        assert.equal(command, 'which');
        return `/usr/bin/${args[0]}`;
    };
    manager.accessible = async device => {
        assert.equal(device, '/dev/net/tun');
        return false;
    };
    manager.exists = async () => assert.fail('must not change interfaces with an inaccessible TUN device');
    await assert.rejects(manager.create(), /Required device is not accessible: \/dev\/net\/tun/);
});

test('network creation assigns every TAP to the QEMU-running user', async () => {
    const manager = new NetworkManager();
    const privilegedCalls = [];
    manager.run = async (command, args) => (command === 'which' ? `/usr/bin/${args[0]}` : '');
    manager.accessible = async () => true;
    manager.exists = async () => false;
    manager.isolateForwarding = async () => {};
    manager.hasRule = async () => false;
    manager.labDnsmasqPids = () => [];
    manager.privileged = async (command, args) => {
        privilegedCalls.push([command, args]);
        return '';
    };

    await manager.create();

    const tapAdds = privilegedCalls.filter(
        ([command, args]) => command === 'ip' && args[0] === 'tuntap' && args[1] === 'add',
    );
    assert.equal(tapAdds.length, 8);
    for (const [, args] of tapAdds) {
        assert.equal(args[args.indexOf('user') + 1], String(process.geteuid()));
    }
});

// Run create() against stubbed commands and record every privileged call.
function createHarness({ forwarding = '0' } = {}) {
    const manager = new NetworkManager();
    const privilegedCalls = [];
    manager.run = async (command, args) => {
        if (command === 'which') return `/usr/bin/${args[0]}`;
        if (command === 'sysctl' && args[0] === '-n') return `${forwarding}\n`;
        return '';
    };
    manager.accessible = async () => true;
    manager.exists = async () => false;
    manager.isolateForwarding = async () => {};
    manager.hasRule = async () => false;
    manager.labDnsmasqPids = () => [];
    manager.privileged = async (command, args) => {
        privilegedCalls.push([command, args]);
        return '';
    };
    return { manager, privilegedCalls };
}

test('network creation writes the forwarding sysctl only when it is off', async () => {
    for (const [forwarding, writes] of [
        ['1', 0],
        ['0', 1],
    ]) {
        const { manager, privilegedCalls } = createHarness({ forwarding });
        await manager.create();
        const sysctlWrites = privilegedCalls.filter(([command]) => command === 'sysctl');
        assert.equal(sysctlWrites.length, writes, `ip_forward=${forwarding}`);
        for (const [, args] of sysctlWrites) assert.deepEqual(args, ['-w', 'net.ipv4.ip_forward=1']);
    }
});

test('network creation and teardown delete links without a separate down step', async () => {
    const { manager, privilegedCalls } = createHarness();
    manager.exists = async () => true;
    manager.removeForwardingIsolation = async () => {};
    await manager.create();
    await manager.delete();
    const deleted = privilegedCalls.filter(([command, args]) => command === 'ip' && args[1] === 'delete');
    assert.ok(deleted.some(([, args]) => args[2] === manager.bridge));
    assert.ok(deleted.some(([, args]) => args[2] === manager.taps[0]));
    assert.ok(!privilegedCalls.some(([command, args]) => command === 'ip' && args.includes('down')));
});

test('network creation starts dnsmasq without the system configuration file', async () => {
    const { manager, privilegedCalls } = createHarness();
    await manager.create();
    const starts = privilegedCalls.filter(([command]) => command === 'dnsmasq');
    assert.equal(starts.length, 1);
    assert.ok(starts[0][1].includes('--conf-file=/dev/null'));
    assert.ok(starts[0][1].includes(`--interface=${manager.bridge}`));
});

test('the lab dnsmasq and the portal share a dedicated leases file', async () => {
    assert.equal(leasesFile({}), DEFAULT_LEASES_FILE);
    assert.notEqual(DEFAULT_LEASES_FILE, '/var/lib/misc/dnsmasq.leases');
    assert.equal(leasesFile({ DNSMASQ_LEASES_FILE: 'lab/leases' }), path.resolve('lab/leases'));
    for (const [env, expected] of [
        [{}, DEFAULT_LEASES_FILE],
        [{ DNSMASQ_LEASES_FILE: '/srv/lab.leases' }, '/srv/lab.leases'],
    ]) {
        const { manager, privilegedCalls } = createHarness();
        manager.leasesFile = new NetworkManager(env).leasesFile;
        await manager.create();
        const [, args] = privilegedCalls.find(([command]) => command === 'dnsmasq');
        assert.ok(args.includes(`--dhcp-leasefile=${expected}`));
    }
});

// A fake /proc with the lab dnsmasq, another bridge's dnsmasq, and a shell
// whose arguments merely mention the lab bridge.
function fakeProc(t) {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-proc-'));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    const processes = {
        1: ['/sbin/init'],
        100: ['/usr/sbin/dnsmasq', '--conf-file=/dev/null', '--interface=br-winlab0', '--bind-interfaces'],
        101: ['dnsmasq', '--interface=virbr0'],
        102: ['/bin/sh', '-c', 'dnsmasq --interface=br-winlab0'],
    };
    for (const [pid, argv] of Object.entries(processes)) {
        fs.mkdirSync(path.join(root, pid));
        fs.writeFileSync(path.join(root, pid, 'cmdline'), `${argv.join('\0')}\0`);
    }
    fs.mkdirSync(path.join(root, 'self'));
    return root;
}

// /proc/net/{udp,tcp,...}: header line, then "sl local rem st ..." rows.
function fakeProcNet(t, tables) {
    const root = fakeProc(t);
    fs.mkdirSync(path.join(root, 'net'));
    for (const proto of ['udp', 'udp6', 'tcp', 'tcp6']) {
        const rows = (tables[proto] || []).map(
            ([local, st], n) => `  ${n}: ${local} ${'0'.repeat(local.indexOf(':'))}:0000 ${st} 00000000:00000000`,
        );
        fs.writeFileSync(
            path.join(root, 'net', proto),
            ['  sl  local_address rem_address   st', ...rows, ''].join('\n'),
        );
    }
    return root;
}

test('wildcard listener lookup finds sockets bound to every address and nothing else', async t => {
    const manager = new NetworkManager();
    manager.procDir = fakeProcNet(t, {
        udp: [
            ['00000000:0035', '07'], // 0.0.0.0:53, the conflict
            ['0164A8C0:0035', '07'], // 192.168.100.1:53, specific: no conflict
            ['00000000:14E9', '07'], // 0.0.0.0:5353, other port
        ],
        tcp: [['00000000:0035', '06']], // not listening
        tcp6: [['00000000000000000000000000000000:0035', '0A']], // [::]:53 listening
    });
    assert.deepEqual(manager.wildcardListeners(53), ['udp 0.0.0.0:53', 'tcp6 [::]:53']);
    assert.deepEqual(manager.wildcardListeners(67), []);
});

test('a dnsmasq port conflict names the wildcard listener and the way to fix it', async t => {
    const manager = new NetworkManager();
    manager.procDir = fakeProcNet(t, { udp: [['00000000:0035', '07']] });
    const raw = new Error('dnsmasq: failed to create listening socket for 192.168.100.1: Address already in use');
    const explained = manager.explainDnsmasqConflict(raw);
    assert.match(explained.message, /^dnsmasq: failed to create listening socket/);
    assert.match(explained.message, /udp 0\.0\.0\.0:53/);
    assert.match(explained.message, /skip br-winlab0 or stop it\. See "Port 53 or 67 already in use"/);
    const other = new Error('dnsmasq: unknown interface br-winlab0');
    assert.equal(manager.explainDnsmasqConflict(other), other);
    manager.procDir = fakeProcNet(t, {});
    assert.equal(manager.explainDnsmasqConflict(raw), raw);
});

test('dnsmasq lookup and stop touch only the instance serving the lab bridge', async t => {
    const manager = new NetworkManager();
    manager.procDir = fakeProc(t);
    assert.deepEqual(manager.labDnsmasqPids(), [100]);
    const killed = [];
    manager.privileged = async (command, args) => {
        assert.equal(command, 'kill');
        killed.push(args[0]);
        fs.rmSync(path.join(manager.procDir, args[0]), { recursive: true });
        return '';
    };
    await manager.stopDnsmasq();
    assert.deepEqual(killed, ['100']);
    assert.deepEqual(manager.labDnsmasqPids(), []);
    assert.ok(fs.existsSync(path.join(manager.procDir, '101')));
});

test('dnsmasq stop reports an instance that keeps running', async t => {
    const manager = new NetworkManager();
    manager.procDir = fakeProc(t);
    manager.privileged = async () => '';
    await assert.rejects(manager.stopDnsmasq(), /dnsmasq for br-winlab0 did not stop \(pid 100\)/);
});

test('dnsmasq lookup refuses to guess when other processes are hidden', { skip: process.getuid() === 0 }, async t => {
    const manager = new NetworkManager();
    manager.procDir = fakeProc(t);
    fs.rmSync(path.join(manager.procDir, '1'), { recursive: true });
    assert.throws(() => manager.labDnsmasqPids(), /Cannot inspect other users' processes/);
});

// Model chain traversal with an initially permissive host firewall. No test
// changes real interfaces, sysctls, or firewall rules.
function firewallHarness() {
    const manager = new NetworkManager();
    const tables = Object.fromEntries(
        ['iptables', 'ip6tables'].map(command => [
            command,
            new Map([
                ['FORWARD', [['-j', 'ACCEPT']]],
                ['INPUT', [['-j', 'ACCEPT']]],
                ['OUTPUT', [['-j', 'ACCEPT']]],
            ]),
        ]),
    );
    const calls = [];
    manager.privileged = async (command, args) => {
        calls.push([command, [...args]]);
        const table = tables[command];
        assert.ok(table, `unexpected command ${command}`);
        const [action, chain, ...rest] = args;
        const rules = table.get(chain);
        if (action === '-N') {
            if (rules) throw new Error('chain already exists');
            table.set(chain, []);
            return '';
        }
        if (!rules) throw new Error('chain does not exist');
        const index = rules.findIndex(rule => JSON.stringify(rule) === JSON.stringify(rest));
        if (action === '-S') return '';
        if (action === '-C') {
            if (index < 0) throw new Error('rule does not exist');
        } else if (action === '-A') rules.push(rest);
        else if (action === '-I') rules.splice(Number(rest[0]) - 1, 0, rest.slice(1));
        else if (action === '-D') {
            if (index < 0) throw new Error('rule does not exist');
            rules.splice(index, 1);
        } else if (action === '-F') rules.length = 0;
        else if (action === '-X') {
            assert.equal(rules.length, 0);
            assert.ok(![...table.values()].some(list => list.some(rule => rule.includes(chain))));
            table.delete(chain);
        } else assert.fail(`unexpected action ${action}`);
        return '';
    };
    function verdict(command, packet, chain = 'FORWARD') {
        for (const rule of tables[command].get(chain)) {
            const value = flag => rule[rule.indexOf(flag) + 1];
            if (rule.includes('-i') && value('-i') !== packet.input) continue;
            if (rule.includes('-o') && value('-o') !== packet.output) continue;
            if (rule.includes('-s') && !packet.source?.startsWith('192.168.100.')) continue;
            if (rule.includes('-d') && !packet.destination?.startsWith('192.168.100.')) continue;
            if (rule.includes('--ctstate') && !value('--ctstate').split(',').includes(packet.state)) continue;
            const target = value('-j');
            if (target === 'ACCEPT' || target === 'DROP') return target;
            if (target === 'RETURN') return null;
            const result = verdict(command, packet, target);
            if (result) return result;
        }
        return null;
    }
    return { manager, tables, calls, verdict };
}

test('isolation permits VM egress and replies, blocks inbound VM traffic, and preserves other forwarding', async () => {
    const { manager, tables, calls, verdict } = firewallHarness();
    await manager.isolateForwarding();
    const outbound = { input: manager.bridge, output: 'eth0', source: '192.168.100.10', destination: '8.8.8.8' };
    const inbound = { input: 'eth0', output: manager.bridge, source: '8.8.8.8', destination: '192.168.100.10' };
    for (const state of ['NEW', 'ESTABLISHED', 'RELATED']) {
        assert.equal(verdict('iptables', { ...outbound, state }), 'ACCEPT');
    }
    for (const state of ['ESTABLISHED', 'RELATED']) {
        assert.equal(verdict('iptables', { ...inbound, state }), 'ACCEPT');
    }
    for (const state of ['NEW', 'INVALID', 'UNTRACKED']) {
        assert.equal(verdict('iptables', { ...inbound, state }), 'DROP');
    }
    assert.equal(verdict('iptables', { ...outbound, state: 'INVALID' }), 'DROP');
    assert.equal(verdict('iptables', { ...outbound, source: '10.0.0.1', state: 'NEW' }), 'DROP');
    for (const command of ['iptables', 'ip6tables']) {
        for (const state of ['NEW', 'ESTABLISHED', 'RELATED']) {
            assert.equal(verdict(command, { input: 'eth0', output: 'eth1', state }), 'ACCEPT');
            assert.equal(verdict(command, { input: 'docker0', output: 'eth0', state }), 'ACCEPT');
            assert.equal(verdict(command, { input: 'eth0', output: 'docker0', state }), 'ACCEPT');
        }
        assert.equal(verdict(command, inbound, 'OUTPUT'), 'ACCEPT');
        assert.equal(verdict(command, outbound, 'INPUT'), 'ACCEPT');
    }
    assert.equal(verdict('ip6tables', { ...inbound, state: 'NEW' }), 'DROP');
    assert.equal(verdict('ip6tables', { ...outbound, state: 'NEW' }), 'DROP');
    // Returning to the caller must also respect an existing host deny rule.
    for (const command of ['iptables', 'ip6tables']) {
        tables[command].get('FORWARD')[1] = ['-j', 'DROP'];
        assert.equal(verdict(command, { input: 'eth0', output: 'eth1', state: 'NEW' }), 'DROP');
    }
    assert.ok(calls.every(([, args]) => !['INPUT', 'OUTPUT'].includes(args[1])));
});

test('repeated isolation restores priority without duplicating rules and teardown preserves host rules', async () => {
    const { manager, tables, verdict } = firewallHarness();
    await manager.isolateForwarding();
    // An unrelated service may have inserted an allow rule since the last start.
    tables.iptables.get('FORWARD').unshift(['-j', 'ACCEPT']);
    await manager.isolateForwarding();
    for (const command of ['iptables', 'ip6tables']) {
        assert.deepEqual(tables[command].get('FORWARD')[0], ['-j', manager.forwardChain]);
        assert.equal(tables[command].get('FORWARD').filter(rule => rule.includes(manager.forwardChain)).length, 1);
        assert.equal(tables[command].has(manager.guardChain), false);
    }
    assert.equal(tables.iptables.get(manager.forwardChain).length, 5);
    assert.equal(tables.ip6tables.get(manager.forwardChain).length, 3);
    await manager.removeForwardingIsolation();
    await manager.removeForwardingIsolation();
    for (const command of ['iptables', 'ip6tables']) {
        assert.equal(tables[command].has(manager.forwardChain), false);
        assert.equal(verdict(command, {}), 'ACCEPT');
    }
    assert.equal(tables.iptables.get('FORWARD').length, 2);
});

test('failed rule installation leaves VM forwarding closed, preserves other forwarding, and a retry recovers', async () => {
    const { manager, verdict } = firewallHarness();
    const privileged = manager.privileged;
    manager.privileged = async (command, args) => {
        if (command === 'iptables' && args[0] === '-A' && args.includes('--ctstate')) {
            throw new Error('installation failed');
        }
        return privileged(command, args);
    };
    await assert.rejects(manager.isolateForwarding(), /installation failed/);
    assert.equal(verdict('iptables', { input: 'eth0', output: manager.bridge, state: 'NEW' }), 'DROP');
    assert.equal(verdict('iptables', { input: 'eth0', output: 'eth1', state: 'NEW' }), 'ACCEPT');
    assert.equal(verdict('iptables', { input: 'docker0', output: 'eth0', state: 'NEW' }), 'ACCEPT');
    manager.privileged = privileged;
    await manager.isolateForwarding();
    assert.equal(
        verdict('iptables', {
            input: manager.bridge,
            output: 'eth0',
            source: '192.168.100.10',
            state: 'NEW',
        }),
        'ACCEPT',
    );
});

test('Node supervisor starts and stops only its recorded process', async t => {
    const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-supervisor-'));
    t.after(() => fs.rmSync(root, { recursive: true, force: true }));
    fs.writeFileSync(path.join(root, 'server.js'), 'setInterval(() => {}, 1000);\n');
    const supervisor = new PortalSupervisor({ serverDir: root, repoRoot: root });
    t.after(async () => {
        await supervisor.stop();
    });
    const started = await supervisor.start();
    assert.equal(started.running, true);
    assert.equal(supervisor.status().pid, started.pid);
    await supervisor.stop();
    assert.deepEqual(supervisor.status(), { running: false, pid: null });
});

// authorize() as seen by the lab user: root skips sudo entirely.
function authorizeFixture(probeError) {
    const manager = new NetworkManager();
    manager.sudoBinary = '/usr/bin/sudo';
    const calls = { probes: [], prompts: [] };
    manager.run = async (command, args) => {
        calls.probes.push([command, ...args]);
        if (probeError) throw new Error(probeError);
        return '';
    };
    manager.promptForSudo = async (...args) => {
        calls.prompts.push(args);
    };
    return { manager, calls };
}
const asLabUser = { skip: process.getuid() === 0 };

test('net-manager does not prompt when the lab commands already run without a password', asLabUser, async () => {
    const { manager, calls } = authorizeFixture(null);
    await manager.authorize({ interactive: true });
    assert.deepEqual(calls.probes, [['/usr/bin/sudo', '-n', 'ip', 'link', 'show', 'lo']]);
    assert.deepEqual(calls.prompts, []);
});

test('net-manager asks for the sudo password on a terminal instead of failing', asLabUser, async () => {
    const { manager, calls } = authorizeFixture('sudo: a password is required');
    await manager.authorize({ interactive: true });
    assert.deepEqual(calls.prompts, [[]]);
});

test('net-manager without a terminal fails with the way out instead of prompting', asLabUser, async () => {
    const { manager, calls } = authorizeFixture('sudo: a password is required');
    await assert.rejects(manager.authorize({ interactive: false }), /no terminal to ask on.*sudo -v/s);
    assert.deepEqual(calls.prompts, []);
});

test('net-manager reports sudo refusals other than a missing password as they are', asLabUser, async () => {
    const { manager, calls } = authorizeFixture('sudo: user is not allowed to execute ip');
    await assert.rejects(manager.authorize({ interactive: true }), /not allowed to execute ip/);
    assert.deepEqual(calls.prompts, []);
});

function withSudoFixture(probeError) {
    const manager = new NetworkManager();
    manager.sudoBinary = '/usr/bin/sudo';
    const calls = [];
    manager.run = async (command, args) => {
        calls.push([command, ...args].join(' '));
        if (probeError && args.includes('ip')) throw new Error(probeError);
        return '';
    };
    manager.promptForSudo = async () => {
        calls.push('prompt');
    };
    return { manager, calls };
}

test('net-manager clears the sudo credentials it cached once the work is done', asLabUser, async () => {
    const { manager, calls } = withSudoFixture('sudo: a password is required');
    const result = await manager.withSudo(
        async () => {
            calls.push('work');
            return 'done';
        },
        { interactive: true },
    );
    assert.equal(result, 'done');
    assert.deepEqual(calls, ['/usr/bin/sudo -n ip link show lo', 'prompt', 'work', '/usr/bin/sudo -k']);
});

test('net-manager clears the sudo credentials it cached even when the work fails', asLabUser, async () => {
    const { manager, calls } = withSudoFixture('sudo: a password is required');
    await assert.rejects(
        manager.withSudo(
            async () => {
                throw new Error('bridge failed');
            },
            { interactive: true },
        ),
        /bridge failed/,
    );
    assert.equal(calls.at(-1), '/usr/bin/sudo -k');
});

test('net-manager leaves credentials it did not ask for alone', asLabUser, async () => {
    const { manager, calls } = withSudoFixture(null);
    await manager.withSudo(async () => calls.push('work'), { interactive: true });
    assert.deepEqual(calls, ['/usr/bin/sudo -n ip link show lo', 'work']);
});

test('sudo comes from a root-owned system path, not the caller PATH', async t => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-fake-sudo-'));
    t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
    const fake = path.join(dir, 'sudo');
    fs.writeFileSync(fake, '#!/bin/sh\nexit 0\n', { mode: 0o755 });
    let found;
    try {
        found = new NetworkManager({ PATH: dir }).sudoPath();
    } catch (_) {
        t.skip('no system sudo on this host');
        return;
    }
    assert.notEqual(found, fake);
    const stat = fs.statSync(found);
    assert.equal(stat.uid, 0);
    assert.ok(stat.mode & 0o4000, 'setuid');
});

test('a sudo the lab user could replace is refused', asLabUser, async t => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ntpilot-own-sudo-'));
    t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
    const own = path.join(dir, 'sudo');
    fs.writeFileSync(own, '#!/bin/sh\nexit 0\n', { mode: 0o4755 });
    const manager = new NetworkManager();
    manager.sudoCandidates = [own];
    assert.throws(() => manager.sudoPath(), /no root-owned setuid sudo/);
    await assert.rejects(manager.privileged('ip', ['link', 'show', 'lo']), /no root-owned setuid sudo/);
});

// The sudo prompt is the one child process that gets the terminal. Fail if
// that becomes a general-purpose runner or something else inherits stdio.
test('only a fixed sudo -v is ever attached to the terminal', () => {
    const serverDir = path.resolve(__dirname, '..');
    const binDir = path.resolve(serverDir, '../bin');
    const files = [
        path.join(serverDir, 'server.js'),
        ...fs.readdirSync(path.join(serverDir, 'lib')).map(name => path.join(serverDir, 'lib', name)),
        ...fs.readdirSync(binDir).map(name => path.join(binDir, name)),
    ].filter(file => fs.statSync(file).isFile());
    const inheriting = [];
    for (const file of files) {
        const source = fs.readFileSync(file, 'utf8');
        for (const match of source.matchAll(/^.*stdio:\s*'inherit'.*$/gm))
            inheriting.push(`${path.relative(serverDir, file)}: ${match[0].trim()}`);
    }
    assert.equal(inheriting.length, 1, inheriting.join('\n'));
    assert.match(
        inheriting[0],
        /^lib\/host-tools\.js: const child = spawn\(this\.sudoPath\(\), \['-v'\], \{ stdio: 'inherit'/,
    );
    assert.equal(NetworkManager.prototype.promptForSudo.length, 0);
});

// privileged() and sudo are NetworkManager-only (see "Privilege model" in
// docs/network.md). Fail if anything else in the portal starts using them.
test('privilege escalation stays inside NetworkManager', () => {
    const serverDir = path.resolve(__dirname, '..');
    const binDir = path.resolve(serverDir, '../bin');
    const files = [
        path.join(serverDir, 'server.js'),
        ...fs.readdirSync(path.join(serverDir, 'lib')).map(name => path.join(serverDir, 'lib', name)),
        ...fs.readdirSync(binDir).map(name => path.join(binDir, name)),
    ].filter(file => fs.statSync(file).isFile());
    const offenders = [];
    for (const file of files) {
        let source = fs.readFileSync(file, 'utf8');
        if (path.basename(file) === 'host-tools.js') {
            const start = source.indexOf('class NetworkManager {');
            const end = source.indexOf('\n}\n', start);
            assert.ok(start >= 0 && end > start, 'NetworkManager class not found');
            source = source.slice(0, start) + source.slice(end + 3);
        }
        for (const pattern of [/['"`/]sudo['"`\s]/, /\bprivileged\s*\(/]) {
            if (pattern.test(source)) offenders.push(`${path.relative(serverDir, file)}: ${pattern}`);
        }
    }
    assert.deepEqual(offenders, []);
});
