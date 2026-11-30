import pg from 'pg';
import env, { enforceLocalhostDatabaseUrl, isLoopbackHost } from './env.js';
import logger from '../utils/logger.js';

const { Pool } = pg;

export function resolveDatabaseUrl(rawUrl) {
  const validatedUrl = enforceLocalhostDatabaseUrl(rawUrl);
  try {
    const parsed = new URL(validatedUrl);
    if (isLoopbackHost(parsed.hostname)) {
      // Localhost PostgreSQL connection: default to sslmode=disable if not explicitly set,
      // or keep libpq compatibility when sslmode=require is explicitly requested locally.
      if (parsed.searchParams.get('sslmode') === 'require' && !parsed.searchParams.has('uselibpqcompat')) {
        parsed.searchParams.set('uselibpqcompat', 'true');
      }
      return parsed.toString();
    }
  } catch {
    // Fallback jika bukan URL standar
  }
  return validatedUrl;
}

const pool = new Pool({
  connectionString: resolveDatabaseUrl(env.databaseUrl),
});

pool.on('error', (err) => {
  logger.error('Unexpected PostgreSQL pool error', { message: err.message });
});

/**
 * Execute a parameterised query.
 *
 * @param {string} text — SQL with $1, $2, … placeholders
 * @param {any[]}  params — values for placeholders
 * @returns {Promise<import('pg').QueryResult>}
 */
export async function query(text, params) {
  const start = Date.now();
  const result = await pool.query(text, params);
  const duration = Date.now() - start;

  logger.debug('Executed query', { text, duration, rows: result.rowCount });

  return result;
}

/**
 * Get a client from the pool (for transactions).
 */
export async function getClient() {
  return pool.connect();
}

export default pool;
