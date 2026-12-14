'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const net = require('node:net');
const { PNG } = require('pngjs');

const { freePort } = require('./helpers');
const {
    captureVncScreenshot,
    parseScreenshotOptions,
    targetSize,
    boxResize,
    DEFAULT_SCALE,
    DEFAULT_COMPRESS_LEVEL,
} = require('../lib/vnc-screenshot');

// --- fake QEMU VNC server --------------------------------------------------
// Speaks just enough RFB 3.8 (None security, raw encoding) to drive the client
// under test: version, security handshake, ServerInit, then a single
// full-screen framebuffer update once the client asks for one.

function serverInit(width, height) {
    const header = Buffer.alloc(24);
    header.writeUInt16BE(width, 0);
    header.writeUInt16BE(height, 2);
    header.writeUInt8(32, 4); // bits-per-pixel
    header.writeUInt8(24, 5); // depth
    header.writeUInt8(0, 6); // little-endian
    header.writeUInt8(1, 7); // true colour
    header.writeUInt16BE(255, 8); // red max
    header.writeUInt16BE(255, 10); // green max
    header.writeUInt16BE(255, 12); // blue max
    header.writeUInt8(16, 14); // red shift
    header.writeUInt8(8, 15); // green shift
    header.writeUInt8(0, 16); // blue shift
    header.writeUInt32BE(1, 20); // name length
    return Buffer.concat([header, Buffer.from('x')]);
}

function framebufferUpdate(width, height, [red, green, blue]) {
    const pixels = Buffer.alloc(width * height * 4);
    const value = (red << 16) | (green << 8) | blue;
    for (let i = 0; i < width * height; i++) pixels.writeUInt32LE(value >>> 0, i * 4);
    const rect = Buffer.alloc(12);
    rect.writeUInt16BE(0, 0);
    rect.writeUInt16BE(0, 2);
    rect.writeUInt16BE(width, 4);
    rect.writeUInt16BE(height, 6);
    rect.writeInt32BE(0, 8); // raw encoding
    const header = Buffer.alloc(4);
    header.writeUInt8(0, 0); // FramebufferUpdate
    header.writeUInt16BE(1, 2); // one rectangle
    return Buffer.concat([header, rect, pixels]);
}

function startFakeRfbServer({ width, height, color, securityType = 1 }) {
    return new Promise(resolve => {
        const server = net.createServer(socket => {
            let buffer = Buffer.alloc(0);
            let phase = 'version';
            const need = n => buffer.length >= n;
            const take = n => {
                const out = buffer.subarray(0, n);
                buffer = buffer.subarray(n);
                return out;
            };

            socket.write('RFB 003.008\n');
            socket.on('data', chunk => {
                buffer = Buffer.concat([buffer, chunk]);
                for (;;) {
                    if (phase === 'version') {
                        if (!need(12)) return;
                        take(12);
                        phase = 'security-choice';
                        socket.write(Buffer.from([1, securityType]));
                    } else if (phase === 'security-choice') {
                        if (!need(1)) return;
                        take(1);
                        phase = 'client-init';
                        socket.write(Buffer.from([0, 0, 0, 0])); // SecurityResult OK
                    } else if (phase === 'client-init') {
                        if (!need(1)) return;
                        take(1);
                        phase = 'client-messages';
                        socket.write(serverInit(width, height));
                    } else {
                        if (!need(1)) return;
                        const type = buffer[0];
                        if (type === 0) {
                            if (!need(20)) return;
                            take(20); // SetPixelFormat
                        } else if (type === 2) {
                            if (!need(4)) return;
                            const count = buffer.readUInt16BE(2);
                            if (!need(4 + count * 4)) return;
                            take(4 + count * 4); // SetEncodings
                        } else if (type === 3) {
                            if (!need(10)) return;
                            take(10); // FramebufferUpdateRequest
                            socket.write(framebufferUpdate(width, height, color));
                        } else {
                            return; // unexpected client message; stop parsing
                        }
                    }
                }
            });
        });
        server.listen(0, '127.0.0.1', () => resolve({ server, port: server.address().port }));
    });
}

// --- pure helpers ----------------------------------------------------------

