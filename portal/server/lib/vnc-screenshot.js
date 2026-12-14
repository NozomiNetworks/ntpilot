'use strict';

// Capture a VM's current display straight from its QEMU VNC server.
//
// The lab's QEMU is launched with `-vnc <bind>:<display>,lossy=on` and no
// password (see lib/vm-manager.js), so we request the `None` security type and
// the `raw` encoding only. The output defaults are deliberately small: half
// resolution, RGB (alpha dropped) and maximum deflate, because a screenshot is
// usually fed to a model or shown inline rather than archived.

const net = require('node:net');
const rfb = require('rfb2');
const { PNG } = require('pngjs');

const DEFAULT_SCALE = 0.5;
const DEFAULT_COMPRESS_LEVEL = 9;
const DEFAULT_TIMEOUT_MS = 10000;
// QEMU answers a non-incremental request with one full-screen rectangle. If an
// update is split, wait this long for the remaining rectangles before encoding
// what arrived.
const UPDATE_SETTLE_MS = 150;

function screenshotError(code, message, httpStatus) {
    return Object.assign(new Error(message), { code, httpStatus });
}

// Parse and validate the query options shared by the HTTP route and any other
// caller. Undefined fields mean "use the module default".
function parseScreenshotOptions(query = {}) {
    const number = (raw, name) => {
        if (raw === undefined || raw === null || raw === '') return undefined;
        const value = Number(raw);
        if (!Number.isFinite(value)) {
            throw screenshotError('INVALID_SCREENSHOT_OPTION', `${name} must be a number`, 400);
        }
        return value;
    };

    const scale = number(query.scale, 'scale');
    if (scale !== undefined && (scale <= 0 || scale > 1)) {
        throw screenshotError('INVALID_SCREENSHOT_OPTION', 'scale must be greater than 0 and at most 1', 400);
    }

    const maxWidth = number(query.max_width, 'max_width');
    if (maxWidth !== undefined && (!Number.isInteger(maxWidth) || maxWidth < 0)) {
        throw screenshotError('INVALID_SCREENSHOT_OPTION', 'max_width must be a non-negative integer', 400);
    }

    const compressLevel = number(query.compress_level, 'compress_level');
    if (compressLevel !== undefined && (!Number.isInteger(compressLevel) || compressLevel < 0 || compressLevel > 9)) {
        throw screenshotError('INVALID_SCREENSHOT_OPTION', 'compress_level must be an integer between 0 and 9', 400);
    }

    return { scale, maxWidth, compressLevel };
}

// Delivered image size: scale first, then the optional width cap, never
// upscaling past the native resolution.
function targetSize(width, height, scale, maxWidth) {
    const effectiveScale = scale === undefined ? DEFAULT_SCALE : scale;
    let targetWidth = Math.max(1, Math.round(width * effectiveScale));
    if (maxWidth) targetWidth = Math.min(targetWidth, maxWidth);
    targetWidth = Math.min(targetWidth, width);
    const targetHeight = Math.max(1, Math.round(height * (targetWidth / width)));
    return { width: targetWidth, height: targetHeight };
}

function blitRaw(framebuffer, fbWidth, fbHeight, format, rect) {
    const { bpp, isBigEndian, redShift, greenShift, blueShift, redMax, greenMax, blueMax } = format;
    const bytesPerPixel = bpp >> 3;
    const data = rect.data;
    const redScale = 255 / (redMax || 255);
    const greenScale = 255 / (greenMax || 255);
    const blueScale = 255 / (blueMax || 255);

    let offset = 0;
    for (let y = 0; y < rect.height; y++) {
        const dstY = rect.y + y;
        if (dstY >= fbHeight) break;
        for (let x = 0; x < rect.width; x++, offset += bytesPerPixel) {
            const dstX = rect.x + x;
            if (dstX >= fbWidth) continue;
            const value = isBigEndian ? data.readUInt32BE(offset) : data.readUInt32LE(offset);
            const index = (dstY * fbWidth + dstX) * 4;
            framebuffer[index] = Math.round(((value >>> redShift) & redMax) * redScale);
            framebuffer[index + 1] = Math.round(((value >>> greenShift) & greenMax) * greenScale);
            framebuffer[index + 2] = Math.round(((value >>> blueShift) & blueMax) * blueScale);
            framebuffer[index + 3] = 255;
        }
    }
}

