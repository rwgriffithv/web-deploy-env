import crypto from "node:crypto";

const SALT_LENGTH = 32;
const KEY_LENGTH = 64;

// `salt:hash` scrypt format shared with operator seed tooling, so hashes
// remain portable between seed scripts and this service.
export function hashPassword(password: string): string {
  const salt = crypto.randomBytes(SALT_LENGTH).toString("base64");
  const hash = crypto.scryptSync(password, salt, KEY_LENGTH).toString("base64");
  return `${salt}:${hash}`;
}

export function verifyPassword(password: string, stored: string): boolean {
  const colon = stored.indexOf(":");
  if (colon === -1) return false;
  const salt = stored.slice(0, colon);
  const expected = Buffer.from(stored.slice(colon + 1));
  const actual = Buffer.from(crypto.scryptSync(password, salt, KEY_LENGTH).toString("base64"));
  if (actual.length !== expected.length) return false;
  return crypto.timingSafeEqual(actual, expected);
}
