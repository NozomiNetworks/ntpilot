'use strict';

const crypto = require('node:crypto');
const fs = require('node:fs');
const https = require('node:https');
const path = require('node:path');
const { execFile } = require('node:child_process');

function delay(ms) {
    return new Promise(resolve => setTimeout(resolve, ms));
}
function run(command, args, options = {}) {
    return new Promise((resolve, reject) =>
        execFile(
            command,
            args,
            { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024, ...options },
            (error, stdout, stderr) => {
                if (error) {
                    error.message = (stderr || stdout || error.message).trim();
                    reject(error);
                } else resolve(stdout);
            },
        ),
    );
}
function authHeader(username, password) {
    return `Basic ${Buffer.from(`${username}:${password}`).toString('base64')}`;
}

function jsonRequest({
    host,
    port,
    path: requestPath,
    method = 'GET',
    username,
    password,
    body,
    insecure = true,
    timeoutMs = 10000,
}) {
    return new Promise((resolve, reject) => {
        const data = body === undefined ? null : JSON.stringify(body);
        const req = https.request(
            {
                host,
                port,
                path: requestPath,
                method,
                rejectUnauthorized: !insecure,
                timeout: timeoutMs,
                headers: {
                    authorization: authHeader(username, password),
                    ...(data ? { 'content-type': 'application/json', 'content-length': Buffer.byteLength(data) } : {}),
                },
            },
            response => {
                let raw = '';
                response.on('data', chunk => {
                    raw += chunk;
                });
                response.on('end', () => {
                    let parsed;
                    try {
                        parsed = raw ? JSON.parse(raw) : {};
                    } catch (_) {
                        return reject(new Error(`Invalid JSON from ${host}:${port}${requestPath}`));
                    }
                    if (response.statusCode >= 400 || parsed.ok === false || parsed.success === false) {
                        const detail =
                            typeof parsed.error === 'string'
                                ? parsed.error
                                : parsed.error?.message || parsed.error?.code;
                        return reject(
                            Object.assign(new Error(detail || `HTTP ${response.statusCode} from ${requestPath}`), {
                                status: response.statusCode,
                                response: parsed,
                            }),
                        );
                    }
                    resolve(parsed.result === undefined ? parsed : parsed.result);
                });
            },
        );
        req.on('timeout', () => req.destroy(new Error(`Request timed out: ${requestPath}`)));
        req.on('error', reject);
        if (data) req.write(data);
        req.end();
    });
}

