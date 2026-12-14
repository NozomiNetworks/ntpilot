const express = require('express');
const https = require('https');
const crypto = require('crypto');
const { WebSocketServer } = require('ws');
const net = require('net');
const fs = require('fs');
const path = require('path');
const { execFile, execFileSync } = require('child_process');
const yaml = require('js-yaml');
const { VmManager, machineDefaults } = require('./lib/vm-manager');
const { deviceStats, leasesFile } = require('./lib/host-tools');
const { captureVncScreenshot, parseScreenshotOptions } = require('./lib/vnc-screenshot');

// Helper: Input validators to prevent command injections
function isValidVmName(name) {
    return typeof name === 'string' && /^[a-zA-Z0-9_-]+$/.test(name);
}

function isValidVmId(id) {
    return (
        typeof id === 'string' && /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(id)
    );
}

function isValidRole(role) {
    return typeof role === 'string' && /^[a-zA-Z0-9_-]+$/.test(role);
}

function isValidSnapshotName(name) {
    return typeof name === 'string' && name.length > 0 && name.length <= 128 && /^[a-zA-Z0-9_.-]+$/.test(name);
}

function isValidIso(iso) {
    return (
        typeof iso === 'string' &&
        /^[a-zA-Z0-9_.-]+\.iso$/i.test(iso) &&
        !iso.includes('..') &&
        !iso.includes('/') &&
        !iso.includes('\\')
    );
}

function isValidIpConfig(ip) {
    if (!ip) return true;
    if (typeof ip !== 'string') return false;
    if (/^dhcp$/i.test(ip)) return true;
    const parts = ip.split('.');
    if (parts.length !== 4) return false;
    return parts.every(p => /^\d{1,3}$/.test(p) && parseInt(p, 10) >= 0 && parseInt(p, 10) <= 255);
}

// IPv4 validation is deliberately numeric: it rejects values such as
// 01.2.3.4 and addresses that cannot be assigned to a host on the lab /24.
function parseIpv4(ip) {
    if (typeof ip !== 'string' || !/^\d{1,3}(?:\.\d{1,3}){3}$/.test(ip)) return null;
    const octets = ip.split('.').map(Number);
    if (octets.some(n => !Number.isInteger(n) || n < 0 || n > 255)) return null;
    return octets;
}

function isValidHostIpv4(ip) {
    const o = parseIpv4(ip);
    if (!o) return false;
    // The supported lab network is 192.168.100.0/24.  The same host-address
    // rules are useful for external debugger addresses too: reject only the
    // universally unusable .0/.255 and the configured gateway.
    if (o[3] === 0 || o[3] === 255) return false;
    if (ip === '192.168.100.1') return false;
    return true;
}

function normaliseIpConfig(value, { allowDhcp = true, hostOnly = false, labOnly = false } = {}) {
    if (typeof value !== 'string') throw Object.assign(new Error('IP address must be a string.'), { httpStatus: 400 });
    const ip = value.trim().toLowerCase();
    if (allowDhcp && ip === 'dhcp') return 'dhcp';
    if (!(hostOnly ? isValidHostIpv4(ip) : !!parseIpv4(ip))) {
        throw Object.assign(new Error('Invalid IPv4 address.'), { httpStatus: 400 });
    }
    if (labOnly && !ip.startsWith('192.168.100.')) {
        throw Object.assign(new Error('Static VM addresses must be in 192.168.100.0/24.'), { httpStatus: 400 });
    }
    return ip;
}

// ---------------------------------------------------------------------------
// Configuration.
//
// Every secret the portal uses lives in one file: the password callers present
// to the portal, and the passwords the portal presents to the guest services.
// It is created with the nozomi:nozomi defaults on first start, is never
// committed (config/ is gitignored), and is rewritten in place when the guest
// entries are changed through the UI, so the file is always the truth.
//
// Pass --config to select a different file; there is no environment-variable
// configuration path, so one file remains the unambiguous source of truth.
// ---------------------------------------------------------------------------
const PORTAL_ROOT = path.resolve(__dirname, '..');
const REPO_ROOT = path.resolve(process.env.NTPILOT_ROOT || path.join(PORTAL_ROOT, '..'));

function configArgument(argv) {
    let value = null;
    for (let i = 2; i < argv.length; i++) {
        if (argv[i] === '--config') {
            if (!argv[i + 1]) throw new Error('--config requires a file path');
            value = argv[++i];
        } else if (argv[i].startsWith('--config=')) {
            value = argv[i].slice('--config='.length);
            if (!value) throw new Error('--config requires a file path');
        } else {
            throw new Error(`unknown argument: ${argv[i]}`);
        }
    }
    return value;
}

let configFromArgument;
try {
    configFromArgument = configArgument(process.argv);
} catch (err) {
    console.error(`Usage: node server.js [--config <file>]\n${err.message}`);
    process.exit(2);
}
const PORTAL_CONFIG_FILE = path.resolve(configFromArgument || path.join(REPO_ROOT, 'config', 'portal.yaml'));
const CONFIG_BASE_DIR = path.dirname(PORTAL_CONFIG_FILE);

const CONFIG_DEFAULTS = {
    paths: {
        vms: path.join(REPO_ROOT, 'vms'),
        isos: path.join(REPO_ROOT, 'ISOs'),
    },
    portal: { address: '127.0.0.1', port: 8443, username: 'nozomi', password: 'nozomi' },
    machines: {},
};

const CONFIG_HEADER = `# VM manager configuration — NOT COMMITTED.
#
# 'paths' selects the VM and ISO directories.
# 'portal' controls the HTTPS listen address and port, and what callers must
# present to reach the portal itself.
# 'machines' is the authoritative VM metadata and per-machine service database.
#
# Edit and restart the portal to change them, or change the service entries
# from the portal UI, which rewrites this file. Defaults are nozomi:nozomi;
# change them.
#
# Relative paths under 'paths' are resolved from this file's directory.
`;

// Setting a portal password in the environment and having it quietly ignored
// would leave an operator believing they had changed it, so those two names are
// refused outright. The four names winexec-cli and windbg-cli also read are
// routinely exported in a working shell, so they only warn.
const LEGACY_CREDENTIAL_ENV = ['PORTAL_CONFIG', 'PORTAL_USER', 'PORTAL_PASS'];
const CLI_SHARED_ENV = ['WINEXEC_USER', 'WINEXEC_PASS', 'WINDBG_USER', 'WINDBG_PASS'];

for (const name of LEGACY_CREDENTIAL_ENV) {
    if (process.env[name] !== undefined) {
        console.error(
            `[config] ${name} is no longer read. Put it in ${PORTAL_CONFIG_FILE} ` +
                `(select another file with --config) so configuration lives in one place.`,
        );
        process.exit(1);
    }
}
for (const name of CLI_SHARED_ENV) {
    if (process.env[name] !== undefined) {
        console.warn(
            `[config] ${name} is set but the portal no longer reads it ` +
                `(it is winexec-cli/windbg-cli's variable). The portal uses ${PORTAL_CONFIG_FILE}.`,
        );
    }
}

// Resolve (and create) the credential file before anything serves a request:
// an operator should find the file on disk after a first start, and a broken
// one should be reported at startup rather than on the first authentication.
function initPortalConfig() {
    const config = portalConfig();
    configStrict = false;
    return config;
}

function mergeConfig(loaded) {
    const src = loaded && typeof loaded === 'object' ? loaded : {};
    const portal = src.portal && typeof src.portal === 'object' ? src.portal : {};
    const portalAddress = portal.address === undefined ? CONFIG_DEFAULTS.portal.address : portal.address;
    if (typeof portalAddress !== 'string' || net.isIP(portalAddress.trim()) === 0) {
        throw new Error('portal.address must be a valid IPv4 or IPv6 address');
    }
    const portalPort = portal.port === undefined ? CONFIG_DEFAULTS.portal.port : portal.port;
    if (!Number.isInteger(portalPort) || portalPort < 1 || portalPort > 65535) {
        throw new Error('portal.port must be an integer between 1 and 65535');
    }
    if (Object.hasOwn(src, 'services')) {
        throw new Error("top-level 'services' is no longer supported; put service settings under each machine");
    }
    const paths = src.paths && typeof src.paths === 'object' ? src.paths : {};
    const configuredPath = (name, value, fallback) => {
        if (value === undefined) return fallback;
        if (typeof value !== 'string' || !value.trim()) {
            throw new Error(`paths.${name} must be a non-empty string`);
        }
        return path.resolve(CONFIG_BASE_DIR, value);
    };
    const service = (machineId, name, source) => {
        const got = source[name];
        const field = `machines.${machineId}.services.${name}`;
        if (!got || typeof got !== 'object') throw new Error(`${field} is required`);
        if (typeof got.username !== 'string' || !got.username)
            throw new Error(`${field}.username must be a non-empty string`);
        if (typeof got.password !== 'string') throw new Error(`${field}.password must be a string`);
        if (!Number.isInteger(got.port) || got.port < 1 || got.port > 65535)
            throw new Error(`${field}.port must be between 1 and 65535`);
        const out = { username: got.username, password: got.password, port: got.port };
        if (name === 'windbgremote') {
            if (!Number.isInteger(got.timeout_ms) || got.timeout_ms < 1000 || got.timeout_ms > 600000) {
                throw new Error(`${field}.timeout_ms must be between 1000 and 600000`);
            }
            out.timeout_ms = got.timeout_ms;
        }
        return out;
    };
    const machines = {};
    const loadedMachines = src.machines && typeof src.machines === 'object' ? src.machines : {};
    for (const [id, record] of Object.entries(loadedMachines)) {
        if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i.test(id)) {
            throw new Error(`machines.${id} must be keyed by a VM UUID`);
        }
        const machine = record && typeof record === 'object' ? record : {};
        const machineServices = machine.services && typeof machine.services === 'object' ? machine.services : {};
        const defaults = machineDefaults(id, machine);
        machines[id] = {
            name: defaults.name,
            role: defaults.role,
            ip: defaults.ip,
            debugger_ip: defaults.debuggerIp,
            audio_device: defaults.audioDevice,
            mac: defaults.mac,
            ram_mb: defaults.ramMb,
            vcpus: defaults.vcpus,
            services:
                defaults.role === 'debugger' || defaults.role === 'debuggee'
                    ? {
                          watchdog: service(id, 'watchdog', machineServices),
                          winexecutor: service(id, 'winexecutor', machineServices),
                          ...(defaults.role === 'debugger'
                              ? { windbgremote: service(id, 'windbgremote', machineServices) }
                              : {}),
                      }
                    : {},
        };
    }
    return {
        paths: {
            vms: configuredPath('vms', paths.vms, CONFIG_DEFAULTS.paths.vms),
            isos: configuredPath('isos', paths.isos, CONFIG_DEFAULTS.paths.isos),
        },
        portal: {
            address: portalAddress.trim(),
            port: portalPort,
            username:
                typeof portal.username === 'string' && portal.username
                    ? portal.username
                    : CONFIG_DEFAULTS.portal.username,
            password:
                typeof portal.password === 'string' && portal.password
                    ? portal.password
                    : CONFIG_DEFAULTS.portal.password,
        },
        machines,
    };
}

function writePortalConfig(cfg) {
    fs.mkdirSync(path.dirname(PORTAL_CONFIG_FILE), { recursive: true });
    const tmp = `${PORTAL_CONFIG_FILE}.tmp-${process.pid}-${crypto.randomBytes(6).toString('hex')}`;
    try {
        fs.writeFileSync(tmp, CONFIG_HEADER + '\n' + yaml.dump(cfg, { indent: 2, noRefs: true }), { mode: 0o660 });
        fs.renameSync(tmp, PORTAL_CONFIG_FILE);
        fs.chmodSync(PORTAL_CONFIG_FILE, 0o660);
    } finally {
        try {
            fs.unlinkSync(tmp);
        } catch (error) {
            if (error.code !== 'ENOENT') throw error;
        }
    }
    configCache = { mtimeMs: -1, value: null };
}

// Cached by mtime: checkAuth runs on every request, but an edit to the file
// still takes effect without a restart.
let configCache = { mtimeMs: -1, value: null };
// Strict until the first successful load: see unusableConfig below.
let configStrict = true;

function portalConfig() {
    let stat = null;
    try {
        stat = fs.statSync(PORTAL_CONFIG_FILE);
    } catch (e) {
        const seeded = mergeConfig(null);
        try {
            writePortalConfig(seeded);
            console.log(`[config] created ${PORTAL_CONFIG_FILE}`);
        } catch (writeErr) {
            console.error(`[config] could not create ${PORTAL_CONFIG_FILE}: ${writeErr.message}`);
        }
        configCache = { mtimeMs: -1, value: seeded };
        return seeded;
    }
    if (configCache.value && configCache.mtimeMs === stat.mtimeMs) return configCache.value;

    let raw = null;
    try {
        raw = fs.readFileSync(PORTAL_CONFIG_FILE, 'utf8');
    } catch (e) {
        // Distinguished from a parse failure on purpose: a credential file the
        // portal cannot open is nearly always an ownership mistake, and saying
        // "invalid YAML" sends the reader looking in the wrong place.
        return unusableConfig(`cannot be read (${e.message})`, stat.mtimeMs);
    }
    let parsed = null;
    try {
        parsed = yaml.load(raw);
    } catch (e) {
        return unusableConfig(`is not valid YAML (${e.message})`, stat.mtimeMs);
    }
    let merged;
    try {
        merged = mergeConfig(parsed);
    } catch (e) {
        return unusableConfig(`is invalid (${e.message})`, stat.mtimeMs);
    }
    configCache = { mtimeMs: stat.mtimeMs, value: merged };
    return merged;
}