test('targetSize defaults to half resolution and honours max_width without upscaling', () => {
    assert.deepEqual(targetSize(1920, 1080, undefined, undefined), { width: 960, height: 540 });
    assert.deepEqual(targetSize(1000, 500, 1, undefined), { width: 1000, height: 500 });
    // max_width caps the scaled size, and never grows the image.
    assert.deepEqual(targetSize(1920, 1080, 1, 640), { width: 640, height: 360 });
    assert.deepEqual(targetSize(400, 300, 1, 800), { width: 400, height: 300 });
    assert.equal(DEFAULT_SCALE, 0.5);
    assert.equal(DEFAULT_COMPRESS_LEVEL, 9);
});

test('boxResize averages source blocks and keeps the image opaque', () => {
    const rgba = Buffer.from([
        0, 0, 0, 255, 0, 0, 0, 255, 255, 255, 255, 255, 255, 255, 255, 255, 0, 0, 0, 255, 0, 0, 0, 255, 255, 255, 255,
        255, 255, 255, 255, 255,
    ]);
    const out = boxResize(rgba, 4, 2, 2, 1);
    assert.equal(out.length, 2 * 1 * 4);
    assert.deepEqual([...out.subarray(0, 4)], [0, 0, 0, 255]);
    assert.deepEqual([...out.subarray(4, 8)], [255, 255, 255, 255]);
});

test('parseScreenshotOptions validates ranges', () => {
    assert.deepEqual(parseScreenshotOptions({}), { scale: undefined, maxWidth: undefined, compressLevel: undefined });
    assert.deepEqual(parseScreenshotOptions({ scale: '0.25', max_width: '640', compress_level: '1' }), {
        scale: 0.25,
        maxWidth: 640,
        compressLevel: 1,
    });
    for (const query of [
        { scale: '0' },
        { scale: '2' },
        { max_width: '-1' },
        { compress_level: '10' },
        { scale: 'x' },
    ]) {
        assert.throws(() => parseScreenshotOptions(query), /INVALID_SCREENSHOT_OPTION|scale|max_width|compress_level/);
    }
});

// --- end to end over a socket ----------------------------------------------

test('captureVncScreenshot assembles a raw framebuffer into a scaled PNG', async t => {
    const { server, port } = await startFakeRfbServer({ width: 4, height: 4, color: [10, 20, 30] });
    t.after(() => server.close());

    const shot = await captureVncScreenshot({ host: '127.0.0.1', port, timeoutMs: 5000 });
    assert.equal(shot.width, 2);
    assert.equal(shot.height, 2);
    assert.deepEqual([...shot.png.subarray(0, 8)], [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

    const decoded = PNG.sync.read(shot.png);
    assert.equal(decoded.width, 2);
    assert.equal(decoded.height, 2);
    // Every source pixel is the same colour, so the downscale must preserve it.
    assert.deepEqual([...decoded.data.subarray(0, 4)], [10, 20, 30, 255]);
});

test('captureVncScreenshot returns native pixels when scale is 1', async t => {
    const { server, port } = await startFakeRfbServer({ width: 4, height: 4, color: [200, 100, 50] });
    t.after(() => server.close());

    const shot = await captureVncScreenshot({ host: '127.0.0.1', port, timeoutMs: 5000, scale: 1 });
    assert.deepEqual({ width: shot.width, height: shot.height }, { width: 4, height: 4 });
    const decoded = PNG.sync.read(shot.png);
    assert.deepEqual([...decoded.data.subarray(0, 4)], [200, 100, 50, 255]);
});

test('captureVncScreenshot reports that a password-only server requires authentication', async t => {
    const { server, port } = await startFakeRfbServer({ width: 4, height: 4, color: [0, 0, 0], securityType: 2 });
    t.after(() => server.close());

    await assert.rejects(captureVncScreenshot({ host: '127.0.0.1', port, timeoutMs: 5000 }), {
        code: 'VNC_AUTH_REQUIRED',
        httpStatus: 501,
    });
});

test('captureVncScreenshot fails fast when nothing answers', async () => {
    const port = await freePort();
    await assert.rejects(
        captureVncScreenshot({ host: '127.0.0.1', port, timeoutMs: 500 }),
        error => ['ECONNREFUSED', 'VNC_TIMEOUT', 'VNC_PROTOCOL_ERROR'].includes(error.code) || error.code === undefined,
    );
});
