import RFB from '/novnc/core/rfb.js';

// Inline SVG icons (kept here so button labels can be restored after spinners)
const ICON_MONITOR =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="3" width="20" height="14" rx="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg>';
const ICON_BUG =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m8 2 1.88 1.88"/><path d="M14.12 3.88 16 2"/><path d="M9 7.13v-1a3.003 3.003 0 1 1 6 0v1"/><path d="M12 20c-3.3 0-6-2.7-6-6v-3a4 4 0 0 1 4-4h4a4 4 0 0 1 4 4v3c0 3.3-2.7 6-6 6"/><path d="M12 20v-9"/><path d="M6.53 9C4.6 8.8 3 7.1 3 5"/><path d="M6 13H2"/><path d="M3 21c0-2.1 1.7-3.9 3.8-4"/><path d="M20.97 5c0 2.1-1.6 3.8-3.5 4"/><path d="M22 13h-4"/><path d="M17.2 17c2.1.1 3.8 1.9 3.8 4"/></svg>';
const ICON_TARGET =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="10"/><line x1="22" y1="12" x2="18" y2="12"/><line x1="6" y1="12" x2="2" y2="12"/><line x1="12" y1="6" x2="12" y2="2"/><line x1="12" y1="22" x2="12" y2="18"/></svg>';

// Role -> sidebar icon: bug = debugger host, crosshair = debug target, monitor = default
function roleIcon(role) {
    if (role === 'debugger') return ICON_BUG;
    if (role === 'debuggee' || role === 'debugee') return ICON_TARGET;
    return ICON_MONITOR;
}
const ICON_PLAY =
    '<svg viewBox="0 0 24 24" fill="currentColor" stroke="none"><polygon points="6 4 20 12 6 20 6 4"/></svg>';
const ICON_STOP =
    '<svg viewBox="0 0 24 24" fill="currentColor" stroke="none"><rect x="6" y="6" width="12" height="12" rx="1.5"/></svg>';
const ICON_RESET =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><polyline points="23 4 23 10 17 10"/><path d="M20.49 15a9 9 0 1 1-2.12-9.36L23 10"/></svg>';

let currentRFB = null;
let refreshInterval = null;
let allVMs = [];
// Inventories expose an immutable storage ID alongside the mutable unique name.
let selectedVMName = null;
let selectedVMId = null;
// Lifecycle actions are scoped to the immutable VM identity. A spinner for
// one VM must never leak into the toolbar when another VM is selected.
const vmActions = new Map();
// Break state per debugger IP (from /api/debug-states). Used to show a debuggee
// as "breaked" when its debugger has the target halted.
let debugStates = {};
// Server-probed guest service readiness, keyed by VM name. Missing state is
// intentionally treated as unavailable until the first health check completes.
let serviceStates = {};
let serviceStatesSeq = 0;
// During disruptive actions, do not accept a still-in-flight healthy response
// from the old guest state. Resets require each service to be observed down
// once and then healthy again before its command button can be re-enabled.
const serviceRecoveryGates = new Map();

function vmIdentity(vm) {
    return String((vm && (vm.id || vm.uuid || vm.name)) || '');
}

function findVM(ref) {
    return allVMs.find(vm => vmIdentity(vm) === String(ref) || vm.name === String(ref));
}

function selectedVM() {
    return findVM(selectedVMId || selectedVMName);
}

function vmRoute(vmOrRef) {
    const vm = typeof vmOrRef === 'object' ? vmOrRef : findVM(vmOrRef);
    return encodeURIComponent(vm ? vmIdentity(vm) : String(vmOrRef));
}

function vmAction(vmOrRef) {
    const vm = typeof vmOrRef === 'object' ? vmOrRef : findVM(vmOrRef);
    return vmActions.get(vm ? vmIdentity(vm) : String(vmOrRef)) || null;
}

function refreshSelectedVmControls() {
    const vm = selectedVM();
    if (!vm) return;
    updateCommandBar(vm);
    if (vm.status !== 'RUNNING') renderOfflineCard(vm);
}

// DOM Elements - Navigation & Stats
const statTotal = document.getElementById('stat-total');
const statRunning = document.getElementById('stat-running');
const statMemory = document.getElementById('stat-memory');

// DOM Elements - Sidebar
const vmList = document.getElementById('vm-list');
const inputSearchVm = document.getElementById('input-search-vm');
const vmContextMenu = document.getElementById('vm-context-menu');
const vmMenuSettings = document.getElementById('vm-menu-settings');
const vmMenuClone = document.getElementById('vm-menu-clone');
const vmMenuDelete = document.getElementById('vm-menu-delete');
let contextMenuVM = null;

// DOM Elements - Workspace Panes
const paneEmptyState = document.getElementById('pane-empty-state');
const paneActiveVm = document.getElementById('pane-active-vm');

// DOM Elements - Active VM Command Bar
const activeVmName = document.getElementById('active-vm-name');
const activeVmIp = document.getElementById('active-vm-ip');
const activeVmMac = document.getElementById('active-vm-mac');

const cmdBtnStart = document.getElementById('cmd-btn-start');
const cmdBtnStop = document.getElementById('cmd-btn-stop');
const cmdBtnReset = document.getElementById('cmd-btn-reset');
const cmdBtnSettings = document.getElementById('cmd-btn-settings');
const cmdBtnCtrlAltDel = document.getElementById('cmd-btn-ctrlaltdel');
const cmdBtnFullscreen = document.getElementById('cmd-btn-fullscreen');
const cmdBtnSnapshot = document.getElementById('cmd-btn-snapshot');
const cmdBtnConsole = document.getElementById('cmd-btn-console');
const cmdBtnFiles = document.getElementById('cmd-btn-files');
const cmdBtnPowershell = document.getElementById('cmd-btn-powershell');
const remoteDivider = document.getElementById('remote-divider');

// DOM Elements - Debugger Console Modal
const consoleModal = document.getElementById('console-modal');
const btnCloseConsole = document.getElementById('btn-close-console');
const consoleVmName = document.getElementById('console-vm-name');
const consoleOutput = document.getElementById('console-output');
const consoleSpinner = document.getElementById('console-spinner');
const consoleForm = document.getElementById('console-form');
const consoleInput = document.getElementById('console-input');
const consoleSend = document.getElementById('console-send');
const dbgConn = document.getElementById('dbg-conn');
const dbgConnText = document.getElementById('dbg-conn-text');
const dbgSessionVal = document.getElementById('dbg-session-val');
const dbgTargetVal = document.getElementById('dbg-target-val');
const dbgBtnAttach = document.getElementById('dbg-btn-attach');
const dbgBtnDetach = document.getElementById('dbg-btn-detach');
const dbgBtnBreak = document.getElementById('dbg-btn-break');
const dbgBtnGo = document.getElementById('dbg-btn-go');
const dbgBtnSettings = document.getElementById('dbg-btn-settings');

// DOM Elements - File Manager Modal
const filesModal = document.getElementById('files-modal');
const btnCloseFiles = document.getElementById('btn-close-files');
const filesVmName = document.getElementById('files-vm-name');
const fmConn = document.getElementById('fm-conn');
const fmConnText = document.getElementById('fm-conn-text');
const fmBtnSettings = document.getElementById('fm-btn-settings');
const fmBtnRefresh = document.getElementById('fm-btn-refresh');
const fmBtnUpload = document.getElementById('fm-btn-upload');
const fmFileInput = document.getElementById('fm-file-input');
const fmBtnUp = document.getElementById('fm-btn-up');
const fmPathForm = document.getElementById('fm-path-form');
const fmPathInput = document.getElementById('fm-path-input');
const fmListBody = document.getElementById('fm-list-body');
const fmEmpty = document.getElementById('fm-empty');
const fmSpinner = document.getElementById('fm-spinner');

// DOM Elements - PowerShell Console Modal
const psModal = document.getElementById('ps-modal');
const btnClosePs = document.getElementById('btn-close-ps');
const psVmName = document.getElementById('ps-vm-name');
const psConn = document.getElementById('ps-conn');
const psConnText = document.getElementById('ps-conn-text');
const psBtnSettings = document.getElementById('ps-btn-settings');
const psBtnStop = document.getElementById('ps-btn-stop');
const psOutput = document.getElementById('ps-output');
const psSpinner = document.getElementById('ps-spinner');
const psForm = document.getElementById('ps-form');
const psInput = document.getElementById('ps-input');
const psSend = document.getElementById('ps-send');

// DOM Elements - Unified machine/service configuration panel
const configModal = document.getElementById('config-modal');
const btnCloseConfig = document.getElementById('btn-close-config');
const btnCancelConfig = document.getElementById('btn-cancel-config');
const machineConfigForm = document.getElementById('machine-config-form');
const machineConfigName = document.getElementById('machine-config-name');
const machineNameHint = document.getElementById('machine-name-hint');
const machineConfigIpMode = document.getElementById('machine-config-ip-mode');
const machineConfigIp = document.getElementById('machine-config-ip');
const machineIpHint = document.getElementById('machine-ip-hint');
const machineDebuggerIpGroup = document.getElementById('machine-debugger-ip-group');
const machineConfigDebuggerIp = document.getElementById('machine-config-debugger-ip');
const machineDebuggerIpHint = document.getElementById('machine-debugger-ip-hint');
const machineConfigAudio = document.getElementById('machine-config-audio');
const machineAudioHint = document.getElementById('machine-audio-hint');
const machineConfigProgress = document.getElementById('machine-config-progress');
const btnSaveMachineConfig = document.getElementById('btn-save-machine-config');
const configTabMachine = document.getElementById('config-tab-machine');
const configTabServices = document.getElementById('config-tab-services');
const configMachinePanel = document.getElementById('config-machine-panel');
const configServicesPanel = document.getElementById('config-services-panel');
const servicesConfigForm = document.getElementById('services-config-form');
const serviceWatchdogUser = document.getElementById('service-watchdog-user');
const serviceWatchdogPass = document.getElementById('service-watchdog-pass');
const serviceWatchdogPort = document.getElementById('service-watchdog-port');
const serviceWatchdogHint = document.getElementById('service-watchdog-hint');
const serviceWxUser = document.getElementById('service-wx-user');
const serviceWxPass = document.getElementById('service-wx-pass');
const serviceWxPort = document.getElementById('service-wx-port');
const serviceWxHint = document.getElementById('service-wx-hint');
const serviceWdbgUser = document.getElementById('service-wdbg-user');
const serviceWdbgPass = document.getElementById('service-wdbg-pass');
const serviceWdbgPort = document.getElementById('service-wdbg-port');
const serviceWdbgTimeout = document.getElementById('service-wdbg-timeout');
const serviceWdbgHint = document.getElementById('service-wdbg-hint');
const serviceWdbgFieldset = document.getElementById('service-wdbg-fieldset');
const btnSaveServices = document.getElementById('btn-save-services');

// DOM Elements - Snapshot Modal
const snapshotModal = document.getElementById('snapshot-modal');
const btnCloseSnapshot = document.getElementById('btn-close-snapshot');
const snapshotVmName = document.getElementById('snapshot-vm-name');
const inputSnapshotName = document.getElementById('input-snapshot-name');
const btnCreateSnapshot = document.getElementById('btn-create-snapshot');
const snapshotListBody = document.getElementById('snapshot-list-body');
const snapshotEmpty = document.getElementById('snapshot-empty');

// DOM Elements - Host Stats Modal
const statsModal = document.getElementById('stats-modal');
const btnOpenStats = document.getElementById('btn-open-stats');
const btnCloseStats = document.getElementById('btn-close-stats');
const statsBody = document.getElementById('stats-body');

// DOM Elements - Viewport & Offline Card
const vncViewportContainer = document.getElementById('vnc-viewport-container');
const vmOfflineCard = document.getElementById('vm-offline-card');
const offlineDesc = document.getElementById('offline-desc');
const offlineBtnStart = document.getElementById('offline-btn-start');
const offlineSpecsGrid = document.getElementById('offline-specs-grid');
const vncCanvasWrapper = document.getElementById('vnc-canvas-wrapper');
const vncSpinner = document.getElementById('vnc-spinner');

// DOM Elements - Create VM Modal
const createModal = document.getElementById('create-modal');
const btnOpenCreate = document.getElementById('btn-open-create');
const btnCloseCreate = document.getElementById('btn-close-create');
const createForm = document.getElementById('create-form');
const selectIso = document.getElementById('select-iso');
const btnSubmitCreate = document.getElementById('btn-submit-create');
const selectRole = document.getElementById('select-role');
const inputIp = document.getElementById('input-ip');
const groupDebuggerIp = document.getElementById('group-debugger-ip');
const inputDebuggerIp = document.getElementById('input-debugger-ip');
const selectAudio = document.getElementById('select-audio');
const cloneModal = document.getElementById('clone-modal');
const cloneForm = document.getElementById('clone-form');
const cloneSourceName = document.getElementById('clone-source-name');
const cloneName = document.getElementById('clone-name');
const cloneError = document.getElementById('clone-error');
const cloneProgress = document.getElementById('clone-progress');
const cloneSpinner = document.getElementById('clone-spinner');
const cloneSubmitLabel = document.getElementById('clone-submit-label');
const btnCloseClone = document.getElementById('btn-close-clone');
const btnCancelClone = document.getElementById('btn-cancel-clone');
const btnSubmitClone = document.getElementById('btn-submit-clone');
let cloneSourceVM = null;

// DOM Elements - Toasts & Confirm Dialog
const toastStack = document.getElementById('toast-stack');
const confirmModal = document.getElementById('confirm-modal');
const confirmTitle = document.getElementById('confirm-title');
const confirmMessage = document.getElementById('confirm-message');
const btnConfirmOk = document.getElementById('btn-confirm-ok');
const btnConfirmCancel = document.getElementById('btn-confirm-cancel');
const btnCloseConfirm = document.getElementById('btn-close-confirm');
const chipIp = document.getElementById('chip-ip');
const chipMac = document.getElementById('chip-mac');

// Toast Notifications
const TOAST_ICONS = {
    success:
        '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/><polyline points="22 4 12 14.01 9 11.01"/></svg>',
    error: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="10"/><line x1="12" y1="8" x2="12" y2="12"/><line x1="12" y1="16" x2="12.01" y2="16"/></svg>',
    info: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="10"/><line x1="12" y1="16" x2="12" y2="12"/><line x1="12" y1="8" x2="12.01" y2="8"/></svg>',
};

function showToast(message, type = 'info', duration) {
    const ms = duration || (type === 'error' ? 6000 : 3500);
    const toast = document.createElement('div');
    toast.className = `toast toast-${type}`;
    toast.innerHTML = `<span class="toast-icon">${TOAST_ICONS[type] || TOAST_ICONS.info}</span><span>${escapeHtml(message)}</span>`;
    const dismiss = () => {
        if (toast.dataset.leaving) return;
        toast.dataset.leaving = '1';
        toast.classList.add('leaving');
        setTimeout(() => toast.remove(), 200);
    };
    toast.addEventListener('click', dismiss);
    toastStack.appendChild(toast);
    setTimeout(dismiss, ms);
}

