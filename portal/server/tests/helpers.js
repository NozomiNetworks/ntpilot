// Shared scaffolding for the portal test suites: a throwaway TLS cert, a free
// port, an authenticated request helper, and the portal startup wait.
const fs = require('node:fs');
const path = require('node:path');
const https = require('node:https');
const net = require('node:net');
const { execFileSync } = require('node:child_process');

function freePort() {
    return new Promise((resolve, reject) => {
        const server = net.createServer();
        server.once('error', reject);
        server.listen(0, '127.0.0.1', () => {
            const port = server.address().port;
            server.close(err => (err ? reject(err) : resolve(port)));
        });
    });
}

function certificate(dir) {
    const key = path.join(dir, 'server.key');
    const cert = path.join(dir, 'server.crt');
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
            '1',
            '-subj',
            '/CN=localhost',
            '-addext',
            'subjectAltName=DNS:localhost,IP:127.0.0.1',
            '-keyout',
            key,
            '-out',
            cert,
        ],
        { stdio: ['ignore', 'ignore', 'ignore'] },
    );
    return { key: fs.readFileSync(key), cert: fs.readFileSync(cert) };
}

function request(port, method, requestPath, body, credentials = 'manager:manager-secret') {
    return new Promise((resolve, reject) => {
        const data = body === undefined ? null : JSON.stringify(body);
        const req = https.request(
            {
                hostname: '127.0.0.1',
                port,
                method,
                path: requestPath,
                rejectUnauthorized: false,
                headers: {
                    Authorization: `Basic ${Buffer.from(credentials).toString('base64')}`,
                    ...(data ? { 'Content-Type': 'application/json', 'Content-Length': Buffer.byteLength(data) } : {}),
                },
            },
            res => {
                let raw = '';
                res.setEncoding('utf8');
                res.on('data', chunk => {
                    raw += chunk;
                });
                res.on('end', () => {
                    let parsed = null;
                    try {
                        parsed = raw ? JSON.parse(raw) : null;
                    } catch {
                        parsed = raw;
                    }
                    resolve({ status: res.statusCode, body: parsed });
                });
            },
        );
        req.once('error', reject);
        if (data) req.write(data);
        req.end();
    });
}

function waitForPortal(child) {
    return new Promise((resolve, reject) => {
        let output = '';
        const timer = setTimeout(() => reject(new Error(`portal did not start:\n${output}`)), 10000);
        const consume = chunk => {
            output += chunk.toString();
            if (output.includes('NTPilot Portal running')) {
                clearTimeout(timer);
                resolve();
            }
        };
        child.stdout.on('data', consume);
        child.stderr.on('data', consume);
        child.once('exit', code => {
            clearTimeout(timer);
            reject(new Error(`portal exited with ${code}:\n${output}`));
        });
    });
}

module.exports = { freePort, certificate, request, waitForPortal };
