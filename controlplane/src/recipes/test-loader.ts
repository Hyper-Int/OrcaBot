// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: test-loader-v3-load-from-json
const MODULE_REVISION = 'test-loader-v3-load-from-json';
console.log(`[test-loader] REVISION: ${MODULE_REVISION} loaded at ${new Date().toISOString()}`);

/**
 * Recipe Script Loader
 *
 * Loads JSON recipe scripts and converts them to Recipe format for execution
 * by the RecipeExecutorDO. Scripts are embedded at build time.
 */

import type { RecipeStep, RecipeStepType } from '../types';

// ── Embedded recipe scripts ──────────────────────────────────────────
// In production these would be loaded from R2, KV, or a build-time embed.
// For now, we embed them inline.

interface RecipeScript {
  name: string;
  description: string;
  timeoutMs: number;
  steps: Array<{
    type: string;
    name: string;
    config: Record<string, unknown>;
    onError?: 'fail' | 'skip';
  }>;
}

// Registry of built-in recipe scripts
const RECIPE_SCRIPTS: Record<string, RecipeScript> = {};

/**
 * Register a recipe script. Called at module load or by external loaders.
 */
export function registerTestScript(script: RecipeScript): void {
  RECIPE_SCRIPTS[script.name] = script;
}

/**
 * List all registered recipe scripts.
 */
export function listTestScripts(): Array<{ name: string; description: string; stepCount: number; timeoutMs: number }> {
  return Object.values(RECIPE_SCRIPTS).map(s => ({
    name: s.name,
    description: s.description,
    stepCount: s.steps.length,
    timeoutMs: s.timeoutMs,
  }));
}

/**
 * Get a recipe script by name.
 */
export function getTestScript(name: string): RecipeScript | null {
  return RECIPE_SCRIPTS[name] || null;
}

/**
 * Convert a recipe script to Recipe steps (with generated IDs and linked list).
 */
export function testScriptToRecipeSteps(script: RecipeScript): RecipeStep[] {
  const steps: RecipeStep[] = script.steps.map((step, i) => ({
    id: `step-${i}`,
    type: step.type as RecipeStepType,
    name: step.name,
    config: step.config,
    nextStepId: i < script.steps.length - 1 ? `step-${i + 1}` : null,
    onError: (step.onError || 'fail') as 'fail' | 'retry' | 'skip',
  }));

  return steps;
}

/**
 * Validate a recipe script has required fields and valid step types.
 */
export function validateTestScript(script: unknown): { valid: boolean; errors: string[] } {
  const errors: string[] = [];
  const s = script as Record<string, unknown>;

  if (!s.name || typeof s.name !== 'string') {
    errors.push('Missing or invalid "name" field');
  }
  if (!s.description || typeof s.description !== 'string') {
    errors.push('Missing or invalid "description" field');
  }
  if (!s.timeoutMs || typeof s.timeoutMs !== 'number' || s.timeoutMs <= 0) {
    errors.push('Missing or invalid "timeoutMs" field (must be positive number)');
  }
  if (!Array.isArray(s.steps) || s.steps.length === 0) {
    errors.push('Missing or empty "steps" array');
  }

  const validTypes = new Set([
    'create_terminal', 'setup_secrets', 'send_input', 'wait_for_agent',
    'read_output', 'assert', 'wait', 'cleanup',
  ]);

  if (Array.isArray(s.steps)) {
    for (let i = 0; i < s.steps.length; i++) {
      const step = s.steps[i] as Record<string, unknown>;
      if (!step.type || !validTypes.has(step.type as string)) {
        errors.push(`Step ${i}: invalid type "${step.type}"`);
      }
      if (!step.name || typeof step.name !== 'string') {
        errors.push(`Step ${i}: missing or invalid "name"`);
      }
      if (!step.config || typeof step.config !== 'object') {
        errors.push(`Step ${i}: missing or invalid "config"`);
      }
    }
  }

  return { valid: errors.length === 0, errors };
}

// ── Register built-in recipe scripts ─────────────────────────────────
// Scripts are loaded from JSON files in ./scripts/ — edit the JSON to change test behavior.

import geminiHelloWorld from './scripts/gemini-hello-world.json';

registerTestScript(geminiHelloWorld as RecipeScript);