// Area-average downscale. Cheap and, unlike nearest-neighbour, keeps text and
// icons from aliasing into noise at the small default sizes.
function boxResize(rgba, srcWidth, srcHeight, dstWidth, dstHeight) {
    if (dstWidth === srcWidth && dstHeight === srcHeight) return rgba;
    const out = Buffer.alloc(dstWidth * dstHeight * 4);
    const xRatio = srcWidth / dstWidth;
    const yRatio = srcHeight / dstHeight;

    for (let y = 0; y < dstHeight; y++) {
        const sy0 = Math.floor(y * yRatio);
        const sy1 = Math.min(srcHeight, Math.max(sy0 + 1, Math.floor((y + 1) * yRatio)));
        for (let x = 0; x < dstWidth; x++) {
            const sx0 = Math.floor(x * xRatio);
            const sx1 = Math.min(srcWidth, Math.max(sx0 + 1, Math.floor((x + 1) * xRatio)));
            let red = 0;
            let green = 0;
            let blue = 0;
            let count = 0;
            for (let sy = sy0; sy < sy1; sy++) {
                let offset = (sy * srcWidth + sx0) * 4;
                for (let sx = sx0; sx < sx1; sx++, offset += 4) {
                    red += rgba[offset];
                    green += rgba[offset + 1];
                    blue += rgba[offset + 2];
                    count++;
                }
            }
            const index = (y * dstWidth + x) * 4;
            out[index] = Math.round(red / count);
            out[index + 1] = Math.round(green / count);
            out[index + 2] = Math.round(blue / count);
            out[index + 3] = 255;
        }
    }
    return out;
}

function encodePNG(rgba, width, height, deflateLevel) {
    const image = new PNG({ width, height });
    image.data = rgba;
    // Colour type 2 drops the fully-opaque alpha channel; level 9 is pngjs's
    // maximum deflate.
    return PNG.sync.write(image, { colorType: 2, deflateLevel: deflateLevel ?? DEFAULT_COMPRESS_LEVEL });
}

// Connect, request the whole framebuffer non-incrementally and resolve once it
// has been assembled. Never throws for a remote problem: everything is a
// rejected promise carrying a `code`/`httpStatus`.
function captureFramebuffer({ host, port, timeoutMs = DEFAULT_TIMEOUT_MS }) {
    return new Promise((resolve, reject) => {
        const socket = net.connect({ host, port });
        let settled = false;
        let width = 0;
        let height = 0;
        let framebuffer = null;
        let covered = 0;
        let deadline = null;
        let settle = null;
        let format = null;

        const finish = result => {
            if (settled) return;
            settled = true;
            clearTimeout(deadline);
            clearTimeout(settle);
            try {
                socket.destroy();
            } catch (_) {}
            if (result instanceof Error) reject(result);
            else resolve(result);
        };
        const fail = error => finish(error instanceof Error ? error : new Error(String(error)));

        // rfb2 throws from inside its protocol callbacks (unsupported security,
        // malformed frames). Those run inside the socket's data handler, so an
        // uncaught throw would take the whole portal process down; convert it
        // into a rejected capture instead.
        const emit = socket.emit.bind(socket);
        socket.emit = (event, ...args) => {
            if (event !== 'data') return emit(event, ...args);
            try {
                return emit(event, ...args);
            } catch (error) {
                const message = String((error && error.message) || error);
                const code = /security/i.test(message) ? 'VNC_AUTH_REQUIRED' : 'VNC_PROTOCOL_ERROR';
                const status = code === 'VNC_AUTH_REQUIRED' ? 501 : 502;
                fail(screenshotError(code, message, status));
                return false;
            }
        };

        deadline = setTimeout(() => {
            fail(screenshotError('VNC_TIMEOUT', `no framebuffer received within ${timeoutMs} ms`, 504));
        }, timeoutMs);

        const client = rfb.createConnection({ stream: socket, security: [rfb.security.None] });
        client.on('error', error => {
            fail(screenshotError('VNC_PROTOCOL_ERROR', String((error && error.message) || error), 502));
        });
        client.on('connect', () => {
            width = client.width;
            height = client.height;
            if (client.bpp !== 32) {
                fail(
                    screenshotError(
                        'VNC_UNSUPPORTED_PIXEL_FORMAT',
                        `unsupported VNC pixel depth: ${client.bpp}bpp`,
                        502,
                    ),
                );
                return;
            }
            format = {
                bpp: client.bpp,
                isBigEndian: client.isBigEndian,
                redShift: client.redShift,
                greenShift: client.greenShift,
                blueShift: client.blueShift,
                redMax: client.redMax,
                greenMax: client.greenMax,
                blueMax: client.blueMax,
            };
            framebuffer = Buffer.alloc(width * height * 4, 0xff);
        });
        client.on('rect', rect => {
            if (settled || rect.encoding !== rfb.encodings.raw || !framebuffer) return;
            blitRaw(framebuffer, width, height, format, rect);
            covered += rect.width * rect.height;
            if (covered >= width * height) {
                finish({ width, height, framebuffer });
                return;
            }
            clearTimeout(settle);
            settle = setTimeout(() => finish({ width, height, framebuffer }), UPDATE_SETTLE_MS);
        });
    });
}

async function captureVncScreenshot({ host, port, timeoutMs, scale, maxWidth, compressLevel }) {
    const { width, height, framebuffer } = await captureFramebuffer({ host, port, timeoutMs });
    const target = targetSize(width, height, scale, maxWidth);
    const resized = boxResize(framebuffer, width, height, target.width, target.height);
    return {
        png: encodePNG(resized, target.width, target.height, compressLevel),
        width: target.width,
        height: target.height,
    };
}

module.exports = {
    captureVncScreenshot,
    parseScreenshotOptions,
    targetSize,
    boxResize,
    DEFAULT_SCALE,
    DEFAULT_COMPRESS_LEVEL,
    DEFAULT_TIMEOUT_MS,
};