// Styled replacement for window.confirm(); resolves to true/false
let confirmResolver = null;

function confirmDialog({ title = 'Are you sure?', message = '', confirmLabel = 'Confirm', danger = false }) {
    return new Promise(resolve => {
        if (confirmResolver) confirmResolver(false);
        confirmResolver = resolve;
        confirmTitle.textContent = title;
        confirmMessage.textContent = message;
        btnConfirmOk.querySelector('span').textContent = confirmLabel;
        btnConfirmOk.classList.toggle('btn-danger', danger);
        confirmModal.classList.add('active');
        btnConfirmOk.focus();
    });
}

function settleConfirm(result) {
    confirmModal.classList.remove('active');
    if (confirmResolver) {
        confirmResolver(result);
        confirmResolver = null;
    }
}

btnConfirmOk.addEventListener('click', () => settleConfirm(true));
btnConfirmCancel.addEventListener('click', () => settleConfirm(false));
btnCloseConfirm.addEventListener('click', () => settleConfirm(false));
confirmModal.addEventListener('click', e => {
    if (e.target === confirmModal) settleConfirm(false);
});
document.addEventListener('keydown', e => {
    if (e.key === 'Escape' && confirmModal.classList.contains('active')) settleConfirm(false);
});

// Click-to-copy for the IP / port chips in the command bar
async function copyText(text) {
    try {
        if (navigator.clipboard && window.isSecureContext) {
            await navigator.clipboard.writeText(text);
            return true;
        }
    } catch (e) {}
    try {
        const ta = document.createElement('textarea');
        ta.value = text;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        const ok = document.execCommand('copy');
        ta.remove();
        return ok;
    } catch (e) {
        return false;
    }
}

function wireCopyChip(chip, valueEl) {
    chip.addEventListener('click', async () => {
        const val = chip.dataset.copy;
        if (!val || valueEl.classList.contains('copied')) return;
        if (await copyText(val)) {
            const original = valueEl.textContent;
            valueEl.classList.add('copied');
            valueEl.textContent = 'Copied!';
            setTimeout(() => {
                valueEl.classList.remove('copied');
                valueEl.textContent = original;
            }, 1100);
        } else {
            showToast('Could not copy to clipboard', 'error');
        }
    });
}

wireCopyChip(chipIp, activeVmIp);
wireCopyChip(chipMac, activeVmMac);

function renderSidebarSkeleton(count = 3) {
    vmList.innerHTML = Array.from(
        { length: count },
        () => `
    <div class="skeleton-item">
      <div class="sk-block sk-icon"></div>
      <div class="sk-body">
        <div class="sk-block sk-line-wide"></div>
        <div class="sk-block sk-line-narrow"></div>
      </div>
    </div>`,
    ).join('');
}

function init() {
    renderSidebarSkeleton();
    fetchVMs();
    fetchDebugStates();
    fetchServiceStates();
    fetchSystemStats();
    fetchISOs();

    refreshInterval = setInterval(() => {
        fetchVMs(true);
        fetchDebugStates();
        fetchServiceStates();
        fetchSystemStats();
    }, 4000);
}

// This is a module script, so it is deferred. If the (large) noVNC import
// graph finishes loading only after DOMContentLoaded has already fired, a
// plain DOMContentLoaded listener would never run and the UI would stay empty.
// Guard on readyState so init() runs whether or not the event already passed.
if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
} else {
    init();
}

inputSearchVm.addEventListener('input', () => {
    renderSidebar(allVMs);
});

// Fetch VMs & Update State
async function fetchVMs(isBackground = false) {
    try {
        const res = await fetch('/api/vms');
        const data = await res.json();
        if (data.success) {
            allVMs = data.vms;
            updateStats(allVMs);
            renderSidebar(allVMs);

            // Auto-select first running VM (or first VM) if nothing is selected
            if (!selectedVMId && !selectedVMName && allVMs.length > 0) {
                const firstRunning = allVMs.find(v => v.status === 'RUNNING') || allVMs[0];
                selectVM(vmIdentity(firstRunning));
            } else if (selectedVMId || selectedVMName) {
                const currentVM = selectedVM();
                if (currentVM) {
                    updateCommandBar(currentVM);

                    // Handle dynamic status transitions
                    if (currentVM.status === 'RUNNING') {
                        if (vmOfflineCard.style.display !== 'none') {
                            vmOfflineCard.style.display = 'none';
                            vncCanvasWrapper.style.display = 'flex';
                        }
                        if (!currentRFB && !vmAction(currentVM)) {
                            openVNC(currentVM);
                        }
                    } else {
                        if (currentRFB) {
                            closeVNC();
                        }
                        if (vmOfflineCard.style.display !== 'block') {
                            vncCanvasWrapper.style.display = 'none';
                            vmOfflineCard.style.display = 'block';
                            renderOfflineCard(currentVM);
                        }
                    }
                } else {
                    // Selected VM was deleted
                    selectedVMName = null;
                    selectedVMId = null;
                    closeVNC();
                    paneActiveVm.style.display = 'none';
                    paneEmptyState.style.display = 'flex';
                }
            }
        }
    } catch (err) {
        if (!isBackground) console.error('Failed to fetch VMs:', err);
    }
}

function updateStats(vms) {
    statTotal.textContent = vms.length;
    const runningCount = vms.filter(v => v.status === 'RUNNING').length;
    statRunning.textContent = runningCount;
}

// Refresh per-debugger break state and re-render anything that depends on it.
// Runs on its own so a slow/unreachable debugger never delays the VM listing.
async function fetchDebugStates() {
    let states = {};
    try {
        const res = await fetch('/api/debug-states');
        const data = await res.json();
        if (data && data.success) states = data.debuggers || {};
    } catch (e) {
        states = {}; // treat as "no break info"; debuggees show plain status
    }
    // Only re-render when the break state actually changed, so the common case
    // (nothing attached) adds no extra sidebar rebuilds on top of the VM poll.
    const changed = JSON.stringify(states) !== JSON.stringify(debugStates);
    debugStates = states;
    if (changed && allVMs.length) {
        renderSidebar(allVMs);
        const sel = selectedVM();
        if (sel) updateCommandBar(sel);
    }
}

// Ask the portal to probe each guest service from the server. Keeping this
// separate from /api/vms prevents a booting guest from delaying the VM list.
async function fetchServiceStates() {
    const seq = ++serviceStatesSeq;
    let states = {};
    let receivedStates = false;
    try {
        const res = await fetch('/api/service-states', { cache: 'no-store' });
        const data = await res.json();
        if (data && data.success) {
            states = data.services || {};
            receivedStates = true;
        }
    } catch (e) {
        states = {};
    }
    if (seq !== serviceStatesSeq) return;

    if (receivedStates) applyServiceRecoveryGates(states);
    serviceStates = states;
    const selected = selectedVM();
    if (selected) updateCommandBar(selected);
    if (configVm) updateMachineConfigGates();
    updateServiceConfigGates();
}

function applyServiceRecoveryGates(states) {
    for (const [vmName, gate] of serviceRecoveryGates) {
        const next = states[vmName] || {};
        for (const service of Object.keys(gate)) {
            if (next[service] !== true) {
                gate[service] = true;
                next[service] = false;
            } else if (!gate[service]) {
                // This may still be the pre-reset service answering; keep it disabled.
                next[service] = false;
            } else {
                delete gate[service];
            }
        }
        states[vmName] = next;
        if (Object.keys(gate).length === 0) serviceRecoveryGates.delete(vmName);
    }
}

function beginServiceRecovery(vmName) {
    const vm = findVM(vmName);
    vmName = vm ? vm.name : String(vmName);
    const gate = {};
    if (vm && vm.role === 'debugger') gate.debugger = false;
    if (vm && (vm.role === 'debugger' || isDebuggeeRole(vm.role))) gate.fileManager = false;
    if (Object.keys(gate).length) serviceRecoveryGates.set(vmName, gate);
    invalidateServiceState(vmName);
}

function cancelServiceRecovery(vmName) {
    const vm = findVM(vmName);
    vmName = vm ? vm.name : String(vmName);
    serviceRecoveryGates.delete(vmName);
    invalidateServiceState(vmName);
    fetchServiceStates();
}

function invalidateServiceState(vmName) {
    // Ignore any health request that started before this power-state change.
    serviceStatesSeq += 1;
    const vm = findVM(vmName);
    vmName = vm ? vm.name : String(vmName || '');
    if (!vmName || !serviceStates[vmName]) return;
    serviceStates = {
        ...serviceStates,
        [vmName]: { debugger: false, fileManager: false },
    };
    const selected = allVMs.find(candidate => candidate.name === vmName);
    if (selected) updateCommandBar(selected);
}

// A debuggee is "breaked" when it is running and its debugger currently has an
// attached session with the target halted (target_state === 'stopped').
function isBreaked(vm) {
    if (!vm || !isDebuggeeRole(vm.role)) return false;
    if (vm.status !== 'RUNNING' || !vm.debuggerIp) return false;
    const bs = debugStates[vm.debuggerIp];
    return !!(bs && bs.reachable && bs.session_state === 'attached' && bs.target_state === 'stopped');
}

async function fetchSystemStats() {
    try {
        const res = await fetch('/api/system');
        const data = await res.json();
        if (data.success && data.memory) {
            const match = data.memory.match(/Mem:\s+([0-9]+)\s+([0-9]+)/);
            if (match) {
                const total = Math.round(parseInt(match[1]) / 1024);
                const used = Math.round(parseInt(match[2]) / 1024);
                statMemory.textContent = `${used} / ${total} GB`;
            }
        }
    } catch (e) {}
}

async function fetchISOs() {
    try {
        const res = await fetch('/api/isos');
        const data = await res.json();
        if (data.success && data.isos) {
            selectIso.innerHTML = '<option value="">-- Select Windows ISO --</option>';
            data.isos.forEach(iso => {
                const sizeGb = (iso.sizeBytes / (1024 * 1024 * 1024)).toFixed(1);
                const isoNameHtml = escapeHtml(iso.name);
                selectIso.innerHTML += `<option value="${isoNameHtml}">${isoNameHtml} (${sizeGb} GB)</option>`;
            });
        }
    } catch (e) {}
}

// Render Left Sidebar List
function isDebuggeeRole(role) {
    return role === 'debuggee' || role === 'debugee';
}

// A debugger's session state as a second status line under RUNNING, reading
// like it. Only the session is shown: the target flips between running and
// stopped constantly during a debugging session, which is noise on a card you
// are not looking at; it stays in the tooltip, and in the console's own pills.
// /api/debug-states polls every running debugger; until it has answered for
// this one there is nothing truthful to show, so the line is left out rather
// than guessed at.
function debuggerSessionLine(vm) {
    if (vm.status !== 'RUNNING' || !vm.ip) return '';
    const st = debugStates[vm.ip];
    if (!st) return '';

    let label;
    let severity;
    let tip;
    if (!st.reachable) {
        label = 'OFFLINE';
        severity = 'idle';
        tip = 'Debugger session: windbgremote is not reachable on this machine';
    } else if (st.authFailed) {
        label = 'AUTH FAILED';
        severity = 'bad';
        tip = 'Debugger session: windbgremote rejected the configured credentials';
    } else if (st.error) {
        label = 'ERROR';
        severity = 'warn';
        tip = 'Debugger session: windbgremote answered with an error';
    } else {
        const session = st.session_state || 'unknown';
        label = session.toUpperCase();
        // Reuse the console's own severity mapping, so a card and the modal never
        // disagree about what "starting" or "failed" means.
        severity = sessionPillClass(session).replace('state-', '');
        tip = `Debugger session: ${session} • target: ${st.target_state || 'unknown'}`;
    }
    // The label alone would be ambiguous next to the machine's own status, so
    // the tooltip always names what it describes.
    return (
        `<div class="item-status item-session status-session-${severity}" title="${escapeHtml(tip)}">` +
        `<span class="pulse-led"></span><span>${escapeHtml(label)}</span></div>`
    );
}

function buildVmItem(vm, { isChild = false, isLastChild = false } = {}) {
    const isRunning = vm.status === 'RUNNING';
    const isSelected = vmIdentity(vm) === (selectedVMId || selectedVMName);
    const breaked = isBreaked(vm);
    const statusClass = breaked ? 'status-breaked' : isRunning ? 'status-running' : 'status-stopped';
    const statusLabel = breaked ? 'BREAKED' : vm.status;
    const ramGb = Math.round(vm.ram / 1024);
    const diskGbVal = vm.diskBytes ? Math.round(vm.diskBytes / (1024 * 1024 * 1024)) : 0;
    const ipStr = vm.ip || 'Not assigned';
    const statusText = breaked ? `${vm.status} (breaked — halted by debugger)` : vm.status;
    const tooltipText = `VM: ${vm.name}\nRole: ${vm.role || 'default'}\nStatus: ${statusText}\nIP Address: ${ipStr}\nCPU: ${vm.cpu} vCPU\nRAM: ${ramGb} GB\nDisk Size: ${diskGbVal} GB (${vm.diskBytes ? vm.diskBytes.toLocaleString() + ' bytes' : '0 bytes'})`;

    const nameHtml = escapeHtml(vm.name);
    const roleHtml = escapeHtml(vm.role || 'default');
    const tooltipHtml = escapeHtml(tooltipText);
    const sessionLine = vm.role === 'debugger' ? debuggerSessionLine(vm) : '';
    const specsHtml = `<span class="item-specs" title="${tooltipHtml}">${vm.cpu} vCPU • ${ramGb} GB • ${diskGbVal} GB</span>`;
    const item = document.createElement('div');
    item.className = `vm-list-item ${isSelected ? 'active' : ''} ${isChild ? 'child' : ''}`;
    item.setAttribute('data-id', vmIdentity(vm));
    item.setAttribute('data-name', vm.name);
    item.setAttribute('title', tooltipText);
    item.tabIndex = 0;
    item.innerHTML = `
    ${isChild ? `<span class="tree-connector${isLastChild ? ' last' : ''}"></span>` : ''}
    <div class="item-icon" title="Role: ${roleHtml}">${roleIcon(vm.role)}</div>
    <div class="item-body">
      <div class="item-top-row">
        <span class="item-name" title="${tooltipHtml}">${nameHtml}</span>
      </div>
      <div class="item-bottom-row">
        <div class="item-status ${statusClass}">
          <span class="pulse-led"></span>
          <span>${escapeHtml(statusLabel)}</span>
        </div>
        ${sessionLine ? '' : specsHtml}
      </div>
      ${sessionLine ? `<div class="item-bottom-row item-session-row">${sessionLine}${specsHtml}</div>` : ''}
    </div>
  `;

    item.addEventListener('click', () => selectVM(vmIdentity(vm)));
    item.addEventListener('contextmenu', e => {
        e.preventDefault();
        openVMContextMenu(vm, e.clientX, e.clientY);
    });
    item.addEventListener('keydown', e => {
        if (e.key === 'ContextMenu' || (e.key === 'F10' && e.shiftKey)) {
            e.preventDefault();
            const rect = item.getBoundingClientRect();
            openVMContextMenu(vm, rect.left + 20, rect.top + 20);
        } else if (e.key === 'Enter' || e.key === ' ') {
            e.preventDefault();
            selectVM(vmIdentity(vm));
        }
    });
    return item;
}

