import { randomBytes } from 'node:crypto';
import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';
import path from 'node:path';

const root = path.resolve(import.meta.dirname, '..', process.argv[2] ?? 'dist-e2e');
const port = Number(process.argv[3] ?? '5193');
const TYPES = { '.html': 'text/html; charset=utf-8', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.ico': 'image/x-icon', '.woff2': 'font/woff2', '.txt': 'text/plain' };

const csp = (nonce) =>
  [
    "default-src 'none'",
    "script-src 'self'",
    `style-src 'self' 'nonce-${nonce}'`,
    "img-src 'self' data:",
    "font-src 'self' data:",
    "connect-src 'self'",
    "manifest-src 'self'",
    "base-uri 'none'",
    "form-action 'self'",
    "frame-ancestors 'none'",
    "object-src 'none'",
  ].join('; ');

createServer(async (req, res) => {
  const url = new URL(req.url ?? '/', 'http://localhost');
  let file = path.join(root, path.normalize(url.pathname));
  let body = file.startsWith(root + path.sep) ? await readFile(file).catch(() => null) : null;
  if (body === null || file.endsWith('index.html')) {
    file = path.join(root, 'index.html');
    body = await readFile(file);
  }
  const nonce = randomBytes(18).toString('base64');
  if (file.endsWith('index.html')) body = Buffer.from(body.toString('utf8').replaceAll('__CSP_NONCE__', nonce));
  res.writeHead(200, {
    'Content-Type': TYPES[path.extname(file)] ?? 'application/octet-stream',
    'Content-Security-Policy': csp(nonce),
    'X-Content-Type-Options': 'nosniff',
    'Cache-Control': 'no-store',
  });
  res.end(body);
}).listen(port, '127.0.0.1');
