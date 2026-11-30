import AppError from '../errors/AppError.js';
import { FORBIDDEN } from '../errors/error-codes.js';

const LOOPBACK_ADDRESSES = new Set([
  '127.0.0.1',
  '::1',
  '::ffff:127.0.0.1',
  'localhost',
]);

/**
 * Checks whether a socket remoteAddress belongs to the local loopback interface
 * (where Nginx reverse proxy runs in localhost mode).
 *
 * @param {string | undefined | null} remoteAddress
 * @returns {boolean}
 */
export function isLocalhostSocketAddress(remoteAddress) {
  if (!remoteAddress || typeof remoteAddress !== 'string') return false;
  const trimmed = remoteAddress.trim().toLowerCase();
  if (LOOPBACK_ADDRESSES.has(trimmed)) return true;
  if (/^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(trimmed)) return true;
  if (/^::ffff:127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(trimmed)) return true;
  return false;
}

/**
 * Express middleware that restricts incoming TCP connections to localhost / loopback
 * (127.0.0.1 / ::1) so gettalk-backend only accepts traffic from the local Nginx reverse proxy.
 *
 * Note: Uses `req.socket.remoteAddress` (the actual TCP peer address, i.e. Nginx on 127.0.0.1)
 * rather than `req.ip` (which reflects `X-Forwarded-For` when `trust proxy` is enabled).
 */
export function createLocalhostOnlyMiddleware() {
  return function localhostOnlyMiddleware(req, _res, next) {
    const remoteAddress = req.socket?.remoteAddress || req.connection?.remoteAddress;
    // Allow in-memory test invocations where no real TCP socket is attached
    if (!remoteAddress) {
      return next();
    }
    if (!isLocalhostSocketAddress(remoteAddress)) {
      return next(
        new AppError(
          'Direct external connections are forbidden. Access is only permitted via local Nginx reverse proxy.',
          403,
          FORBIDDEN
        )
      );
    }
    return next();
  };
}

/**
 * Socket.IO Localhost-Only middleware.
 * Ensures WebSocket / Engine.IO connections only originate from the local loopback interface
 * (Nginx reverse proxy on 127.0.0.1 / ::1).
 *
 * @param {import('socket.io').Socket} socket
 * @param {Function} next
 */
export function socketLocalhostOnly(socket, next) {
  const remoteAddress =
    socket?.request?.socket?.remoteAddress ||
    socket?.conn?.remoteAddress ||
    socket?.handshake?.address;

  if (!remoteAddress || isLocalhostSocketAddress(remoteAddress)) {
    return next();
  }

  const message =
    'Direct external connections are forbidden. Access is only permitted via local Nginx reverse proxy.';
  const error = new Error(message);
  /** @type {any} */ (error).code = FORBIDDEN;
  /** @type {any} */ (error).data = {
    code: FORBIDDEN,
    message,
  };
  return next(error);
}

export const localhostOnlyMiddleware = createLocalhostOnlyMiddleware();
export default localhostOnlyMiddleware;