function closeVMContextMenu() {
    vmContextMenu.classList.remove('active');
    contextMenuVM = null;
}

function openVMContextMenu(vm, x, y) {
    contextMenuVM = vm;
    vmMenuClone.disabled = vm.status === 'RUNNING';
    vmMenuClone.title = vmMenuClone.disabled ? 'Stop the machine before cloning it' : '';
    vmContextMenu.classList.add('active');
    const rect = vmContextMenu.getBoundingClientRect();
    vmContextMenu.style.left = `${Math.max(8, Math.min(x, window.innerWidth - rect.width - 8))}px`;
    vmContextMenu.style.top = `${Math.max(8, Math.min(y, window.innerHeight - rect.height - 8))}px`;
    vmMenuSettings.focus();
}

document.addEventListener('click', e => {
    if (!vmContextMenu.contains(e.target)) closeVMContextMenu();
});
document.addEventListener('keydown', e => {
    if (e.key === 'Escape') closeVMContextMenu();
});
vmList.addEventListener('scroll', closeVMContextMenu);

vmMenuSettings.addEventListener('click', () => {
    const vm = contextMenuVM;
    closeVMContextMenu();
    if (!vm) return;
    selectVM(vmIdentity(vm));
    openConfigPanel('machine');
});

vmMenuClone.addEventListener('click', () => {
    const vm = contextMenuVM;
    closeVMContextMenu();
    if (!vm || vm.status === 'RUNNING') return;
    cloneSourceVM = vm;
    cloneSourceName.textContent = vm.name;
    cloneName.value = `${vm.name}-copy`;
    cloneError.textContent = '';
    setCloneBusy(false);
    cloneModal.classList.add('active');
    cloneName.focus();
    cloneName.select();
});

function closeCloneModal() {
    if (btnSubmitClone.disabled) return;
    cloneModal.classList.remove('active');
    cloneSourceVM = null;
}

function setCloneBusy(busy) {
    btnSubmitClone.disabled = busy;
    btnCloseClone.disabled = busy;
    btnCancelClone.disabled = busy;
    cloneName.disabled = busy;
    cloneSpinner.hidden = !busy;
    cloneProgress.hidden = !busy;
    cloneSubmitLabel.textContent = busy ? 'Cloning…' : 'Clone machine';
    cloneForm.setAttribute('aria-busy', String(busy));
}

btnCloseClone.addEventListener('click', closeCloneModal);
btnCancelClone.addEventListener('click', closeCloneModal);
cloneModal.addEventListener('click', e => {
    if (e.target === cloneModal) closeCloneModal();
});
document.addEventListener('keydown', e => {
    if (e.key === 'Escape' && cloneModal.classList.contains('active')) closeCloneModal();
});

cloneForm.addEventListener('submit', async e => {
    e.preventDefault();
    const vm = cloneSourceVM;
    const name = cloneName.value.trim();
    if (!vm || !/^[A-Za-z0-9_-]+$/.test(name)) {
        cloneError.textContent = 'Use letters, numbers, hyphens, or underscores.';
        return;
    }
    setCloneBusy(true);
    cloneError.textContent = '';
    try {
        const res = await fetch(`/api/vms/${vmRoute(vm)}/clone`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ name }),
        });
        const data = await res.json();
        if (!res.ok || !data.success) throw new Error(data.error || 'Clone failed');
        cloneModal.classList.remove('active');
        cloneSourceVM = null;
        await fetchVMs();
        selectVM(data.vm.id);
        showToast(`Machine "${name}" cloned`, 'success');
    } catch (error) {
        cloneError.textContent = error.message;
    } finally {
        setCloneBusy(false);
    }
});

vmMenuDelete.addEventListener('click', async () => {
    const vm = contextMenuVM;
    closeVMContextMenu();
    if (!vm) return;
    const confirmed = await confirmDialog({
        title: `Delete ${vm.name}?`,
        message: `This will ${vm.status === 'RUNNING' ? 'power off the machine and ' : ''}permanently delete its disk, snapshots, and configuration. This cannot be undone.`,
        confirmLabel: 'Delete machine',
        danger: true,
    });
    if (!confirmed) return;
    try {
        const res = await fetch(`/api/vms/${vmRoute(vm)}`, { method: 'DELETE' });
        const data = await res.json();
        if (!res.ok || !data.success) throw new Error(data.error || 'Delete failed');
        if (selectedVMId === vmIdentity(vm)) {
            closeVNC();
            selectedVMId = null;
            selectedVMName = null;
        }
        await fetchVMs();
        if (!allVMs.length) {
            paneActiveVm.style.display = 'none';
            paneEmptyState.style.display = 'flex';
        }
        showToast(`Machine "${vm.name}" deleted`, 'success');
    } catch (error) {
        showToast(`Failed to delete machine: ${error.message}`, 'error');
    }
});

function renderSidebar(vms) {
    const query = inputSearchVm.value.trim().toLowerCase();
    const filtered = vms.filter(
        v => v.name.toLowerCase().includes(query) || (v.role && v.role.toLowerCase().includes(query)),
    );

    if (filtered.length === 0) {
        vmList.innerHTML = `
      <div style="text-align: center; padding: 2.5rem 1rem; color: var(--text-dim); font-size: 0.85rem;">
        No matching VMs found.
      </div>
    `;
        return;
    }

    // Two-level tree: debuggees nest under the debugger whose IP matches their
    // configured DEBUGGER_IP; everything else (debuggers, defaults, and orphan
    // debuggees) stays at the top level. While searching, the tree is flattened
    // and every match renders at the top level.
    const debuggersByIp = new Map();
    if (!query) {
        filtered.forEach(v => {
            if (v.role === 'debugger' && v.ip) debuggersByIp.set(v.ip, v);
        });
    }

    const childrenOf = new Map();
    const topLevel = [];
    filtered.forEach(v => {
        const parent = isDebuggeeRole(v.role) && v.debuggerIp ? debuggersByIp.get(v.debuggerIp) : null;
        if (parent && parent.name !== v.name) {
            if (!childrenOf.has(parent.name)) childrenOf.set(parent.name, []);
            childrenOf.get(parent.name).push(v);
        } else {
            topLevel.push(v);
        }
    });

    vmList.innerHTML = '';
    topLevel.forEach(vm => {
        vmList.appendChild(buildVmItem(vm));
        const children = childrenOf.get(vm.name) || [];
        children.forEach((child, i) => {
            vmList.appendChild(buildVmItem(child, { isChild: true, isLastChild: i === children.length - 1 }));
        });
    });
}

// Select VM & Switch Workspace
function selectVM(vmRef) {
    const vm = findVM(vmRef);
    if (!vm) return;

    const identity = vmIdentity(vm);
    const isSwitching = selectedVMId !== identity;
    if (isSwitching && currentRFB) {
        closeVNC();
    }

    selectedVMId = identity;
    selectedVMName = identity;
    paneEmptyState.style.display = 'none';
    paneActiveVm.style.display = 'flex';

    renderSidebar(allVMs);
    updateCommandBar(vm);

    if (vm.status === 'RUNNING') {
        vmOfflineCard.style.display = 'none';
        vncCanvasWrapper.style.display = 'flex';
        if (isSwitching || !currentRFB) {
            openVNC(vm);
        }
    } else {
        if (currentRFB) closeVNC();
        vncCanvasWrapper.style.display = 'none';
        vmOfflineCard.style.display = 'block';
        renderOfflineCard(vm);
    }
}

// Update Command Toolbar above VNC
function updateCommandBar(vm) {
    const isRunning = vm.status === 'RUNNING';
    const action = vmAction(vm);
    const actionBusy = !!action;

    activeVmName.textContent = vm.name;

    // Skip content updates while a "Copied!" flash is showing
    if (!activeVmIp.classList.contains('copied')) {
        activeVmIp.textContent = vm.ip || (isRunning ? '—' : 'DHCP');
    }
    // The MAC comes from portal.yaml, so it reads the same whether or not the
    // machine is running. 'N/A' is what the inventory reports when unset.
    const macVal = vm.mac && vm.mac !== 'N/A' ? vm.mac : '';
    if (!activeVmMac.classList.contains('copied')) {
        activeVmMac.textContent = `MAC: ${macVal || '—'}`;
    }

    const ipCopyable = vm.ip && !/^dhcp$/i.test(vm.ip);
    chipIp.dataset.copy = ipCopyable ? vm.ip : '';
    chipIp.classList.toggle('copyable', !!ipCopyable);
    chipIp.title = ipCopyable ? 'Click to copy IP address' : '';

    chipMac.dataset.copy = macVal;
    chipMac.classList.toggle('copyable', !!macVal);
    chipMac.title = macVal ? 'Click to copy MAC address' : '';

    // Command Button States
    cmdBtnStart.innerHTML =
        action === 'start' ? '<div class="spinner" style="width:14px;height:14px;border-width:2px;"></div>' : ICON_PLAY;
    cmdBtnStop.innerHTML =
        action === 'stop' ? '<div class="spinner" style="width:14px;height:14px;border-width:2px;"></div>' : ICON_STOP;
    cmdBtnReset.innerHTML =
        action === 'reset'
            ? '<div class="spinner" style="width:14px;height:14px;border-width:2px;"></div>'
            : ICON_RESET;
    cmdBtnStart.disabled = isRunning || actionBusy;
    cmdBtnStop.disabled = !isRunning || actionBusy;
    cmdBtnReset.disabled = !isRunning || actionBusy;
    cmdBtnCtrlAltDel.disabled = !isRunning || !currentRFB;
    cmdBtnFullscreen.disabled = !isRunning;
    cmdBtnSnapshot.disabled = actionBusy;

    // Debugger console is only meaningful for debugger machines, and only when
    // windbgremote has answered a server-side health check.
    const isDebugger = vm.role === 'debugger';
    // The file manager talks to winexecutor, which runs on both debugger and
    // debuggee machines and must independently pass its health check.
    const hasWinexec = isDebugger || isDebuggeeRole(vm.role);
    const vmServices = serviceStates[vm.name] || {};
    const debuggerReady = vmServices.debugger === true;
    // One winexecutor health check gates both winexecutor-backed panels. The
    // API field is still called fileManager, from when it had only one consumer.
    const winexecReady = vmServices.fileManager === true;

    cmdBtnConsole.style.display = isDebugger ? '' : 'none';
    cmdBtnConsole.disabled = !isRunning || actionBusy || !debuggerReady;
    cmdBtnConsole.title = !isRunning
        ? 'VM must be running to open the debugger console'
        : !debuggerReady
          ? 'Debugger service is not reachable yet'
          : 'Open debugger console';

    // A breaked debuggee is frozen by the debugger, so winexecutor cannot service
    // requests; disable both of its panels until the target resumes.
    const breaked = isBreaked(vm);
    const winexecBlocked = !isRunning || actionBusy || breaked || !winexecReady;

    cmdBtnFiles.style.display = hasWinexec ? '' : 'none';
    cmdBtnFiles.disabled = winexecBlocked;
    cmdBtnFiles.title = breaked
        ? 'File manager unavailable — the target is halted by the debugger'
        : !isRunning
          ? 'VM must be running to open the file manager'
          : !winexecReady
            ? 'WinExecutor service is not reachable yet'
            : 'Open file manager';

    cmdBtnPowershell.style.display = hasWinexec ? '' : 'none';
    cmdBtnPowershell.disabled = winexecBlocked;
    cmdBtnPowershell.title = breaked
        ? 'PowerShell unavailable — the target is halted by the debugger'
        : !isRunning
          ? 'VM must be running to open PowerShell'
          : !winexecReady
            ? 'WinExecutor service is not reachable yet'
            : 'Open PowerShell console';

    remoteDivider.style.display = hasWinexec ? '' : 'none';
}

// Render Offline Card
function renderOfflineCard(vm) {
    // Keep the power-on button in sync with the true action state. Without this
    // the button can stay disabled after a start attempt that leaves the VM
    // stopped, making subsequent clicks silently do nothing.
    if (vmAction(vm) === 'start') {
        offlineBtnStart.disabled = true;
        offlineBtnStart.innerHTML =
            '<div class="spinner" style="width:18px;height:18px;border-width:2px;"></div> Powering On...';
    } else {
        offlineBtnStart.disabled = false;
        offlineBtnStart.innerHTML = `${ICON_PLAY}<span>Power On</span>`;
    }
    offlineDesc.textContent = `Virtual Machine "${vm.name}" is currently powered off.`;
    const diskGb = vm.diskBytes ? `${Math.round(vm.diskBytes / (1024 * 1024 * 1024))} GB` : 'No disk configured';

    offlineSpecsGrid.innerHTML = `
    <div class="spec-item">
      <span class="spec-label">vCPUs & RAM</span>
      <span class="spec-val">${vm.cpu} Cores / ${vm.ram} MB</span>
    </div>
    <div class="spec-item">
      <span class="spec-label">Virtual Disk Image</span>
      <span class="spec-val">${diskGb}</span>
    </div>
    <div class="spec-item">
      <span class="spec-label">MAC Address</span>
      <span class="spec-val" style="font-size:0.8rem;">${vm.mac}</span>
    </div>
    <div class="spec-item">
      <span class="spec-label">Profile / Role</span>
      <span class="spec-val" style="text-transform:capitalize; color:var(--accent-indigo);">${vm.role || 'default'}</span>
    </div>
  `;
}

// VNC Client Management
function openVNC(vm) {
    if (currentRFB) return;

    vncSpinner.style.display = 'flex';
    Array.from(vncCanvasWrapper.children).forEach(el => {
        if (el !== vncSpinner) el.remove();
    });

    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const wsUrl = `${protocol}//${window.location.host}${vm.wsUrl}`;

    try {
        currentRFB = new RFB(vncCanvasWrapper, wsUrl);
        currentRFB.scaleViewport = true;
        currentRFB.resizeSession = false;
        currentRFB.clipViewport = false;

        currentRFB.addEventListener('connect', () => {
            console.log('Connected to VNC server!');
            vncSpinner.style.display = 'none';
            if (cmdBtnCtrlAltDel) cmdBtnCtrlAltDel.disabled = false;
        });

        currentRFB.addEventListener('disconnect', detail => {
            console.log('Disconnected from VNC server', detail);
            currentRFB = null;
            if (cmdBtnCtrlAltDel) cmdBtnCtrlAltDel.disabled = true;
            if ((selectedVMId || selectedVMName) === vmIdentity(vm)) {
                // Refresh VM state in case it stopped
                fetchVMs();
            }
        });
    } catch (err) {
        console.error(`Failed to initialize VNC client: ${err.message}`);
        closeVNC();
    }
}

