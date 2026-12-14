'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs');
const net = require('node:net');
const path = require('node:path');
const { execFile, execFileSync, spawn } = require('node:child_process');
const yaml = require('js-yaml');
const { leasesFile } = require('./host-tools');

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
const NAME_RE = /^[A-Za-z0-9_-]+$/;
const SNAPSHOT_RE = /^[A-Za-z0-9_.-]{1,128}$/;
const ROLES = new Set(['default', 'debugger', 'debuggee']);
const AUDIO = new Set(['none', 'intel-hda']);
const SERVICE_DEFAULTS = Object.freeze({
    watchdog: Object.freeze({ username: 'nozomi', password: 'nozomi', port: 8444 }),
    winexecutor: Object.freeze({ username: 'nozomi', password: 'nozomi', port: 8443 }),
    windbgremote: Object.freeze({ username: 'nozomi', password: 'nozomi', port: 5500, timeout_ms: 60000 }),
});

function fail(message, code = 'VM_ERROR', httpStatus = 400) {
    throw Object.assign(new Error(message), { code, httpStatus });
}

function validateId(id) {
    if (!UUID_RE.test(id || '')) fail(`Invalid VM UUID: ${id || ''}`);
    return id;
}

function validateName(name) {
    if (!NAME_RE.test(name || '')) fail(`Invalid VM name: ${name || ''}`);
    return name;
}

function validateRole(role) {
    if (!ROLES.has(role)) fail(`Invalid VM role: ${role}`);
    return role;
}

function validateAudio(audio) {
    if (!AUDIO.has(audio)) fail(`Invalid audio device: ${audio}`);
    return audio;
}

function parseIpv4(value) {
    if (typeof value !== 'string' || !/^\d{1,3}(?:\.\d{1,3}){3}$/.test(value)) return null;
    const parts = value.split('.').map(Number);
    return parts.every(n => n >= 0 && n <= 255) ? parts : null;
}

function validateIp(value, { dhcp = true, lab = true } = {}) {
    const ip = String(value || '').toLowerCase();
    if (dhcp && ip === 'dhcp') return ip;
    const parts = parseIpv4(ip);
    if (!parts) fail(`Invalid IPv4 address: ${value}`);
    if (parts[3] === 0 || parts[3] === 255 || ip === '192.168.100.1') fail(`Reserved IPv4 address: ${ip}`);
    if (lab && !ip.startsWith('192.168.100.')) fail(`Static VM address must be in 192.168.100.0/24: ${ip}`);
    return ip;
}

function validateMac(value) {
    if (!/^(?:[0-9a-f]{2}:){5}[0-9a-f]{2}$/i.test(value || '')) fail(`Invalid MAC address: ${value || ''}`);
    return value.toLowerCase();
}

function machineDefaults(id, record = {}) {
    return {
        id,
        name: record.name || id,
        role: record.role || 'default',
        ip: String(record.ip || 'dhcp').toLowerCase(),
        debuggerIp: record.debugger_ip || '192.168.100.100',
        audioDevice: record.audio_device || 'none',
        mac: record.mac || macFor(id),
        ramMb: Number.isInteger(record.ram_mb) ? record.ram_mb : 4096,
        vcpus: Number.isInteger(record.vcpus) ? record.vcpus : 2,
        services: record.services || {},
    };
}

function machineRecord(machine, services) {
    return {
        name: machine.name,
        role: machine.role,
        ip: machine.ip,
        debugger_ip: machine.debuggerIp,
        audio_device: machine.audioDevice,
        mac: machine.mac,
        ram_mb: machine.ramMb,
        vcpus: machine.vcpus,
        ...(services && Object.keys(services).length ? { services } : {}),
    };
}

function defaultServices(role) {
    if (role !== 'debugger' && role !== 'debuggee') return {};
    return {
        watchdog: { ...SERVICE_DEFAULTS.watchdog },
        winexecutor: { ...SERVICE_DEFAULTS.winexecutor },
        ...(role === 'debugger' ? { windbgremote: { ...SERVICE_DEFAULTS.windbgremote } } : {}),
    };
}

function validateServices(machine) {
    if (machine.role !== 'debugger' && machine.role !== 'debuggee') return machine.services;
    const required = ['watchdog', 'winexecutor', ...(machine.role === 'debugger' ? ['windbgremote'] : [])];
    for (const name of required) {
        const service = machine.services && machine.services[name];
        if (!service || typeof service !== 'object') fail(`Machine '${machine.name}' requires services.${name}.`);
        if (typeof service.username !== 'string' || !service.username)
            fail(`Machine '${machine.name}' has an invalid services.${name}.username.`);
        if (typeof service.password !== 'string') fail(`Machine '${machine.name}' requires services.${name}.password.`);
        if (!Number.isInteger(service.port) || service.port < 1 || service.port > 65535)
            fail(`Machine '${machine.name}' has an invalid services.${name}.port.`);
        if (
            name === 'windbgremote' &&
            (!Number.isInteger(service.timeout_ms) || service.timeout_ms < 1000 || service.timeout_ms > 600000)
        ) {
            fail(`Machine '${machine.name}' has an invalid services.windbgremote.timeout_ms.`);
        }
    }
    return machine.services;
}

function macFor(seed) {
    const hex = crypto.createHash('sha256').update(seed).digest('hex');
    return `52:54:00:${hex.slice(0, 2)}:${hex.slice(2, 4)}:${hex.slice(4, 6)}`;
}