// A credential file that exists but cannot be used must never quietly degrade
// to the defaults: that leaves the portal reachable with nozomi:nozomi while
// the operator believes their own password is in force. At startup that is
// fatal. Once running, a bad edit keeps the last good configuration instead, so
// a typo cannot take a live portal down.
function unusableConfig(what, mtimeMs) {
    const message = `[config] ${PORTAL_CONFIG_FILE} ${what}`;
    if (configStrict || !configCache.value) {
        console.error(`${message}; refusing to run with default credentials`);
        process.exit(1);
    }
    console.error(`${message}; keeping the last good configuration`);
    configCache = { mtimeMs, value: configCache.value };
    return configCache.value;
}

const STARTUP_CONFIG = initPortalConfig();

const CERTS_DIR = path.resolve(process.env.PORTAL_CERTS_DIR || path.join(__dirname, 'certs'));
const TLS_KEY_FILE = path.join(CERTS_DIR, 'server.key');
const TLS_CERT_FILE = path.join(CERTS_DIR, 'server.crt');

function ensureTlsCert() {
    if (!fs.existsSync(TLS_KEY_FILE) || !fs.existsSync(TLS_CERT_FILE)) {
        fs.mkdirSync(CERTS_DIR, { recursive: true });
        execFileSync(
            'openssl',
            [
                'req',
                '-x509',
                '-newkey',
                'rsa:2048',
                '-sha256',
                '-nodes',
                '-days',
                '3650',
                '-subj',
                '/CN=vnc-portal',
                '-addext',
                'subjectAltName=DNS:localhost,IP:127.0.0.1',
                '-keyout',
                TLS_KEY_FILE,
                '-out',
                TLS_CERT_FILE,
            ],
            { stdio: ['ignore', 'ignore', 'pipe'] },
        );
        fs.chmodSync(TLS_KEY_FILE, 0o600);
        console.log(`[TLS] Generated self-signed certificate in ${CERTS_DIR}`);
    }
    return { key: fs.readFileSync(TLS_KEY_FILE), cert: fs.readFileSync(TLS_CERT_FILE) };
}

// Browsers attach cached Basic credentials to cross-site requests too, so a
// page on another site, or another app on localhost, could drive the portal
// through the user's browser. A request is cross-site when the browser says
// so in Sec-Fetch-Site, or its Origin names another host:port than Host. Both
// come from the browser's address bar, so any hostname or SSH-forwarded local
// port still matches. Clients that send neither header (the MCP, the CLIs,
// curl) are not browsers and are not affected.
function crossSite(req) {
    const site = req.headers['sec-fetch-site'];
    if (site && site !== 'same-origin' && site !== 'none') return true;
    const origin = req.headers.origin;
    if (origin === undefined) return false;
    try {
        return new URL(origin).host.toLowerCase() !== String(req.headers.host || '').toLowerCase();
    } catch (_) {
        return true; // "null" or malformed
    }
}

// Timing-safe check of a Basic Authorization header against the portal creds.
function checkAuth(header) {
    if (typeof header !== 'string' || !header.startsWith('Basic ')) return false;
    let given;
    try {
        given = Buffer.from(header.slice(6), 'base64');
    } catch (e) {
        return false;
    }
    const creds = portalConfig().portal;
    const expected = Buffer.from(`${creds.username}:${creds.password}`);
    return given.length === expected.length && crypto.timingSafeEqual(given, expected);
}

const app = express();
const server = https.createServer(ensureTlsCert(), app);

// PORT remains a backwards-compatible runtime override for development and
// test harnesses. Normal deployments should keep the listener configuration
// in portal.yaml with the rest of the portal settings.
const LISTEN_ADDRESS = STARTUP_CONFIG.portal.address;
const PORT = process.env.PORT === undefined ? STARTUP_CONFIG.portal.port : Number(process.env.PORT);
if (!Number.isInteger(PORT) || PORT < 1 || PORT > 65535) {
    console.error('[config] PORT must be an integer between 1 and 65535');
    process.exit(1);
}
const ROOT_DIR = REPO_ROOT;
const VMS_DIR = STARTUP_CONFIG.paths.vms;
const ISOS_DIR = STARTUP_CONFIG.paths.isos;
const LEASES_FILE = leasesFile();
const vmManager = new VmManager({ readConfig: portalConfig, writeConfig: writePortalConfig, repoRoot: REPO_ROOT });

// Guest-service ports and credentials belong to individual machines. The
// watchdog applies changes inside its own guest before the same values are
// committed to that machine's portal.yaml record.

function machineConfigID(vm) {
    return vm && (vm.id || vm.name);
}

function loadMachineServiceSettings(vm, service) {
    const cfg = portalConfig();
    const id = machineConfigID(vm);
    const machine = id && cfg.machines && cfg.machines[id];
    const settings = machine && machine.services && machine.services[service];
    if (!settings) throw new Error(`Machine '${vm.name}' has no ${service} settings.`);
    return {
        user: settings.username,
        pass: settings.password,
        port: settings.port,
        ...(settings.timeout_ms !== undefined ? { timeoutMs: settings.timeout_ms } : {}),
    };
}

function saveMachineServiceSettings(vm, updates) {
    const id = machineConfigID(vm);
    if (!id || !isValidVmId(id)) throw new Error('A stable VM UUID is required for per-machine service settings.');
    const cfg = portalConfig();
    if (!cfg.machines) cfg.machines = {};
    if (!cfg.machines[id]) cfg.machines[id] = { services: {} };
    if (!cfg.machines[id].services) cfg.machines[id].services = {};
    for (const [service, settings] of Object.entries(updates)) {
        cfg.machines[id].services[service] = { ...settings };
    }
    writePortalConfig(cfg);
}

// Reads stay open to cross-site navigation (a link to the portal from another
// page); anything that can change state must come from the portal's own page.
app.use((req, res, next) => {
    if (['GET', 'HEAD'].includes(req.method) || !crossSite(req)) return next();
    res.status(403).json({ success: false, error: 'Cross-site request refused.' });
});
app.use((req, res, next) => {
    if (checkAuth(req.headers.authorization)) return next();
    res.set('WWW-Authenticate', 'Basic realm="vnc-portal"');
    res.status(401).send('Authentication required.');
});
// Uploads carry the file as base64 inside the JSON body, so the default 100kb
// limit is far too small; allow large payloads for the file-manager endpoints.
app.use(express.json({ limit: '256mb' }));
app.use(express.static(path.join(__dirname, 'public')));
app.use('/novnc', express.static(path.join(__dirname, 'node_modules/@novnc/novnc')));

// Helper: Parse DHCP leases
function getLeases() {
    const leases = {};
    try {
        if (fs.existsSync(LEASES_FILE)) {
            const content = fs.readFileSync(LEASES_FILE, 'utf8');
            content.split('\n').forEach(line => {
                const parts = line.trim().split(/\s+/);
                if (parts.length >= 3) {
                    const mac = parts[1].toLowerCase();
                    const ip = parts[2];
                    leases[mac] = ip;
                }
            });
        }
    } catch (e) {}
    return leases;
}

async function getVMs() {
    return vmManager.inventory();
}

// Building the inventory costs one `ps` scan plus a monitor probe per stopped
// VM. The work runs asynchronously so it never blocks the single event loop
// the VNC WebSocket proxy also runs on, and a short TTL keeps repeated
// dashboard polls from repeating it.
//
// Inventory usually changes on lifecycle actions, so a short TTL collapses
// bursts while every lifecycle handler invalidates it explicitly. The TTL also
// catches guest shutdowns, crashes, and vm-manager calls made outside the UI.
const VM_INVENTORY_TTL_MS = parseInt(process.env.VM_INVENTORY_TTL_MS || '1000', 10);
let vmInventoryCache = { at: 0, vms: [] };
let vmInventoryInflight = null;
let vmInventoryGeneration = 0;

// Mark the snapshot stale and advance the generation so a build that started
// before this lifecycle action cannot publish pre-action state afterward.
function invalidateVMInventory() {
    vmInventoryGeneration++;
    vmInventoryCache = { at: 0, vms: vmInventoryCache.vms };
}

// Rebuild the snapshot, sharing one build between concurrent callers. If a
// lifecycle action invalidates the inventory while the build is running, its
// result predates that action and must never become the new authoritative
// snapshot. Retry in that case; every caller awaiting the old build follows
// the retry and observes post-action state.
function refreshVMInventory() {
    if (!vmInventoryInflight) {
        const generation = vmInventoryGeneration;
        vmInventoryInflight = getVMs().then(
            vms => {
                vmInventoryInflight = null;
                if (generation !== vmInventoryGeneration) {
                    return refreshVMInventory();
                }
                vmInventoryCache = { at: Date.now(), vms };
                return vms;
            },
            err => {
                vmInventoryInflight = null;
                throw err;
            },
        );
    }
    return vmInventoryInflight;
}

// Await a rebuild when the snapshot is stale. For callers that must not read
// their own write back stale (the VM list right after a start/stop) or must not
// act on a stale allowlist (the VNC WebSocket). Awaiting costs no event-loop
// time, so this is cheap for everyone else on the server.
function ensureVMInventory({ force = false } = {}) {
    const fresh = vmInventoryCache.at && Date.now() - vmInventoryCache.at < VM_INVENTORY_TTL_MS;
    if (!force && fresh) return Promise.resolve(vmInventoryCache.vms);
    return refreshVMInventory();
}

// Machine configuration is stored only in portal.yaml. UUID directories hold
// runtime assets (disk, sockets and installation payloads), never metadata.
const VM_MUTATION_LOCKS = new Map();

function machineValues(name) {
    const machine = vmManager.find(name);
    return {
        VM_ID: machine.id,
        MACHINE_NAME: machine.name,
        ROLE: machine.role,
        IP_ADDR: machine.ip,
        DEBUGGER_IP: machine.debuggerIp,
        AUDIO_DEVICE: machine.audioDevice,
        MAC_ADDR: machine.mac,
        RAM_MB: String(machine.ramMb),
        VCPUS: String(machine.vcpus),
    };
}

function updateMachineValues(name, updates) {
    const fields = {
        MACHINE_NAME: 'name',
        ROLE: 'role',
        IP_ADDR: 'ip',
        DEBUGGER_IP: 'debuggerIp',
        AUDIO_DEVICE: 'audioDevice',
        MAC_ADDR: 'mac',
        RAM_MB: 'ramMb',
        VCPUS: 'vcpus',
    };
    const mapped = {};
    for (const [key, value] of Object.entries(updates)) {
        if (!fields[key]) continue;
        mapped[fields[key]] = ['RAM_MB', 'VCPUS'].includes(key) ? Number(value) : value;
    }
    return vmManager.update(name, mapped);
}

function effectiveVmConfig(name, values = machineValues(name)) {
    return {
        name: values.MACHINE_NAME || name,
        ip: String(values.IP_ADDR || 'dhcp').toLowerCase(),
        debuggerIp: values.DEBUGGER_IP || '192.168.100.100',
        audioDevice: values.AUDIO_DEVICE || 'none',
    };
}

function enqueueVmMutation(name, operation) {
    const previous = VM_MUTATION_LOCKS.get(name) || Promise.resolve();
    const current = previous.catch(() => {}).then(operation);
    let tracked;
    tracked = current.finally(() => {
        if (VM_MUTATION_LOCKS.get(name) === tracked) VM_MUTATION_LOCKS.delete(name);
    });
    // The caller observes the original promise so route errors can map to an
    // HTTP response.  Consume the bookkeeping promise's mirrored rejection to
    // avoid Node treating it as an unhandled rejection.
    tracked.catch(() => {});
    VM_MUTATION_LOCKS.set(name, tracked);
    return current;
}

function runningFromInventory(name, vms) {
    const vm = (vms || []).find(v => v.name === name);
    return vm && vm.status === 'RUNNING' ? vm : null;
}

function apiErrorStatus(error, fallback = 500) {
    if (error && error.httpStatus) return error.httpStatus;
    if (
        error &&
        [
            'GUEST_UNREACHABLE',
            'AUTH_FAILED',
            'RUN_FAILED',
            'POLL_FAILED',
            'GUEST_OPERATION_FAILED',
            'GUEST_VERIFICATION_FAILED',
            'EMPTY_OUTPUT',
            'BAD_OUTPUT',
        ].includes(error.code)
    )
        return 502;
    if (error && error.code === 'MIGRATION_UNCERTAIN') return 504;
    return fallback;
}

// API Endpoints
app.get('/api/vms', async (req, res) => {
    try {
        const vms = await ensureVMInventory();
        res.json({ success: true, vms });
    } catch (err) {
        res.status(500).json({ success: false, error: err.message });
    }
});

