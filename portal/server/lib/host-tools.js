'use strict';

const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFile, spawn } = require('node:child_process');

// The lab dnsmasq writes here and the portal reads it. Keep it separate from
// the distribution default, which other dnsmasq instances on the host share.
const DEFAULT_LEASES_FILE = '/var/lib/misc/ntpilot-dnsmasq.leases';
function leasesFile(env = process.env) {
    return path.resolve(env.DNSMASQ_LEASES_FILE || DEFAULT_LEASES_FILE);
}

function run(command, args = [], options = {}) {
    return new Promise((resolve, reject) =>
        execFile(
            command,
            args,
            { encoding: 'utf8', maxBuffer: 8 * 1024 * 1024, ...options },
            (error, stdout = '', stderr = '') => {
                if (error) {
                    error.message = (stderr || stdout || error.message).trim();
                    reject(error);
                } else resolve(stdout);
            },
        ),
    );
}

// sudo refusing to run a command, iptables refusing the caller, or a missing
// binary says nothing about the rule being checked: report it, don't read it
// as "absent". sudo and `iptables -C` both exit 1, so match the message.
function unverifiable(error) {
    return (
        error.code === 'ENOENT' ||
        /^sudo:|permission denied|you must be root|operation not permitted/im.test(error.message)
    );
}

function alive(pid) {
    if (!Number.isInteger(pid) || pid < 2) return false;
    try {
        process.kill(pid, 0);
        return true;
    } catch (_) {
        return false;
    }
}

class PortalSupervisor {
    constructor({ serverDir = path.resolve(__dirname, '..'), repoRoot = path.resolve(__dirname, '../../..') } = {}) {
        this.serverDir = serverDir;
        this.repoRoot = repoRoot;
        this.pidFile = path.join(serverDir, 'portal.pid');
        this.logFile = path.join(serverDir, 'portal.log');
    }
    pid() {
        try {
            return Number(fs.readFileSync(this.pidFile, 'utf8').trim());
        } catch (_) {
            return null;
        }
    }
    status() {
        const pid = this.pid();
        return { running: alive(pid), pid: alive(pid) ? pid : null };
    }
    async start(configFile) {
        const current = this.status();
        if (current.running) return current;
        if (this.pid()) fs.rmSync(this.pidFile, { force: true });
        const log = fs.openSync(this.logFile, 'a');
        const args = [path.join(this.serverDir, 'server.js')];
        if (configFile) args.push('--config', path.resolve(configFile));
        const child = spawn(process.execPath, args, {
            cwd: this.serverDir,
            detached: true,
            stdio: ['ignore', log, log],
            env: { ...process.env, NTPILOT_ROOT: this.repoRoot },
        });
        child.unref();
        fs.closeSync(log);
        fs.writeFileSync(this.pidFile, `${child.pid}\n`);
        await new Promise(resolve => setTimeout(resolve, 500));
        if (!alive(child.pid)) throw new Error(`Server failed to start; inspect ${this.logFile}`);
        return { running: true, pid: child.pid };
    }
    async stop() {
        const pid = this.pid();
        if (!alive(pid)) {
            fs.rmSync(this.pidFile, { force: true });
            return { running: false, pid: null };
        }
        process.kill(pid, 'SIGTERM');
        for (let i = 0; i < 20 && alive(pid); i++) await new Promise(resolve => setTimeout(resolve, 100));
        if (alive(pid)) process.kill(pid, 'SIGKILL');
        fs.rmSync(this.pidFile, { force: true });
        return { running: false, pid: null };
    }
}