function exec(command, args, options = {}) {
    return new Promise((resolve, reject) => {
        execFile(
            command,
            args,
            { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024, ...options },
            (error, stdout = '', stderr = '') => {
                if (error) {
                    error.stdout = stdout;
                    error.stderr = stderr;
                    error.message = (stderr || stdout || error.message).trim();
                    reject(error);
                } else resolve({ stdout, stderr });
            },
        );
    });
}

function delay(ms) {
    return new Promise(resolve => setTimeout(resolve, ms));
}

function snapshotInfo(record) {
    const bytes = Number(record['vm-state-size'] || 0);
    const vmSize =
        bytes === 0
            ? '0 B'
            : bytes >= 1024 ** 3
              ? `${(bytes / 1024 ** 3).toFixed(1)} GiB`
              : bytes >= 1024 ** 2
                ? `${(bytes / 1024 ** 2).toFixed(1)} MiB`
                : `${Math.ceil(bytes / 1024)} KiB`;
    const clock = Number(record['vm-clock-sec'] || 0);
    const clockNs = Number(record['vm-clock-nsec'] || 0);
    const hours = Math.floor(clock / 3600);
    const minutes = Math.floor((clock % 3600) / 60);
    const seconds = clock % 60;
    return {
        id: String(record.id),
        tag: String(record.name),
        vmStateSize: bytes,
        vmSize,
        date: new Date(Number(record['date-sec'] || 0) * 1000).toISOString().slice(0, 19).replace('T', ' '),
        vmClock: `${String(hours).padStart(4, '0')}:${String(minutes).padStart(2, '0')}:${String(seconds).padStart(2, '0')}.${String(Math.floor(clockNs / 1000000)).padStart(3, '0')}`,
    };
}

class PortalDatabase {
    constructor(configFile, { repoRoot = path.resolve(__dirname, '../../..') } = {}) {
        this.file = path.resolve(configFile);
        this.repoRoot = repoRoot;
    }

    read() {
        let parsed;
        try {
            parsed = yaml.load(fs.readFileSync(this.file, 'utf8')) || {};
        } catch (error) {
            fail(`Could not read ${this.file}: ${error.message}`, 'CONFIG_ERROR', 500);
        }
        if (Object.hasOwn(parsed, 'services')) {
            fail(
                "Top-level 'services' is no longer supported; put service settings under each machine.",
                'CONFIG_ERROR',
                500,
            );
        }
        parsed.paths ||= {};
        parsed.paths.vms = path.resolve(path.dirname(this.file), parsed.paths.vms || path.join(this.repoRoot, 'vms'));
        parsed.paths.isos = path.resolve(
            path.dirname(this.file),
            parsed.paths.isos || path.join(this.repoRoot, 'ISOs'),
        );
        parsed.machines ||= {};
        return parsed;
    }

    write(config) {
        const serializable = structuredClone(config);
        const relative = target => {
            const got = path.relative(path.dirname(this.file), target);
            return got && !got.startsWith('..') ? got : target;
        };
        serializable.paths = {
            ...(serializable.paths || {}),
            vms: relative(config.paths.vms),
            isos: relative(config.paths.isos),
        };
        fs.mkdirSync(path.dirname(this.file), { recursive: true });
        const tmp = `${this.file}.tmp-${process.pid}-${crypto.randomBytes(6).toString('hex')}`;
        try {
            fs.writeFileSync(tmp, yaml.dump(serializable, { indent: 2, noRefs: true }), { mode: 0o660 });
            fs.renameSync(tmp, this.file);
            fs.chmodSync(this.file, 0o660);
        } finally {
            try {
                fs.unlinkSync(tmp);
            } catch (error) {
                if (error.code !== 'ENOENT') throw error;
            }
        }
    }
}

class VmManager {
    constructor({ readConfig, writeConfig, configFile, repoRoot, env = process.env } = {}) {
        if (configFile) {
            const db = new PortalDatabase(configFile, { repoRoot });
            this.readConfig = () => db.read();
            this.writeConfig = config => db.write(config);
        } else {
            this.readConfig = readConfig;
            this.writeConfig = writeConfig;
        }
        if (!this.readConfig || !this.writeConfig) throw new Error('VmManager requires config accessors or configFile');
        this.env = env;
        // Device nodes QEMU opens directly. Overridable so tests can stage them.
        this.kvmDevice = '/dev/kvm';
        this.tunDevice = '/dev/net/tun';
        this.repoRoot = repoRoot || path.resolve(__dirname, '../../..');
        this.portalRoot = path.resolve(__dirname, '../..');
    }