function closeVNC() {
    if (currentRFB) {
        try {
            currentRFB.disconnect();
        } catch (e) {}
        currentRFB = null;
    }
    Array.from(vncCanvasWrapper.children).forEach(el => {
        if (el !== vncSpinner) el.remove();
    });
    vncSpinner.style.display = 'none';
    if (cmdBtnCtrlAltDel) cmdBtnCtrlAltDel.disabled = true;
}

// Action Button Listeners
cmdBtnStart.addEventListener('click', () => {
    if (selectedVMName) doStartVM(selectedVMName);
});
offlineBtnStart.addEventListener('click', () => {
    if (selectedVMName) doStartVM(selectedVMName);
});
cmdBtnStop.addEventListener('click', () => {
    if (selectedVMName) doStopVM(selectedVMName);
});
cmdBtnReset.addEventListener('click', () => {
    if (selectedVMName) doResetVM(selectedVMName);
});

cmdBtnCtrlAltDel.addEventListener('click', () => {
    if (currentRFB) {
        currentRFB.sendCtrlAltDel();
    }
});

cmdBtnFullscreen.addEventListener('click', () => {
    if (!document.fullscreenElement) {
        vncViewportContainer.requestFullscreen().catch(err => {
            showToast(`Fullscreen failed: ${err.message}`, 'error');
        });
    } else {
        document.exitFullscreen();
    }
});

async function doStartVM(name) {
    if (vmActions.has(String(name))) return;
    const label = (findVM(name) || {}).name || name;
    vmActions.set(String(name), 'start');
    invalidateServiceState(name);
    refreshSelectedVmControls();

    try {
        const res = await fetch(`/api/vms/${name}/start`, { method: 'POST' });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to start "${label}": ${data.error}`, 'error');
        } else {
            showToast(`"${label}" is powering on`, 'success');
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        setTimeout(() => {
            invalidateServiceState(name);
            vmActions.delete(String(name));
            refreshSelectedVmControls();
            fetchVMs();
            fetchServiceStates();
        }, 1500);
    }
}

async function doStopVM(name) {
    if (vmActions.has(String(name))) return;
    const label = (findVM(name) || {}).name || name;
    const ok = await confirmDialog({
        title: 'Power off machine',
        message: `Power off "${label}"? Any unsaved state in the guest will be lost.`,
        confirmLabel: 'Power Off',
        danger: true,
    });
    if (!ok) return;

    vmActions.set(String(name), 'stop');
    invalidateServiceState(name);
    refreshSelectedVmControls();
    closeVNC();

    try {
        const res = await fetch(`/api/vms/${name}/stop`, { method: 'POST' });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to stop "${label}": ${data.error}`, 'error');
        } else {
            showToast(`"${label}" powered off`, 'success');
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        setTimeout(() => {
            invalidateServiceState(name);
            vmActions.delete(String(name));
            refreshSelectedVmControls();
            fetchVMs();
            fetchServiceStates();
        }, 1500);
    }
}

async function doResetVM(name) {
    if (vmActions.has(String(name))) return;
    const label = (findVM(name) || {}).name || name;
    const ok = await confirmDialog({
        title: 'Reset machine',
        message: `Send a hard reset signal to "${label}"? This is equivalent to pressing the physical reset button.`,
        confirmLabel: 'Reset',
        danger: true,
    });
    if (!ok) return;

    vmActions.set(String(name), 'reset');
    beginServiceRecovery(name);
    refreshSelectedVmControls();

    let resetSucceeded = false;
    try {
        const res = await fetch(`/api/vms/${name}/reset`, { method: 'POST' });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to reset "${label}": ${data.error}`, 'error');
        } else {
            resetSucceeded = true;
            showToast(`Reset signal sent to "${label}"`, 'success');
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        setTimeout(() => {
            if (resetSucceeded) invalidateServiceState(name);
            else cancelServiceRecovery(name);
            vmActions.delete(String(name));
            refreshSelectedVmControls();
            fetchVMs();
            fetchServiceStates();
        }, 1200);
    }
}

// Snapshot Manager
function escapeHtml(str) {
    return String(str).replace(
        /[&<>"']/g,
        c => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' })[c],
    );
}

function openSnapshotModal() {
    if (!selectedVMName) return;
    snapshotVmName.textContent = (selectedVM() || {}).name || selectedVMName;
    inputSnapshotName.value = '';
    snapshotModal.classList.add('active');
    loadSnapshots();
}

function closeSnapshotModal() {
    snapshotModal.classList.remove('active');
}

async function loadSnapshots() {
    if (!selectedVMName) return;
    snapshotEmpty.style.display = 'none';
    snapshotListBody.innerHTML = `
    <tr><td colspan="4" style="text-align:center; padding:2rem;">
      <div class="spinner" style="width:22px;height:22px;border-width:2px;margin:0 auto;"></div>
    </td></tr>`;

    try {
        const res = await fetch(`/api/vms/${selectedVMName}/snapshots`);
        const data = await res.json();
        if (!data.success) {
            snapshotListBody.innerHTML = `<tr><td colspan="4" style="text-align:center;color:#fb7185;padding:1.5rem;">${escapeHtml(data.error || 'Failed to load snapshots')}</td></tr>`;
            return;
        }
        renderSnapshots(data.snapshots || []);
    } catch (e) {
        snapshotListBody.innerHTML = `<tr><td colspan="4" style="text-align:center;color:#fb7185;padding:1.5rem;">Network error: ${escapeHtml(e.message)}</td></tr>`;
    }
}

function relativeTime(dateStr) {
    const d = new Date(String(dateStr).replace(' ', 'T'));
    if (isNaN(d.getTime())) return '';
    const secs = Math.round((Date.now() - d.getTime()) / 1000);
    if (secs < 45) return 'just now';
    const mins = Math.round(secs / 60);
    if (mins < 60) return `${mins} min ago`;
    const hours = Math.round(mins / 60);
    if (hours < 24) return `${hours} hour${hours === 1 ? '' : 's'} ago`;
    const days = Math.round(hours / 24);
    if (days < 30) return `${days} day${days === 1 ? '' : 's'} ago`;
    const months = Math.round(days / 30);
    if (months < 12) return `${months} month${months === 1 ? '' : 's'} ago`;
    const years = Math.round(months / 12);
    return `${years} year${years === 1 ? '' : 's'} ago`;
}

function renderSnapshots(snapshots) {
    snapshotListBody.innerHTML = '';
    if (snapshots.length === 0) {
        snapshotEmpty.style.display = 'block';
        return;
    }
    snapshotEmpty.style.display = 'none';

    const tagCounts = new Map();
    for (const snap of snapshots) tagCounts.set(snap.tag, (tagCounts.get(snap.tag) || 0) + 1);
    snapshots.forEach(snap => {
        const tag = escapeHtml(snap.tag);
        const duplicated = tagCounts.get(snap.tag) > 1;
        const rel = relativeTime(snap.date);
        const tr = document.createElement('tr');
        tr.innerHTML = `
      <td><span class="snap-name">${tag}</span>${duplicated ? ` <span class="snap-meta">(ID ${escapeHtml(snap.id)}, duplicate)</span>` : ''}</td>
      <td class="snap-meta">${escapeHtml(snap.vmSize || '-')}</td>
      <td class="snap-meta">${escapeHtml(snap.date || '-')}${rel ? ` <span class="snap-rel">(${escapeHtml(rel)})</span>` : ''}</td>
      <td>
        <div class="snap-actions">
          <button class="btn-snap-sm btn-snap-restore" data-tag="${tag}">Restore</button>
          <button class="btn-snap-sm btn-snap-delete" data-tag="${tag}">Delete</button>
        </div>
      </td>`;
        const restoreBtn = tr.querySelector('.btn-snap-restore');
        const deleteBtn = tr.querySelector('.btn-snap-delete');
        restoreBtn.addEventListener('click', () => doRestoreSnapshot(snap.tag, restoreBtn));
        deleteBtn.addEventListener('click', () => doDeleteSnapshot(snap.tag, deleteBtn, duplicated ? snap.id : null));
        snapshotListBody.appendChild(tr);
    });
}

// Snapshot actions run qemu-img or QMP against a disk image that is tens of
// gigabytes, so they take seconds. Without this the row sat completely inert
// and the first sign anything had happened was the toast at the end.
function setSnapshotActionsBusy(busy) {
    snapshotModal.querySelectorAll('.btn-snap-sm').forEach(button => {
        button.disabled = busy;
    });
    btnCreateSnapshot.disabled = busy;
    inputSnapshotName.disabled = busy;
}

// Puts a spinner in the button that was clicked and returns the undo, so the
// caller restores it in a finally rather than reconstructing the label.
function markSnapshotButtonBusy(button, label) {
    if (!button) return () => {};
    const original = button.innerHTML;
    button.classList.add('is-busy');
    button.innerHTML = `<div class="spinner"></div><span>${escapeHtml(label)}</span>`;
    return () => {
        button.classList.remove('is-busy');
        button.innerHTML = original;
    };
}

async function doCreateSnapshot() {
    if (!selectedVMName) return;
    const name = inputSnapshotName.value.trim();
    if (!name) {
        showToast('Please enter a snapshot name.', 'error');
        return;
    }
    if (!/^[a-zA-Z0-9_.-]+$/.test(name)) {
        showToast('Invalid snapshot name: only letters, numbers, dots, hyphens, and underscores are allowed.', 'error');
        return;
    }

    // Also locks the row actions: a delete or restore started mid-create would
    // run a second qemu-img against the same disk image.
    setSnapshotActionsBusy(true);
    btnCreateSnapshot.innerHTML =
        '<div class="spinner" style="width:16px;height:16px;border-width:2px;"></div><span>Creating...</span>';
    try {
        const res = await fetch(`/api/vms/${selectedVMName}/snapshots`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ snapshot: name }),
        });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to create snapshot: ${data.error}`, 'error');
        } else {
            showToast(`Snapshot "${name}" created`, 'success');
            inputSnapshotName.value = '';
            loadSnapshots();
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        setSnapshotActionsBusy(false);
        btnCreateSnapshot.innerHTML = '<span>+ Create Snapshot</span>';
    }
}

async function doRestoreSnapshot(tag, button) {
    if (!selectedVMName) return;
    const vmName = selectedVMName;
    const ok = await confirmDialog({
        title: 'Restore snapshot',
        message: `Restore snapshot "${tag}"? Any unsaved state on "${vmName}" will be discarded.`,
        confirmLabel: 'Restore',
        danger: true,
    });
    if (!ok) return;

    beginServiceRecovery(vmName);
    const endBusy = markSnapshotButtonBusy(button, 'Restoring...');
    setSnapshotActionsBusy(true);
    let restoreSucceeded = false;
    try {
        const res = await fetch(`/api/vms/${vmName}/snapshots/${encodeURIComponent(tag)}/restore`, { method: 'POST' });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to restore snapshot: ${data.error}`, 'error');
        } else {
            restoreSucceeded = true;
            showToast(`Snapshot "${tag}" restored on "${vmName}"`, 'success');
            closeSnapshotModal();
            // loadvm has completed when the restore request returns. Discard every
            // probe from before that boundary, then require a fresh post-restore
            // health response before enabling either service button.
            serviceRecoveryGates.delete(vmName);
            invalidateServiceState(vmName);
            fetchVMs();
            fetchServiceStates();
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        endBusy();
        setSnapshotActionsBusy(false);
        if (!restoreSucceeded) cancelServiceRecovery(vmName);
    }
}

async function doDeleteSnapshot(tag, button, duplicateId = null) {
    if (!selectedVMName) return;
    const ok = await confirmDialog({
        title: 'Delete snapshot',
        message: `Delete snapshot "${tag}"${duplicateId ? ` (ID ${duplicateId})` : ''}? This cannot be undone.`,
        confirmLabel: 'Delete',
        danger: true,
    });
    if (!ok) return;

    const endBusy = markSnapshotButtonBusy(button, 'Deleting...');
    setSnapshotActionsBusy(true);
    try {
        const endpoint = duplicateId
            ? `/api/vms/${selectedVMName}/snapshots/id/${encodeURIComponent(duplicateId)}`
            : `/api/vms/${selectedVMName}/snapshots/${encodeURIComponent(tag)}`;
        const res = await fetch(endpoint, {
            method: 'DELETE',
        });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to delete snapshot: ${data.error}`, 'error');
        } else {
            showToast(`Snapshot "${tag}" deleted`, 'success');
            // Awaited so the spinner stays up until the refreshed list replaces the
            // row, instead of blinking back to "Delete" on a snapshot that is gone.
            await loadSnapshots();
        }
    } catch (e) {
        showToast(`Network error: ${e.message}`, 'error');
    } finally {
        endBusy();
        setSnapshotActionsBusy(false);
    }
}

cmdBtnSnapshot.addEventListener('click', openSnapshotModal);
btnCloseSnapshot.addEventListener('click', closeSnapshotModal);
btnCreateSnapshot.addEventListener('click', doCreateSnapshot);
inputSnapshotName.addEventListener('keydown', e => {
    if (e.key === 'Enter') {
        e.preventDefault();
        doCreateSnapshot();
    }
});
snapshotModal.addEventListener('click', e => {
    if (e.target === snapshotModal) closeSnapshotModal();
});

// ---------------------------------------------------------------------------
// Debugger Console
// windbgremote may be offline, mid-attach, or the target may be running, so
// every interaction reads current status and degrades gracefully. Per-VM
// output history is retained across open/close.
// ---------------------------------------------------------------------------
const CONSOLE_HISTORY_CAP = 800;
const consoleHistory = new Map(); // vmName -> [{ type, text }]
const consoleCmdHistory = new Map(); // vmName -> [command strings]
let consoleVM = null;
let consolePollTimer = null;
let consoleActionBusy = false;
let consoleReachable = false;
let consoleSession = null;
let consoleCmdIndex = -1;
let consoleStatusSeq = 0; // guards against out-of-order status responses
let consoleStatusPending = false;

function openConsoleModal() {
    if (!selectedVMName) return;
    consoleVM = selectedVMName;
    consoleVmName.textContent = consoleVM;
    consoleCmdIndex = -1;
    renderConsoleHistory();
    consoleModal.classList.add('active');
    // Reset live indicators to a neutral "checking" state until the first poll.
    consoleReachable = false;
    consoleSession = null;
    dbgConn.className = 'dbg-conn';
    dbgConnText.textContent = 'Checking…';
    setDbgPill(dbgSessionVal, '—', 'state-idle');
    setDbgPill(dbgTargetVal, '—', 'state-idle');
    updateConsoleControls();
    refreshConsoleStatus(true);
    startConsolePolling();
}

function closeConsoleModal() {
    stopConsolePolling();
    consoleModal.classList.remove('active');
}

function startConsolePolling() {
    stopConsolePolling();
    consolePollTimer = setInterval(() => {
        if (!consoleActionBusy) refreshConsoleStatus();
    }, 2500);
}

function stopConsolePolling() {
    if (consolePollTimer) {
        clearInterval(consolePollTimer);
        consolePollTimer = null;
    }
}

function getConsoleLog(name) {
    if (!consoleHistory.has(name)) consoleHistory.set(name, []);
    return consoleHistory.get(name);
}

