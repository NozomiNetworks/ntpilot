'use strict';

const path = require('node:path');
const { VmManager } = require('./vm-manager');

const repoRoot = path.resolve(__dirname, '../../..');

function option(args, names, fallback) {
    for (let i = 0; i < args.length; i++) {
        const name = names.find(candidate => args[i] === candidate || args[i].startsWith(`${candidate}=`));
        if (!name) continue;
        const value = args[i] === name ? args[i + 1] : args[i].slice(name.length + 1);
        args.splice(i, args[i] === name ? 2 : 1);
        if (value === undefined || value === '') throw new Error(`${name} requires a value`);
        return value;
    }
    return fallback;
}

function context(argv) {
    const args = [...argv];
    const configFile = path.resolve(option(args, ['--config'], path.join(repoRoot, 'config', 'portal.yaml')));
    return { args, manager: new VmManager({ configFile, repoRoot }) };
}

async function managerMain(argv) {
    const { args, manager } = context(argv);
    const action = args.shift();
    if (!action || ['-h', '--help'].includes(action)) {
        process.stdout.write('Usage: vm-manager [--config FILE] {status|start|stop|reset|snapshot|config} [args...]\n');
        return;
    }
    let result;
    if (action === 'status') {
        const vms = await manager.inventory();
        if (args.includes('--json')) process.stdout.write(`${JSON.stringify(vms)}\n`);
        else {
            process.stdout.write(
                `${'STATUS'.padEnd(11)} ${'NAME'.padEnd(20)} ${'PID'.padEnd(10)} ${'VNC'.padEnd(8)} IP\n`,
            );
            for (const vm of vms)
                process.stdout.write(
                    `${vm.status.padEnd(11)} ${vm.name.padEnd(20)} ${String(vm.pid || '-').padEnd(10)} ${String(vm.vncPort || '-').padEnd(8)} ${vm.ip || 'unresolved'}\n`,
                );
        }
        return;
    }
    if (action === 'start') result = await manager.start(args[0]);
    else if (action === 'stop') result = await manager.stop(args[0]);
    else if (action === 'reset' || action === 'reboot') result = await manager.reset(args[0]);
    else if (action === 'snapshot') result = await manager.snapshot(args[0], args[1], args[2]);
    else if (action === 'config') {
        const subcommand = args.shift();
        const selector = args.shift();
        if (subcommand === 'show') {
            const machine = manager.find(selector);
            process.stdout.write(`${JSON.stringify(machine, null, args.includes('--json') ? 0 : 2)}\n`);
            return;
        }
        if (subcommand !== 'set') throw new Error('Usage: vm-manager config {show|set} <vm> [options]');
        const updates = {};
        for (const [names, field] of [
            [['--name'], 'name'],
            [['--audio'], 'audioDevice'],
            [['--role'], 'role'],
            [['--mac'], 'mac'],
        ]) {
            const value = option(args, names, undefined);
            if (value !== undefined) updates[field] = value;
        }
        const ram = option(args, ['--ram'], undefined);
        const cpus = option(args, ['--cpus', '--cpu'], undefined);
        if (ram !== undefined) updates.ramMb = Number(ram);
        if (cpus !== undefined) updates.vcpus = Number(cpus);
        if (args.length) throw new Error(`Unknown option: ${args[0]}`);
        if (!Object.keys(updates).length) throw new Error('No configuration changes requested.');
        result = { output: JSON.stringify(manager.update(selector, updates)) };
    } else throw new Error(`Unknown action: ${action}`);
    if (result && result.output) process.stdout.write(`${result.output.trim()}\n`);
}

async function createMain(argv) {
    const { args, manager } = context(argv);
    if (args.includes('-h') || args.includes('--help')) {
        process.stdout.write(
            'Usage: vm-create [--config FILE] <name> <iso> [--cpu N] [--ram MB] [--role ROLE] [--ip IP] [--debugger-ip IP] [--audio DEVICE] [--vnc N]\n',
        );
        return;
    }
    const name = args.shift();
    const iso = args.shift();
    const settings = {
        name,
        iso,
        role: option(args, ['--role'], 'default'),
        ip: option(args, ['--ip'], undefined),
        debuggerIp: option(args, ['--debugger-ip'], '192.168.100.100'),
        audioDevice: option(args, ['--audio'], 'none'),
        vcpus: Number(option(args, ['--cpus', '--cpu'], '4')),
        ramMb: Number(option(args, ['--ram', '--memory'], '4096')),
    };
    const display = option(args, ['--vnc', '--display'], undefined);
    if (display !== undefined) settings.vncDisplay = Number(display);
    if (!name || !iso || args.length) throw new Error('Invalid vm-create arguments; use --help.');
    const result = await manager.create(settings);
    process.stdout.write(`${result.output.trim()}\n`);
}

async function cloneMain(argv) {
    const { args, manager } = context(argv);
    if (args.includes('-h') || args.includes('--help')) {
        process.stdout.write('Usage: vm-clone [--config FILE] <source-name-or-id> <new-name>\n');
        return;
    }
    if (args.length !== 2) throw new Error('Usage: vm-clone [--config FILE] <source-name-or-id> <new-name>');
    const result = await manager.clone(args[0], args[1]);
    process.stdout.write(`${result.output.trim()}\n`);
}

async function run(kind, argv = process.argv.slice(2)) {
    try {
        if (kind === 'manager') await managerMain(argv);
        else if (kind === 'create') await createMain(argv);
        else if (kind === 'clone') await cloneMain(argv);
        else throw new Error(`Unknown CLI: ${kind}`);
    } catch (error) {
        process.stderr.write(`[ERROR] ${error.message}\n`);
        process.exitCode = 1;
    }
}

module.exports = { run, managerMain, createMain, cloneMain };
