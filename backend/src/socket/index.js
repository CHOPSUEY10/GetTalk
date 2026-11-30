import { Server } from 'socket.io';
import {
  socketLocalhostOnly,
  socketKillSwitch,
  socketAuth,
  socketConnectionLimit,
} from './middleware.js';
import { registerHandlers } from './handlers.js';
import * as rooms from './rooms.js';
import {
  handleSocketActive,
  handleSocketInactive,
  createPresenceMonitor,
} from './presence.js';
import {
  setLiveSocketChecker,
  pruneStalePresenceOnStartup,
} from '../services/presence.service.js';
import { isChatBackendEnabled } from '../services/kill-switch.service.js';
import { SERVICE_UNAVAILABLE } from '../errors/error-codes.js';
import { createCorsOptions } from '../config/cors.js';
import sessionMiddleware from '../config/session.js';
import logger from '../utils/logger.js';

function createKillSwitchMonitor(io, intervalMs = 2000) {
  const timer = setInterval(async () => {
    const sockets = io?.sockets?.sockets;
    if (!sockets || sockets.size === 0) return;

    const enabled = await isChatBackendEnabled();
    if (enabled) return;

    const msg =
      'GetTalk chat server is temporarily unavailable due to emergency security maintenance.';
    for (const sock of sockets.values()) {
      sock.emit('service:unavailable', { code: SERVICE_UNAVAILABLE, message: msg });
      sock.emit('error', { code: SERVICE_UNAVAILABLE, message: msg });
      const t = setTimeout(() => {
        sock.disconnect(true);
      }, 50);
      if (typeof t?.unref === 'function') {
        t.unref();
      }
    }
  }, intervalMs);

  if (typeof timer.unref === 'function') {
    timer.unref();
  }

  return () => clearInterval(timer);
}

export function createSocketServer(httpServer, env) {
  const io = new Server(httpServer, {
    cors: createCorsOptions(env.corsOrigins ?? env.corsOrigin),
    pingInterval: 15_000,
    pingTimeout: 10_000,
  });

  // Only accept WebSocket / Engine.IO connections forwarded via local loopback (Nginx reverse proxy)
  io.use(socketLocalhostOnly);

  // Reject new WebSocket connections immediately if Chat Server Kill Switch is engaged
  io.use(socketKillSwitch);

  // Share session middleware with Socket.IO
  io.use((socket, next) => {
    sessionMiddleware(socket.request, {}, next);
  });

  // Authenticate every incoming socket connection (plan §16)
  io.use(socketAuth);

  // Enforce maximum 3 concurrent WebSocket connections per user account (Rule #18)
  io.use(socketConnectionLimit);

  // Authoritatively verify Redis socket fields against live connected sockets on this server
  // so any ghost `s:<socketId>` left over from before a backend restart is immediately pruned.
  setLiveSocketChecker((socketId) => Boolean(io?.sockets?.sockets?.has(socketId)));
  pruneStalePresenceOnStartup().catch(() => {});

  const stopPresenceMonitor = createPresenceMonitor(io);
  const stopKillSwitchMonitor = createKillSwitchMonitor(io);
  const originalClose = io.close.bind(io);
  io.close = (cb) => {
    stopPresenceMonitor();
    stopKillSwitchMonitor();
    setLiveSocketChecker(null);
    return originalClose(cb);
  };

  io.on('connection', (socket) => {
    const userId = socket.data.user?.id;
    socket.data.sessionId = socket.request?.sessionID || null;
    logger.info(`Socket connected: ${socket.id} (user: ${userId})`);

    // Register domain event handlers on authenticated socket
    registerHandlers(socket, io);

    const initiallyActive = socket.handshake?.auth?.active !== false;
    if (userId && initiallyActive) {
      handleSocketActive(io, socket).catch((err) => {
        logger.warn('Failed to mark socket active on connect', {
          userId,
          message: err?.message,
        });
      });
    } else {
      socket.data.presenceActive = false;
      socket.data.lastHeartbeatAt = Date.now();
      if (userId) {
        // Prune any stale pre-restart socket entries in Redis when reconnecting in a hidden tab
        handleSocketInactive(io, socket).catch(() => {});
      }
    }

    socket.on('disconnect', (reason) => {
      if (userId) {
        socket.leave(rooms.userRoom(userId));
        handleSocketInactive(io, socket).catch((err) => {
          logger.warn('Failed to mark socket inactive on disconnect', {
            userId,
            message: err?.message,
          });
        });
      }
      logger.info(`Socket disconnected: ${socket.id}`, { reason, userId });
    });
  });

  return io;
}