class RemoteUpdater {
    constructor(manager, options = {}) {
        const { insecure = false, portalHost, portalPort, pollMs = 2000, confirmBudgetMs = 420000 } = options;
        const portal = manager.config()?.portal || {};
        const configuredHost = portal.address || '127.0.0.1';
        this.manager = manager;
        this.insecure = insecure;
        this.portalHost = portalHost || (['0.0.0.0', '::'].includes(configuredHost) ? '127.0.0.1' : configuredHost);
        this.portalPort = portalPort || Number(process.env.PORT || portal.port || 8443);
        this.pollMs = pollMs;
        this.confirmBudgetMs = confirmBudgetMs;
    }
    service(machine, name) {
        return machine.services?.[name];
    }
    async portal(machine, service, requestPath, body, timeoutMs) {
        const config = this.manager.config();
        return jsonRequest({
            host: this.portalHost,
            port: this.portalPort,
            path: `/api/vms/${encodeURIComponent(machine.id)}/services/${service}${requestPath}`,
            method: body === undefined ? 'GET' : 'POST',
            username: config.portal.username,
            password: config.portal.password,
            body,
            insecure: this.insecure,
            timeoutMs,
        });
    }
    async watchdog(machine, requestPath, body, timeoutMs) {
        const service = this.service(machine, 'watchdog');
        if (!service) throw new Error(`No watchdog settings for '${machine.name}'.`);
        const inventory = await this.manager.inventory();
        const live = inventory.find(item => item.id === machine.id);
        if (!live || live.status !== 'RUNNING' || !live.ip)
            throw new Error(`Machine '${machine.name}' must be running with a known IP.`);
        return jsonRequest({
            host: live.ip,
            port: service.port,
            path: requestPath,
            method: body === undefined ? 'GET' : 'POST',
            username: service.username,
            password: service.password,
            body,
            insecure: this.insecure,
            timeoutMs,
        });
    }
    async verifyInstalled(machine, hashes) {
        const installed = (await this.watchdog(machine, '/api/v1/binaries', undefined, 10000)).binaries;
        for (const [name, expected] of Object.entries(hashes)) {
            if (installed?.[name]?.sha256 !== expected)
                throw new Error(`${machine.name}: ${name} hash was not installed.`);
        }
    }
    async ensureHealthy(machine) {
        await this.portal(machine, 'winexecutor', '/health', undefined, 10000);
        if (machine.role !== 'debugger') return;
        let status = await this.portal(machine, 'windbgremote', '/target/status', undefined, 15000);
        if (status.session_state !== 'attached') {
            await this.portal(machine, 'windbgremote', '/attach', {}, 120000);
            status = await this.portal(machine, 'windbgremote', '/target/status', undefined, 15000);
        }
        if (status.target_state === 'stopped')
            await this.portal(machine, 'windbgremote', '/target/resume', { timeout_ms: 10000 }, 30000);
    }
    artifacts(directory, role) {
        const names = [
            'watchdog.exe',
            'winexecutor.exe',
            ...(role === 'debugger' ? ['windbgremote.exe', 'dbgeng-rest.exe'] : []),
        ];
        const files = {},
            hashes = {};
        for (const name of names) {
            const data = fs.readFileSync(path.join(directory, name));
            hashes[name] = crypto.createHash('sha256').update(data).digest('hex');
            files[name] = { sha256: hashes[name], content_base64: data.toString('base64') };
        }
        return { files, hashes };
    }
    async deploy(machine, directory) {
        const { files, hashes } = this.artifacts(directory, machine.role);
        await this.watchdog(machine, '/health', undefined, 5000);
        if (machine.role === 'debugger') await this.portal(machine, 'windbgremote', '/detach', {}, 60000);
        const update = await this.watchdog(machine, '/api/v1/updates', { files }, 120000);
        const deadline = Date.now() + this.confirmBudgetMs;
        let acknowledged = false;
        while (Date.now() < deadline) {
            try {
                const state = await this.watchdog(machine, `/api/v1/updates/${update.id}`, undefined, 15000);
                if (['failed', 'rolled_back'].includes(state.state))
                    throw new Error(`${machine.name}: update ${state.state}: ${state.error || 'unknown error'}`);
                if (state.state === 'awaiting_confirmation' && !acknowledged) {
                    await this.watchdog(machine, '/health', undefined, 10000);
                    await this.portal(machine, 'winexecutor', '/health', undefined, 15000);
                    await this.verifyInstalled(machine, hashes);
                    await this.ensureHealthy(machine);
                    await this.watchdog(machine, `/api/v1/updates/${update.id}/confirm`, {}, 15000);
                    acknowledged = true;
                }
                if (state.state === 'complete') {
                    if (!acknowledged) throw new Error(`${machine.name}: update completed without confirmation.`);
                    return {
                        machine: machine.name,
                        id: machine.id,
                        role: machine.role,
                        update_id: update.id,
                        sha256: hashes,
                        state: 'complete',
                    };
                }
            } catch (error) {
                if (error.status && error.status !== 404) throw error;
                if (!error.status && !/ECONN|socket|timed out/i.test(error.message)) throw error;
            }
            await delay(this.pollMs);
        }
        throw new Error(`${machine.name}: confirmation deadline exceeded for ${update.id}; the update will roll back.`);
    }
}

async function buildArtifacts(
    directory,
    roles,
    { toolsDir = path.resolve(__dirname, '../../..', 'tools'), env = process.env } = {},
) {
    // go build runs from toolsDir, so a relative -o would land under tools/
    // while mkdir and the dbgeng-rest copy use the caller's directory.
    directory = path.resolve(directory);
    fs.mkdirSync(directory, { recursive: true });
    const buildEnv = { ...env, GOOS: 'windows', GOARCH: 'amd64', CGO_ENABLED: '0' };
    for (const name of ['watchdog', 'winexecutor', ...(roles.includes('debugger') ? ['windbgremote'] : [])]) {
        // -buildvcs=false as in tools/Makefile: stamping needs a git checkout
        // git trusts, and the guest binaries never read the stamp.
        const args = ['build', '-buildvcs=false', '-o', path.join(directory, `${name}.exe`), `./cmd/${name}`];
        await run(env.GO || 'go', args, {
            cwd: toolsDir,
            env: buildEnv,
        });
    }
    if (roles.includes('debugger')) {
        const native = path.join(directory, 'native');
        await run('cmake', [
            '-S',
            path.join(toolsDir, 'native/dbgeng-rest'),
            '-B',
            native,
            '-DCMAKE_SYSTEM_NAME=Windows',
            '-DCMAKE_CXX_COMPILER=x86_64-w64-mingw32-g++-posix',
        ]);
        await run('cmake', ['--build', native, '--target', 'dbgeng-rest', '-j', '2']);
        fs.copyFileSync(path.join(native, 'dbgeng-rest.exe'), path.join(directory, 'dbgeng-rest.exe'));
    }
}

module.exports = { RemoteUpdater, buildArtifacts, jsonRequest };
