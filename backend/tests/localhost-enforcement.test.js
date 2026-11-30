/**
 * Tests for:
 *  1. Database connection URL enforcement (localhost / 127.0.0.1 / ::1 only; external hosts rejected)
 *  2. gettalk-backend server listening in localhost-only mode (127.0.0.1 / ::1 / localhost) for Nginx reverse proxy
 *  3. HTTP and Socket.IO middleware rejecting non-loopback direct socket connections with 403 FORBIDDEN
 */

import { test, describe } from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import env, {
  isLoopbackHost,
  normalizeLoopbackBindHost,
  enforceLocalhostDatabaseUrl,
} from '../src/config/env.js';
import {
  isLocalhostSocketAddress,
  createLocalhostOnlyMiddleware,
  socketLocalhostOnly,
} from '../src/middleware/localhost-only.middleware.js';
import { FORBIDDEN } from '../src/errors/error-codes.js';

describe('Localhost Database Access Enforcement (Outbound PostgreSQL Port Closed)', () => {
  test('isLoopbackHost identifies localhost, 127.0.0.1/8, and IPv6 ::1 accurately', () => {
    assert.equal(isLoopbackHost('localhost'), true);
    assert.equal(isLoopbackHost('LOCALHOST'), true);
    assert.equal(isLoopbackHost('127.0.0.1'), true);
    assert.equal(isLoopbackHost('127.0.0.2'), true);
    assert.equal(isLoopbackHost('::1'), true);
    assert.equal(isLoopbackHost('[::1]'), true);

    assert.equal(isLoopbackHost('0.0.0.0'), false);
    assert.equal(isLoopbackHost('192.168.1.10'), false);
    assert.equal(isLoopbackHost('10.0.0.5'), false);
    assert.equal(isLoopbackHost('pg-3d4d51fe.c.aivencloud.com'), false);
    assert.equal(isLoopbackHost('db.supabase.co'), false);
    assert.equal(isLoopbackHost(''), false);
  });

  test('enforceLocalhostDatabaseUrl accepts localhost, 127.0.0.1, ::1, and local Unix socket PostgreSQL URLs', () => {
    const validUrls = [
      'postgresql://postgres:postgres@localhost:5432/gettalk',
      'postgresql://postgres:postgres@127.0.0.1:5432/gettalk?sslmode=disable',
      'postgres://gettalk_user:secret@127.0.0.1:5432/gettalk',
      'postgresql://postgres:postgres@[::1]:5432/gettalk',
      'postgresql:///gettalk?host=/var/run/postgresql',
    ];

    for (const url of validUrls) {
      const validated = enforceLocalhostDatabaseUrl(url);
      assert.ok(validated.startsWith('postgres'), `Expected ${url} to be accepted`);
    }
  });

  test('enforceLocalhostDatabaseUrl rejects external / remote PostgreSQL hosts', () => {
    const externalUrls = [
      'postgres://avnadmin:secret@pg-3d4d51fe-sughara76-85f6.c.aivencloud.com:20324/defaultdb?sslmode=require',
      'postgresql://postgres:secret@db.grlxndmktyqxddnijqqn.supabase.co:5432/postgres',
      'postgresql://user:pass@192.168.1.100:5432/gettalk',
      'postgresql://user:pass@10.10.0.15:5432/gettalk',
      'postgresql://user:pass@0.0.0.0:5432/gettalk',
    ];

    for (const remoteUrl of externalUrls) {
      assert.throws(
        () => enforceLocalhostDatabaseUrl(remoteUrl),
        /localhost/i,
        `Expected external database URL ${remoteUrl} to be rejected`
      );
    }
  });

  test('active runtime env.databaseUrl is bound to a localhost PostgreSQL instance', () => {
    const parsed = new URL(env.databaseUrl);
    assert.equal(
      isLoopbackHost(parsed.hostname),
      true,
      `env.databaseUrl hostname must be localhost/loopback, got ${parsed.hostname}`
    );
  });
});