    config() {
        return this.readConfig();
    }
    run(command, args, options = {}) {
        return exec(command, args, { env: this.env, ...options });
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
    async withVmLock(id, operation) {
        const lockDir = path.join(this.vmsDir(), '.vm-locks');
        fs.mkdirSync(lockDir, { recursive: true });
        const lockFile = path.join(lockDir, `${validateId(id)}.lock`);
        // flock releases the lock if either process exits. Keeping its stdin
        // open holds it across the entire asynchronous operation.
        const child = spawn('flock', ['-x', '-w', '300', lockFile, 'sh', '-c', "printf 'READY\\n'; cat >/dev/null"], {
            stdio: ['pipe', 'pipe', 'pipe'],
        });
        child.stdin.on('error', () => {});
        let ready = false;
        let stderr = '';
        child.stderr.on('data', chunk => (stderr += chunk));
        const exited = new Promise(resolve => child.once('close', resolve));
        try {
            await new Promise((resolve, reject) => {
                child.once('error', reject);
                child.stdout.once('data', chunk => {
                    if (String(chunk).includes('READY')) {
                        ready = true;
                        resolve();
                    } else reject(new Error('VM lock did not become ready'));
                });
                child.once('close', () => {
                    if (!ready)
                        reject(
                            Object.assign(new Error(stderr.trim() || `Timed out locking VM ${id}`), {
                                httpStatus: 409,
                            }),
                        );
                });
            });
            return await operation();
        } finally {
            child.stdin.end();
            await exited;
        }
    }
    async _listSnapshots(machine) {
        const { stdout } = await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', [
            'info',
            '--output=json',
            '-U',
            this.disk(machine.id),
        ]);
        let data;
        try {
            data = JSON.parse(stdout);
        } catch (error) {
            fail(`Could not parse snapshot metadata: ${error.message}`, 'SNAPSHOT_LIST_FAILED', 502);
        }
        return (data.snapshots || []).map(snapshotInfo);
    }
    async listSnapshots(selector) {
        const machine = this.find(selector);
        return this.withVmLock(machine.id, () => this._listSnapshots(machine));
    }
    async deleteSnapshotById(selector, id) {
        const machine = this.find(selector);
        if (!/^\d+$/.test(String(id))) fail('Invalid snapshot ID.');
        return this.withVmLock(machine.id, async () => {
            if ((await this.isRunning(machine)).running)
                fail('Stop the VM before deleting a duplicate snapshot by ID.', 'VM_RUNNING', 409);
            const snapshots = await this._listSnapshots(machine);
            const target = snapshots.find(snapshot => snapshot.id === String(id));
            if (!target) fail(`Snapshot ID ${id} not found.`, 'SNAPSHOT_NOT_FOUND', 404);
            const matches = snapshots.filter(snapshot => snapshot.tag === target.tag);
            if (matches.length < 2)
                fail('Use the normal delete action for a unique snapshot.', 'SNAPSHOT_NOT_AMBIGUOUS', 409);
            if (matches[0].id !== String(id))
                fail(
                    `Snapshot ID ${id} cannot be selected by qemu-img; delete earlier duplicate ID ${matches[0].id} first.`,
                    'SNAPSHOT_AMBIGUOUS',
                    409,
                );
            await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', ['snapshot', '-d', target.tag, this.disk(machine.id)]);
            return { output: `Deleted snapshot ID ${id} (${target.tag}).`, machine };
        });
    }
    async _uniqueSnapshot(machine, name) {
        const matches = (await this._listSnapshots(machine)).filter(snapshot => snapshot.tag === name);
        if (matches.length > 1)
            fail(
                `Snapshot '${name}' has duplicate tags (IDs ${matches.map(s => s.id).join(', ')}); resolve the ambiguity before using its name.`,
                'SNAPSHOT_AMBIGUOUS',
                409,
            );
        if (!matches.length) fail(`Snapshot '${name}' not found.`, 'SNAPSHOT_NOT_FOUND', 404);
        return matches[0];
    }
    vmsDir() {
        return this.config().paths.vms;
    }
    isosDir() {
        return this.config().paths.isos;
    }
    vmDir(id) {
        return path.join(this.vmsDir(), validateId(id));
    }
    disk(id) {
        return path.join(this.vmDir(id), `${id}.qcow2`);
    }

    machines() {
        const config = this.config();
        return Object.entries(config.machines || {}).map(([id, record]) => {
            validateId(id);
            const machine = machineDefaults(id, record);
            validateName(machine.name);
            validateRole(machine.role);
            validateIp(machine.ip, { lab: false });
            validateIp(machine.debuggerIp, { dhcp: false, lab: false });
            validateAudio(machine.audioDevice);
            validateMac(machine.mac);
            validateServices(machine);
            return machine;
        });
    }

    find(selector) {
        validateName(selector);
        const matches = this.machines().filter(vm => vm.id === selector || vm.name === selector);
        if (!matches.length) fail(`VM '${selector}' not found.`, 'VM_NOT_FOUND', 404);
        if (matches.length > 1) fail(`VM name '${selector}' is not unique.`, 'VM_NOT_UNIQUE', 409);
        return matches[0];
    }

    save(machine) {
        const config = this.config();
        const prior = config.machines[machine.id] || {};
        config.machines[machine.id] = machineRecord(machine, prior.services || machine.services);
        this.writeConfig(config);
        return machine;
    }

    remove(id) {
        const config = this.config();
        delete config.machines[id];
        this.writeConfig(config);
    }

    update(selector, updates) {
        const machine = this.find(selector);
        const next = { ...machine, ...updates };
        validateName(next.name);
        validateRole(next.role);
        next.ip = validateIp(next.ip);
        next.debuggerIp = validateIp(next.debuggerIp, { dhcp: false, lab: false });
        next.audioDevice = validateAudio(next.audioDevice);
        next.mac = validateMac(next.mac);
        if (!Number.isInteger(next.ramMb) || next.ramMb < 512 || next.ramMb > 131072)
            fail('RAM must be between 512 and 131072 MB.');
        if (!Number.isInteger(next.vcpus) || next.vcpus < 1 || next.vcpus > 64) fail('vCPUs must be between 1 and 64.');
        const collision = this.machines().find(
            other => other.id !== machine.id && (other.name === next.name || other.id === next.name),
        );
        if (collision) fail(`VM name '${next.name}' is already in use.`, 'VM_EXISTS', 409);
        return this.save(next);
    }

    async processes() {
        try {
            const { stdout } = await this.run('ps', ['-eo', 'pid=,args=']);
            return stdout
                .split('\n')
                .map(line => line.match(/^\s*(\d+)\s+(.*)$/))
                .filter(Boolean)
                .map(match => ({ pid: Number(match[1]), args: match[2] }));
        } catch (_) {
            return [];
        }
    }

    qemuProcess(machine, processes) {
        const marker = `-name ${machine.name}`;
        return (
            processes.find(
                item =>
                    item.args.includes('qemu') &&
                    item.args.includes(marker) &&
                    (item.args.endsWith(marker) ||
                        /\s/.test(item.args[item.args.indexOf(marker) + marker.length] || '')),
            ) || null
        );
    }

    monitorAlive(machine, timeoutMs = 700) {
        const socketPath = path.join(this.vmDir(machine.id), 'monitor.sock');
        return new Promise(resolve => {
            if (!fs.existsSync(socketPath)) return resolve(false);
            const socket = net.connect({ path: socketPath });
            const timer = setTimeout(() => {
                socket.destroy();
                resolve(false);
            }, timeoutMs);
            socket.once('connect', () => {
                clearTimeout(timer);
                socket.destroy();
                resolve(true);
            });
            socket.once('error', () => {
                clearTimeout(timer);
                resolve(false);
            });
        });
    }

    leases() {
        const result = {};
        const file = leasesFile(this.env);
        try {
            for (const line of fs.readFileSync(file, 'utf8').split('\n')) {
                const fields = line.trim().split(/\s+/);
                if (fields.length >= 3) result[fields[1].toLowerCase()] = fields[2];
            }
        } catch (_) {}
        return result;
    }

    async inventory() {
        const processes = await this.processes();
        const leases = this.leases();
        return Promise.all(
            this.machines().map(async machine => {
                const proc = this.qemuProcess(machine, processes);
                const external = !proc && (await this.monitorAlive(machine));
                let vncDisplay = null;
                if (proc) {
                    const match = proc.args.match(/-vnc\s+[^ ]*:(\d+)/);
                    vncDisplay = match ? Number(match[1]) : 1;
                }
                let diskBytes = 0;
                try {
                    diskBytes = fs.statSync(this.disk(machine.id)).size;
                } catch (_) {}
                const ip = machine.ip === 'dhcp' ? leases[machine.mac.toLowerCase()] || null : machine.ip;
                return {
                    id: machine.id,
                    name: machine.name,
                    role: machine.role,
                    debuggerIp: machine.debuggerIp,
                    status: proc || external ? 'RUNNING' : 'STOPPED',
                    pid: proc ? proc.pid : external ? 'Host/Ext' : null,
                    vncDisplay,
                    vncPort: vncDisplay === null ? null : 5900 + vncDisplay,
                    wsUrl: vncDisplay === null ? null : `/ws/vnc/${5900 + vncDisplay}`,
                    ip,
                    mac: machine.mac,
                    cpu: machine.vcpus,
                    ram: machine.ramMb,
                    diskBytes,
                };
            }),
        );
    }

    async isRunning(machine) {
        const proc = this.qemuProcess(machine, await this.processes());
        return { running: !!proc || (await this.monitorAlive(machine)), process: proc };
    }

    async availableVncDisplay() {
        const processes = await this.processes();
        const used = new Set();
        for (const item of processes) {
            const match = item.args.match(/-vnc\s+[^ ]*:(\d+)/);
            if (match) used.add(Number(match[1]));
        }
        let display = 1;
        while (used.has(display)) display++;
        return display;
    }

    async networkArgs(machine) {
        const bridge = this.env.NTPILOT_BRIDGE_DEV || 'br-winlab0';
        const prefix = this.env.NTPILOT_TAP_PREFIX || 'tap-winlab';
        try {
            await this.run('ip', ['link', 'show', bridge]);
        } catch (_) {
            return ['-netdev', 'user,id=net0', '-device', `e1000,netdev=net0,mac=${machine.mac}`];
        }
        const processes = await this.processes();
        for (let index = 0; index < 8; index++) {
            const tap = `${prefix}${index}`;
            const busy = processes.some(
                item => item.args.includes(`ifname=${tap},`) || item.args.includes(`ifname=${tap} `),
            );
            if (busy) continue;
            try {
                await this.run('ip', ['link', 'show', tap]);
            } catch (_) {
                continue;
            }
            if (!(await this.accessible(this.tunDevice)))
                fail(
                    `TAP networking is unavailable: ${this.tunDevice} is not accessible, so QEMU cannot attach ` +
                        `${tap}. Expose the device to the container or give the lab user access (tun group or a ` +
                        `udev rule), or delete the ${bridge} bridge to fall back to user-mode networking.`,
                    'TUN_INACCESSIBLE',
                    500,
                );
            return [
                '-netdev',
                `tap,id=net0,ifname=${tap},script=no,downscript=no`,
                '-device',
                `e1000,netdev=net0,mac=${machine.mac}`,
            ];
        }
        return ['-netdev', 'user,id=net0', '-device', `e1000,netdev=net0,mac=${machine.mac}`];
    }

    async start(selector, options = {}) {
        const machine = this.find(selector);
        return this.withVmLock(machine.id, () => this._start(machine.id, options));
    }

    async _start(selector, { cdrom, unattendDir, installerDir, vncDisplay, loadvm } = {}) {
        const machine = this.find(selector);
        const state = await this.isRunning(machine);
        if (state.running)
            return {
                output: `VM '${machine.name}' is already running (PID: ${state.process ? state.process.pid : 'Host/Ext'}).`,
                machine,
            };
        if (!fs.existsSync(this.disk(machine.id)))
            fail(`Disk image not found: ${this.disk(machine.id)}`, 'DISK_NOT_FOUND', 404);
        const display =
            vncDisplay === undefined || vncDisplay === null ? await this.availableVncDisplay() : Number(vncDisplay);
        if (!Number.isInteger(display) || display < 0 || display > 65535 - 5900) fail('Invalid VNC display.');
        const vmDir = this.vmDir(machine.id);
        const vncBind = this.env.NTPILOT_VNC_BIND || '127.0.0.1';
        const vncOpts = this.env.NTPILOT_VNC_OPTS === undefined ? 'lossy=on' : this.env.NTPILOT_VNC_OPTS;
        const args = ['-name', machine.name, '-m', String(machine.ramMb), '-smp', String(machine.vcpus)];
        let kvm = false;
        if (fs.existsSync(this.kvmDevice)) {
            // QEMU would fail later with an opaque KVM initialization error, so
            // report the permission problem where it can still be fixed.
            if (!(await this.accessible(this.kvmDevice)))
                fail(
                    `KVM device is not accessible: ${this.kvmDevice}. Add the lab user to the kvm group ` +
                        'or adjust the device permissions.',
                    'KVM_INACCESSIBLE',
                    500,
                );
            kvm = true;
            args.push('-enable-kvm', '-cpu', 'host');
        } else args.push('-cpu', 'max');
        args.push('-drive', `file=${this.disk(machine.id)},format=qcow2,if=ide,cache=writeback,aio=threads`);
        if (cdrom) args.push('-cdrom', cdrom);
        if (unattendDir) args.push('-drive', `file=fat:floppy:${unattendDir},if=floppy,readonly=on`, '-boot', 'd');
        args.push(...(await this.networkArgs(machine)));
        if (machine.audioDevice === 'intel-hda')
            args.push('-device', 'ich9-intel-hda,id=sound0', '-device', 'hda-duplex,id=sound0-codec0,bus=sound0.0');
        args.push('-vga', 'std', '-usb', '-device', 'usb-tablet');
        if (installerDir)
            args.push(
                '-drive',
                `file=fat:${installerDir},id=instdrv,if=none,readonly=on`,
                '-device',
                'usb-storage,drive=instdrv',
            );
        args.push(
            '-vnc',
            `${vncBind}:${display}${vncOpts ? `,${vncOpts}` : ''}`,
            '-monitor',
            `unix:${path.join(vmDir, 'monitor.sock')},server,nowait`,
            '-qmp',
            `unix:${path.join(vmDir, 'qmp.sock')},server=on,wait=off`,
            '-daemonize',
        );
        if (loadvm) args.push('-loadvm', loadvm);
        for (const socket of ['monitor.sock', 'qmp.sock']) {
            try {
                fs.unlinkSync(path.join(vmDir, socket));
            } catch (_) {}
        }
        await this.run(this.env.QEMU_SYSTEM_BIN || 'qemu-system-x86_64', args);
        // QEMU applies the caller's umask when creating its Unix sockets. The
        // repository is shared with the secres group, whose operators and
        // tooling must be able to connect even when a different group member
        // launched the VM. Preserve ownership and grant group read/write.
        for (const socket of ['monitor.sock', 'qmp.sock']) {
            fs.chmodSync(path.join(vmDir, socket), 0o770);
        }
        return {
            output:
                `VM '${machine.name}' started on VNC :${display} (TCP ${5900 + display}).` +
                (kvm ? '' : ' KVM is unavailable; running under TCG software emulation, which is much slower.'),
            machine,
            vncDisplay: display,
            command: args,
        };
    }

    async stop(selector) {
        const machine = this.find(selector);
        return this.withVmLock(machine.id, () => this._stop(machine.id));
    }

    async _stop(selector) {
        const machine = this.find(selector);
        let { process: proc } = await this.isRunning(machine);
        if (!proc) {
            if (await this.monitorAlive(machine))
                fail(
                    `VM '${machine.name}' runs outside this process namespace and cannot be signalled directly.`,
                    'EXTERNAL_VM',
                    409,
                );
            return { output: `VM '${machine.name}' is not currently running.`, machine };
        }
        process.kill(proc.pid, 'SIGTERM');
        for (let n = 0; n < 20; n++) {
            await delay(250);
            proc = this.qemuProcess(machine, await this.processes());
            if (!proc) break;
        }
        if (proc) {
            process.kill(proc.pid, 'SIGKILL');
            for (let n = 0; n < 20; n++) {
                await delay(250);
                proc = this.qemuProcess(machine, await this.processes());
                if (!proc) break;
            }
            if (proc) fail(`VM '${machine.name}' did not stop.`, 'VM_RUNNING', 409);
        }
        for (const socket of ['monitor.sock', 'qmp.sock']) {
            try {
                fs.unlinkSync(path.join(this.vmDir(machine.id), socket));
            } catch (_) {}
        }
        return { output: `VM '${machine.name}' has been stopped.`, machine };
    }

    qmp(machine, command, timeoutMs = 120000) {
        const socketPath = path.join(this.vmDir(machine.id), 'qmp.sock');
        return new Promise((resolve, reject) => {
            let buffer = '';
            let ready = false;
            const socket = net.connect({ path: socketPath });
            const timer = setTimeout(() => socket.destroy(new Error(`QMP timed out running '${command}'`)), timeoutMs);
            const finish = (error, value) => {
                clearTimeout(timer);
                socket.destroy();
                error ? reject(error) : resolve(value);
            };
            socket.on('data', chunk => {
                buffer += chunk;
                while (buffer.includes('\n')) {
                    const split = buffer.indexOf('\n');
                    const line = buffer.slice(0, split).trim();
                    buffer = buffer.slice(split + 1);
                    if (!line) continue;
                    let message;
                    try {
                        message = JSON.parse(line);
                    } catch (_) {
                        continue;
                    }
                    if (message.QMP && !ready) {
                        ready = true;
                        socket.write(JSON.stringify({ execute: 'qmp_capabilities' }) + '\r\n');
                    } else if (ready && Object.prototype.hasOwnProperty.call(message, 'return')) {
                        if (message.return === '' && command === null) continue;
                        if (command !== null && !message.__commandSent) {
                            command = String(command);
                            socket.write(
                                JSON.stringify({
                                    execute: 'human-monitor-command',
                                    arguments: { 'command-line': command },
                                }) + '\r\n',
                            );
                            command = null;
                        } else finish(null, message.return || '');
                    } else if (message.error) finish(new Error(message.error.desc || 'QMP command failed'));
                }
            });
            socket.on('error', error => finish(error));
        });
    }

    async hmp(machine, command) {
        const socketPath = path.join(this.vmDir(machine.id), 'qmp.sock');
        if (!fs.existsSync(socketPath)) fail(`QMP socket not found at ${socketPath}.`, 'QMP_UNAVAILABLE', 409);
        const configuredTimeout = Number(this.env.NTPILOT_SNAPSHOT_HMP_TIMEOUT_MS);
        const timeoutMs =
            /^(savevm|loadvm) /.test(command) &&
            Number.isInteger(configuredTimeout) &&
            configuredTimeout >= 1000 &&
            configuredTimeout <= 86400000
                ? configuredTimeout
                : /^(savevm|loadvm) /.test(command)
                  ? 600000
                  : 120000;
        return new Promise((resolve, reject) => {
            let buffer = '';
            let phase = 'greeting';
            const socket = net.connect({ path: socketPath });
            const timer = setTimeout(
                () => socket.destroy(new Error(`QMP timed out running '${command}'; the snapshot outcome is unknown`)),
                timeoutMs,
            );
            const finish = (error, value) => {
                clearTimeout(timer);
                socket.destroy();
                error ? reject(error) : resolve(value);
            };
            socket.on('data', chunk => {
                buffer += chunk;
                while (buffer.includes('\n')) {
                    const at = buffer.indexOf('\n');
                    const line = buffer.slice(0, at).trim();
                    buffer = buffer.slice(at + 1);
                    if (!line) continue;
                    let msg;
                    try {
                        msg = JSON.parse(line);
                    } catch (_) {
                        continue;
                    }
                    if (phase === 'greeting' && msg.QMP) {
                        phase = 'capabilities';
                        socket.write('{"execute":"qmp_capabilities"}\r\n');
                    } else if (phase === 'capabilities' && Object.hasOwn(msg, 'return')) {
                        phase = 'command';
                        socket.write(
                            JSON.stringify({
                                execute: 'human-monitor-command',
                                arguments: { 'command-line': command },
                            }) + '\r\n',
                        );
                    } else if (phase === 'command' && Object.hasOwn(msg, 'return')) finish(null, msg.return || '');
                    else if (msg.error) finish(new Error(msg.error.desc || 'QMP command failed'));
                }
            });
            socket.on('error', error => finish(error));
        });
    }

    async reset(selector) {
        const machine = this.find(selector);
        return this.withVmLock(machine.id, () => this._reset(machine.id));
    }

    async _reset(selector) {
        const machine = this.find(selector);
        if (!(await this.isRunning(machine)).running) return this._start(selector);
        const output = await this.hmp(machine, 'system_reset');
        if (String(output).trim()) fail(`Reset command returned unexpected output: ${output}`, 'QMP_ERROR', 500);
        return { output: `Reset signal sent to '${machine.name}'.`, machine };
    }

    async snapshot(action, selector, snapshotName) {
        const machine = this.find(selector);
        return this.withVmLock(machine.id, () => this._snapshot(action, machine.id, snapshotName));
    }

    launchOptions(processInfo) {
        if (!processInfo) return {};
        let args;
        try {
            args = fs.readFileSync(`/proc/${processInfo.pid}/cmdline`, 'utf8').split('\0');
        } catch (_) {
            return {};
        }
        const options = {};
        for (let i = 0; i < args.length - 1; i++) {
            if (args[i] === '-vnc') {
                const match = args[i + 1].match(/:(\d+)(?:,|$)/);
                if (match) options.vncDisplay = Number(match[1]);
            }
            if (args[i] === '-cdrom') options.cdrom = args[i + 1];
            if (args[i] === '-drive' && args[i + 1].startsWith('file=fat:floppy:'))
                options.unattendDir = args[i + 1].slice('file=fat:floppy:'.length).split(',')[0];
            if (args[i] === '-drive' && args[i + 1].startsWith('file=fat:') && args[i + 1].includes('id=instdrv'))
                options.installerDir = args[i + 1].slice('file=fat:'.length).split(',')[0];
        }
        return options;
    }

    async _snapshot(action, selector, snapshotName) {
        const machine = this.find(selector);
        if (action !== 'list') {
            if (!SNAPSHOT_RE.test(snapshotName || '')) fail('Invalid snapshot name.');
        }
        if (!fs.existsSync(this.disk(machine.id)))
            fail(`Disk image not found: ${this.disk(machine.id)}`, 'DISK_NOT_FOUND', 404);
        const state = await this.isRunning(machine);
        const running = state.running;
        if (action === 'list') {
            const snapshots = await this._listSnapshots(machine);
            const header = 'ID      TAG               VM_SIZE                DATE        VM_CLOCK';
            const rows = snapshots.map(
                snapshot =>
                    `${snapshot.id.padEnd(7)} ${snapshot.tag.padEnd(17)} ${snapshot.vmSize.padStart(14)} ${snapshot.date}  ${snapshot.vmClock}`,
            );
            return { output: [header, ...rows].join('\n'), machine };
        }
        if (action === 'create') {
            const existing = (await this._listSnapshots(machine)).filter(snapshot => snapshot.tag === snapshotName);
            if (existing.length) fail(`Snapshot '${snapshotName}' already exists.`, 'SNAPSHOT_EXISTS', 409);
            const output = running
                ? await this.hmp(machine, `savevm ${snapshotName}`)
                : (
                      await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', [
                          'snapshot',
                          '-c',
                          snapshotName,
                          this.disk(machine.id),
                      ])
                  ).stdout;
            if (running && String(output).trim()) fail(`Failed to create live snapshot: ${output}`, 'QMP_ERROR', 500);
            return { output: output || `Snapshot '${snapshotName}' created.`, machine };
        }
        if (action === 'delete') {
            await this._uniqueSnapshot(machine, snapshotName);
            const output = running
                ? await this.hmp(machine, `delvm ${snapshotName}`)
                : (
                      await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', [
                          'snapshot',
                          '-d',
                          snapshotName,
                          this.disk(machine.id),
                      ])
                  ).stdout;
            if (running && String(output).trim()) fail(`Failed to delete live snapshot: ${output}`, 'QMP_ERROR', 500);
            return { output: output || `Snapshot '${snapshotName}' deleted.`, machine };
        }
        if (action === 'restore') {
            const snapshot = await this._uniqueSnapshot(machine, snapshotName);
            if (!running) {
                if (snapshot.vmStateSize > 0) {
                    await this._start(machine.id, { loadvm: snapshotName });
                    return { output: `Snapshot '${snapshotName}' restored with saved VM state and started.`, machine };
                }
                const { stdout } = await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', [
                    'snapshot',
                    '-a',
                    snapshotName,
                    this.disk(machine.id),
                ]);
                return { output: stdout || `Snapshot '${snapshotName}' restored.`, machine };
            }
            const output = await this.hmp(machine, `loadvm ${snapshotName}`);
            if (/disk-only snapshot/i.test(output)) {
                const options = this.launchOptions(state.process);
                await this._stop(machine.id);
                await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', [
                    'snapshot',
                    '-a',
                    snapshotName,
                    this.disk(machine.id),
                ]);
                await this._start(machine.id, options);
                return { output: `Disk-only snapshot '${snapshotName}' restored and VM restarted.`, machine };
            }
            if (String(output).trim()) fail(`Failed to restore live snapshot: ${output}`, 'QMP_ERROR', 500);
            return { output: `Snapshot '${snapshotName}' restored.`, machine };
        }
        fail(`Unknown snapshot action: ${action}`);
    }

    async create({
        name,
        iso,
        role = 'default',
        ip,
        debuggerIp = '192.168.100.100',
        audioDevice = 'none',
        vcpus = 4,
        ramMb = 4096,
        vncDisplay,
    } = {}) {
        validateName(name);
        validateRole(role);
        validateAudio(audioDevice);
        ip = validateIp(ip || (role === 'debugger' ? '192.168.100.100' : 'dhcp'));
        debuggerIp = validateIp(debuggerIp, { dhcp: false, lab: false });
        if (!Number.isInteger(vcpus) || vcpus < 1 || vcpus > 64) fail('vCPUs must be between 1 and 64.');
        if (!Number.isInteger(ramMb) || ramMb < 512 || ramMb > 131072) fail('RAM must be between 512 and 131072 MB.');
        if (this.machines().some(vm => vm.name === name || vm.id === name))
            fail(`VM name '${name}' is already in use.`, 'VM_EXISTS', 409);
        iso = path.resolve(iso);
        if (!fs.existsSync(iso) || !fs.statSync(iso).isFile() || path.extname(iso).toLowerCase() !== '.iso')
            fail(`ISO file not found: ${iso}`, 'ISO_NOT_FOUND', 404);
        const id = crypto.randomUUID();
        const vmDir = this.vmDir(id);
        fs.mkdirSync(vmDir, { recursive: false });
        const machine = {
            id,
            name,
            role,
            ip,
            debuggerIp,
            audioDevice,
            mac: macFor(id),
            ramMb,
            vcpus,
            services: defaultServices(role),
        };
        try {
            await this.run(this.env.QEMU_IMG_BIN || 'qemu-img', ['create', '-f', 'qcow2', this.disk(id), '64G']);
            const template = path.join(
                this.portalRoot,
                'autounattend',
                `autounattend${role === 'default' ? '' : `-${role}`}.xml`,
            );
            if (!fs.existsSync(template))
                fail(`Unattended answer file not found: ${template}`, 'TEMPLATE_NOT_FOUND', 500);
            const unattendDir = path.join(vmDir, 'unattend');
            fs.mkdirSync(unattendDir);
            let answer = fs.readFileSync(template, 'utf8');
            const win = /win(?:dows)?_?10|10_/i.test(iso)
                ? 'win10'
                : /win(?:dows)?_?11|11_/i.test(iso)
                  ? 'win11'
                  : 'win00';
            const prefix = { debugger: 'dbgr', debuggee: 'dbge', default: 'dflt' }[role];
            answer = answer
                .replaceAll('@COMPUTER_NAME@', `${prefix}-${win}-${String(crypto.randomInt(10000)).padStart(4, '0')}`)
                .replaceAll('@DEBUGGER_IP@', debuggerIp);
            const staticBlock =
                ip === 'dhcp'
                    ? ''
                    : `\t{\n\t\ttry {\n\t\t\t$adapter = Get-NetAdapter | Where-Object { $_.Status -eq 'Up' } | Select-Object -First 1;\n\t\t\tif ($adapter) {\n\t\t\t\tNew-NetIPAddress -InterfaceIndex $adapter.InterfaceIndex -IPAddress '${ip}' -PrefixLength 24 -DefaultGateway '192.168.100.1' -ErrorAction SilentlyContinue;\n\t\t\t\tSet-DnsClientServerAddress -InterfaceIndex $adapter.InterfaceIndex -ServerAddresses '192.168.100.1' -ErrorAction SilentlyContinue;\n\t\t\t}\n\t\t} catch {}\n\t};`;
            answer = answer.replace('@STATIC_IP_CONFIG@', staticBlock);
            fs.writeFileSync(path.join(unattendDir, 'autounattend.xml'), answer);
            let installerDir;
            if (role !== 'default') {
                const zip = path.join(
                    this.env.NTPILOT_INSTALLERS_DIR || path.join(this.portalRoot, 'installers'),
                    `${role}-installer.zip`,
                );
                if (fs.existsSync(zip)) {
                    installerDir = path.join(vmDir, 'installer');
                    fs.mkdirSync(installerDir);
                    await this.run('unzip', ['-q', zip, '-d', installerDir]);
                }
            }
            this.save(machine);
            const launched = await this.start(id, { cdrom: iso, unattendDir, installerDir, vncDisplay });
            return { ...launched, output: `Created '${name}' (${id}).\n${launched.output}` };
        } catch (error) {
            try {
                this.remove(id);
            } catch (_) {}
            try {
                fs.rmSync(vmDir, { recursive: true, force: true });
            } catch (_) {}
            throw error;
        }
    }

    async clone(selector, newName) {
        validateName(newName);
        const source = this.find(selector);
        if ((await this.isRunning(source)).running)
            fail(`Source VM '${source.name}' must be stopped before cloning.`, 'VM_RUNNING', 409);
        if (this.machines().some(vm => vm.name === newName || vm.id === newName))
            fail(`VM name '${newName}' is already in use.`, 'VM_EXISTS', 409);
        if (!fs.existsSync(this.disk(source.id)))
            fail(`Source disk image not found: ${this.disk(source.id)}`, 'DISK_NOT_FOUND', 404);
        const id = crypto.randomUUID();
        const target = this.vmDir(id);
        fs.mkdirSync(target);
        try {
            for (const entry of fs.readdirSync(this.vmDir(source.id), { withFileTypes: true })) {
                if ([`${source.id}.qcow2`, 'monitor.sock', 'qmp.sock'].includes(entry.name)) continue;
                fs.cpSync(path.join(this.vmDir(source.id), entry.name), path.join(target, entry.name), {
                    recursive: true,
                    preserveTimestamps: true,
                });
            }
            fs.copyFileSync(this.disk(source.id), this.disk(id), fs.constants.COPYFILE_FICLONE);
            const clone = {
                ...source,
                id,
                name: newName,
                mac: macFor(id),
                services: structuredClone(source.services || {}),
            };
            this.save(clone);
            return { output: `Cloned '${source.name}' as '${newName}' (${id}).`, machine: clone };
        } catch (error) {
            try {
                this.remove(id);
            } catch (_) {}
            fs.rmSync(target, { recursive: true, force: true });
            throw error;
        }
    }

    async delete(selector) {
        const machine = this.find(selector);
        if ((await this.isRunning(machine)).running) {
            await this.stop(machine.id);
            if ((await this.isRunning(machine)).running)
                fail(`VM '${machine.name}' is still running and cannot be deleted.`, 'VM_RUNNING', 409);
        }
        fs.rmSync(this.vmDir(machine.id), { recursive: true, force: true });
        this.remove(machine.id);
        return { output: `Deleted '${machine.name}' (${machine.id}).`, machine };
    }
}

module.exports = {
    PortalDatabase,
    VmManager,
    machineDefaults,
    machineRecord,
    macFor,
    validateId,
    validateName,
    validateRole,
    validateIp,
    validateAudio,
    validateMac,
};
