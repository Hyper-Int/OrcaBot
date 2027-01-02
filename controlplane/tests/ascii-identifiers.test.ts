// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Audit F12: a Cyrillic letter inside an identifier looks like a Latin one in
// review but is a different symbol, so a function can silently shadow or bypass
// a security check. Every identifier in the control plane must be ASCII.
import { describe, expect, it } from 'vitest';
import ts from 'typescript';
import { readdirSync, readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';

const NON_ASCII = /[^\x00-\x7f]/;

export function nonAsciiIdentifiers(fileName: string, text: string): string[] {
  const sf = ts.createSourceFile(fileName, text, ts.ScriptTarget.Latest, true);
  const found: string[] = [];
  const walk = (n: ts.Node): void => {
    if ((ts.isIdentifier(n) || ts.isPrivateIdentifier(n)) && NON_ASCII.test(n.text)) {
      const { line } = sf.getLineAndCharacterOfPosition(n.getStart(sf));
      found.push(`${fileName}:${line + 1}: ${JSON.stringify(n.text)}`);
    }
    ts.forEachChild(n, walk);
  };
  walk(sf);
  return found;
}

function tsFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const p = join(dir, name);
    if (name === 'node_modules') return [];
    if (statSync(p).isDirectory()) return tsFiles(p);
    return /\.tsx?$/.test(name) ? [p] : [];
  });
}

describe('ASCII identifiers (audit F12)', () => {
  it('flags a Cyrillic letter inside a name', () => {
    // "о" below is U+043E (Cyrillic), not Latin "o".
    expect(nonAsciiIdentifiers('x.ts', 'function getDashbоardRole() {}')).toHaveLength(1);
  });

  it('ignores non-ASCII text in comments and strings', () => {
    expect(nonAsciiIdentifiers('x.ts', '// проверка\nconst s = "привет";')).toEqual([]);
  });

  it('control plane sources and tests contain only ASCII identifiers', () => {
    const root = join(__dirname, '..');
    const findings = [...tsFiles(join(root, 'src')), ...tsFiles(join(root, 'tests'))].flatMap((f) =>
      nonAsciiIdentifiers(f, readFileSync(f, 'utf8')),
    );
    expect(findings).toEqual([]);
  });
});