describe('gettalk-backend Nginx Localhost-Only Listener & Guard Mode', () => {
  test('normalizeLoopbackBindHost maps wildcard or empty hosts to 127.0.0.1 and rejects non-loopback IPs', () => {
    assert.equal(normalizeLoopbackBindHost('127.0.0.1'), '127.0.0.1');
    assert.equal(normalizeLoopbackBindHost('localhost'), 'localhost');
    assert.equal(normalizeLoopbackBindHost('::1'), '::1');
    assert.equal(normalizeLoopbackBindHost('[::1]'), '::1');

    // Wildcard bind addresses are normalized to 127.0.0.1 so the server never listens on public interfaces
    assert.equal(normalizeLoopbackBindHost('0.0.0.0'), '127.0.0.1');
    assert.equal(normalizeLoopbackBindHost('::'), '127.0.0.1');
    assert.equal(normalizeLoopbackBindHost(''), '127.0.0.1');
    assert.equal(normalizeLoopbackBindHost(undefined), '127.0.0.1');

    // Explicit external interface bind addresses are rejected
    assert.throws(() => normalizeLoopbackBindHost('192.168.1.50'), /mode localhost/i);
    assert.throws(() => normalizeLoopbackBindHost('38.9.47.209'), /mode localhost/i);
  });

  test('active runtime env.host is restricted to localhost / loopback and trusts local loopback proxy', () => {
    assert.equal(
      isLoopbackHost(env.host),
      true,
      `env.host must be a loopback address, got ${env.host}`
    );
    assert.ok(env.trustProxy, 'trustProxy must be enabled for local Nginx reverse proxy');
  });

  test('isLocalhostSocketAddress validates IPv4, IPv6, and IPv4-mapped IPv6 loopback addresses', () => {
    assert.equal(isLocalhostSocketAddress('127.0.0.1'), true);
    assert.equal(isLocalhostSocketAddress('127.0.1.1'), true);
    assert.equal(isLocalhostSocketAddress('::1'), true);
    assert.equal(isLocalhostSocketAddress('::ffff:127.0.0.1'), true);
    assert.equal(isLocalhostSocketAddress('localhost'), true);

    assert.equal(isLocalhostSocketAddress('203.0.113.45'), false);
    assert.equal(isLocalhostSocketAddress('::ffff:203.0.113.45'), false);
    assert.equal(isLocalhostSocketAddress('192.168.0.10'), false);
    assert.equal(isLocalhostSocketAddress(''), false);
    assert.equal(isLocalhostSocketAddress(null), false);
  });

  test('localhostOnlyMiddleware allows Nginx loopback connections (with X-Forwarded-For) and rejects non-loopback sockets', () => {
    const mw = createLocalhostOnlyMiddleware();

    // 1. Connection from local Nginx (127.0.0.1) forwarding external client IP in X-Forwarded-For -> ALLOWED
    let err1 = null;
    let next1 = false;
    mw(
      {
        socket: { remoteAddress: '127.0.0.1' },
        headers: { 'x-forwarded-for': '203.0.113.88' },
      },
      {},
      (err) => {
        err1 = err || null;
        next1 = !err;
      }
    );
    assert.equal(err1, null);
    assert.equal(next1, true);

    // 2. Direct connection from external socket IP (bypassing Nginx on localhost) -> REJECTED 403 FORBIDDEN
    let err2 = null;
    mw(
      {
        socket: { remoteAddress: '203.0.113.88' },
        headers: {},
      },
      {},
      (err) => {
        err2 = err || null;
      }
    );
    assert.ok(err2);
    assert.equal(err2.statusCode, 403);
    assert.equal(err2.code, FORBIDDEN);
  });

  test('socketLocalhostOnly allows loopback Socket.IO handshakes from Nginx and rejects external direct sockets', () => {
    let allowedErr = null;
    socketLocalhostOnly(
      /** @type {any} */ ({
        request: { socket: { remoteAddress: '::ffff:127.0.0.1' } },
      }),
      (err) => {
        allowedErr = err || null;
      }
    );
    assert.equal(allowedErr, null);

    let blockedErr = null;
    socketLocalhostOnly(
      /** @type {any} */ ({
        request: { socket: { remoteAddress: '198.51.100.44' } },
      }),
      (err) => {
        blockedErr = err || null;
      }
    );
    assert.ok(blockedErr);
    assert.equal(blockedErr.code, FORBIDDEN);
    assert.equal(blockedErr.data?.code, FORBIDDEN);
  });

  test('HTTP server bound to 127.0.0.1 with localhostOnlyMiddleware serves requests proxied from localhost Nginx with X-Forwarded-For headers', async () => {
    const mw = createLocalhostOnlyMiddleware();
    const server = http.createServer((req, res) => {
      mw(req, res, (err) => {
        if (err) {
          res.writeHead(err.statusCode || 403, { 'Content-Type': 'application/json' });
          res.end(JSON.stringify({ error: { code: err.code, message: err.message } }));
          return;
        }
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ status: 'ok' }));
      });
    });
    const listenHost = normalizeLoopbackBindHost(env.host);
    await new Promise((resolve) => server.listen(0, listenHost, resolve));
    const addr = /** @type {import('node:net').AddressInfo} */ (server.address());
    assert.equal(addr.address, '127.0.0.1');

    try {
      const res = await fetch(`http://127.0.0.1:${addr.port}/health`, {
        headers: {
          'X-Real-IP': '198.51.100.25',
          'X-Forwarded-For': '198.51.100.25',
          'X-Forwarded-Proto': 'https',
        },
      });
      assert.equal(res.status, 200);
      assert.deepEqual(await res.json(), { status: 'ok' });
    } finally {
      await new Promise((resolve) => server.close(resolve));
    }
  });
});