app.post('/api/vms/:name/clone', async (req, res) => {
    const newName = typeof req.body?.name === 'string' ? req.body.name.trim() : '';
    if (!isValidVmName(newName)) {
        return res.status(400).json({
            success: false,
            error: 'New VM name must contain only letters, numbers, hyphens, and underscores.',
        });
    }
    try {
        const source = vmManager.find(req.params.name);
        const result = await enqueueVmMutation(source.id, () => vmManager.clone(source.id, newName));
        invalidateVMInventory();
        return res.json({
            success: true,
            vm: { id: result.machine.id, name: result.machine.name },
            message: result.output,
        });
    } catch (error) {
        return res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.delete('/api/vms/:name', async (req, res) => {
    try {
        const machine = vmManager.find(req.params.name);
        const result = await enqueueVmMutation(machine.id, () => vmManager.delete(machine.id));
        invalidateVMInventory();
        return res.json({ success: true, message: result.output });
    } catch (error) {
        invalidateVMInventory();
        return res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.post('/api/vms/:name/start', async (req, res) => {
    const vmName = req.params.name;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    try {
        const result = await vmManager.start(vmName);
        invalidateVMInventory();
        res.json({ success: true, message: `VM ${vmName} started successfully`, output: result.output });
    } catch (error) {
        invalidateVMInventory();
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.post('/api/vms/:name/stop', async (req, res) => {
    const vmName = req.params.name;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    try {
        const result = await vmManager.stop(vmName);
        invalidateVMInventory();
        res.json({ success: true, message: `VM ${vmName} stopped successfully`, output: result.output });
    } catch (error) {
        invalidateVMInventory();
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.post('/api/vms/:name/reset', async (req, res) => {
    const vmName = req.params.name;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    try {
        const result = await vmManager.reset(vmName);
        invalidateVMInventory();
        res.json({ success: true, message: `VM ${vmName} reset successfully`, output: result.output });
    } catch (error) {
        invalidateVMInventory();
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

// Return a VM by its stable directory identity, accepting the display name as
// a compatibility alias.  A rename changes MACHINE_NAME only; paths and disk
// basenames remain stable so snapshots, MAC addresses and external references
// are not silently invalidated.
async function findConfiguredVm(identity) {
    if (!isValidVmName(identity)) throw Object.assign(new Error('Invalid VM name format.'), { httpStatus: 400 });
    const vms = await ensureVMInventory();
    const match = vms.find(vm => vm.id === identity || vm.name === identity);
    if (!match) {
        // Inventory may contain a legacy config with an invalid display name;
        // the stable directory name is still safe to resolve directly.
        try {
            const cfg = machineValues(identity);
            return {
                id: identity,
                name: cfg.MACHINE_NAME || identity,
                role: cfg.ROLE || 'default',
                status: 'STOPPED',
                ip: cfg.IP_ADDR,
                mac: cfg.MAC_ADDR,
            };
        } catch (e) {
            throw Object.assign(new Error(`VM '${identity}' not found.`), { httpStatus: 404 });
        }
    }
    return match;
}

function configResponse(name, values, effects = {}) {
    return {
        success: effects.success !== undefined ? effects.success : true,
        config: effectiveVmConfig(name, values),
        restartRequired: !!effects.restartRequired,
        debuggerRebootRequired: !!effects.debuggerRebootRequired,
        ...(effects.outcome ? { outcome: effects.outcome } : {}),
        ...(effects.oldIp ? { oldIp: effects.oldIp } : {}),
        ...(effects.requestedIp ? { requestedIp: effects.requestedIp } : {}),
        ...(effects.recovery ? { recovery: effects.recovery } : {}),
    };
}

function vmByIdentity(vms, identity) {
    return vms.find(vm => vm.id === identity || vm.name === identity) || null;
}

function vmAddressForConfig(vm, values, leases = getLeases()) {
    const ip = String(values.IP_ADDR || vm.ip || '').toLowerCase();
    return ip === 'dhcp' ? leases[(values.MAC_ADDR || vm.mac || '').toLowerCase()] || vm.ip || null : ip;
}

function explicitWinexecEndpoint(vm, address) {
    if (!address) throw Object.assign(new Error(`IP for '${vm.name || vm.id}' is not known yet.`), { httpStatus: 409 });
    const settings = loadMachineServiceSettings(vm, 'winexecutor');
    return { host: address, port: settings.port, user: settings.user, pass: settings.pass, vm };
}

async function winexecHealthAt(vm, address, timeoutMs = 2500) {
    try {
        const response = await winexecCall(
            explicitWinexecEndpoint(vm, address),
            'GET',
            '/health',
            undefined,
            timeoutMs,
        );
        // A 401 proves a listener exists, but mutation preflight must prove
        // that the configured portal credentials can actually perform the
        // guest operation.
        return response.statusCode >= 200 && response.statusCode < 300 && !!(response.body && response.body.ok);
    } catch (e) {
        return false;
    }
}

function buildNetworkMigrationScript(target, mac = '') {
    const ip = target === 'dhcp' ? '' : psSingleQuote(target);
    const macFilter = mac
        ? `$physical = @(Get-NetAdapter | Where-Object { $_.Status -eq 'Up' -and $_.HardwareInterface })\n$adapter = $physical | Where-Object { (($_.MacAddress -replace '-', ':').ToLower() -eq '${psSingleQuote(mac.toLowerCase())}') } | Select-Object -First 1\nif (-not $adapter -and $physical.Count -eq 1) { $adapter = $physical[0] }`
        : `$physical = @(Get-NetAdapter | Where-Object { $_.Status -eq 'Up' -and $_.HardwareInterface })\n$adapter = if ($physical.Count -eq 1) { $physical[0] } else { $null }`;
    if (target === 'dhcp') {
        return `$ErrorActionPreference='Stop'
${macFilter.trim()}
if (-not $adapter) { throw 'No unambiguous active physical adapter found.' }
Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 | Where-Object { $_.PrefixOrigin -ne 'WellKnown' -and $_.IPAddress -notlike '169.254.*' } | Remove-NetIPAddress -Confirm:$false -ErrorAction SilentlyContinue
Get-NetRoute -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.DestinationPrefix -eq '0.0.0.0/0' } | Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue
Set-NetIPInterface -InterfaceIndex $adapter.ifIndex -Dhcp Enabled
Set-DnsClientServerAddress -InterfaceIndex $adapter.ifIndex -ResetServerAddresses
Start-Sleep -Seconds 2`;
    }
    return `$ErrorActionPreference='Stop'
${macFilter.trim()}
if (-not $adapter) { throw 'No unambiguous active physical adapter found.' }
Get-NetIPAddress -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 | Where-Object { $_.PrefixOrigin -ne 'WellKnown' -and $_.IPAddress -notlike '169.254.*' } | Remove-NetIPAddress -Confirm:$false -ErrorAction SilentlyContinue
Get-NetRoute -InterfaceIndex $adapter.ifIndex -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.DestinationPrefix -eq '0.0.0.0/0' } | Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue
Set-NetIPInterface -InterfaceIndex $adapter.ifIndex -Dhcp Disabled
New-NetIPAddress -InterfaceIndex $adapter.ifIndex -IPAddress '${ip}' -PrefixLength 24 -DefaultGateway '192.168.100.1'
Set-DnsClientServerAddress -InterfaceIndex $adapter.ifIndex -ServerAddresses '192.168.100.1'`;
}

async function submitNetworkMigration(vm, oldAddress, target) {
    const ep = explicitWinexecEndpoint(vm, oldAddress);
    // The delay lets /process/run send its accepted response before Windows
    // tears down the adapter and the WinExecutor connection.
    const script = `Start-Sleep -Milliseconds 750\n${buildNetworkMigrationScript(target, vm.mac || '')}`;
    return winexecStartPowerShell(ep, script);
}

async function waitForDhcpAddress(vm, timeoutMs) {
    const mac = String(vm.mac || '').toLowerCase();
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
        const ip = getLeases()[mac];
        if (ip && isValidHostIpv4(ip) && (await winexecHealthAt(vm, ip, 1800))) return ip;
        await new Promise(resolve => setTimeout(resolve, 250));
    }
    return null;
}

async function verifyNetworkMigration(vm, target, timeoutMs = 15000) {
    if (target === 'dhcp') return waitForDhcpAddress(vm, timeoutMs);
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
        if (await winexecHealthAt(vm, target, 1800)) return target;
        await new Promise(resolve => setTimeout(resolve, 250));
    }
    return null;
}

async function applyDebuggerIp(vm, values, target) {
    const current = vmAddressForConfig(vm, values);
    if (!current)
        throw Object.assign(new Error(`IP for '${vm.name || vm.id}' is not known yet.`), { code: 'GUEST_UNREACHABLE' });
    if (!(await winexecHealthAt(vm, current)))
        throw Object.assign(new Error(`WinExecutor on '${vm.name || vm.id}' is unavailable.`), {
            code: 'GUEST_UNREACHABLE',
        });
    const ep = explicitWinexecEndpoint(vm, current);
    const readBack = () => readGuestDebuggerIp(ep, 30000);
    try {
        const result = await winexecRunCommand(
            ep,
            ['bcdedit.exe', '/dbgsettings', 'net', `hostip:${target}`, 'port:50000', 'key:1.2.3.4'],
            45000,
        );
        if (result.state !== 'exited' || Number(result.exit_code) !== 0)
            throw Object.assign(new Error('bcdedit failed.'), { code: 'GUEST_OPERATION_FAILED' });
    } catch (error) {
        if (error.code !== 'TIMEOUT') throw error;
        try {
            if ((await readBack()) === target) return;
        } catch (_) {}
        throw Object.assign(
            new Error('Debugger host change timed out; check bcdedit /dbgsettings in the guest before retrying.'),
            { code: 'MIGRATION_UNCERTAIN' },
        );
    }
    let actual;
    try {
        actual = await readBack();
    } catch (error) {
        throw Object.assign(new Error('Debugger host change finished, but its guest setting could not be verified.'), {
            code: 'MIGRATION_UNCERTAIN',
        });
    }
    if (actual !== target) {
        throw Object.assign(new Error('Guest debugger IP verification failed.'), { code: 'GUEST_VERIFICATION_FAILED' });
    }
}

async function readGuestDebuggerIp(ep, timeoutMs = 8000) {
    const result = await winexecRunCommand(ep, ['bcdedit.exe', '/dbgsettings'], timeoutMs);
    if (result.state !== 'exited' || Number(result.exit_code) !== 0)
        throw Object.assign(new Error('Could not read guest debugger settings.'), {
            code: 'GUEST_VERIFICATION_FAILED',
        });
    // BCDEdit formats this as aligned columns, sometimes with ':' or '='.
    return String(result.stdout || '').match(/hostip\s*(?::|=)?\s*([\d.]+)/i)?.[1] || null;
}

function configuredAddressCollision(target, identity, vms) {
    if (target === 'dhcp') return false;
    const leases = getLeases();
    const own = vms.find(vm => vm.id === identity || vm.name === identity);
    const ownMac = String((own && own.mac) || '').toLowerCase();
    if (Object.entries(leases).some(([mac, ip]) => mac !== ownMac && ip === target)) return true;
    return vms.some(vm => {
        if (vm.id === identity || vm.name === identity) return false;
        const ip = (vm.ip || '').toLowerCase();
        if (ip === target.toLowerCase()) return true;
        const cfg = (() => {
            try {
                return machineValues(vm.id || vm.name);
            } catch (e) {
                return {};
            }
        })();
        return (
            String(cfg.IP_ADDR || '').toLowerCase() === target.toLowerCase() ||
            leases[String(cfg.MAC_ADDR || vm.mac || '').toLowerCase()] === target
        );
    });
}

app.get('/api/vms/:name/config', async (req, res) => {
    try {
        const vm = await findConfiguredVm(req.params.name);
        const values = machineValues(vm.id || req.params.name);
        const result = configResponse(vm.id || req.params.name, values);
        result.config.id = vm.id || req.params.name;
        if (
            req.query.verifyGuest === '1' &&
            (vm.role === 'debuggee' || vm.role === 'debugee') &&
            vm.status === 'RUNNING'
        ) {
            try {
                const address = vmAddressForConfig(vm, values);
                result.guestDebuggerIp = await readGuestDebuggerIp(explicitWinexecEndpoint(vm, address));
            } catch (_) {
                result.guestDebuggerIp = null;
            }
        }
        return res.json(result);
    } catch (e) {
        return res.status(apiErrorStatus(e, 404)).json({ success: false, error: e.message });
    }
});

app.patch('/api/vms/:name/config', async (req, res) => {
    const identity = req.params.name;
    if (!isValidVmName(identity)) return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    const body = req.body || {};
    if (body.forceDebuggerIp !== undefined && (body.forceDebuggerIp !== true || body.debuggerIp === undefined))
        return res.status(400).json({ success: false, error: 'forceDebuggerIp requires debuggerIp and must be true.' });
    try {
        const vm = await findConfiguredVm(identity);
        return await enqueueVmMutation(vm.id || identity, async () => {
            let values = machineValues(vm.id || identity);
            const before = effectiveVmConfig(vm.id || identity, values);
            const vms = await ensureVMInventory({ force: true });
            const live = vmByIdentity(vms, identity) || vm;
            const running = live.status === 'RUNNING';
            if (body.name !== undefined) {
                if (!isValidVmName(body.name))
                    throw Object.assign(new Error('Invalid VM name format.'), { httpStatus: 400 });
                if (body.name !== before.name) {
                    if (
                        vms.some(
                            item =>
                                item.id !== (live.id || identity) && (item.name === body.name || item.id === body.name),
                        )
                    ) {
                        throw Object.assign(new Error(`VM name '${body.name}' is already in use.`), {
                            httpStatus: 409,
                        });
                    }
                    if (running)
                        throw Object.assign(new Error('VM must be stopped before it can be renamed.'), {
                            httpStatus: 409,
                        });
                }
            }
            const nextIp =
                body.ip === undefined
                    ? before.ip
                    : normaliseIpConfig(body.ip, { allowDhcp: true, hostOnly: true, labOnly: true });
            const nextDbg =
                body.debuggerIp === undefined
                    ? before.debuggerIp
                    : normaliseIpConfig(body.debuggerIp, { allowDhcp: false, hostOnly: true });
            const nextAudio =
                body.audioDevice === undefined ? before.audioDevice : String(body.audioDevice).toLowerCase();
            if (!['none', 'intel-hda'].includes(nextAudio))
                throw Object.assign(new Error('audioDevice must be none or intel-hda.'), { httpStatus: 400 });
            if (configuredAddressCollision(nextIp, live.id || identity, vms))
                throw Object.assign(new Error(`IP address '${nextIp}' is already in use.`), { httpStatus: 409 });

            const effects = { restartRequired: running && nextAudio !== before.audioDevice };
            const isDebuggee = live.role === 'debuggee' || live.role === 'debugee';
            if (body.debuggerIp !== undefined && !isDebuggee)
                throw Object.assign(new Error('Only debuggee VMs accept debuggerIp.'), { httpStatus: 400 });
            if (body.ip !== undefined && nextIp !== before.ip) {
                if (!running)
                    throw Object.assign(new Error('VM must be running for a guest IP change.'), { httpStatus: 409 });
                const oldAddress = vmAddressForConfig(live, values);
                if (!oldAddress || !(await winexecHealthAt(live, oldAddress)))
                    throw Object.assign(new Error('WinExecutor is unavailable at the current VM address.'), {
                        code: 'GUEST_UNREACHABLE',
                    });
                await submitNetworkMigration(live, oldAddress, nextIp);
                const confirmed = await verifyNetworkMigration(live, nextIp, 15000);
                if (!confirmed) {
                    invalidateVMInventory();
                    return res.status(504).json(
                        configResponse(live.id || identity, values, {
                            success: false,
                            outcome: 'uncertain',
                            oldIp: oldAddress,
                            requestedIp: nextIp,
                            recovery: 'Use the VM VNC console to inspect or repair its Windows network configuration.',
                        }),
                    );
                }
                values.IP_ADDR = nextIp === 'dhcp' ? 'dhcp' : nextIp;
            }
            if (body.debuggerIp !== undefined && (nextDbg !== before.debuggerIp || body.forceDebuggerIp === true)) {
                if (!running)
                    throw Object.assign(new Error('VM must be running for a debugger IP change.'), { httpStatus: 409 });
                await applyDebuggerIp(live, values, nextDbg);
                values.DEBUGGER_IP = nextDbg;
                effects.debuggerRebootRequired = true;
            }
            if (body.name !== undefined && body.name !== before.name) values.MACHINE_NAME = body.name;
            values.AUDIO_DEVICE = nextAudio;
            const updates = {};
            for (const key of ['MACHINE_NAME', 'IP_ADDR', 'DEBUGGER_IP', 'AUDIO_DEVICE']) {
                if (values[key] !== machineValues(live.id || identity)[key]) updates[key] = values[key];
            }
            if (Object.keys(updates).length) updateMachineValues(live.id || identity, updates);
            invalidateVMInventory();
            const result = configResponse(live.id || identity, values, effects);
            result.config.id = live.id || identity;
            result.config.name = values.MACHINE_NAME || live.name || identity;
            return res.json(result);
        });
    } catch (e) {
        return res.status(apiErrorStatus(e)).json({
            success: false,
            error: e.message,
            ...(e.code === 'MIGRATION_UNCERTAIN' ? { outcome: 'uncertain' } : {}),
        });
    }
});

// ---------------------------------------------------------------------------
// Debugger console: proxy to the windbgremote REST API on a debugger VM.
// windbgremote listens on HTTPS :5006 with a self-signed cert and Basic auth,
// and can be offline or mid-attach, so every call is wrapped defensively.
// ---------------------------------------------------------------------------

// Resolve the windbgremote endpoint for a debugger VM: always the machine's own
// IP, with the configured port and credentials. Throws with .httpStatus when
// the VM is invalid or its IP is not known yet.
async function resolveDebuggerEndpoint(name) {
    if (!isValidVmName(name)) {
        throw Object.assign(new Error('Invalid VM name format.'), { httpStatus: 400 });
    }
    const vm = (await ensureVMInventory()).find(v => v.id === name || v.name === name);
    if (!vm) {
        throw Object.assign(new Error(`VM '${name}' not found.`), { httpStatus: 404 });
    }
    if (vm.role !== 'debugger') {
        throw Object.assign(new Error(`VM '${name}' is not a debugger.`), { httpStatus: 400 });
    }
    if (!vm.ip || /^dhcp$/i.test(vm.ip)) {
        throw Object.assign(new Error(`Debugger IP for '${name}' is not known yet.`), { httpStatus: 409 });
    }
    const settings = loadMachineServiceSettings(vm, 'windbgremote');
    return {
        host: vm.ip,
        port: settings.port,
        user: settings.user,
        pass: settings.pass,
        timeoutMs: settings.timeoutMs,
        vm,
    };
}

// Agent for guest-service calls (windbgremote / winexecutor). Node >= 19 gives
// https.globalAgent keepAlive with a 5s socket timeout, so a request that omits
// `timeout` still inherits a 5s timer and long guest operations (a WinExecutor
// /reset running cleanup commands, an /attach after reboot, a large upload) are
// cut off mid-flight. This agent sets no socket timeout, so omitting `timeout`
// really means unbounded and caller cancellation is the only bound.
const guestAgent = new https.Agent({ keepAlive: true, scheduling: 'lifo', timeout: 0 });

// Perform one windbgremote REST call. Resolves { statusCode, body } where body
// is the parsed { ok, result, error } envelope; rejects with err.unreachable
// set when the service cannot be contacted (refused / timeout / TLS).
function windbgCall(ep, method, routePath, payload, timeoutMs, signal) {
    return new Promise((resolve, reject) => {
        const data = payload !== undefined ? JSON.stringify(payload) : null;
        const requestTimeout = timeoutMs === null ? null : timeoutMs || 8000;
        const req = https.request(
            {
                host: ep.host,
                port: ep.port,
                method,
                path: routePath,
                rejectUnauthorized: false,
                agent: guestAgent,
                ...(requestTimeout ? { timeout: requestTimeout } : {}),
                headers: {
                    Authorization: 'Basic ' + Buffer.from(`${ep.user}:${ep.pass}`).toString('base64'),
                    ...(data ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data) } : {}),
                },
            },
            resp => {
                let buf = '';
                resp.on('data', c => (buf += c));
                resp.on('end', () => {
                    let body = null;
                    try {
                        body = buf ? JSON.parse(buf) : null;
                    } catch (e) {
                        body = { raw: buf };
                    }
                    resolve({ statusCode: resp.statusCode, body });
                });
            },
        );
        req.on('timeout', () =>
            req.destroy(Object.assign(new Error('windbgremote request timed out'), { unreachable: true })),
        );
        req.on('error', err => {
            err.unreachable = true;
            reject(err);
        });
        if (signal) {
            const abort = () =>
                req.destroy(Object.assign(new Error('caller cancelled request'), { unreachable: true }));
            if (signal.aborted) abort();
            else signal.addEventListener('abort', abort, { once: true });
        }
        if (data) req.write(data);
        req.end();
    });
}

// Normalize a windbgremote call into the portal's { success, ... } shape.
// Always responds HTTP 200 for reachable-but-failed and unreachable cases so
// the frontend can branch on data.success / data.unreachable / data.code.
async function proxyWindbg(res, name, method, routePath, payload, timeoutMs, resolvedEndpoint) {
    let ep = resolvedEndpoint;
    if (!ep) {
        try {
            ep = await resolveDebuggerEndpoint(name);
        } catch (e) {
            return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
        }
    }
    try {
        const { statusCode, body } = await windbgCall(ep, method, routePath, payload, timeoutMs);
        if (statusCode === 401) {
            return res.json({
                success: false,
                code: 'AUTH_FAILED',
                error: 'Authentication failed — check the username and password in connection settings.',
                httpStatus: 401,
            });
        }
        if (body && body.ok) {
            return res.json({ success: true, result: body.result });
        }
        const err = (body && body.error) || { code: 'UNKNOWN', message: `windbgremote returned HTTP ${statusCode}` };
        return res.json({ success: false, code: err.code, error: err.message, httpStatus: statusCode });
    } catch (e) {
        return res.json({
            success: false,
            unreachable: true,
            error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}`,
        });
    }
}

// Status stays snappy (short timeout so an unreachable host fails fast); attach
// and commands are given longer budgets to accommodate real debugger work.
app.get('/api/vms/:name/debugger/status', (req, res) =>
    proxyWindbg(res, req.params.name, 'GET', '/target/status', undefined, 8000),
);
app.post('/api/vms/:name/debugger/attach', (req, res) =>
    proxyWindbg(res, req.params.name, 'POST', '/attach', {}, 45000),
);
app.post('/api/vms/:name/debugger/detach', (req, res) =>
    proxyWindbg(res, req.params.name, 'POST', '/detach', {}, 20000),
);
app.post('/api/vms/:name/debugger/interrupt', (req, res) =>
    proxyWindbg(res, req.params.name, 'POST', '/target/interrupt', { timeout_ms: 20000 }, 25000),
);
app.post('/api/vms/:name/debugger/resume', (req, res) =>
    proxyWindbg(res, req.params.name, 'POST', '/target/resume', { timeout_ms: 20000 }, 25000),
);
app.post('/api/vms/:name/debugger/command', async (req, res) => {
    const command = ((req.body && req.body.command) || '').toString();
    if (!command.trim()) {
        return res.status(400).json({ success: false, error: 'Command is required.' });
    }
    // windbgremote enforces timeout_ms itself; give the outer HTTP call a small
    // margin so the debugger's own timeout wins and returns a clean result.
    try {
        const ep = await resolveDebuggerEndpoint(req.params.name);
        return proxyWindbg(
            res,
            req.params.name,
            'POST',
            '/command',
            { command, timeout_ms: ep.timeoutMs },
            ep.timeoutMs + 5000,
            ep,
        );
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
});

// Step/trace commands (t, p, pt, tt, pa, wt) resume execution and are rejected
// by /command; windbgremote handles them through a dedicated /step endpoint.
// The UI retries here after /command reports COMMAND_REJECTED for such a command.
app.post('/api/vms/:name/debugger/step', async (req, res) => {
    const command = ((req.body && req.body.command) || '').toString();
    if (!command.trim()) {
        return res.status(400).json({ success: false, error: 'Command is required.' });
    }
    try {
        const ep = await resolveDebuggerEndpoint(req.params.name);
        return proxyWindbg(
            res,
            req.params.name,
            'POST',
            '/step',
            { command, timeout_ms: ep.timeoutMs },
            ep.timeoutMs + 5000,
            ep,
        );
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
});

// Break-state overview: query windbgremote's /target/status on every running
// debugger and report the session/target state keyed by the debugger's IP.
// The dashboard uses this twice over: to show a debuggee as "breaked" (target
// halted by the debugger), and to show each debugger's own session/target on
// its sidebar card. This never throws to the client: an unreachable/mid-attach
// debugger simply reports reachable:false, and its debuggees fall back to
// their plain running status.
function isDebuggeeRoleName(role) {
    return role === 'debuggee' || role === 'debugee';
}

app.get('/api/debug-states', async (req, res) => {
    let vms;
    try {
        vms = await ensureVMInventory();
    } catch (e) {
        return res.json({ success: true, debuggers: {} });
    }
    // Every running debugger is polled, whether or not a debuggee depends on
    // it: the sidebar shows each debugger's own state on its card.
    const debuggers = vms.filter(v => v.role === 'debugger' && v.status === 'RUNNING' && v.ip && !/^dhcp$/i.test(v.ip));
    const out = {};
    await Promise.all(
        debuggers.map(async vm => {
            const settings = loadMachineServiceSettings(vm, 'windbgremote');
            const ep = { host: vm.ip, port: settings.port, user: settings.user, pass: settings.pass };
            try {
                // Short timeout so a slow/hung debugger cannot stall the dashboard.
                const { statusCode, body } = await windbgCall(ep, 'GET', '/target/status', undefined, 3500);
                if (statusCode === 401) {
                    out[vm.ip] = { reachable: true, authFailed: true };
                } else if (body && body.ok) {
                    const r = body.result || {};
                    out[vm.ip] = {
                        reachable: true,
                        session_state: r.session_state || 'unknown',
                        target_state: r.target_state || 'unknown',
                    };
                } else {
                    out[vm.ip] = { reachable: true, error: true };
                }
            } catch (e) {
                out[vm.ip] = { reachable: false };
            }
        }),
    );
    res.json({ success: true, debuggers: out });
});

// ---------------------------------------------------------------------------
// File manager: proxy to the winexecutor REST API on any lab VM.
// winexecutor runs on both debugger and debuggee machines, listens on HTTPS
// with a self-signed cert and Basic auth, and exposes file upload/download plus
// async process execution. Directory browsing is done by running a small
// PowerShell listing script through /process/run and parsing its JSON output,
// mirroring what winexec-cli does. Every call is wrapped defensively because
// the VM may be offline or booting.
// ---------------------------------------------------------------------------

// Resolve the winexecutor endpoint for a VM: its own IP with the configured
// port and credentials. Unlike the debugger console this is not restricted to a
// role, since winexecutor is deployed on every lab machine. Throws with
// .httpStatus when the VM is invalid or its IP is not known yet.
async function resolveWinexecEndpoint(name) {
    if (!isValidVmName(name)) {
        throw Object.assign(new Error('Invalid VM name format.'), { httpStatus: 400 });
    }
    const vm = (await ensureVMInventory()).find(v => v.id === name || v.name === name);
    if (!vm) {
        throw Object.assign(new Error(`VM '${name}' not found.`), { httpStatus: 404 });
    }
    if (!vm.ip || /^dhcp$/i.test(vm.ip)) {
        throw Object.assign(new Error(`IP for '${name}' is not known yet.`), { httpStatus: 409 });
    }
    const settings = loadMachineServiceSettings(vm, 'winexecutor');
    return { host: vm.ip, port: settings.port, user: settings.user, pass: settings.pass, vm };
}

// Perform one winexecutor REST call. Resolves { statusCode, body } where body
// is the parsed { ok, result, error } envelope; rejects with err.unreachable
// set when the service cannot be contacted (refused / timeout / TLS).
function winexecCall(ep, method, routePath, payload, timeoutMs, signal) {
    return new Promise((resolve, reject) => {
        const data = payload !== undefined ? JSON.stringify(payload) : null;
        const requestTimeout = timeoutMs === null ? null : timeoutMs || 15000;
        const req = https.request(
            {
                host: ep.host,
                port: ep.port,
                method,
                path: routePath,
                rejectUnauthorized: false,
                agent: guestAgent,
                ...(requestTimeout ? { timeout: requestTimeout } : {}),
                headers: {
                    Authorization: 'Basic ' + Buffer.from(`${ep.user}:${ep.pass}`).toString('base64'),
                    ...(data ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data) } : {}),
                },
            },
            resp => {
                let buf = '';
                resp.on('data', c => (buf += c));
                resp.on('end', () => {
                    let body = null;
                    try {
                        body = buf ? JSON.parse(buf) : null;
                    } catch (e) {
                        body = { raw: buf };
                    }
                    resolve({ statusCode: resp.statusCode, body });
                });
            },
        );
        req.on('timeout', () =>
            req.destroy(Object.assign(new Error('winexecutor request timed out'), { unreachable: true })),
        );
        req.on('error', err => {
            err.unreachable = true;
            reject(err);
        });
        if (signal) {
            const abort = () =>
                req.destroy(Object.assign(new Error('caller cancelled request'), { unreachable: true }));
            if (signal.aborted) abort();
            else signal.addEventListener('abort', abort, { once: true });
        }
        if (data) req.write(data);
        req.end();
    });
}

// Raw service proxies used by the MCP. These preserve the guest services'
// {ok,result,error} envelope so the same Go client works in proxied and direct
// test modes. Only explicitly registered routes can be reached; the VM name is
// resolved against manager-owned inventory and the guest credentials never
// come from the caller.
function rawProxyError(res, status, code, message) {
    return res.status(status).json({ ok: false, error: { code, message } });
}

async function proxyRawService(req, res, service, guestPath, timeoutMs) {
    let ep;
    try {
        ep =
            service === 'windbgremote'
                ? await resolveDebuggerEndpoint(req.params.name)
                : await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        const status = e.httpStatus || 400;
        const code = status === 404 ? 'VM_NOT_FOUND' : status === 409 ? 'VM_IP_UNKNOWN' : 'INVALID_VM';
        return rawProxyError(res, status, code, e.message);
    }

    if (ep.vm.status !== 'RUNNING') {
        return rawProxyError(res, 409, 'VM_NOT_RUNNING', `VM '${ep.vm.name}' is not running.`);
    }

    const method = req.method.toUpperCase();
    const payload = method === 'GET' ? undefined : req.body || {};
    const controller = new AbortController();
    req.once('aborted', () => controller.abort());
    res.once('close', () => {
        if (!res.writableEnded) controller.abort();
    });
    try {
        const response =
            service === 'windbgremote'
                ? await windbgCall(ep, method, guestPath, payload, timeoutMs, controller.signal)
                : await winexecCall(ep, method, guestPath, payload, timeoutMs, controller.signal);
        if (!response.body || Object.prototype.hasOwnProperty.call(response.body, 'raw')) {
            return rawProxyError(res, 502, 'INVALID_SERVICE_RESPONSE', `${service} returned a non-JSON response.`);
        }
        return res.status(response.statusCode).json(response.body);
    } catch (e) {
        return rawProxyError(
            res,
            502,
            'SERVICE_UNREACHABLE',
            `${service} on VM '${ep.vm.name}' is unreachable: ${e.message || 'connection failed'}`,
        );
    }
}

function registerRawProxy(method, routePath, service, guestPath, timeoutMs) {
    app[method.toLowerCase()](routePath, (req, res) => {
        const upstreamPath = typeof guestPath === 'function' ? guestPath(req) : guestPath;
        const timeout = typeof timeoutMs === 'function' ? timeoutMs(req) : timeoutMs;
        return proxyRawService(req, res, service, upstreamPath, timeout);
    });
}

// Keep the proxy socket alive longer than the budget the guest enforces, so
// the guest's own answer always wins the race and reaches the caller.
//
// The margin must exceed the guest's OWN watchdog margin, not just timeout_ms.
// windbgremote allows its dbgeng-rest helper commandTimeoutMargin /
// controlTimeoutMargin (30s, see internal/windbgremote/backend_proxy.go) past
// timeout_ms before reporting WORKER_UNRESPONSIVE; cutting the socket sooner
// replaces that typed, recoverable error with a transport-level
// SERVICE_UNREACHABLE and hides the managed-recovery path from the caller.
// winexecutor stops jobs directly, with no helper in between, so it needs only
// transport slack. If a requested timeout exceeds Node's timer range, omit the
// proxy timer entirely and let caller cancellation bound the request.
const WINDBG_PROXY_MARGIN_MS = 35000;
const WINEXEC_PROXY_MARGIN_MS = 5000;

function guestTimeoutWithMargin(req, fallbackMs, marginMs) {
    const requested = Number(req.body && req.body.timeout_ms);
    const guestTimeout = Number.isFinite(requested) && requested > 0 ? requested : fallbackMs;
    const withMargin = Math.max(guestTimeout, 0) + marginMs;
    return withMargin > 2147483647 ? null : withMargin;
}

const winexecProxyBase = '/api/vms/:name/services/winexecutor';
registerRawProxy('GET', `${winexecProxyBase}/health`, 'winexecutor', '/health', 8000);
registerRawProxy('POST', `${winexecProxyBase}/files/upload`, 'winexecutor', '/files/upload', null);
registerRawProxy('POST', `${winexecProxyBase}/files/download`, 'winexecutor', '/files/download', null);
registerRawProxy('POST', `${winexecProxyBase}/files/delete`, 'winexecutor', '/files/delete', null);
registerRawProxy('POST', `${winexecProxyBase}/process/run`, 'winexecutor', '/process/run', null);
registerRawProxy('GET', `${winexecProxyBase}/process/list`, 'winexecutor', '/process/list', null);
registerRawProxy(
    'GET',
    `${winexecProxyBase}/process/by-request/:requestId`,
    'winexecutor',
    req => `/process/by-request/${encodeURIComponent(req.params.requestId)}`,
    null,
);
registerRawProxy(
    'GET',
    `${winexecProxyBase}/process/status/:jobId`,
    'winexecutor',
    req => `/process/status/${encodeURIComponent(req.params.jobId)}`,
    null,
);
registerRawProxy(
    'POST',
    `${winexecProxyBase}/process/stop/:jobId`,
    'winexecutor',
    req => `/process/stop/${encodeURIComponent(req.params.jobId)}`,
    req => guestTimeoutWithMargin(req, 0, WINEXEC_PROXY_MARGIN_MS),
);
registerRawProxy(
    'POST',
    `${winexecProxyBase}/process/kill/:jobId`,
    'winexecutor',
    req => `/process/kill/${encodeURIComponent(req.params.jobId)}`,
    null,
);
registerRawProxy('POST', `${winexecProxyBase}/reset`, 'winexecutor', '/reset', null);

const windbgProxyBase = '/api/vms/:name/services/windbgremote';
registerRawProxy('GET', `${windbgProxyBase}/health`, 'windbgremote', '/health', 8000);
registerRawProxy('POST', `${windbgProxyBase}/attach`, 'windbgremote', '/attach', null);
registerRawProxy('POST', `${windbgProxyBase}/detach`, 'windbgremote', '/detach', null);
registerRawProxy('GET', `${windbgProxyBase}/target/status`, 'windbgremote', '/target/status', null);
registerRawProxy('POST', `${windbgProxyBase}/target/interrupt`, 'windbgremote', '/target/interrupt', req =>
    guestTimeoutWithMargin(req, 20000, WINDBG_PROXY_MARGIN_MS),
);
registerRawProxy('POST', `${windbgProxyBase}/target/resume`, 'windbgremote', '/target/resume', req =>
    guestTimeoutWithMargin(req, 20000, WINDBG_PROXY_MARGIN_MS),
);
registerRawProxy('POST', `${windbgProxyBase}/command`, 'windbgremote', '/command', req =>
    guestTimeoutWithMargin(req, 180000, WINDBG_PROXY_MARGIN_MS),
);
registerRawProxy('POST', `${windbgProxyBase}/step`, 'windbgremote', '/step', req =>
    guestTimeoutWithMargin(req, 180000, WINDBG_PROXY_MARGIN_MS),
);
registerRawProxy('POST', `${windbgProxyBase}/reset`, 'windbgremote', '/reset', null);

// Service readiness for command-bar actions. QEMU can be running while Windows
// and its services are still rebooting, so VM process state alone is not a
// sufficient readiness signal. A 401 still proves the expected HTTPS service
// is listening and lets the user open its modal to correct credentials.
function serviceAnsweredHealth(response) {
    if (!response) return false;
    if (response.statusCode === 401) return true;
    return response.statusCode >= 200 && response.statusCode < 300 && !!(response.body && response.body.ok);
}

// Configuration rollout must prove the new credentials, not merely that an
// HTTPS listener answered. In particular, HTTP 401 is never rollout success.
function serviceAuthenticatedHealth(response) {
    return (
        !!response && response.statusCode >= 200 && response.statusCode < 300 && !!(response.body && response.body.ok)
    );
}

app.get('/api/service-states', async (req, res) => {
    res.set('Cache-Control', 'no-store');
    let vms;
    try {
        vms = await ensureVMInventory();
    } catch (e) {
        return res.json({ success: true, services: {} });
    }

    const services = {};
    const probes = [];
    for (const vm of vms) {
        const hasWinexec = vm.role === 'debugger' || isDebuggeeRoleName(vm.role);
        if (vm.role !== 'debugger' && !hasWinexec) continue;

        services[vm.name] = {
            watchdog: false,
            debugger: false,
            fileManager: false,
        };

        if (vm.status !== 'RUNNING' || !vm.ip || /^dhcp$/i.test(vm.ip)) continue;

        const watchdogSettings = loadMachineServiceSettings(vm, 'watchdog');
        const watchdogEp = {
            host: vm.ip,
            port: watchdogSettings.port,
            user: watchdogSettings.user,
            pass: watchdogSettings.pass,
        };
        probes.push(
            watchdogCall(watchdogEp, 'GET', '/health', undefined, 2000)
                .then(response => {
                    services[vm.name].watchdog = serviceAnsweredHealth(response);
                })
                .catch(() => {}),
        );

        if (vm.role === 'debugger') {
            const windbgSettings = loadMachineServiceSettings(vm, 'windbgremote');
            const ep = {
                host: vm.ip,
                port: windbgSettings.port,
                user: windbgSettings.user,
                pass: windbgSettings.pass,
            };
            probes.push(
                windbgCall(ep, 'GET', '/health', undefined, 2000)
                    .then(response => {
                        services[vm.name].debugger = serviceAnsweredHealth(response);
                    })
                    .catch(() => {}),
            );
        }

        if (hasWinexec) {
            const winexecSettings = loadMachineServiceSettings(vm, 'winexecutor');
            const ep = {
                host: vm.ip,
                port: winexecSettings.port,
                user: winexecSettings.user,
                pass: winexecSettings.pass,
            };
            probes.push(
                winexecCall(ep, 'GET', '/health', undefined, 2000)
                    .then(response => {
                        services[vm.name].fileManager = serviceAnsweredHealth(response);
                    })
                    .catch(() => {}),
            );
        }
    }

    await Promise.all(probes);
    res.json({ success: true, services });
});

// PowerShell -EncodedCommand expects a UTF-16LE, base64-encoded script.
function encodePowerShell(script) {
    return Buffer.from(script, 'utf16le').toString('base64');
}

// Escape a value for embedding inside a single-quoted PowerShell string literal.
// PowerShell also ends such a literal at the typographic quotes U+2018-U+201B,
// so double those too, as PowerShell's own escaping does.
function psSingleQuote(s) {
    return String(s).replace(/['\u2018\u2019\u201a\u201b]/g, c => c + c);
}

// A PowerShell expression that evaluates to `s`. The value travels as base64,
// which has no quote characters, so a path the guest itself named (and the file
// manager sends back) cannot end the literal and run as code.
function psStringExpression(s) {
    const encoded = Buffer.from(String(s), 'utf8').toString('base64');
    return `[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${encoded}'))`;
}

// Status polling backoff. A fixed interval has to choose between wasting round
// trips on long jobs and adding its full period to every short one; the file
// manager runs almost exclusively short jobs (a directory listing is a few ms
// of work once PowerShell is up), so a flat sleep-then-poll floors every
// browse at the poll period. Start tight and back off instead: fast jobs are
// noticed almost immediately,
// while a long one settles at POLL_MAX_MS and costs only a few extra requests
// on an already-open keep-alive socket.
const POLL_INITIAL_MS = 25;
const POLL_MAX_MS = 250;

// Start a guest command via /process/run and poll /process/status until it
// reaches a terminal state. PowerShell callers add their own command wrapper.
// Return the finished job (stdout, stderr, exit_code), or throw on failure.
const JOB_TERMINAL_STATES = ['exited', 'failed', 'killed', 'lost'];

// Launch a command as a WinExecutor job and return its id. The interactive
// console drives its own poll loop from the browser so it can stop long jobs.
async function winexecStartCommand(ep, command) {
    const started = await winexecCall(
        ep,
        'POST',
        '/process/run',
        { command, stdout_mode: 'capture', stderr_mode: 'capture' },
        15000,
    );
    if (started.statusCode === 401) {
        throw Object.assign(
            new Error('Authentication failed — check the username and password in connection settings.'),
            { code: 'AUTH_FAILED' },
        );
    }
    if (!started.body || !started.body.ok || !started.body.result) {
        const e = (started.body && started.body.error) || {};
        throw Object.assign(new Error(e.message || `winexecutor returned HTTP ${started.statusCode}`), {
            code: e.code || 'RUN_FAILED',
        });
    }
    return started.body.result.job_id;
}

async function winexecStartPowerShell(ep, script) {
    return winexecStartCommand(ep, [
        'powershell',
        '-NoProfile',
        '-NonInteractive',
        '-EncodedCommand',
        encodePowerShell(script),
    ]);
}

async function winexecPollJob(ep, jobId, timeoutMs) {
    const deadline = Date.now() + (timeoutMs || 30000);
    let pollDelay = POLL_INITIAL_MS;
    for (;;) {
        await new Promise(r => setTimeout(r, pollDelay));
        pollDelay = Math.min(pollDelay * 2, POLL_MAX_MS);
        const st = await winexecCall(ep, 'GET', `/process/status/${encodeURIComponent(jobId)}`, undefined, 8000);
        if (!st.body || !st.body.ok || !st.body.result) {
            const e = (st.body && st.body.error) || {};
            throw Object.assign(new Error(e.message || 'failed to read job status'), { code: e.code || 'POLL_FAILED' });
        }
        const job = st.body.result;
        if (JOB_TERMINAL_STATES.includes(job.state)) return job;
        if (Date.now() > deadline) {
            winexecCall(ep, 'POST', `/process/stop/${encodeURIComponent(jobId)}`, { timeout_ms: 3000 }, 8000).catch(
                () => {},
            );
            throw Object.assign(
                new Error(`remote command timed out after ${Math.round((timeoutMs || 30000) / 1000)}s`),
                { code: 'TIMEOUT' },
            );
        }
    }
}

async function winexecRunCommand(ep, command, timeoutMs) {
    return winexecPollJob(ep, await winexecStartCommand(ep, command), timeoutMs);
}

async function winexecRunPowerShell(ep, script, timeoutMs) {
    return winexecPollJob(ep, await winexecStartPowerShell(ep, script), timeoutMs);
}

// Run a PowerShell script that is expected to print a single JSON value to
// stdout, and return the parsed value. The scripts below always exit 0 and
// carry success/error in their own JSON envelope, avoiding PowerShell's noisy
// CLIXML stderr formatting.
async function winexecPowerShellJSON(ep, script, timeoutMs) {
    const job = await winexecRunPowerShell(ep, script, timeoutMs);
    const data = (job.stdout || '').trim();
    if (!data) {
        const stderr = (job.stderr || '').replace(/\s+/g, ' ').trim();
        throw Object.assign(new Error(stderr || `remote command produced no output (exit ${job.exit_code})`), {
            code: 'EMPTY_OUTPUT',
        });
    }
    try {
        return JSON.parse(data);
    } catch (e) {
        throw Object.assign(new Error('could not parse remote command output'), { code: 'BAD_OUTPUT' });
    }
}

// Compute the parent directory of a Windows path. Returns '' for a drive root
// (i.e. the "This PC" drives view) and null when already at the drives view.
function winParent(p) {
    if (!p) return null;
    const s = String(p).replace(/\//g, '\\').replace(/\\+$/, '');
    if (/^[A-Za-z]:$/.test(s)) return '';
    const idx = s.lastIndexOf('\\');
    if (idx < 0) return '';
    let parent = s.slice(0, idx);
    if (/^[A-Za-z]:$/.test(parent)) parent += '\\';
    return parent;
}

// Join a directory and a leaf name into a Windows path.
function winJoin(dir, name) {
    if (!dir) return name;
    return dir.replace(/[/\\]+$/, '') + '\\' + name;
}

// PowerShell that lists a directory (or the filesystem drives when path is
// empty) and prints { ok, entries }, or { ok:false, error } on failure.
function buildListScript(reqPath) {
    return `
$ErrorActionPreference = 'Stop'
try {
  $path = ${psStringExpression(reqPath)}
  if ($path -eq '') {
    $entries = @(Get-PSDrive -PSProvider FileSystem | ForEach-Object {
      [pscustomobject]@{ name = $_.Name + ':'; path = $_.Root; is_dir = $true; size = 0; modified_at = '' }
    })
  } else {
    if (-not (Test-Path -LiteralPath $path)) { throw "Path not found: $path" }
    $item = Get-Item -LiteralPath $path -Force
    if (-not $item.PSIsContainer) { throw "Not a directory: $path" }
    $entries = @(Get-ChildItem -LiteralPath $item.FullName -Force -ErrorAction SilentlyContinue |
      Sort-Object @{ Expression = { -not $_.PSIsContainer } }, Name |
      ForEach-Object {
        [pscustomobject]@{
          name = $_.Name
          path = $_.FullName
          is_dir = [bool]$_.PSIsContainer
          size = $(if ($_.PSIsContainer) { 0 } else { [int64]$_.Length })
          modified_at = $_.LastWriteTimeUtc.ToString('o')
        }
      })
  }
  $out = [pscustomobject]@{ ok = $true; entries = @($entries) }
  [Console]::Out.Write(($out | ConvertTo-Json -Compress -Depth 5))
} catch {
  [Console]::Out.Write(([pscustomobject]@{ ok = $false; error = $_.Exception.Message } | ConvertTo-Json -Compress))
}
`;
}

// PowerShell that deletes a file or directory (recursively) and prints
// { ok }, or { ok:false, error } on failure.
function buildDeleteScript(reqPath) {
    return `
$ErrorActionPreference = 'Stop'
try {
  $path = ${psStringExpression(reqPath)}
  if (-not (Test-Path -LiteralPath $path)) { throw "Path not found: $path" }
  Remove-Item -LiteralPath $path -Recurse -Force
  [Console]::Out.Write('{"ok":true}')
} catch {
  [Console]::Out.Write(([pscustomobject]@{ ok = $false; error = $_.Exception.Message } | ConvertTo-Json -Compress))
}
`;
}

function readServiceUsername(value, fallback) {
    return typeof value === 'string' && value.trim() ? value.trim() : fallback;
}

function readServicePort(value, fallback) {
    if (value === undefined || value === null || value === '') return fallback;
    const p = Number(value);
    if (!Number.isInteger(p) || p < 1 || p > 65535) throw new Error('Port must be between 1 and 65535.');
    return p;
}

async function waitForServiceHealth(ep, call, timeoutMs = 60000) {
    const deadline = Date.now() + timeoutMs;
    while (Date.now() < deadline) {
        try {
            const response = await call(ep, 'GET', '/health', undefined, 2500);
            if (serviceAuthenticatedHealth(response)) return true;
        } catch (e) {}
        await new Promise(resolve => setTimeout(resolve, 1000));
    }
    return false;
}

function watchdogCall(ep, method, routePath, payload, timeoutMs) {
    return windbgCall(ep, method, routePath, payload, timeoutMs);
}

async function watchdogResult(ep, method, routePath, payload, timeoutMs = 15000) {
    const response = await watchdogCall(ep, method, routePath, payload, timeoutMs);
    if (response.statusCode === 401)
        throw Object.assign(new Error(`Watchdog authentication failed on '${ep.vm.name}'.`), { httpStatus: 409 });
    if (!response.body || !response.body.ok) {
        const error = response.body && response.body.error;
        throw Object.assign(
            new Error((error && error.message) || `Watchdog on '${ep.vm.name}' returned HTTP ${response.statusCode}.`),
            { httpStatus: 502 },
        );
    }
    return response.body.result;
}

async function applyGuestServiceChanges(vms, changes, nextWatch, nextWin, nextDbg) {
    const watchdogChanged = !!changes.watchdog;
    const winChanged = !!changes.winexecutor;
    const dbgChanged = !!changes.windbgremote;
    const targets = vms.filter(
        vm =>
            (watchdogChanged && (vm.role === 'debugger' || isDebuggeeRoleName(vm.role))) ||
            (winChanged && (vm.role === 'debugger' || isDebuggeeRoleName(vm.role))) ||
            (dbgChanged && vm.role === 'debugger'),
    );
    if (!targets.length)
        throw Object.assign(new Error('No managed machines use the changed guest services.'), { httpStatus: 409 });

    const prepared = [];
    for (const vm of targets) {
        if (vm.status !== 'RUNNING')
            throw Object.assign(
                new Error(`VM '${vm.name}' must be running before guest service settings can change.`),
                { httpStatus: 409 },
            );
        if (!vm.ip || /^dhcp$/i.test(vm.ip))
            throw Object.assign(new Error(`VM '${vm.name}' has no reachable IP address.`), { httpStatus: 409 });
        const currentWatch = loadMachineServiceSettings(vm, 'watchdog');
        const currentWin = loadMachineServiceSettings(vm, 'winexecutor');
        const currentDbg = vm.role === 'debugger' ? loadMachineServiceSettings(vm, 'windbgremote') : null;
        const ep = { host: vm.ip, port: currentWatch.port, user: currentWatch.user, pass: currentWatch.pass, vm };
        const health = await watchdogCall(ep, 'GET', '/health', undefined, 2500).catch(() => null);
        if (!health || !serviceAuthenticatedHealth(health)) {
            throw Object.assign(
                new Error(`Watchdog on '${vm.name}' must be reachable before guest service settings can change.`),
                { httpStatus: 409 },
            );
        }
        const guestChanges = {
            ...(watchdogChanged ? { watchdog: changes.watchdog } : {}),
            ...(winChanged ? { winexecutor: changes.winexecutor } : {}),
            ...(dbgChanged && vm.role === 'debugger' ? { windbgremote: changes.windbgremote } : {}),
        };
        const rollback = {
            ...(watchdogChanged
                ? { watchdog: { username: currentWatch.user, password: currentWatch.pass, port: currentWatch.port } }
                : {}),
            ...(winChanged
                ? { winexecutor: { username: currentWin.user, password: currentWin.pass, port: currentWin.port } }
                : {}),
            ...(dbgChanged && vm.role === 'debugger'
                ? { windbgremote: { username: currentDbg.user, password: currentDbg.pass, port: currentDbg.port } }
                : {}),
        };
        prepared.push({ vm, ep, guestChanges, rollback });
    }

    // Preflight every machine before changing any of them. Each watchdog owns
    // its configuration and atomically publishes the requested patch.
    try {
        for (const item of prepared) {
            await watchdogResult(item.ep, 'PATCH', '/api/v1/config', item.guestChanges, 15000);
        }

        for (const item of prepared) {
            const nextWatchEp = {
                host: item.vm.ip,
                port: nextWatch.port,
                user: nextWatch.user,
                pass: nextWatch.pass,
                vm: item.vm,
            };
            if (watchdogChanged && !(await waitForServiceHealth(nextWatchEp, watchdogCall))) {
                throw Object.assign(new Error(`Updated Watchdog on '${item.vm.name}' did not become reachable.`), {
                    httpStatus: 504,
                });
            }
            const nextWinEp = {
                host: item.vm.ip,
                port: nextWin.port,
                user: nextWin.user,
                pass: nextWin.pass,
                vm: item.vm,
            };
            if (winChanged && !(await waitForServiceHealth(nextWinEp, winexecCall))) {
                throw Object.assign(new Error(`Updated WinExecutor on '${item.vm.name}' did not become reachable.`), {
                    httpStatus: 504,
                });
            }
            if (dbgChanged && item.vm.role === 'debugger') {
                const nextDbgEp = {
                    host: item.vm.ip,
                    port: nextDbg.port,
                    user: nextDbg.user,
                    pass: nextDbg.pass,
                    vm: item.vm,
                };
                if (!(await waitForServiceHealth(nextDbgEp, windbgCall))) {
                    throw Object.assign(
                        new Error(`Updated WinDBGRemote on '${item.vm.name}' did not become reachable.`),
                        { httpStatus: 504 },
                    );
                }
            }
        }
    } catch (rolloutError) {
        const rollbackErrors = [];
        for (const item of prepared) {
            const nextEp = {
                host: item.vm.ip,
                port: nextWatch.port,
                user: nextWatch.user,
                pass: nextWatch.pass,
                vm: item.vm,
            };
            let restored = false;
            for (const ep of [nextEp, item.ep]) {
                try {
                    await watchdogResult(ep, 'PATCH', '/api/v1/config', item.rollback, 15000);
                    restored = true;
                    break;
                } catch (e) {}
            }
            if (!restored || !(await waitForServiceHealth(item.ep, watchdogCall))) {
                rollbackErrors.push(item.vm.name);
            }
        }
        if (rollbackErrors.length) {
            rolloutError.message += ` Rollback could not be verified on: ${rollbackErrors.join(', ')}.`;
        }
        throw rolloutError;
    }
    return targets;
}

function publicMachineServices(vm) {
    const out = {};
    for (const name of ['watchdog', 'winexecutor', 'windbgremote']) {
        if (name === 'windbgremote' && vm.role !== 'debugger') continue;
        const settings = loadMachineServiceSettings(vm, name);
        out[name] = {
            username: settings.user,
            port: settings.port,
            hasPassword: !!settings.pass,
            ...(settings.timeoutMs !== undefined ? { timeoutMs: settings.timeoutMs } : {}),
        };
    }
    return out;
}

app.get('/api/vms/:name/config/services', async (req, res) => {
    try {
        const vm = vmByIdentity(await ensureVMInventory(), req.params.name);
        if (!vm) return res.status(404).json({ success: false, error: `VM '${req.params.name}' not found.` });
        return res.json({ success: true, vmId: machineConfigID(vm), services: publicMachineServices(vm) });
    } catch (e) {
        return res.status(e.httpStatus || 500).json({ success: false, error: e.message });
    }
});

app.patch('/api/vms/:name/config/services', async (req, res) => {
    try {
        const vm = vmByIdentity(await ensureVMInventory({ force: true }), req.params.name);
        if (!vm) return res.status(404).json({ success: false, error: `VM '${req.params.name}' not found.` });
        const body = req.body || {};
        const next = {};
        const changes = {};
        for (const name of ['watchdog', 'winexecutor', 'windbgremote']) {
            if (name === 'windbgremote' && vm.role !== 'debugger') continue;
            const current = loadMachineServiceSettings(vm, name);
            const incoming = body[name];
            const value = incoming && typeof incoming === 'object' ? incoming : {};
            const settings = {
                user: readServiceUsername(value.username !== undefined ? value.username : value.user, current.user),
                pass:
                    typeof (value.password !== undefined ? value.password : value.pass) === 'string' &&
                    (value.password !== undefined ? value.password : value.pass) !== ''
                        ? value.password !== undefined
                            ? value.password
                            : value.pass
                        : current.pass,
                port: readServicePort(value.port, current.port),
                ...(current.timeoutMs !== undefined ? { timeoutMs: current.timeoutMs } : {}),
            };
            if (name === 'windbgremote') {
                const raw = value.timeoutMs !== undefined ? value.timeoutMs : value.timeout_ms;
                if (raw !== undefined && raw !== '' && raw !== null) {
                    settings.timeoutMs = Number(raw);
                    if (
                        !Number.isInteger(settings.timeoutMs) ||
                        settings.timeoutMs < 1000 ||
                        settings.timeoutMs > 600000
                    ) {
                        throw new Error('Timeout must be between 1 and 600 seconds.');
                    }
                }
            }
            next[name] = settings;
            if (
                incoming &&
                (settings.user !== current.user || settings.pass !== current.pass || settings.port !== current.port)
            ) {
                changes[name] = { username: settings.user, password: settings.pass, port: settings.port };
            }
        }
        if (Object.keys(changes).length) {
            await applyGuestServiceChanges([vm], changes, next.watchdog, next.winexecutor, next.windbgremote);
        }
        const persisted = {};
        for (const [name, settings] of Object.entries(next)) {
            persisted[name] = {
                username: settings.user,
                password: settings.pass,
                port: settings.port,
                ...(settings.timeoutMs !== undefined ? { timeout_ms: settings.timeoutMs } : {}),
            };
        }
        saveMachineServiceSettings(vm, persisted);
        return res.json({
            success: true,
            vmId: machineConfigID(vm),
            services: publicMachineServices(vm),
            remoteUpdated: Object.keys(changes).length > 0,
        });
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
});

// Browse a directory. An empty/absent path lists the filesystem drives.
app.get('/api/vms/:name/files/list', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    const reqPath = (req.query.path || '').toString();
    try {
        const parsed = await winexecPowerShellJSON(ep, buildListScript(reqPath), 30000);
        if (parsed && parsed.ok === false) {
            return res.json({ success: false, error: parsed.error || 'Could not list this folder.' });
        }
        let entries = parsed && parsed.entries;
        entries = Array.isArray(entries) ? entries : entries ? [entries] : [];
        res.json({ success: true, path: reqPath, parent: winParent(reqPath), entries });
    } catch (e) {
        if (e.unreachable) {
            return res.json({
                success: false,
                unreachable: true,
                error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}`,
            });
        }
        res.json({ success: false, code: e.code, error: e.message || 'Could not list this folder.' });
    }
});

// Download a file: fetch it from winexecutor (base64) and stream it to the
// browser as an attachment.
app.get('/api/vms/:name/files/download', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    const p = (req.query.path || '').toString();
    if (!p.trim()) {
        return res.status(400).json({ success: false, error: 'A file path is required.' });
    }
    try {
        const { statusCode, body } = await winexecCall(ep, 'POST', '/files/download', { path: p }, 120000);
        if (statusCode === 401) {
            return res
                .status(502)
                .json({ success: false, error: 'Authentication failed — check connection settings.' });
        }
        if (!body || !body.ok || !body.result) {
            const err = (body && body.error) || {};
            const status = err.code === 'FILE_NOT_FOUND' ? 404 : 502;
            return res.status(status).json({
                success: false,
                code: err.code,
                error: err.message || `Download failed (HTTP ${statusCode}).`,
            });
        }
        const buf = Buffer.from(body.result.content_base64 || '', 'base64');
        const base = (
            p
                .replace(/[/\\]+$/, '')
                .split(/[/\\]/)
                .pop() || 'download'
        ).replace(/["\r\n]/g, '');
        res.setHeader('Content-Type', 'application/octet-stream');
        res.setHeader('Content-Disposition', `attachment; filename="${base}"`);
        res.setHeader('Content-Length', buf.length);
        res.end(buf);
    } catch (e) {
        res.status(502).json({
            success: false,
            unreachable: true,
            error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}`,
        });
    }
});

// Upload a file into a directory. The browser sends the file as base64 in the
// JSON body; the portal forwards it to winexecutor's /files/upload.
app.post('/api/vms/:name/files/upload', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    const b = req.body || {};
    const dir = (b.path || '').toString();
    const name = (b.name || '').toString();
    const contentB64 = (b.content_base64 || '').toString();
    if (!name.trim()) {
        return res.status(400).json({ success: false, error: 'A file name is required.' });
    }
    if (/[\\/]/.test(name) || name.includes('..')) {
        return res.status(400).json({ success: false, error: 'Invalid file name.' });
    }
    if (!dir.trim()) {
        return res.status(400).json({ success: false, error: 'Choose a folder before uploading.' });
    }
    const dest = winJoin(dir, name);
    try {
        const { statusCode, body } = await winexecCall(
            ep,
            'POST',
            '/files/upload',
            { path: dest, content_base64: contentB64, overwrite: b.overwrite !== false, create_dirs: true },
            120000,
        );
        if (statusCode === 401) {
            return res.json({ success: false, error: 'Authentication failed — check connection settings.' });
        }
        if (!body || !body.ok) {
            const err = (body && body.error) || {};
            return res.json({
                success: false,
                code: err.code,
                error: err.message || `Upload failed (HTTP ${statusCode}).`,
            });
        }
        res.json({ success: true, result: body.result });
    } catch (e) {
        res.json({ success: false, unreachable: true, error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}` });
    }
});

// Delete a file or directory (recursively).
app.post('/api/vms/:name/files/delete', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    const p = ((req.body && req.body.path) || '').toString();
    if (!p.trim()) {
        return res.status(400).json({ success: false, error: 'A path is required.' });
    }
    try {
        const parsed = await winexecPowerShellJSON(ep, buildDeleteScript(p), 60000);
        if (parsed && parsed.ok === false) {
            return res.json({ success: false, error: parsed.error || 'Delete failed.' });
        }
        res.json({ success: true });
    } catch (e) {
        if (e.unreachable) {
            return res.json({
                success: false,
                unreachable: true,
                error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}`,
            });
        }
        res.json({ success: false, code: e.code, error: e.message || 'Delete failed.' });
    }
});

// ---------------------------------------------------------------------------
// PowerShell console: run commands on any lab VM through winexecutor. Each
// command is a fresh powershell.exe, so this is a command runner rather than a
// shell: no working directory, variable or imported module survives from one
// command to the next, and the UI says so on first open.
//
// The console starts a job, polls it, and can stop it, rather than waiting on
// one long request: that is what lets the user end a command that would
// otherwise run forever, and it is why no deadline is imposed here.
// ---------------------------------------------------------------------------

// Progress records go to stderr, so a cmdlet that reports progress would look
// like it failed. Silence them and otherwise run the command exactly as typed.
function wrapPowerShellCommand(command) {
    return `$ProgressPreference = 'SilentlyContinue'\n${command}`;
}

// powershell.exe serialises its *error stream* as CLIXML whenever stderr is
// redirected, which is exactly what winexecutor does. Rendering that raw would
// answer an ordinary typo with a wall of XML, so unwrap the text nodes back
// into plain lines. Output written straight to the console handle, or by a
// native tool, is not wrapped and passes through untouched. (_x005F_, the
// escape for a literal underscore, is rare enough to leave alone.)
function cleanPowerShellStderr(stderr) {
    const raw = (stderr || '').toString();
    if (!raw.startsWith('#< CLIXML')) return raw;
    const parts = [];
    const re = /<S[^>]*>([\s\S]*?)<\/S>/g;
    let m;
    while ((m = re.exec(raw)) !== null) parts.push(m[1]);
    if (!parts.length) return raw;
    return parts
        .join('')
        .replace(/_x([0-9A-Fa-f]{4})_/g, (_, hex) => String.fromCharCode(parseInt(hex, 16)))
        .replace(/&lt;/g, '<')
        .replace(/&gt;/g, '>')
        .replace(/&quot;/g, '"')
        .replace(/&apos;/g, "'")
        .replace(/&amp;/g, '&'); // last, so a literal "&amp;" survives
}

// One job's state as the console needs it. Output accumulates in winexecutor
// while the process runs, so a stopped command still reports what it managed
// to print.
function powerShellJobResult(job) {
    return {
        state: job.state,
        running: !JOB_TERMINAL_STATES.includes(job.state),
        stdout: job.stdout || '',
        stderr: cleanPowerShellStderr(job.stderr),
        exit_code: job.exit_code === undefined ? null : job.exit_code,
        truncated: !!(job.stdout_truncated || job.stderr_truncated),
    };
}

// Service reachability for the PowerShell panel's status pill. Mirrors
// /debugger/status: a short timeout so an unreachable host fails fast.
app.get('/api/vms/:name/powershell/status', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    try {
        const { statusCode, body } = await winexecCall(ep, 'GET', '/health', undefined, 5000);
        if (statusCode === 401) {
            return res.json({
                success: false,
                code: 'AUTH_FAILED',
                error: 'Authentication failed — check the username and password in connection settings.',
            });
        }
        if (!body || !body.ok) {
            return res.json({ success: false, error: `winexecutor returned HTTP ${statusCode}` });
        }
        res.json({ success: true, result: body.result || {} });
    } catch (e) {
        res.json({ success: false, unreachable: true, error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}` });
    }
});

// Start a command and hand the job id back immediately. There is deliberately
// no time limit: the console polls /job and offers a Stop button, so a command
// that never returns is the user's to end rather than a deadline's to guess.
app.post('/api/vms/:name/powershell/start', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    const command = ((req.body && req.body.command) || '').toString();
    if (!command.trim()) {
        return res.status(400).json({ success: false, error: 'A command is required.' });
    }
    try {
        const jobId = await winexecStartPowerShell(ep, wrapPowerShellCommand(command));
        res.json({ success: true, job_id: jobId });
    } catch (e) {
        if (e.unreachable) {
            return res.json({
                success: false,
                unreachable: true,
                error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}`,
            });
        }
        res.json({ success: false, code: e.code, error: e.message || 'Could not start the command.' });
    }
});

// Poll one job. A command that fails is still a successful *call*: the console
// renders stderr and the exit code.
app.get('/api/vms/:name/powershell/job/:jobId', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    try {
        const { statusCode, body } = await winexecCall(
            ep,
            'GET',
            `/process/status/${encodeURIComponent(req.params.jobId)}`,
            undefined,
            8000,
        );
        if (statusCode === 401) {
            return res.json({
                success: false,
                code: 'AUTH_FAILED',
                error: 'Authentication failed — check connection settings.',
            });
        }
        if (!body || !body.ok || !body.result) {
            const err = (body && body.error) || {};
            return res.json({
                success: false,
                code: err.code || 'POLL_FAILED',
                error: err.message || `winexecutor returned HTTP ${statusCode}`,
            });
        }
        res.json({ success: true, result: powerShellJobResult(body.result) });
    } catch (e) {
        res.json({ success: false, unreachable: true, error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}` });
    }
});

// Stop a running command. winexecutor kills the process and waits briefly for
// it to actually die, so the answer reflects the real state. Note this kills
// powershell.exe itself; a native child process it spawned may outlive it.
app.post('/api/vms/:name/powershell/stop/:jobId', async (req, res) => {
    let ep;
    try {
        ep = await resolveWinexecEndpoint(req.params.name);
    } catch (e) {
        return res.status(e.httpStatus || 400).json({ success: false, error: e.message });
    }
    try {
        const { statusCode, body } = await winexecCall(
            ep,
            'POST',
            `/process/stop/${encodeURIComponent(req.params.jobId)}`,
            { timeout_ms: 3000 },
            12000,
        );
        if (statusCode === 401) {
            return res.json({
                success: false,
                code: 'AUTH_FAILED',
                error: 'Authentication failed — check connection settings.',
            });
        }
        if (!body || !body.ok || !body.result) {
            const err = (body && body.error) || {};
            return res.json({
                success: false,
                code: err.code || 'STOP_FAILED',
                error: err.message || `winexecutor returned HTTP ${statusCode}`,
            });
        }
        res.json({ success: true, result: powerShellJobResult(body.result) });
    } catch (e) {
        res.json({ success: false, unreachable: true, error: `${ep.host}:${ep.port} — ${e.message || 'unreachable'}` });
    }
});

app.get('/api/vms/:name/snapshots', async (req, res) => {
    const vmName = req.params.name;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    try {
        const vm = await findConfiguredVm(vmName);
        const snapshots = await vmManager.listSnapshots(vm.id || vmName);
        res.json({ success: true, snapshots });
    } catch (err) {
        res.status(err.httpStatus || 500).json({ success: false, error: err.message });
    }
});

app.post('/api/vms/:name/snapshots', async (req, res) => {
    const vmName = req.params.name;
    const snapName = (req.body && req.body.snapshot) || '';
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    if (!isValidSnapshotName(snapName)) {
        return res.status(400).json({
            success: false,
            error: 'Invalid snapshot name: only letters, numbers, dots, hyphens, and underscores are allowed.',
        });
    }
    try {
        const result = await vmManager.snapshot('create', vmName, snapName);
        res.json({ success: true, message: `Snapshot '${snapName}' created for ${vmName}`, output: result.output });
    } catch (error) {
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.post('/api/vms/:name/snapshots/:snap/restore', async (req, res) => {
    const vmName = req.params.name;
    const snapName = req.params.snap;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    if (!isValidSnapshotName(snapName)) {
        return res.status(400).json({ success: false, error: 'Invalid snapshot name.' });
    }
    try {
        const result = await vmManager.snapshot('restore', vmName, snapName);
        invalidateVMInventory();
        res.json({ success: true, message: `Snapshot '${snapName}' restored on ${vmName}`, output: result.output });
    } catch (error) {
        invalidateVMInventory();
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.delete('/api/vms/:name/snapshots/:snap', async (req, res) => {
    const vmName = req.params.name;
    const snapName = req.params.snap;
    if (!isValidVmName(vmName)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.' });
    }
    if (!isValidSnapshotName(snapName)) {
        return res.status(400).json({ success: false, error: 'Invalid snapshot name.' });
    }
    try {
        const result = await vmManager.snapshot('delete', vmName, snapName);
        res.json({ success: true, message: `Snapshot '${snapName}' deleted from ${vmName}`, output: result.output });
    } catch (error) {
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.delete('/api/vms/:name/snapshots/id/:id', async (req, res) => {
    if (!isValidVmName(req.params.name) || !/^\d+$/.test(req.params.id)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name or snapshot ID.' });
    }
    try {
        const vm = await findConfiguredVm(req.params.name);
        const snapshots = await vmManager.listSnapshots(vm.id || vm.name);
        const target = snapshots.find(snapshot => snapshot.id === req.params.id);
        if (!target) return res.status(404).json({ success: false, error: `Snapshot ID ${req.params.id} not found.` });
        const result = await vmManager.deleteSnapshotById(vm.id || vm.name, req.params.id);
        res.json({ success: true, message: result.output });
    } catch (error) {
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.get('/api/isos', (req, res) => {
    try {
        const isos = [];
        if (fs.existsSync(ISOS_DIR)) {
            fs.readdirSync(ISOS_DIR).forEach(file => {
                if (file.toLowerCase().endsWith('.iso')) {
                    const stats = fs.statSync(path.join(ISOS_DIR, file));
                    isos.push({ name: file, sizeBytes: stats.size });
                }
            });
        }
        res.json({ success: true, isos });
    } catch (err) {
        res.status(500).json({ success: false, error: err.message });
    }
});

app.post('/api/vms/create', async (req, res) => {
    const {
        name,
        iso,
        role = 'default',
        cpu = 2,
        ram = 4096,
        ip = '',
        debuggerIp = '',
        debugger_ip = '',
        audioDevice = 'none',
    } = req.body;
    if (!name || !iso) {
        return res.status(400).json({ success: false, error: 'VM Name and ISO file are required.' });
    }
    if (!isValidVmName(name)) {
        return res.status(400).json({
            success: false,
            error: 'Invalid VM Name: Only alphanumeric characters, hyphens, and underscores are allowed.',
        });
    }
    if (!isValidIso(iso)) {
        return res.status(400).json({ success: false, error: 'Invalid ISO filename.' });
    }
    if (!isValidRole(role)) {
        return res.status(400).json({ success: false, error: 'Invalid VM profile role.' });
    }
    if (!['none', 'intel-hda'].includes(audioDevice)) {
        return res.status(400).json({ success: false, error: 'Invalid audio device.' });
    }
    if (!isValidIpConfig(ip)) {
        return res.status(400).json({ success: false, error: 'Invalid VM IP address format.' });
    }
    const dbgIp = debuggerIp || debugger_ip;
    if (!isValidIpConfig(dbgIp)) {
        return res.status(400).json({ success: false, error: 'Invalid Debugger Host IP address format.' });
    }
    const cpuVal = parseInt(cpu, 10);
    const ramVal = parseInt(ram, 10);
    if (
        !Number.isInteger(cpuVal) ||
        cpuVal < 1 ||
        cpuVal > 64 ||
        !Number.isInteger(ramVal) ||
        ramVal < 512 ||
        ramVal > 131072
    ) {
        return res.status(400).json({ success: false, error: 'CPU or RAM out of allowed range.' });
    }
    let existing;
    try {
        existing = await ensureVMInventory({ force: true });
    } catch (e) {
        return res.status(500).json({ success: false, error: e.message });
    }
    if (existing.some(vm => vm.name === name || vm.id === name)) {
        return res.status(409).json({ success: false, error: `VM name '${name}' is already in use.` });
    }

    const isoPath = path.join(ISOS_DIR, iso);
    try {
        const result = await vmManager.create({
            name,
            iso: isoPath,
            role,
            vcpus: cpuVal,
            ramMb: ramVal,
            ip: ip || undefined,
            debuggerIp: dbgIp || undefined,
            audioDevice,
        });
        invalidateVMInventory();
        res.json({ success: true, message: `VM ${name} created and launched successfully!`, output: result.output });
    } catch (error) {
        res.status(error.httpStatus || 500).json({ success: false, error: error.message });
    }
});

app.get('/api/host-stats', async (req, res) => {
    try {
        res.json({ success: true, stats: await deviceStats() });
    } catch (error) {
        res.status(500).json({ success: false, error: error.message });
    }
});

function runText(command, args) {
    return new Promise(resolve => {
        execFile(command, args, { encoding: 'utf8' }, (err, stdout) => resolve(err ? null : stdout));
    });
}

// Polled every 4s with the rest of the dashboard, so it is read off the event
// loop like the inventory, without blocking a frame.
app.get('/api/system', async (req, res) => {
    const [memOut, uptimeOut] = await Promise.all([runText('free', ['-m']), runText('uptime', ['-p'])]);
    if (memOut === null && uptimeOut === null) {
        return res.json({ success: true, uptime: 'Online' });
    }
    res.json({ success: true, memory: memOut || '', uptime: (uptimeOut || 'Online').trim() });
});

// --- VNC target resolution -------------------------------------------------
// Shared by the noVNC WebSocket proxy and the screenshot route. A target is
// only ever resolved against the running-VM inventory, never trusted as a
// host/port pair, so neither caller can be turned into an open TCP tunnel.

function canConnect(host, port, timeoutMs = 200) {
    return new Promise(resolve => {
        const sock = net.connect({ host, port });
        let settled = false;
        const finish = ok => {
            if (settled) return;
            settled = true;
            clearTimeout(timer);
            sock.destroy();
            resolve(ok);
        };
        const timer = setTimeout(() => finish(false), timeoutMs);
        sock.on('connect', () => finish(true));
        sock.on('error', () => finish(false));
    });
}

function defaultGateway() {
    return new Promise(resolve => {
        execFile('ip', ['route', 'show', 'default'], { encoding: 'utf8' }, (err, stdout) => {
            const match = !err && stdout ? stdout.match(/via\s+([0-9.]+)/) : null;
            resolve(match ? match[1] : null);
        });
    });
}

// QEMU usually runs beside the portal; when the portal is containerised it can
// instead be out on the host, reachable via the default gateway.
async function vncHostForPort(port) {
    if (await canConnect('127.0.0.1', port)) return '127.0.0.1';
    const gateway = await defaultGateway();
    return gateway || '127.0.0.1';
}

// `param` may be a VM name, a display number, or a port. Returns the matched
// VM (or null), plus host/port when it is running and its VNC port is known.
async function resolveVncTarget(param) {
    const numeric = parseInt(param, 10);
    const vms = await ensureVMInventory({ force: true });
    const vm =
        vms.find(
            v =>
                v.name === param || `${v.vncDisplay}` === param || (Number.isInteger(numeric) && v.vncPort === numeric),
        ) || null;
    if (!vm || !vm.vncPort) return { vm, host: null, port: null };
    return { vm, host: await vncHostForPort(vm.vncPort), port: vm.vncPort };
}

// Capture the current display of a running VM over its QEMU VNC server.
// Defaults are small and heavily compressed; `scale`, `max_width` and
// `compress_level` tune that per call.
app.get('/api/vms/:name/screenshot', async (req, res) => {
    if (!isValidVmName(req.params.name)) {
        return res.status(400).json({ success: false, error: 'Invalid VM name format.', code: 'INVALID_VM_NAME' });
    }
    let options;
    try {
        options = parseScreenshotOptions(req.query);
    } catch (error) {
        return res
            .status(error.httpStatus || 400)
            .json({ success: false, error: error.message, code: error.code || 'INVALID_SCREENSHOT_OPTION' });
    }

    let target;
    try {
        target = await resolveVncTarget(req.params.name);
    } catch (error) {
        return res.status(500).json({ success: false, error: error.message, code: 'INVENTORY_UNAVAILABLE' });
    }
    if (!target.vm) {
        return res
            .status(404)
            .json({ success: false, error: `VM '${req.params.name}' not found.`, code: 'VM_NOT_FOUND' });
    }
    if (!target.port) {
        return res.status(409).json({
            success: false,
            error: `VM '${req.params.name}' is not running or its VNC port is unknown.`,
            code: 'VM_NOT_RUNNING',
        });
    }

    try {
        const { png, width, height } = await captureVncScreenshot({
            host: target.host,
            port: target.port,
            scale: options.scale,
            maxWidth: options.maxWidth,
            compressLevel: options.compressLevel,
        });
        res.set('Content-Type', 'image/png');
        res.set('Cache-Control', 'no-store');
        res.set('X-Screenshot-Width', String(width));
        res.set('X-Screenshot-Height', String(height));
        return res.send(png);
    } catch (error) {
        return res.status(error.httpStatus || 502).json({
            success: false,
            error: error.message,
            code: error.code || 'VNC_SCREENSHOT_FAILED',
        });
    }
});

// WebSocket Server for noVNC proxying
const wss = new WebSocketServer({ noServer: true });

// How much encoded framebuffer may sit in this process for one session before
// it stops reading from QEMU.
const WS_HIGH_WATER_BYTES = 4 * 1024 * 1024;

server.on('upgrade', (request, socket, head) => {
    // A WebSocket handshake is exempt from the same-origin policy, so a foreign
    // page could otherwise drive a VM's console with the user's credentials.
    if (crossSite(request)) {
        socket.write('HTTP/1.1 403 Forbidden\r\nConnection: close\r\n\r\n');
        socket.destroy();
        return;
    }
    // The browser reuses the page's Basic credentials on same-origin upgrades,
    // so the VNC WebSocket is gated by the same auth as the rest of the portal.
    if (!checkAuth(request.headers.authorization)) {
        socket.write(
            'HTTP/1.1 401 Unauthorized\r\nWWW-Authenticate: Basic realm="vnc-portal"\r\nConnection: close\r\n\r\n',
        );
        socket.destroy();
        return;
    }
    const url = new URL(request.url, `http://${request.headers.host || 'localhost'}`);
    if (url.pathname.startsWith('/ws/vnc/')) {
        wss.handleUpgrade(request, socket, head, ws => {
            wss.emit('connection', ws, request);
        });
    } else {
        socket.destroy();
    }
});

wss.on('connection', async (ws, req) => {
    const url = new URL(req.url, `http://${req.headers.host || 'localhost'}`);
    const param = url.pathname.split('/').pop();

    // Confine the proxy to VNC ports that actually belong to a running VM.
    // The param may be a VM name, a display number, or a port, but in every
    // case we resolve it to a known VM's vncPort rather than trusting the
    // client-supplied number. This prevents the WebSocket from being abused as
    // an open TCP tunnel to arbitrary host/gateway ports (SSRF).
    let target;
    try {
        target = await resolveVncTarget(param);
    } catch (e) {
        ws.close(1011, 'Could not read the VM inventory');
        return;
    }
    if (ws.readyState !== ws.OPEN) return; // client gave up while we looked
    if (!target.port) {
        ws.close(1008, 'Target VM is not running or VNC port unknown');
        return;
    }
    const targetPort = target.port;
    const targetHost = target.host;

    console.log(`[WebSocket] New VNC connection requested for TCP port ${targetPort} on host ${targetHost}`);
    const tcpSocket = net.connect({ port: targetPort, host: targetHost }, () => {
        console.log(`[WebSocket] Connected to QEMU VNC Server on port ${targetPort}`);
    });
    // Framebuffer updates answer small requests: Nagle would hold them back
    // waiting for company. Matters when QEMU is a real hop away; ws already
    // does this on the browser-facing socket.
    tcpSocket.setNoDelay(true);

    // Stop reading from QEMU while the browser is behind, instead of queueing
    // frames in this process: an unbounded queue only turns into latency and
    // memory, and a VNC client that is behind wants the newest frame anyway.
    tcpSocket.on('data', data => {
        try {
            if (ws.readyState !== ws.OPEN) return;
            ws.send(data, () => {
                if (ws.bufferedAmount < WS_HIGH_WATER_BYTES && tcpSocket.isPaused()) tcpSocket.resume();
            });
            if (ws.bufferedAmount > WS_HIGH_WATER_BYTES) tcpSocket.pause();
        } catch (e) {}
    });

    ws.on('message', message => {
        try {
            if (!tcpSocket.destroyed) {
                tcpSocket.write(message);
            }
        } catch (e) {}
    });

    tcpSocket.on('close', () => {
        console.log(`[TCP] Connection closed for VNC port ${targetPort}`);
        if (ws.readyState === ws.OPEN) ws.close();
    });

    tcpSocket.on('error', err => {
        console.error(`[TCP Error] Port ${targetPort}:`, err.message);
        if (ws.readyState === ws.OPEN) ws.close(1011, 'TCP Connection Error');
    });

    ws.on('close', () => {
        console.log(`[WebSocket] Closed for VNC port ${targetPort}`);
        tcpSocket.destroy();
    });

    ws.on('error', () => {
        tcpSocket.destroy();
    });
});

// Build the first snapshot before serving. A failure here is not fatal; the
// portal starts and the next inventory-backed request tries again.
refreshVMInventory()
    .catch(err => {
        console.error(`[inventory] initial scan failed: ${err.message}`);
    })
    .then(() =>
        server.listen(PORT, LISTEN_ADDRESS, () => {
            console.log(`===================================================================`);
            const displayAddress = net.isIPv6(LISTEN_ADDRESS) ? `[${LISTEN_ADDRESS}]` : LISTEN_ADDRESS;
            console.log(`  NTPilot Portal running on https://${displayAddress}:${PORT}`);
            console.log(`  Config: ${PORTAL_CONFIG_FILE}`);
            console.log(`  VMs:    ${VMS_DIR}`);
            console.log(`  ISOs:   ${ISOS_DIR}`);
            const portalCreds = portalConfig().portal;
            const usingDefaults =
                portalCreds.username === CONFIG_DEFAULTS.portal.username &&
                portalCreds.password === CONFIG_DEFAULTS.portal.password;
            console.log(
                `  Basic auth user: ${portalCreds.username}` +
                    (usingDefaults ? ` (DEFAULT PASSWORD — change it in ${PORTAL_CONFIG_FILE})` : ''),
            );
            console.log(`===================================================================`);
        }),
    );
