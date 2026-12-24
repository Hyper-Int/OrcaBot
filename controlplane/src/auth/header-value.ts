// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: header-value-v1-unicode-names
const MODULE_REVISION = 'header-value-v1-unicode-names';
console.log(`[header-value] REVISION: ${MODULE_REVISION} loaded at ${new Date().toISOString()}`);

/**
 * Read a header the frontend percent-encoded (encodeHeaderValue in
 * frontend/src/lib/header-value.ts). Clients that send the raw value (the CLI,
 * older frontends) still work: a value that isn't valid encoding is returned as is.
 */
export function decodeHeaderValue(value: string | null): string | null {
  if (!value) return value;
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}