function appendConsole(type, text) {
    if (!consoleVM) return;
    const log = getConsoleLog(consoleVM);
    log.push({ type, text });
    if (log.length > CONSOLE_HISTORY_CAP) log.splice(0, log.length - CONSOLE_HISTORY_CAP);

    // Auto-scroll only when the user is already near the bottom.
    const nearBottom = consoleOutput.scrollHeight - consoleOutput.scrollTop - consoleOutput.clientHeight < 40;
    const line = document.createElement('span');
    line.className = `console-line ${type}`;
    line.textContent = text;
    consoleOutput.appendChild(line);
    if (nearBottom) consoleOutput.scrollTop = consoleOutput.scrollHeight;
}

function renderConsoleHistory() {
    const log = consoleHistory.get(consoleVM) || [];
    consoleOutput.innerHTML = '';
    log.forEach(({ type, text }) => {
        const line = document.createElement('span');
        line.className = `console-line ${type}`;
        line.textContent = text;
        consoleOutput.appendChild(line);
    });
    consoleOutput.scrollTop = consoleOutput.scrollHeight;
}

function setDbgPill(el, text, cls) {
    el.textContent = text;
    el.className = `dbg-pill-val ${cls}`;
}

function sessionPillClass(s) {
    if (s === 'attached') return 'state-good';
    if (s === 'starting' || s === 'disconnected') return 'state-warn';
    if (s === 'failed') return 'state-bad';
    return 'state-idle';
}

function targetPillClass(t) {
    if (t === 'running') return 'state-good';
    if (t === 'stopped') return 'state-warn';
    if (t === 'unresponsive') return 'state-bad';
    return 'state-idle';
}

function applyConsoleStatus(data) {
    if (data && data.unreachable) {
        consoleReachable = false;
        consoleSession = null;
        dbgConn.className = 'dbg-conn offline';
        dbgConnText.textContent = 'offline';
        dbgConn.title = data.error ? `${data.error}\n\nCheck the debugger connection settings (gear icon).` : '';
        setDbgPill(dbgSessionVal, '—', 'state-idle');
        setDbgPill(dbgTargetVal, '—', 'state-idle');
    } else if (data && data.success) {
        const r = data.result || {};
        consoleReachable = true;
        consoleSession = r.session_state || 'unknown';
        const target = r.target_state || 'unknown';
        const degraded = consoleSession === 'failed' || target === 'unresponsive';
        dbgConn.className = degraded ? 'dbg-conn warn' : 'dbg-conn online';
        dbgConnText.textContent = degraded ? 'degraded' : 'online';
        setDbgPill(dbgSessionVal, consoleSession, sessionPillClass(consoleSession));
        setDbgPill(dbgTargetVal, target, targetPillClass(target));
    } else {
        // Reachable portal, but windbgremote returned an error envelope.
        consoleReachable = true;
        consoleSession = null;
        dbgConn.className = 'dbg-conn warn';
        dbgConnText.textContent = data && data.error ? `Error: ${data.error}` : 'Error querying debugger';
        setDbgPill(dbgSessionVal, '—', 'state-idle');
        setDbgPill(dbgTargetVal, '—', 'state-idle');
    }
    updateConsoleControls();
}

function updateConsoleControls() {
    const target = dbgTargetVal.textContent;
    const attached = consoleReachable && consoleSession === 'attached';
    // A degraded session/target can be recovered by re-attaching, so keep Attach
    // enabled in that case even though a session is nominally present.
    const degraded = consoleSession === 'failed' || target === 'unresponsive';
    const canAttach = !consoleActionBusy && (consoleSession !== 'attached' || degraded);
    const canDetach = !consoleActionBusy && consoleReachable && consoleSession && consoleSession !== 'detached';

    dbgBtnAttach.disabled = !canAttach;
    dbgBtnDetach.disabled = !canDetach;
    dbgBtnBreak.disabled = consoleActionBusy || !attached || target !== 'running';
    dbgBtnGo.disabled = consoleActionBusy || !attached || target !== 'stopped';

    // kd commands need an attached session with a halted (stopped) target.
    const canType = !consoleActionBusy && attached && target === 'stopped';
    consoleInput.disabled = !canType;
    consoleSend.disabled = !canType;
    consoleInput.placeholder = !consoleReachable
        ? 'Debugger executor is offline'
        : !attached
          ? 'Attach a session to run commands'
          : target === 'stopped'
            ? 'Type a kd command and press Enter'
            : 'Break into the target to run commands';
}

function setConsoleBusy(busy) {
    consoleActionBusy = busy;
    consoleSpinner.hidden = !busy;
    updateConsoleControls();
}

// force=true bypasses the "already polling" guard (used after settings changes
// and control actions). A sequence token ensures only the most recently issued
// request updates the UI, so a slow response to a stale host cannot clobber a
// newer one.
async function refreshConsoleStatus(force = false) {
    if (!consoleVM) return;
    if (consoleStatusPending && !force) return;
    const seq = ++consoleStatusSeq;
    const vmAtStart = consoleVM;
    consoleStatusPending = true;
    let data;
    try {
        const res = await fetch(`/api/vms/${consoleVM}/debugger/status`);
        data = await res.json();
    } catch (e) {
        data = { unreachable: true, error: e.message };
    }
    consoleStatusPending = false;
    // Ignore if a newer request superseded this one, or the VM/modal changed.
    if (seq !== consoleStatusSeq || vmAtStart !== consoleVM) return;
    applyConsoleStatus(data);
}

// Shared driver for the attach/detach/break/go control buttons. Progress and
// errors surface via the output spinner and toasts; the console output pane is
// reserved for actual windbg output.
async function consoleAction(path, { fail }) {
    if (consoleActionBusy || !consoleVM) return;
    setConsoleBusy(true);
    try {
        const res = await fetch(`/api/vms/${consoleVM}/debugger/${path}`, { method: 'POST' });
        const data = await res.json();
        if (data.success) {
            // Success is reflected by the refreshed Session/Target pills.
        } else if (data.unreachable) {
            showToast(`${fail} — windbgremote unreachable. Is the debugger VM up? Check connection settings.`, 'error');
        } else {
            showToast(`${fail}: ${data.code ? data.code + ' — ' : ''}${data.error || 'operation failed.'}`, 'error');
        }
    } catch (e) {
        showToast(`${fail}: network error (${e.message}).`, 'error');
    } finally {
        setConsoleBusy(false);
        refreshConsoleStatus(true);
    }
}

