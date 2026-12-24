// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary
// REVISION: header-value-v1-unicode-names

/**
 * Make a string safe to send as an HTTP header value. fetch() throws
 * ("String contains non ISO-8859-1 code point") on e.g. a Japanese display
 * name, before the request is sent. Everything outside printable ASCII, and "%"
 * itself, is percent-encoded as UTF-8; plain ASCII is unchanged.
 * Decoded by decodeHeaderValue in controlplane/src/auth/header-value.ts.
 */
export function encodeHeaderValue(value: string): string {
  // Lone surrogates make encodeURIComponent throw; replace them first.
  return value
    .replace(/\p{Surrogate}/gu, "\uFFFD")
    .replace(/[^\x20-\x24\x26-\x7e]+/g, encodeURIComponent);
}