class NetworkManager {
    constructor(env = process.env) {
        this.env = env;
        // Login shells often omit sbin, where dnsmasq and iptables are installed.
        this.commandEnv = {
            ...process.env,
            ...env,
            PATH: [
                env.PATH ?? process.env.PATH ?? '',
                '/usr/local/sbin',
                '/usr/sbin',
                '/sbin',
                '/usr/local/bin',
                '/usr/bin',
                '/bin',
            ].join(path.delimiter),
        };
        this.bridge = env.NTPILOT_BRIDGE_DEV || 'br-winlab0';
        this.tapPrefix = env.NTPILOT_TAP_PREFIX || 'tap-winlab';
        this.taps = Array.from({ length: 8 }, (_, n) => `${this.tapPrefix}${n}`);
        this.subnet = '192.168.100.0/24';
        this.forwardChain = 'NTPILOT-FWD';
        this.guardChain = 'NTPILOT-GUARD';
        // QEMU opens this control node to attach to the persistent TAP devices.
        this.tunDevice = '/dev/net/tun';
        this.procDir = '/proc';
        this.leasesFile = leasesFile(env);
        this.sudoCandidates = ['/usr/bin/sudo', '/bin/sudo', '/usr/local/bin/sudo', '/run/wrappers/bin/sudo'];
    }
    // sudo from a root-owned system location, never looked up on the caller's
    // PATH. A `sudo` earlier on PATH would show the password prompt, and could
    // run the real sudo with the credentials `sudo -v` just cached.
    sudoPath() {
        if (this.sudoBinary) return this.sudoBinary;
        const rootOnly = stat => stat.uid === 0 && !(stat.mode & 0o022);
        for (const candidate of this.sudoCandidates) {
            try {
                const stat = fs.statSync(candidate);
                if (
                    stat.isFile() &&
                    rootOnly(stat) &&
                    stat.mode & 0o4000 &&
                    rootOnly(fs.statSync(path.dirname(candidate)))
                )
                    return (this.sudoBinary = candidate);
            } catch (_) {}
        }
        throw new Error(`no root-owned setuid sudo in a root-owned directory: ${this.sudoCandidates.join(', ')}`);
    }
    run(command, args = [], options = {}) {
        return run(command, args, { ...options, env: this.commandEnv });
    }
    // The only privilege escalation in the portal. It is reserved for
    // NetworkManager (the bin/net-manager CLI): building the bridge, TAPs,
    // firewall/NAT rules and dnsmasq needs CAP_NET_ADMIN. PortalSupervisor,
    // deviceStats and the portal server run unprivileged and must not call it.
    // Runs the command directly as root, otherwise through `sudo -n`, which
    // fails instead of prompting. See "Privilege model" in docs/network.md.
    async privileged(command, args, options) {
        return process.getuid && process.getuid() === 0
            ? this.run(command, args, options)
            : this.run(this.sudoPath(), ['-n', command, ...args], options);
    }
    // Lets the net-manager CLI ask for the sudo password once, up front, when
    // a person is at the terminal. `sudo -v` prompts and caches the
    // credentials, so the `sudo -n` calls that follow succeed without
    // prompting. A harmless probe runs first: with passwordless sudo for the
    // lab commands there is nothing to ask, and `sudo -v` would still prompt
    // unless every sudoers entry for the user is passwordless.
    // Resolves true only when it asked for the password.
    async authorize({ interactive = Boolean(process.stdin.isTTY) } = {}) {
        if (process.getuid && process.getuid() === 0) return false;
        try {
            await this.privileged('ip', ['link', 'show', 'lo']);
            return false;
        } catch (error) {
            if (!/password is required/i.test(error.message)) throw error;
            if (!interactive)
                throw new Error(
                    `${error.message}, and there is no terminal to ask on. ` +
                        'Run `sudo -v` first, or grant passwordless sudo (see "Privilege model" in docs/network.md).',
                );
        }
        await this.promptForSudo();
        return true;
    }
    // Runs `action` with sudo authorized and, when this process asked for the
    // password, clears the cached credentials afterwards. Otherwise they would
    // stay usable by anything run from the same terminal for sudo's timeout
    // (15 minutes by default), with all the rights the user's sudoers entry
    // grants. Credentials the user cached before are left alone.
    async withSudo(action, options) {
        const prompted = await this.authorize(options);
        try {
            return await action();
        } finally {
            if (prompted) await this.forgetSudo();
        }
    }
    // `sudo -k` never asks for a password.
    async forgetSudo() {
        try {
            await this.run(this.sudoPath(), ['-k']);
        } catch (error) {
            process.stderr.write(
                `[WARN] could not clear the cached sudo credentials (run \`sudo -k\`): ${error.message}\n`,
            );
        }
    }
    // Runs `sudo -v` attached to this process's terminal so it can ask for the
    // password. Deliberately fixed: no caller can hand the terminal to any
    // other command.
    promptForSudo() {
        return new Promise((resolve, reject) => {
            const child = spawn(this.sudoPath(), ['-v'], { stdio: 'inherit', env: this.commandEnv });
            child.on('error', reject);
            child.on('exit', (code, signal) =>
                code === 0 ? resolve() : reject(new Error(`sudo -v failed (${signal || code})`)),
            );
        });
    }
    async exists(name) {
        try {
            await this.run('ip', ['link', 'show', name]);
            return true;
        } catch (_) {
            return false;
        }
    }
    // fs.access checks the real uid, which is also the uid QEMU inherits.
    async accessible(device, mode = fs.constants.R_OK | fs.constants.W_OK) {
        try {
            await fs.promises.access(device, mode);
            return true;
        } catch (_) {
            return false;
        }
    }
    // The lab dnsmasq is the one started with --interface=<bridge>. Other
    // instances (libvirt, NetworkManager, another lab) are left alone.
    // /proc/<pid>/cmdline is world-readable, so this needs no privilege
    // unless /proc is mounted with hidepid.
    labDnsmasqPids() {
        const marker = `--interface=${this.bridge}`;
        const isRoot = process.getuid && process.getuid() === 0;
        if (!isRoot) {
            try {
                fs.readFileSync(path.join(this.procDir, '1', 'cmdline'));
            } catch (_) {
                throw new Error(`Cannot inspect other users' processes in ${this.procDir} (hidepid?)`);
            }
        }
        const pids = [];
        for (const entry of fs.readdirSync(this.procDir)) {
            if (!/^\d+$/.test(entry)) continue;
            let argv;
            try {
                argv = fs.readFileSync(path.join(this.procDir, entry, 'cmdline'), 'utf8').split('\0');
            } catch (_) {
                continue;
            }
            if (path.basename(argv[0]) === 'dnsmasq' && argv.includes(marker)) pids.push(Number(entry));
        }
        return pids;
    }
    // Sockets bound to every address on `port` (for TCP, listening ones only),
    // read from /proc/net without privilege. A wildcard socket on 53 or 67
    // stops the lab dnsmasq from binding 192.168.100.1.
    wildcardListeners(port) {
        const hexPort = port.toString(16).toUpperCase().padStart(4, '0');
        const found = new Set();
        for (const proto of ['udp', 'udp6', 'tcp', 'tcp6']) {
            let lines;
            try {
                lines = fs
                    .readFileSync(path.join(this.procDir, 'net', proto), 'utf8')
                    .split('\n')
                    .slice(1);
            } catch (_) {
                continue;
            }
            for (const line of lines) {
                const fields = line.trim().split(/\s+/);
                if (fields.length < 4) continue;
                const [address, localPort] = fields[1].split(':');
                if (localPort !== hexPort || !/^0+$/.test(address)) continue;
                if (proto.startsWith('tcp') && fields[3] !== '0A') continue;
                found.add(`${proto} ${proto.endsWith('6') ? '[::]' : '0.0.0.0'}:${port}`);
            }
        }
        return [...found];
    }
    // dnsmasq's own message says the address is in use but not by whom.
    explainDnsmasqConflict(error) {
        if (!/address already in use/i.test(error.message)) return error;
        const listeners = [...this.wildcardListeners(53), ...this.wildcardListeners(67)];
        if (!listeners.length) return error;
        return new Error(
            `${error.message}. Another server is bound to every address (${listeners.join(', ')}), ` +
                'so the lab dnsmasq cannot bind 192.168.100.1. It is usually the system dnsmasq service: ' +
                `make it skip ${this.bridge} or stop it. See "Port 53 or 67 already in use" in docs/network.md.`,
        );
    }
    async stopDnsmasq() {
        for (const pid of this.labDnsmasqPids()) {
            await this.privileged('kill', [String(pid)]).catch(() => {});
        }
        for (let i = 0; i < 20 && this.labDnsmasqPids().length; i++) {
            await new Promise(resolve => setTimeout(resolve, 100));
        }
        const left = this.labDnsmasqPids();
        if (left.length) throw new Error(`dnsmasq for ${this.bridge} did not stop (pid ${left.join(', ')})`);
    }
    async forwardingEnabled() {
        try {
            return (await this.run('sysctl', ['-n', 'net.ipv4.ip_forward'])).trim() === '1';
        } catch (_) {
            return false;
        }
    }
    async hasRule(args, table, command = 'iptables') {
        try {
            await this.privileged(command, [...(table ? ['-t', table] : []), '-C', ...args]);
            return true;
        } catch (error) {
            if (unverifiable(error)) throw error;
            return false;
        }
    }
    async ensureChain(command, chain) {
        try {
            await this.privileged(command, ['-S', chain]);
        } catch (_) {
            await this.privileged(command, ['-N', chain]);
        }
    }
    async removeRule(command, rule) {
        while (await this.hasRule(rule, undefined, command)) {
            await this.privileged(command, ['-D', ...rule]);
        }
    }
    async isolateForwarding() {
        // IPv6 has no managed guest routing: block it only on the VM bridge.
        for (const command of ['ip6tables', 'iptables']) {
            // Keep VM forwarding closed during repeated starts. If a
            // command fails, leave this guard installed until a successful retry.
            await this.ensureChain(command, this.guardChain);
            for (const direction of ['-i', '-o']) {
                const rule = [this.guardChain, direction, this.bridge, '-j', 'DROP'];
                if (!(await this.hasRule(rule, undefined, command))) {
                    await this.privileged(command, ['-A', ...rule]);
                }
            }
            await this.privileged(command, ['-I', 'FORWARD', '1', '-j', this.guardChain]);
            await this.ensureChain(command, this.forwardChain);
            await this.privileged(command, ['-F', this.forwardChain]);
            if (command === 'iptables') {
                await this.privileged(command, [
                    '-A',
                    this.forwardChain,
                    '-i',
                    this.bridge,
                    '-s',
                    this.subnet,
                    '-m',
                    'conntrack',
                    '--ctstate',
                    'NEW,ESTABLISHED,RELATED',
                    '-j',
                    'ACCEPT',
                ]);
                await this.privileged(command, [
                    '-A',
                    this.forwardChain,
                    '-o',
                    this.bridge,
                    '-d',
                    this.subnet,
                    '-m',
                    'conntrack',
                    '--ctstate',
                    'ESTABLISHED,RELATED',
                    '-j',
                    'ACCEPT',
                ]);
            }
            // Drop remaining VM traffic; let Docker and the host firewall decide
            // what happens to traffic unrelated to the lab bridge.
            for (const direction of ['-i', '-o']) {
                await this.privileged(command, ['-A', this.forwardChain, direction, this.bridge, '-j', 'DROP']);
            }
            await this.privileged(command, ['-A', this.forwardChain, '-j', 'RETURN']);
            await this.removeRule(command, ['FORWARD', '-j', this.forwardChain]);
            await this.privileged(command, ['-I', 'FORWARD', '1', '-j', this.forwardChain]);
            await this.removeRule(command, ['FORWARD', '-j', this.guardChain]);
            await this.privileged(command, ['-F', this.guardChain]);
            await this.privileged(command, ['-X', this.guardChain]);
        }
    }
    async removeForwardingIsolation() {
        for (const command of ['iptables', 'ip6tables']) {
            for (const chain of [this.forwardChain, this.guardChain]) {
                await this.removeRule(command, ['FORWARD', '-j', chain]);
                let exists = false;
                try {
                    await this.privileged(command, ['-S', chain]);
                    exists = true;
                } catch (_) {}
                if (exists) {
                    await this.privileged(command, ['-F', chain]);
                    await this.privileged(command, ['-X', chain]);
                }
            }
        }
    }
    async status() {
        const bridge = await this.exists(this.bridge);
        const taps = {};
        for (const tap of this.taps) taps[tap] = await this.exists(tap);
        let dnsmasq = null;
        try {
            dnsmasq = this.labDnsmasqPids().length > 0;
        } catch (_) {}
        const forwarding = await this.forwardingEnabled();
        const natRule = ['POSTROUTING', '-s', this.subnet, '!', '-d', this.subnet, '-j', 'MASQUERADE'];
        // null: the rule could not be checked (usually no sudo rights), not that it is missing.
        let nat = null;
        let natError;
        try {
            nat = await this.hasRule(natRule, 'nat');
        } catch (error) {
            natError = error.message;
        }
        const result = { bridge: { name: this.bridge, active: bridge }, taps, dnsmasq, forwarding, nat };
        if (nat === null) result.nat_error = natError;
        return result;
    }
    async create() {
        for (const command of ['ip', 'dnsmasq', 'iptables', 'ip6tables']) {
            try {
                await this.run('which', [command]);
            } catch (_) {
                throw new Error(`Required command is missing: ${command}`);
            }
        }
        // QEMU attaches the persistent TAP devices through this control node. If
        // the lab user cannot open it, every VM start fails later with an opaque
        // QEMU error, so refuse here while the fix is still obvious.
        if (!(await this.accessible(this.tunDevice)))
            throw new Error(
                `Required device is not accessible: ${this.tunDevice}. QEMU must open it to attach TAP ` +
                    'interfaces; expose the device to the container or give the lab user access ' +
                    '(tun group or a udev rule).',
            );
        await this.isolateForwarding();
        // Deleting a link also takes it down, so no separate 'set down' is needed.
        if (await this.exists(this.bridge)) {
            await this.privileged('ip', ['link', 'delete', this.bridge, 'type', 'bridge']).catch(() => {});
        }
        await this.privileged('ip', ['link', 'add', this.bridge, 'type', 'bridge']);
        await this.privileged('ip', ['addr', 'add', '192.168.100.1/24', 'dev', this.bridge]);
        await this.privileged('ip', ['link', 'set', this.bridge, 'up']);
        for (const tap of this.taps) {
            if (await this.exists(tap)) await this.privileged('ip', ['link', 'delete', tap]).catch(() => {});
            // Creating a persistent TAP needs CAP_NET_ADMIN. Owning it lets the
            // unprivileged QEMU attach later, so the owner is this process's uid:
            // run net-manager as the lab user, not under sudo.
            await this.privileged('ip', [
                'tuntap',
                'add',
                'dev',
                tap,
                'mode',
                'tap',
                'user',
                String(process.geteuid()),
            ]);
            await this.privileged('ip', ['link', 'set', tap, 'master', this.bridge]);
            await this.privileged('ip', ['link', 'set', tap, 'up']);
        }
        await this.stopDnsmasq();
        await this.privileged('dnsmasq', [
            // Ignore /etc/dnsmasq.conf: this root instance must serve only the lab bridge.
            '--conf-file=/dev/null',
            '--interface=' + this.bridge,
            '--dhcp-leasefile=' + this.leasesFile,
            '--bind-interfaces',
            '--dhcp-range=192.168.100.10,192.168.100.99,12h',
            '--dhcp-option=option:dns-server,8.8.8.8,1.1.1.1,192.168.100.1',
            '--listen-address=192.168.100.1',
            '--except-interface=lo',
        ]).catch(error => {
            throw this.explainDnsmasqConflict(error);
        });
        // Reading the sysctl needs no privilege; Docker hosts usually have it on already.
        if (!(await this.forwardingEnabled())) await this.privileged('sysctl', ['-w', 'net.ipv4.ip_forward=1']);
        const nat = ['POSTROUTING', '-s', this.subnet, '!', '-d', this.subnet, '-j', 'MASQUERADE'];
        if (!(await this.hasRule(nat, 'nat'))) await this.privileged('iptables', ['-t', 'nat', '-A', ...nat]);
        return this.status();
    }
    async delete() {
        await this.stopDnsmasq();
        const nat = ['POSTROUTING', '-s', this.subnet, '!', '-d', this.subnet, '-j', 'MASQUERADE'];
        while (await this.hasRule(nat, 'nat')) await this.privileged('iptables', ['-t', 'nat', '-D', ...nat]);
        for (const tap of this.taps)
            if (await this.exists(tap)) await this.privileged('ip', ['link', 'delete', tap]).catch(() => {});
        // Deleting a link also takes it down, so no separate 'set down' is needed.
        if (await this.exists(this.bridge)) {
            await this.privileged('ip', ['link', 'delete', this.bridge, 'type', 'bridge']).catch(() => {});
        }
        await this.removeForwardingIsolation();
        return this.status();
    }
}