// POST a command to one of the debugger command endpoints ('command' or 'step')
// and return the parsed response envelope.
function postConsoleCommand(endpoint, command) {
    return fetch(`/api/vms/${consoleVM}/debugger/${endpoint}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ command }),
    }).then(res => res.json());
}

function renderConsoleCommandResult(data) {
    if (data.success) {
        const r = data.result || {};
        if (r.output && r.output.length) {
            appendConsole('output', r.output.replace(/\s+$/, ''));
        } else {
            appendConsole('system', '(no output)');
        }
        if (r.timed_out) appendConsole('error', '(command timed out on the debugger)');
    } else if (data.unreachable) {
        appendConsole('error', `windbgremote unreachable (${data.error || 'no response'}) — the command was not run.`);
    } else if (data.code === 'TARGET_NOT_STOPPED') {
        appendConsole('error', 'Target is running; commands need a halted target.');
        appendConsole('system', 'Press "Break" to halt the target, then re-run the command.');
    } else if (data.code === 'SESSION_NOT_READY') {
        appendConsole('error', 'No debugger session. Press "Attach" first.');
    } else if (data.code === 'COMMAND_REJECTED') {
        appendConsole('error', `Command rejected: ${data.error}`);
    } else {
        appendConsole('error', `${data.code ? data.code + ': ' : ''}${data.error || 'Command failed.'}`);
    }
}

async function sendConsoleCommand(command) {
    if (consoleActionBusy || !consoleVM) return;
    appendConsole('cmd', command);
    const hist = consoleCmdHistory.get(consoleVM) || [];
    if (hist[hist.length - 1] !== command) hist.push(command);
    consoleCmdHistory.set(consoleVM, hist);
    consoleCmdIndex = -1;

    setConsoleBusy(true);
    try {
        // A bare `g` resumes target execution, which /command refuses. Route it to
        // the dedicated resume endpoint instead, same as the "Go" button. Only the
        // bare form maps to resume; variants with arguments (`g <addr>`, `gu`, ...)
        // still go to /command and surface windbgremote's own answer.
        if (/^g$/i.test(command)) {
            const res = await fetch(`/api/vms/${consoleVM}/debugger/resume`, { method: 'POST' });
            const data = await res.json();
            if (data.success) {
                appendConsole('system', 'Target resumed.');
            } else {
                renderConsoleCommandResult(data);
            }
            return;
        }
        let data = await postConsoleCommand('command', command);
        // Step/trace commands (t, p, pt, tt, pa, wt) resume execution and are
        // handled by windbgremote's separate /step endpoint; /command rejects them
        // and points at /step, so transparently retry there instead of surfacing
        // the rejection to the user.
        if (!data.success && data.code === 'COMMAND_REJECTED' && /\/step\b/.test(data.error || '')) {
            data = await postConsoleCommand('step', command);
        }
        renderConsoleCommandResult(data);
    } catch (e) {
        appendConsole('error', `Network error: ${e.message}`);
    } finally {
        setConsoleBusy(false);
        // Return focus to the prompt so the next command can be typed right away.
        if (!consoleInput.disabled) consoleInput.focus();
        refreshConsoleStatus(true);
    }
}

cmdBtnConsole.addEventListener('click', openConsoleModal);
btnCloseConsole.addEventListener('click', closeConsoleModal);
consoleModal.addEventListener('click', e => {
    if (e.target === consoleModal) closeConsoleModal();
});

dbgBtnAttach.addEventListener('click', () => consoleAction('attach', { fail: 'Attach failed' }));
dbgBtnDetach.addEventListener('click', () => consoleAction('detach', { fail: 'Detach failed' }));
dbgBtnBreak.addEventListener('click', () => consoleAction('interrupt', { fail: 'Break failed' }));
dbgBtnGo.addEventListener('click', () => consoleAction('resume', { fail: 'Resume failed' }));

consoleForm.addEventListener('submit', e => {
    e.preventDefault();
    const command = consoleInput.value.trim();
    if (!command || consoleInput.disabled) return;
    consoleInput.value = '';
    sendConsoleCommand(command);
});

// Up/Down arrows recall previous commands for the active VM.
consoleInput.addEventListener('keydown', e => {
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return;
    const hist = consoleCmdHistory.get(consoleVM) || [];
    if (hist.length === 0) return;
    e.preventDefault();
    if (consoleCmdIndex === -1) consoleCmdIndex = hist.length;
    if (e.key === 'ArrowUp') consoleCmdIndex = Math.max(0, consoleCmdIndex - 1);
    else consoleCmdIndex = Math.min(hist.length, consoleCmdIndex + 1);
    consoleInput.value = consoleCmdIndex >= hist.length ? '' : hist[consoleCmdIndex];
    consoleInput.setSelectionRange(consoleInput.value.length, consoleInput.value.length);
});

// ---------------------------------------------------------------------------
// File Manager
// Talks to winexecutor via the portal (never the browser directly). winexecutor
// may be offline or the VM booting, so every call degrades gracefully. Browsing
// starts at the folder last visited on that VM, or C:\ the first time; an empty
// path shows the drive list ("This PC").
// ---------------------------------------------------------------------------
const FM_HOME = 'C:\\';

let fmVM = null;
let fmPath = FM_HOME;
let fmParent = null;
let fmReachable = false;
let fmBusy = false;
let fmLoadSeq = 0; // guards against out-of-order list responses

// Last folder we successfully listed on each VM, so reopening the modal lands
// where the user left off instead of back at C:\. Keyed by VM because the
// machines have unrelated filesystems. Only successful listings are recorded;
// a remembered folder that has since gone away falls back to FM_HOME on open.
const fmLastPath = new Map();

const FILE_ICON =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/></svg>';
const FOLDER_ICON =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>';
const DRIVE_ICON =
    '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="14" width="20" height="8" rx="2"/><line x1="6" y1="18" x2="6.01" y2="18"/><path d="M6 14V4a2 2 0 0 1 2-2h8a2 2 0 0 1 2 2v10"/></svg>';

function openFilesModal() {
    if (!selectedVMName) return;
    fmVM = selectedVMName;
    filesVmName.textContent = fmVM;
    filesModal.classList.add('active');
    fmReachable = false;
    setFmConn('checking');
    // '' is a valid remembered location (the drives view), so test membership.
    const start = fmLastPath.has(fmVM) ? fmLastPath.get(fmVM) : FM_HOME;
    loadFiles(start, { restore: true });
}

function closeFilesModal() {
    filesModal.classList.remove('active');
    // A listing can still be in flight when the modal is closed. Clear its
    // click-swallowing overlay immediately and make the eventual response stale.
    ++fmLoadSeq;
    fmVM = null;
    setFmBusy(false);
}

function setFmConn(state, msg) {
    const cls = state === 'online' ? ' online' : state === 'offline' ? ' offline' : state === 'warn' ? ' warn' : '';
    fmConn.className = 'dbg-conn' + cls;
    fmConnText.textContent =
        state === 'online' ? 'online' : state === 'offline' ? 'offline' : state === 'warn' ? 'error' : 'Checking…';
    fmConn.title = msg || '';
}

function setFmBusy(busy) {
    fmBusy = busy;
    fmSpinner.hidden = !busy;
    updateFmControls();
}

function updateFmControls() {
    const atDrives = fmPath === '' || fmPath == null;
    fmBtnUp.disabled = fmBusy || fmParent == null;
    fmBtnUpload.disabled = fmBusy || !fmReachable || atDrives;
    fmBtnRefresh.disabled = fmBusy;
}

function formatBytes(n) {
    if (n == null || isNaN(n)) return '';
    if (n < 1024) return `${n} B`;
    const units = ['KB', 'MB', 'GB', 'TB'];
    let v = n / 1024,
        i = 0;
    while (v >= 1024 && i < units.length - 1) {
        v /= 1024;
        i++;
    }
    return `${v.toFixed(v >= 10 || i === 0 ? 0 : 1)} ${units[i]}`;
}

function formatModified(iso) {
    if (!iso) return '';
    const d = new Date(iso);
    if (isNaN(d.getTime())) return '';
    return d.toLocaleString();
}

async function loadFiles(targetPath, opts = {}) {
    if (!fmVM) return;
    const seq = ++fmLoadSeq;
    const vmAtStart = fmVM;
    fmPath = targetPath;
    fmPathInput.value = targetPath == null ? '' : targetPath;
    fmPathInput.placeholder = targetPath === '' || targetPath == null ? 'This PC (drives)' : 'C:\\';
    setFmBusy(true);
    let data;
    try {
        const res = await fetch(`/api/vms/${fmVM}/files/list?path=${encodeURIComponent(targetPath || '')}`);
        data = await res.json();
    } catch (e) {
        data = { unreachable: true, error: e.message };
    }
    // Ignore if superseded by a newer navigation or the modal/VM changed.
    if (seq !== fmLoadSeq || vmAtStart !== fmVM) return;
    setFmBusy(false);
    applyFilesResult(data, opts.restore === true);
}

function applyFilesResult(data, restore) {
    if (data && data.unreachable) {
        fmReachable = false;
        setFmConn('offline', `${data.error || ''}\n\nCheck the WinExecutor connection settings (gear icon).`);
        fmListBody.innerHTML = '';
        fmEmpty.hidden = false;
        fmEmpty.textContent = 'WinExecutor is unreachable. Is the VM up? Check connection settings (gear).';
        updateFmControls();
        return;
    }
    if (!data || !data.success) {
        // The remembered folder can be gone (deleted, or the VM rolled back to a
        // snapshot). Open at the drive root rather than on an error.
        if (restore && fmVM) {
            // Say why on the console: silently landing somewhere other than the
            // remembered folder is otherwise indistinguishable from not remembering.
            console.warn(
                `File manager: cannot reopen ${fmPath} on ${fmVM} (${(data && data.error) || 'listing failed'}); falling back to ${FM_HOME}.`,
            );
            fmLastPath.delete(fmVM);
            loadFiles(FM_HOME);
            return;
        }
        fmReachable = true;
        setFmConn('warn', (data && data.error) || 'Error');
        fmListBody.innerHTML = '';
        fmEmpty.hidden = false;
        fmEmpty.textContent = (data && data.error) || 'Could not list this folder.';
        updateFmControls();
        return;
    }
    fmReachable = true;
    setFmConn('online');
    fmLastPath.set(fmVM, fmPath);
    fmParent = data.parent; // '' = drives view; null = already at drives view
    renderFileList(data.entries || []);
    updateFmControls();
}

function renderFileList(entries) {
    fmListBody.innerHTML = '';
    const atDrives = fmPath === '' || fmPath == null;
    if (!entries.length) {
        fmEmpty.hidden = false;
        fmEmpty.textContent = atDrives ? 'No drives found.' : 'This folder is empty.';
        return;
    }
    fmEmpty.hidden = true;

    entries.forEach(entry => {
        const tr = document.createElement('tr');

        // Name cell
        const nameTd = document.createElement('td');
        const name = document.createElement('div');
        name.className = 'fm-name' + (entry.is_dir ? ' is-dir' : '');
        const icon = document.createElement('span');
        icon.innerHTML = atDrives ? DRIVE_ICON : entry.is_dir ? FOLDER_ICON : FILE_ICON;
        icon.style.display = 'inline-flex';
        const label = document.createElement('span');
        label.textContent = entry.name;
        label.title = entry.path || entry.name;
        name.appendChild(icon);
        name.appendChild(label);
        if (entry.is_dir && entry.path) {
            name.classList.add('clickable');
            name.addEventListener('click', () => loadFiles(entry.path));
        }
        nameTd.appendChild(name);

        // Size cell
        const sizeTd = document.createElement('td');
        sizeTd.className = 'fm-meta';
        sizeTd.textContent = entry.is_dir ? '—' : formatBytes(entry.size);

        // Modified cell
        const modTd = document.createElement('td');
        modTd.className = 'fm-meta';
        modTd.textContent = formatModified(entry.modified_at);

        // Actions cell
        const actTd = document.createElement('td');
        const actions = document.createElement('div');
        actions.className = 'fm-row-actions';
        if (!atDrives) {
            if (!entry.is_dir) {
                const dl = document.createElement('button');
                dl.className = 'fm-link-btn';
                dl.textContent = 'Download';
                dl.addEventListener('click', () => doDownload(entry.path, entry.name));
                actions.appendChild(dl);
            }
            const del = document.createElement('button');
            del.className = 'fm-link-btn danger';
            del.textContent = 'Delete';
            del.addEventListener('click', () => doDelete(entry));
            actions.appendChild(del);
        }
        actTd.appendChild(actions);

        tr.appendChild(nameTd);
        tr.appendChild(sizeTd);
        tr.appendChild(modTd);
        tr.appendChild(actTd);
        fmListBody.appendChild(tr);
    });
}

function goFilesUp() {
    if (fmParent == null) return;
    loadFiles(fmParent);
}

async function doDownload(p, name) {
    showToast(`Downloading ${name}…`, 'info');
    try {
        const res = await fetch(`/api/vms/${fmVM}/files/download?path=${encodeURIComponent(p)}`);
        if (!res.ok) {
            let msg = `HTTP ${res.status}`;
            try {
                const j = await res.json();
                msg = j.error || msg;
            } catch (e) {}
            showToast(`Download failed: ${msg}`, 'error');
            return;
        }
        const blob = await res.blob();
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = name;
        document.body.appendChild(a);
        a.click();
        a.remove();
        setTimeout(() => URL.revokeObjectURL(url), 10000);
    } catch (e) {
        showToast(`Download failed: ${e.message}`, 'error');
    }
}

function fileToBase64(file) {
    return new Promise((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => {
            const s = String(reader.result);
            const i = s.indexOf(',');
            resolve(i >= 0 ? s.slice(i + 1) : s);
        };
        reader.onerror = () => reject(new Error('could not read file'));
        reader.readAsDataURL(file);
    });
}

async function doUpload(fileList) {
    if (fmPath === '' || fmPath == null) {
        showToast('Open a folder before uploading.', 'error');
        return;
    }
    const files = Array.from(fileList);
    const dest = fmPath;
    setFmBusy(true);
    let ok = 0;
    for (const f of files) {
        try {
            const contentB64 = await fileToBase64(f);
            const res = await fetch(`/api/vms/${fmVM}/files/upload`, {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ path: dest, name: f.name, content_base64: contentB64, overwrite: true }),
            });
            const data = await res.json();
            if (data.success) {
                ok++;
            } else if (data.unreachable) {
                showToast(`Upload failed (${f.name}): WinExecutor unreachable.`, 'error');
            } else {
                showToast(`Upload failed (${f.name}): ${data.error || 'unknown error'}`, 'error');
            }
        } catch (e) {
            showToast(`Upload failed (${f.name}): ${e.message}`, 'error');
        }
    }
    setFmBusy(false);
    if (ok) showToast(`Uploaded ${ok} file${ok === 1 ? '' : 's'} to ${dest}`, 'success');
    // Refresh only if we are still looking at the destination folder.
    if (fmVM && fmPath === dest) loadFiles(dest);
}

async function doDelete(entry) {
    const ok = await confirmDialog({
        title: `Delete ${entry.is_dir ? 'folder' : 'file'}?`,
        message: `"${entry.name}" will be permanently deleted from ${fmVM}.${entry.is_dir ? ' Everything inside it will be removed too.' : ''}`,
        confirmLabel: 'Delete',
        danger: true,
    });
    if (!ok || !fmVM) return;
    setFmBusy(true);
    try {
        const res = await fetch(`/api/vms/${fmVM}/files/delete`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ path: entry.path }),
        });
        const data = await res.json();
        if (data.success) {
            showToast(`Deleted ${entry.name}`, 'success');
        } else if (data.unreachable) {
            showToast('Delete failed: WinExecutor unreachable.', 'error');
        } else {
            showToast(`Delete failed: ${data.error || 'unknown error'}`, 'error');
        }
    } catch (e) {
        showToast(`Delete failed: ${e.message}`, 'error');
    }
    setFmBusy(false);
    if (fmVM) loadFiles(fmPath);
}

cmdBtnFiles.addEventListener('click', openFilesModal);
btnCloseFiles.addEventListener('click', closeFilesModal);
filesModal.addEventListener('click', e => {
    if (e.target === filesModal) closeFilesModal();
});
fmBtnRefresh.addEventListener('click', () => loadFiles(fmPath));
fmBtnUp.addEventListener('click', goFilesUp);
fmBtnUpload.addEventListener('click', () => fmFileInput.click());
fmFileInput.addEventListener('change', () => {
    if (fmFileInput.files.length) doUpload(fmFileInput.files);
    fmFileInput.value = '';
});
fmPathForm.addEventListener('submit', e => {
    e.preventDefault();
    loadFiles(fmPathInput.value.trim());
});

// ---------------------------------------------------------------------------
// PowerShell Console
// Available on every winexecutor machine (debugger and debuggee alike), unlike
// the debugger console. Each command is a fresh powershell.exe on the VM, so
// nothing carries over between commands: not the working directory, not
// variables. Commands are started, polled and stopped rather than awaited in
// one request, so a command that never ends can still be killed from the UI;
// that also means no deadline is imposed on one.
// Per-VM output history is retained across open/close, like the debugger
// console, and a command keeps running (and still records its output) if the
// panel is closed or another VM is selected while it works.
// ---------------------------------------------------------------------------
const PS_HISTORY_CAP = 800;
const PS_POLL_INITIAL_MS = 100;
const PS_POLL_MAX_MS = 1000;
const psHistory = new Map(); // vmName -> [{ type, text }]
const psCmdHistory = new Map(); // vmName -> [command strings]
const psJobs = new Map(); // vmName -> id of the job running there
let psVM = null;
let psPollTimer = null;
let psReachable = false;
let psCmdIndex = -1;
let psStatusSeq = 0; // guards against out-of-order status responses
let psStatusPending = false;

function openPsModal() {
    if (!selectedVMName) return;
    psVM = selectedVMName;
    psVmName.textContent = psVM;
    psCmdIndex = -1;
    // "PS>" suggests a session this panel does not have, so say what it is,
    // once per VM, so it does not get repetitive.
    const firstVisit = !psHistory.has(psVM);
    renderPsHistory();
    if (firstVisit) {
        appendPsFor(
            psVM,
            'system',
            'Each command runs in a new PowerShell process — the working directory, variables and imported modules do not carry over.',
        );
    }
    psModal.classList.add('active');
    psReachable = false;
    psConn.className = 'dbg-conn';
    psConnText.textContent = 'Checking…';
    psConn.title = '';
    updatePsControls();
    // The prompt stays disabled until the first health answer, so take focus
    // when that lands rather than now, when it would be ignored.
    refreshPsStatus(true).then(() => {
        if (psModal.classList.contains('active') && !psInput.disabled) psInput.focus();
    });
    startPsPolling();
}

function closePsModal() {
    // Only the health poll stops; a running command is left alone and keeps
    // recording its output into this VM's log.
    stopPsPolling();
    psModal.classList.remove('active');
}

function startPsPolling() {
    stopPsPolling();
    psPollTimer = setInterval(refreshPsStatus, 2500);
}

function stopPsPolling() {
    if (psPollTimer) {
        clearInterval(psPollTimer);
        psPollTimer = null;
    }
}

function getPsLog(name) {
    if (!psHistory.has(name)) psHistory.set(name, []);
    return psHistory.get(name);
}

// Named for a VM rather than reading psVM, so output from a command that
// outlives the panel (closed, or another VM selected) still lands in the log
// it belongs to instead of whichever VM is on screen now.
function appendPsFor(vm, type, text) {
    if (!vm) return;
    const log = getPsLog(vm);
    log.push({ type, text });
    if (log.length > PS_HISTORY_CAP) log.splice(0, log.length - PS_HISTORY_CAP);
    if (vm !== psVM) return;

    // Auto-scroll only when the user is already near the bottom.
    const nearBottom = psOutput.scrollHeight - psOutput.scrollTop - psOutput.clientHeight < 40;
    psOutput.appendChild(psLine(type, text));
    if (nearBottom) psOutput.scrollTop = psOutput.scrollHeight;
}

function psLine(type, text) {
    const line = document.createElement('span');
    line.className = `console-line ${type}`;
    line.textContent = text;
    return line;
}

function renderPsHistory() {
    const log = psHistory.get(psVM) || [];
    psOutput.innerHTML = '';
    log.forEach(({ type, text }) => psOutput.appendChild(psLine(type, text)));
    psOutput.scrollTop = psOutput.scrollHeight;
}

function updatePsControls() {
    const running = psJobs.has(psVM);
    const canType = psReachable && !running;
    psSpinner.hidden = !running;
    psInput.disabled = !canType;
    psSend.disabled = !canType;
    psBtnStop.disabled = !running;
    psInput.placeholder = running
        ? 'Running… press Stop to end the command'
        : psReachable
          ? 'Type a PowerShell command and press Enter'
          : 'WinExecutor is offline';
}

// force=true bypasses the "already polling" guard (used right after opening and
// after settings changes). A sequence token ensures only the most recent
// request updates the UI.
async function refreshPsStatus(force = false) {
    if (!psVM) return;
    if (psStatusPending && !force) return;
    const seq = ++psStatusSeq;
    const vmAtStart = psVM;
    psStatusPending = true;
    let data;
    try {
        const res = await fetch(`/api/vms/${psVM}/powershell/status`);
        data = await res.json();
    } catch (e) {
        data = { unreachable: true, error: e.message };
    }
    psStatusPending = false;
    if (seq !== psStatusSeq || vmAtStart !== psVM) return;
    applyPsStatus(data);
}

function applyPsStatus(data) {
    if (data && data.success) {
        psReachable = true;
        psConn.className = 'dbg-conn online';
        psConnText.textContent = 'online';
        psConn.title = '';
    } else if (data && data.unreachable) {
        psReachable = false;
        psConn.className = 'dbg-conn offline';
        psConnText.textContent = 'offline';
        psConn.title = data.error ? `${data.error}\n\nCheck the WinExecutor connection settings (gear icon).` : '';
    } else {
        // Reachable, but winexecutor answered with an error (bad credentials, say).
        psReachable = false;
        psConn.className = 'dbg-conn warn';
        psConnText.textContent = 'error';
        psConn.title = (data && data.error) || 'Error querying WinExecutor';
    }
    updatePsControls();
}

function renderPsFailure(vm, data) {
    if (data && data.unreachable) {
        appendPsFor(vm, 'error', `WinExecutor unreachable (${data.error || 'no response'}).`);
    } else {
        appendPsFor(
            vm,
            'error',
            `${data && data.code ? data.code + ': ' : ''}${(data && data.error) || 'Command failed.'}`,
        );
    }
}

function renderPsJobResult(vm, r) {
    const stdout = (r.stdout || '').replace(/\s+$/, '');
    const stderr = (r.stderr || '').replace(/\s+$/, '');
    if (stdout) appendPsFor(vm, 'output', stdout);
    if (stderr) appendPsFor(vm, 'error', stderr);
    if (!stdout && !stderr) appendPsFor(vm, 'system', '(no output)');
    if (r.truncated) appendPsFor(vm, 'system', '(output truncated by winexecutor)');
    if (r.state === 'killed') {
        appendPsFor(vm, 'system', '(command stopped)');
    } else if (r.state !== 'exited') {
        appendPsFor(vm, 'system', `(command ${r.state})`);
    } else if (r.exit_code) {
        // A non-zero exit is ordinary for a failing command, but silent; name it.
        appendPsFor(vm, 'system', `(exit code ${r.exit_code})`);
    }
}

// Poll one job to completion, backing off from a tight first poll so a quick
// command feels immediate without hammering the portal during a long one.
async function pollPsJob(vm, jobId) {
    let delay = PS_POLL_INITIAL_MS;
    for (;;) {
        await new Promise(r => setTimeout(r, delay));
        delay = Math.min(delay * 2, PS_POLL_MAX_MS);
        let data;
        try {
            const res = await fetch(`/api/vms/${vm}/powershell/job/${encodeURIComponent(jobId)}`);
            data = await res.json();
        } catch (e) {
            appendPsFor(vm, 'error', `Network error while reading the command's state: ${e.message}`);
            return;
        }
        if (!data.success) {
            renderPsFailure(vm, data);
            return;
        }
        const r = data.result || {};
        if (!r.running) {
            renderPsJobResult(vm, r);
            return;
        }
    }
}

