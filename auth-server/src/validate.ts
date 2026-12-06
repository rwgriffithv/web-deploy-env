import { HttpError } from "./errors.js";

export function bodyRecord(body: unknown): Record<string, unknown> {
  if (typeof body !== "object" || body === null) {
    throw new HttpError(400, "body_required");
  }
  return body as Record<string, unknown>;
}

export function requireString(
  body: Record<string, unknown>,
  field: string,
  maxLength: number,
): string {
  const value = body[field];
  if (typeof value !== "string" || value.trim() === "") {
    throw new HttpError(400, `${field}_required`);
  }
  if (value.length > maxLength) {
    throw new HttpError(400, `${field}_too_long`);
  }
  return value;
}

// Username is the only login identifier. Email-shaped values are allowed
// so apps that want email-as-username can use them directly; there is no
// separate email identity field.
export function requireUsername(body: Record<string, unknown>): string {
  const username = requireString(body, "username", 254).trim();
  if (!/^[A-Za-z0-9._@+-]{3,254}$/.test(username)) {
    throw new HttpError(400, "invalid_username");
  }
  return username;
}

// Account-token purposes are app-defined labels, not credentials: lowercase
// snake_case words. The service enforces the format and exact matching at
// confirm, never the purpose's meaning.
export function requirePurpose(body: Record<string, unknown>): string {
  const purpose = requireString(body, "purpose", 64).trim();
  if (!/^[a-z][a-z0-9_]{2,63}$/.test(purpose)) {
    throw new HttpError(400, "invalid_purpose");
  }
  return purpose;
}

export function requirePassword(
  body: Record<string, unknown>,
  field: string,
  minLength: number,
): string {
  const value = body[field];
  if (typeof value !== "string" || value === "") {
    throw new HttpError(400, `${field}_required`);
  }
  if (value.length > 1024) {
    throw new HttpError(400, `${field}_too_long`);
  }
  if (value.length < minLength) {
    throw new HttpError(400, "password_too_short");
  }
  return value;
}