function procFields(file) {
    const result = {};
    for (const line of fs.readFileSync(file, 'utf8').split('\n')) {
        const match = line.match(/^([^:]+):\s+(\d+)/);
        if (match) result[match[1]] = Number(match[2]);
    }
    return result;
}
function cpuSample() {
    return fs.readFileSync('/proc/stat', 'utf8').split('\n')[0].trim().split(/\s+/).slice(1).map(Number);
}
function thermal() {
    const values = [];
    try {
        for (const zone of fs.readdirSync('/sys/class/thermal').filter(x => x.startsWith('thermal_zone'))) {
            const root = path.join('/sys/class/thermal', zone);
            const raw = Number(fs.readFileSync(path.join(root, 'temp'), 'utf8'));
            if (raw > 0)
                values.push(
                    `${fs.readFileSync(path.join(root, 'type'), 'utf8').trim()}: ${(raw > 1000 ? raw / 1000 : raw).toFixed(1)}°C`,
                );
        }
    } catch (_) {}
    return values.length ? values : ['N/A (No thermal sensors exposed by host/VM)'];
}
async function deviceStats() {
    const first = cpuSample();
    await new Promise(resolve => setTimeout(resolve, 200));
    const second = cpuSample();
    const idle1 = first[3] + (first[4] || 0),
        idle2 = second[3] + (second[4] || 0);
    const total1 = first.reduce((a, b) => a + b, 0),
        total2 = second.reduce((a, b) => a + b, 0);
    const usage = total2 === total1 ? 0 : 100 * (1 - (idle2 - idle1) / (total2 - total1));
    const mem = procFields('/proc/meminfo');
    const used = mem.MemTotal - mem.MemAvailable;
    let osName = os.type();
    try {
        osName =
            fs
                .readFileSync('/etc/os-release', 'utf8')
                .match(/^PRETTY_NAME=(?:"([^"]+)"|(.*))$/m)
                ?.slice(1)
                .find(Boolean) || osName;
    } catch (_) {}
    let disks = [];
    try {
        disks = (await run('df', ['-h', '-x', 'tmpfs', '-x', 'devtmpfs', '-x', 'overlay']))
            .trim()
            .split('\n')
            .slice(1)
            .map(line => {
                const f = line.trim().split(/\s+/);
                return {
                    filesystem: f[0],
                    size: f[1],
                    used: f[2],
                    available: f[3],
                    use_pct: f[4],
                    mount: f.slice(5).join(' '),
                };
            });
    } catch (_) {}
    const load = os.loadavg();
    const swapUsed = (mem.SwapTotal || 0) - (mem.SwapFree || 0);
    return {
        hostname: os.hostname(),
        os: osName,
        kernel: os.release(),
        uptime: `${Math.floor(os.uptime() / 86400)}d ${Math.floor((os.uptime() % 86400) / 3600)}h`,
        ip_addresses: Object.values(os.networkInterfaces())
            .flat()
            .filter(x => x && x.family === 'IPv4')
            .map(x => x.address)
            .join(' '),
        cpu: {
            model: os.cpus()[0]?.model || 'Unknown CPU',
            cores: os.cpus().length,
            usage_pct: Number(usage.toFixed(1)),
            load_average: `${load[0]} (1m), ${load[1]} (5m), ${load[2]} (15m)`,
        },
        memory: {
            ram_summary: `${(used / 1048576).toFixed(2)} GB / ${(mem.MemTotal / 1048576).toFixed(2)} GB (${((used * 100) / mem.MemTotal).toFixed(1)}%) | Available: ${(mem.MemAvailable / 1048576).toFixed(2)} GB`,
            swap_summary: mem.SwapTotal
                ? `${(swapUsed / 1048576).toFixed(2)} GB / ${(mem.SwapTotal / 1048576).toFixed(2)} GB`
                : 'None configured',
        },
        temperatures: thermal(),
        disks,
        processes: fs.readFileSync('/proc/loadavg', 'utf8').trim().split(/\s+/)[3],
    };
}

module.exports = { PortalSupervisor, NetworkManager, deviceStats, leasesFile, DEFAULT_LEASES_FILE };