async function sendPsCommand(command) {
    const vm = psVM;
    if (!vm || psJobs.has(vm)) return;
    appendPsFor(vm, 'cmd', command);
    const hist = psCmdHistory.get(vm) || [];
    if (hist[hist.length - 1] !== command) hist.push(command);
    psCmdHistory.set(vm, hist);
    psCmdIndex = -1;

    try {
        const res = await fetch(`/api/vms/${vm}/powershell/start`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ command }),
        });
        const data = await res.json();
        if (!data.success) {
            renderPsFailure(vm, data);
            return;
        }
        psJobs.set(vm, data.job_id);
        updatePsControls();
        await pollPsJob(vm, data.job_id);
    } catch (e) {
        appendPsFor(vm, 'error', `Network error: ${e.message}`);
    } finally {
        psJobs.delete(vm);
        updatePsControls();
        if (vm === psVM && !psInput.disabled) psInput.focus();
        refreshPsStatus(true);
    }
}

async function stopPsCommand() {
    const vm = psVM;
    const jobId = psJobs.get(vm);
    if (!jobId) return;
    // Leave it disabled on success: the poll loop reports the outcome.
    psBtnStop.disabled = true;
    try {
        const res = await fetch(`/api/vms/${vm}/powershell/stop/${encodeURIComponent(jobId)}`, { method: 'POST' });
        const data = await res.json();
        if (!data.success) {
            appendPsFor(vm, 'error', `Stop failed: ${(data && data.error) || 'unknown error'}`);
            updatePsControls();
        }
    } catch (e) {
        appendPsFor(vm, 'error', `Stop failed: ${e.message}`);
        updatePsControls();
    }
}

cmdBtnPowershell.addEventListener('click', openPsModal);
btnClosePs.addEventListener('click', closePsModal);
psModal.addEventListener('click', e => {
    if (e.target === psModal) closePsModal();
});
psBtnSettings.addEventListener('click', () => openConfigPanel('services'));
psBtnStop.addEventListener('click', stopPsCommand);

psForm.addEventListener('submit', e => {
    e.preventDefault();
    const command = psInput.value.trim();
    if (!command || psInput.disabled) return;
    psInput.value = '';
    sendPsCommand(command);
});

// Up/Down arrows recall previous commands for the active VM.
psInput.addEventListener('keydown', e => {
    if (e.key !== 'ArrowUp' && e.key !== 'ArrowDown') return;
    const hist = psCmdHistory.get(psVM) || [];
    if (hist.length === 0) return;
    e.preventDefault();
    if (psCmdIndex === -1) psCmdIndex = hist.length;
    if (e.key === 'ArrowUp') psCmdIndex = Math.max(0, psCmdIndex - 1);
    else psCmdIndex = Math.min(hist.length, psCmdIndex + 1);
    psInput.value = psCmdIndex >= hist.length ? '' : hist[psCmdIndex];
    psInput.setSelectionRange(psInput.value.length, psInput.value.length);
});

// Machine metadata and per-machine guest-service configuration
let configVm = null;
let loadedServiceConfig = null;

function showConfigTab(tab) {
    const machine = tab !== 'services';
    configTabMachine.classList.toggle('active', machine);
    configTabServices.classList.toggle('active', !machine);
    configMachinePanel.hidden = !machine;
    configServicesPanel.hidden = machine;
}

function closeConfigPanel() {
    configModal.classList.remove('active');
    configModal.setAttribute('aria-hidden', 'true');
    configVm = null;
    loadedServiceConfig = null;
    machineConfigProgress.hidden = true;
}

async function openConfigPanel(tab = 'machine') {
    showConfigTab(tab);
    configModal.classList.add('active');
    configModal.setAttribute('aria-hidden', 'false');
    const vm = selectedVM();
    if (!vm) return;
    configVm = vm;
    if (tab === 'services') {
        await loadServicesConfig();
        updateServiceConfigGates();
        if (!serviceWxUser.disabled) serviceWxUser.focus();
        else serviceWdbgTimeout.focus();
        return;
    }
    await loadMachineConfig(vm);
    machineConfigName.focus();
}

async function loadMachineConfig(vm) {
    const fallback = {
        name: vm.name,
        ip: vm.ip || 'dhcp',
        debuggerIp: vm.debuggerIp || '',
        audioDevice: vm.audioDevice || 'none',
    };
    let config = fallback;
    machineConfigProgress.hidden = true;
    configVm.guestDebuggerIp = null;
    btnSaveMachineConfig.disabled = true;
    try {
        const verifyGuest = isDebuggeeRole(vm.role) && vm.status === 'RUNNING' ? '?verifyGuest=1' : '';
        const res = await fetch(`/api/vms/${vmRoute(vm)}/config${verifyGuest}`, { cache: 'no-store' });
        const data = await res.json();
        if (data.success && data.config) config = { ...fallback, ...data.config };
        else if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
        configVm.guestDebuggerIp = data.guestDebuggerIp || null;
    } catch (e) {
        showToast(`Could not load machine settings: ${e.message}`, 'error');
    } finally {
        btnSaveMachineConfig.disabled = false;
    }
    machineConfigName.value = config.name || vm.name;
    const ip = String(config.ip || 'dhcp').toLowerCase();
    machineConfigIpMode.value = ip === 'dhcp' ? 'dhcp' : 'static';
    machineConfigIp.value = ip === 'dhcp' ? '' : ip;
    machineConfigDebuggerIp.value = config.debuggerIp || '';
    machineConfigAudio.value = config.audioDevice || 'none';
    configVm.configuredIp = ip;
    configVm.configuredDebuggerIp = config.debuggerIp || '';
    configVm.audioDevice = config.audioDevice || 'none';
    machineDebuggerIpGroup.style.display = isDebuggeeRole(vm.role) ? '' : 'none';
    updateMachineConfigGates();
}

function updateMachineConfigGates() {
    if (!configVm) return;
    const running = configVm.status === 'RUNNING';
    const state = serviceStates[configVm.name] || serviceStates[vmIdentity(configVm)] || {};
    const healthy = state.fileManager === true || state.winexecutor === true || !!configVm.guestDebuggerIp;
    const guestFields = [machineConfigIpMode, machineConfigIp, machineConfigDebuggerIp];
    guestFields.forEach(field => {
        field.disabled = !running || !healthy;
    });
    machineConfigName.disabled = running;
    machineIpHint.textContent = !running
        ? 'The VM must be running before a guest network change can be verified.'
        : !healthy
          ? 'WinExecutor is not healthy yet; guest network changes are disabled.'
          : 'The VM connection will move; save asks for confirmation.';
    machineDebuggerIpHint.textContent = !running
        ? 'The VM must be running to apply a KDNET debugger change.'
        : !healthy
          ? 'WinExecutor is not healthy yet; debugger changes are disabled.'
          : isDebuggeeRole(configVm.role) &&
              configVm.guestDebuggerIp &&
              configVm.guestDebuggerIp !== configVm.configuredDebuggerIp
            ? `The guest currently points to ${configVm.guestDebuggerIp}; the saved address is ${configVm.configuredDebuggerIp}. Save to reapply it, then reboot Windows.`
            : 'The KDNET setting takes effect after a Windows reboot.';
    machineNameHint.textContent = running
        ? 'Stop the VM before changing its display name. This does not rename Windows.'
        : 'The name is a host/QEMU identity; it does not rename the Windows computer.';
    machineAudioHint.textContent =
        configVm.audioDevice && configVm.audioDevice !== machineConfigAudio.value
            ? 'Audio change requires VM restart.'
            : 'Audio hardware changes apply on the next VM restart; this does not provide browser audio.';
    machineConfigIp.closest('.form-group').style.display = machineConfigIpMode.value === 'static' ? '' : 'none';
}

machineConfigIpMode.addEventListener('change', updateMachineConfigGates);
machineConfigAudio.addEventListener('change', updateMachineConfigGates);
configTabMachine.addEventListener('click', () => showConfigTab('machine'));
configTabServices.addEventListener('click', () => {
    showConfigTab('services');
    loadServicesConfig();
});
cmdBtnSettings.addEventListener('click', () => openConfigPanel('machine'));
fmBtnSettings.addEventListener('click', () => openConfigPanel('services'));
dbgBtnSettings.addEventListener('click', () => openConfigPanel('services'));
btnCloseConfig.addEventListener('click', closeConfigPanel);
btnCancelConfig.addEventListener('click', closeConfigPanel);
configModal.addEventListener('click', e => {
    if (e.target === configModal) closeConfigPanel();
});

async function saveMachineConfig() {
    if (!configVm) return;
    const oldVm = configVm;
    const running = oldVm.status === 'RUNNING';
    const state = serviceStates[oldVm.name] || serviceStates[vmIdentity(oldVm)] || {};
    const guestWritable =
        running && (state.fileManager === true || state.winexecutor === true || !!oldVm.guestDebuggerIp);
    const name = machineConfigName.value.trim();
    const ip = machineConfigIpMode.value === 'dhcp' ? 'dhcp' : machineConfigIp.value.trim();
    const debuggerIp = machineConfigDebuggerIp.value.trim();
    const oldIp = String(oldVm.configuredIp || oldVm.ip || 'dhcp').toLowerCase();
    const oldDebuggerIp = String(oldVm.configuredDebuggerIp || '');
    const oldAudio = oldVm.audioDevice || 'none';
    const changingName = !running && name !== oldVm.name;
    const movingNetwork = guestWritable && ip !== oldIp;
    const guestDebuggerIp = oldVm.guestDebuggerIp;
    const debuggerDrift = !!guestDebuggerIp && guestDebuggerIp !== debuggerIp;
    const movingDebugger =
        guestWritable && isDebuggeeRole(oldVm.role) && (debuggerIp !== oldDebuggerIp || debuggerDrift);
    if (changingName && !/^[A-Za-z0-9_-]+$/.test(name)) return showToast('Invalid VM name.', 'error');
    if ((movingNetwork && !isValidPortalIpv4(ip, true)) || (movingDebugger && !isValidPortalIpv4(debuggerIp, false))) {
        return showToast('Enter valid IPv4 addresses (or DHCP).', 'error');
    }
    if (movingDebugger) {
        const managed = allVMs.find(
            vm => vm.role === 'debugger' && String(vm.ip || '').toLowerCase() === debuggerIp.toLowerCase(),
        );
        const ok = await confirmDialog({
            title: 'Change the KDNET debugger?',
            message: managed
                ? `KDNET will point to managed debugger "${managed.name}" (${debuggerIp}). The debuggee requires a Windows reboot afterward.`
                : `KDNET will point to external debugger address ${debuggerIp}. No managed debugger currently owns that address. The debuggee requires a Windows reboot afterward.`,
            confirmLabel: 'Apply debugger change',
        });
        if (!ok) return;
    }
    if (movingNetwork) {
        const dependents =
            oldVm.role === 'debugger'
                ? allVMs.filter(vm => isDebuggeeRole(vm.role) && String(vm.debuggerIp || '').toLowerCase() === oldIp)
                : [];
        const dependentNotice = dependents.length
            ? ` Debuggees ${dependents.map(vm => `"${vm.name}"`).join(', ')} will keep their current debugger address. Change each one separately if it should connect to the new address.`
            : '';
        const ok = await confirmDialog({
            title: 'Move the VM network connection?',
            message: `The WinExecutor connection for "${oldVm.name}" will move to ${ip}. Keep this panel open while the portal verifies the new address.${dependentNotice}`,
            confirmLabel: 'Apply network change',
        });
        if (!ok) return;
    }
    // Host and guest settings have opposite lifecycle requirements. Only send
    // changed fields from the side that is writable in the current VM state.
    const hostPayload = {};
    const guestPayload = {};
    if (changingName) hostPayload.name = name;
    if (machineConfigAudio.value !== oldAudio) hostPayload.audioDevice = machineConfigAudio.value;
    if (movingNetwork) guestPayload.ip = ip;
    if (movingDebugger) guestPayload.debuggerIp = debuggerIp;
    if (movingDebugger && debuggerIp === oldDebuggerIp) guestPayload.forceDebuggerIp = true;
    const payload = { ...hostPayload, ...guestPayload };
    if (!Object.keys(payload).length) {
        showToast('No writable machine settings changed.', 'info');
        return;
    }
    btnSaveMachineConfig.disabled = true;
    machineConfigProgress.hidden = false;
    machineConfigProgress.textContent = movingNetwork
        ? 'Submitting guest network migration…'
        : 'Saving machine settings…';
    try {
        const res = await fetch(`/api/vms/${vmRoute(oldVm)}/config`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(payload),
        });
        const data = await res.json();
        if (data.outcome === 'uncertain') {
            machineConfigProgress.textContent = movingDebugger
                ? `${data.error || 'Debugger host change could not be verified.'} Check the guest setting before retrying.`
                : `Network migration is uncertain. Old address: ${data.oldIp || oldIp}; requested: ${data.requestedIp || ip}. Recover through the VNC console.`;
            showToast('The guest change could not be verified; see this panel for recovery guidance.', 'error', 8000);
            return;
        }
        if (!data.success) throw new Error(data.error || 'Configuration update failed');
        const notices = [];
        if (data.restartRequired) notices.push('VM restart required for the audio change');
        if (data.debuggerRebootRequired) notices.push('Windows reboot required for the debugger change');
        showToast(
            `Machine settings saved${notices.length ? `. ${notices.join('. ')}.` : ''}`,
            'success',
            notices.length ? 6000 : undefined,
        );
        const newVm = data.config || {};
        const newIdentity = newVm.id || newVm.uuid || vmIdentity(oldVm);
        selectedVMId = String(newIdentity);
        selectedVMName = String(newIdentity);
        await fetchVMs();
        configVm = selectedVM();
        if (configVm) updateMachineConfigGates();
        fetchServiceStates();
        closeConfigPanel();
    } catch (e) {
        machineConfigProgress.textContent = `Save failed: ${e.message}`;
        showToast(`Failed to save machine settings: ${e.message}`, 'error');
    } finally {
        btnSaveMachineConfig.disabled = false;
    }
}

function isValidPortalIpv4(value, allowDhcp) {
    if (allowDhcp && /^dhcp$/i.test(value)) return true;
    const parts = String(value).split('.');
    if (parts.length !== 4 || parts.some(p => !/^\d{1,3}$/.test(p))) return false;
    const nums = parts.map(Number);
    return nums.every(n => n >= 0 && n <= 255) && nums[0] !== 0 && nums[3] !== 0 && nums[3] !== 255;
}

machineConfigForm.addEventListener('submit', e => {
    e.preventDefault();
    saveMachineConfig();
});

function serviceValue(service, key, fallback) {
    return (
        (service &&
            (service[key] ??
                (key === 'username' ? service.user : key === 'hasPassword' ? service.hasPass : undefined))) ??
        fallback
    );
}

function updateServiceConfigGates() {
    if (!serviceWxUser || !configVm) return;
    const state = serviceStates[configVm.name] || serviceStates[vmIdentity(configVm)] || {};
    const watchdogReady = configVm.status === 'RUNNING' && state.watchdog === true;
    const isDebugger = configVm.role === 'debugger';
    [
        serviceWatchdogUser,
        serviceWatchdogPass,
        serviceWatchdogPort,
        serviceWxUser,
        serviceWxPass,
        serviceWxPort,
        serviceWdbgUser,
        serviceWdbgPass,
        serviceWdbgPort,
        serviceWdbgTimeout,
    ].forEach(field => {
        field.disabled = !watchdogReady;
    });
    serviceWdbgFieldset.hidden = !isDebugger;
    btnSaveServices.disabled = !watchdogReady;
    const unavailable =
        configVm.status !== 'RUNNING'
            ? 'Start this VM to change its service configuration.'
            : "Wait for this machine's watchdog to become reachable.";
    serviceWatchdogHint.textContent = watchdogReady
        ? `Changes are applied live to ${configVm.name}'s watchdog.`
        : unavailable;
    serviceWxHint.textContent = watchdogReady
        ? `Changes are applied live to ${configVm.name}'s WinExecutor through its watchdog.`
        : unavailable;
    serviceWdbgHint.textContent = watchdogReady
        ? `Changes are applied live to ${configVm.name}; command timeout is portal-only.`
        : unavailable;
}

async function loadServicesConfig() {
    if (!configVm) return;
    serviceWatchdogPass.value = '';
    serviceWxPass.value = '';
    serviceWdbgPass.value = '';
    try {
        const res = await fetch(`/api/vms/${vmRoute(configVm)}/config/services`, { cache: 'no-store' });
        const data = await res.json();
        if (!data.success) throw new Error(data.error || `HTTP ${res.status}`);
        const watchdog = data.services.watchdog || {};
        const wx = data.services.winexecutor || {};
        const wd = data.services.windbgremote || null;
        serviceWatchdogUser.value = serviceValue(watchdog, 'username', '');
        serviceWatchdogPort.value = serviceValue(watchdog, 'port', 8444);
        serviceWxUser.value = serviceValue(wx, 'username', '');
        serviceWxPort.value = serviceValue(wx, 'port', 8443);
        serviceWdbgUser.value = serviceValue(wd, 'username', '');
        serviceWdbgPort.value = serviceValue(wd, 'port', 5500);
        serviceWdbgTimeout.value = Math.round(Number(serviceValue(wd, 'timeoutMs', 60000)) / 1000);
        serviceWatchdogPass.placeholder = serviceValue(watchdog, 'hasPassword', false)
            ? 'Leave blank to keep current'
            : 'Enter password';
        serviceWxPass.placeholder = serviceValue(wx, 'hasPassword', false)
            ? 'Leave blank to keep current'
            : 'Enter password';
        serviceWdbgPass.placeholder = serviceValue(wd, 'hasPassword', false)
            ? 'Leave blank to keep current'
            : 'Enter password';
        loadedServiceConfig = {
            watchdog: { username: serviceWatchdogUser.value, port: Number(serviceWatchdogPort.value) },
            winexecutor: { username: serviceWxUser.value, port: Number(serviceWxPort.value) },
            windbgremote: wd
                ? {
                      username: serviceWdbgUser.value,
                      port: Number(serviceWdbgPort.value),
                      timeoutMs: Number(serviceWdbgTimeout.value) * 1000,
                  }
                : null,
        };
        updateServiceConfigGates();
    } catch (e) {
        showToast(`Could not load service settings: ${e.message}`, 'error');
    }
}

servicesConfigForm.addEventListener('submit', async e => {
    e.preventDefault();
    if (!loadedServiceConfig) return;
    const watchdog = {};
    const winexecutor = {};
    const windbgremote = {};
    if (!serviceWatchdogUser.disabled && serviceWatchdogUser.value.trim() !== loadedServiceConfig.watchdog.username)
        watchdog.username = serviceWatchdogUser.value.trim();
    if (!serviceWatchdogPass.disabled && serviceWatchdogPass.value) watchdog.password = serviceWatchdogPass.value;
    if (!serviceWatchdogPort.disabled && Number(serviceWatchdogPort.value) !== loadedServiceConfig.watchdog.port)
        watchdog.port = Number(serviceWatchdogPort.value);
    if (!serviceWxUser.disabled && serviceWxUser.value.trim() !== loadedServiceConfig.winexecutor.username)
        winexecutor.username = serviceWxUser.value.trim();
    if (!serviceWxPass.disabled && serviceWxPass.value) winexecutor.password = serviceWxPass.value;
    if (!serviceWxPort.disabled && Number(serviceWxPort.value) !== loadedServiceConfig.winexecutor.port)
        winexecutor.port = Number(serviceWxPort.value);
    if (loadedServiceConfig.windbgremote) {
        if (!serviceWdbgUser.disabled && serviceWdbgUser.value.trim() !== loadedServiceConfig.windbgremote.username)
            windbgremote.username = serviceWdbgUser.value.trim();
        if (!serviceWdbgPass.disabled && serviceWdbgPass.value) windbgremote.password = serviceWdbgPass.value;
        if (!serviceWdbgPort.disabled && Number(serviceWdbgPort.value) !== loadedServiceConfig.windbgremote.port)
            windbgremote.port = Number(serviceWdbgPort.value);
        const timeoutMs = Number(serviceWdbgTimeout.value) * 1000;
        if (timeoutMs !== loadedServiceConfig.windbgremote.timeoutMs) windbgremote.timeoutMs = timeoutMs;
    }
    const payload = {
        ...(Object.keys(watchdog).length ? { watchdog } : {}),
        ...(Object.keys(winexecutor).length ? { winexecutor } : {}),
        ...(Object.keys(windbgremote).length ? { windbgremote } : {}),
    };
    if (!Object.keys(payload).length) {
        showToast('No service settings changed.', 'info');
        return;
    }
    btnSaveServices.disabled = true;
    try {
        const res = await fetch(`/api/vms/${vmRoute(configVm)}/config/services`, {
            method: 'PATCH',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify(payload),
        });
        const data = await res.json();
        if (!data.success) throw new Error(data.error || 'Service settings update failed');
        showToast(
            data.remoteUpdated
                ? 'Guest services updated and portal settings saved'
                : 'Portal-only service settings saved',
            'success',
        );
        if (filesModal.classList.contains('active')) loadFiles(fmPath);
        if (psModal.classList.contains('active')) refreshPsStatus(true);
        if (consoleModal.classList.contains('active')) refreshConsoleStatus(true);
        fetchServiceStates();
        closeConfigPanel();
    } catch (e) {
        showToast(`Failed to save service settings: ${e.message}`, 'error');
    } finally {
        btnSaveServices.disabled = false;
    }
});

// Host Stats Modal
function openStatsModal() {
    statsModal.classList.add('active');
    loadHostStats();
}

function closeStatsModal() {
    statsModal.classList.remove('active');
}

async function loadHostStats() {
    statsBody.innerHTML = `
    <div style="text-align:center; padding:2.5rem;">
      <div class="spinner" style="width:26px;height:26px;border-width:2px;margin:0 auto;"></div>
    </div>`;

    try {
        const res = await fetch('/api/host-stats');
        const data = await res.json();
        if (!data.success) {
            statsBody.innerHTML = `<div style="text-align:center;color:#fb7185;padding:1.5rem;">${escapeHtml(data.error || 'Failed to load host stats')}</div>`;
            return;
        }
        renderHostStats(data.stats || {});
    } catch (e) {
        statsBody.innerHTML = `<div style="text-align:center;color:#fb7185;padding:1.5rem;">Network error: ${escapeHtml(e.message)}</div>`;
    }
}

function renderHostStats(s) {
    const item = (label, val, wide = false) => `
    <div class="spec-item${wide ? ' stat-wide' : ''}">
      <span class="spec-label">${escapeHtml(label)}</span>
      <span class="spec-val">${escapeHtml(String(val ?? '—'))}</span>
    </div>`;

    let html = '<div class="stats-grid">';
    html += item('Hostname', s.hostname);
    html += item('Uptime', s.uptime);
    html += item('OS', s.os);
    html += item('Kernel', s.kernel);
    html += item('IP Addresses', s.ip_addresses);
    html += item('Tasks (running / total)', s.processes);
    if (s.cpu) {
        html += item('CPU', `${s.cpu.model ?? '—'} (${s.cpu.cores ?? '?'} cores)`, true);
        html += item('CPU Usage', s.cpu.usage_pct != null ? `${s.cpu.usage_pct}%` : '—');
        html += item('Load Average', s.cpu.load_average);
    }
    if (s.memory) {
        html += item('RAM', s.memory.ram_summary, true);
        html += item('Swap', s.memory.swap_summary, true);
    }
    if (Array.isArray(s.temperatures) && s.temperatures.length) {
        html += item('Temperatures', s.temperatures.join(' • '), true);
    }
    html += '</div>';

    if (Array.isArray(s.disks) && s.disks.length) {
        html += `
      <div class="snapshot-list-wrap" style="margin-top:1rem;">
        <table class="snapshot-table">
          <thead>
            <tr><th>Filesystem</th><th>Mount</th><th>Size</th><th>Used</th><th>Available</th><th>Use</th></tr>
          </thead>
          <tbody>
            ${s.disks
                .map(
                    d => `
              <tr>
                <td><span class="snap-name">${escapeHtml(d.filesystem || '—')}</span></td>
                <td class="snap-meta">${escapeHtml(d.mount || '—')}</td>
                <td class="snap-meta">${escapeHtml(d.size || '—')}</td>
                <td class="snap-meta">${escapeHtml(d.used || '—')}</td>
                <td class="snap-meta">${escapeHtml(d.available || '—')}</td>
                <td class="snap-meta">${escapeHtml(d.use_pct || '—')}</td>
              </tr>`,
                )
                .join('')}
          </tbody>
        </table>
      </div>`;
    }

    statsBody.innerHTML = html;
}

btnOpenStats.addEventListener('click', openStatsModal);
btnCloseStats.addEventListener('click', closeStatsModal);
statsModal.addEventListener('click', e => {
    if (e.target === statsModal) closeStatsModal();
});

// Create VM Modal Handlers
function updateNetworkDefaults() {
    const role = selectRole.value;
    if (role === 'debugger') {
        if (inputIp.value === 'dhcp' || !inputIp.value.trim()) {
            inputIp.value = '192.168.100.100';
        }
        groupDebuggerIp.style.display = 'none';
    } else if (role === 'debuggee') {
        if (inputIp.value === '192.168.100.100' || !inputIp.value.trim()) {
            inputIp.value = 'dhcp';
        }
        groupDebuggerIp.style.display = 'block';
        if (!inputDebuggerIp.value.trim()) {
            inputDebuggerIp.value = '192.168.100.100';
        }
    } else {
        if (inputIp.value === '192.168.100.100' || !inputIp.value.trim()) {
            inputIp.value = 'dhcp';
        }
        groupDebuggerIp.style.display = 'none';
    }
}

selectRole.addEventListener('change', updateNetworkDefaults);

btnOpenCreate.addEventListener('click', () => {
    createModal.classList.add('active');
    updateNetworkDefaults();
});

btnCloseCreate.addEventListener('click', () => createModal.classList.remove('active'));
createModal.addEventListener('click', e => {
    if (e.target === createModal) createModal.classList.remove('active');
});

createForm.addEventListener('submit', async e => {
    e.preventDefault();
    const name = document.getElementById('input-name').value.trim();
    const role = selectRole.value;
    const iso = document.getElementById('select-iso').value;
    const ram = parseInt(document.getElementById('input-ram').value, 10);
    const cpu = parseInt(document.getElementById('input-cpu').value, 10);
    const ip = inputIp.value.trim();
    const debuggerIp = role === 'debuggee' ? inputDebuggerIp.value.trim() : '';
    const audioDevice = selectAudio.value || 'none';

    if (!name || !iso) return;

    const nameRegex = /^[a-zA-Z0-9_-]+$/;
    if (!nameRegex.test(name)) {
        showToast('Invalid VM name: only letters, numbers, hyphens, and underscores are allowed.', 'error');
        return;
    }

    const roleRegex = /^[a-zA-Z0-9_-]+$/;
    if (!roleRegex.test(role)) {
        showToast('Invalid role profile selected.', 'error');
        return;
    }

    const isoRegex = /^[a-zA-Z0-9_.-]+\.iso$/i;
    if (!isoRegex.test(iso) || iso.includes('..') || iso.includes('/') || iso.includes('\\')) {
        showToast('Invalid ISO filename selected.', 'error');
        return;
    }

    const isValidIpConfig = val => {
        if (!val) return true;
        if (/^dhcp$/i.test(val)) return true;
        const parts = val.split('.');
        if (parts.length !== 4) return false;
        return parts.every(p => /^\d{1,3}$/.test(p) && parseInt(p, 10) >= 0 && parseInt(p, 10) <= 255);
    };

    if (!isValidIpConfig(ip)) {
        showToast('Invalid VM IP address: must be "dhcp" or a valid IPv4 address (e.g. 192.168.100.100).', 'error');
        return;
    }

    if (debuggerIp && !isValidIpConfig(debuggerIp)) {
        showToast('Invalid debugger host IP: must be a valid IPv4 address.', 'error');
        return;
    }

    if (isNaN(ram) || ram < 512 || ram > 131072 || isNaN(cpu) || cpu < 1 || cpu > 64) {
        showToast('CPU or RAM is out of the allowed range.', 'error');
        return;
    }

    btnSubmitCreate.disabled = true;
    btnSubmitCreate.innerHTML =
        '<div class="spinner" style="width:18px;height:18px;border-width:2px;"></div><span>Launching VM Setup...</span>';

    try {
        const res = await fetch('/api/vms/create', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ name, role, iso, ram, cpu, ip, debuggerIp, audioDevice }),
        });
        const data = await res.json();
        if (!data.success) {
            showToast(`Failed to create VM: ${data.error}`, 'error');
        } else {
            showToast(`VM "${name}" created — Windows installation is starting`, 'success', 5000);
            createModal.classList.remove('active');
            createForm.reset();
            updateNetworkDefaults();
            fetchVMs();
        }
    } catch (err) {
        showToast(`Network error: ${err.message}`, 'error');
    } finally {
        btnSubmitCreate.disabled = false;
        btnSubmitCreate.innerHTML = '<span>Launch Virtual Machine</span>';
    }
});
