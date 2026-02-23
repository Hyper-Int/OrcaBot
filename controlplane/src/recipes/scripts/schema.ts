// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

/**
 * Recipe Script Schema
 *
 * JSON scripts define automated smoke tests / chaos monkey flows for Orcabot dashboards.
 * Scripts are static, versioned files checked into the repo — predictable and repeatable.
 * Triggered by admin users via Orcabot chat or scheduled execution.
 *
 * Execution flow:
 *   1. Script loader reads JSON script
 *   2. Converts to Recipe format (steps with IDs)
 *   3. Creates recipe + execution in DB
 *   4. RecipeExecutorDO drives step execution
 *   5. Results stored as artifacts (pass/fail per assertion)
 */

export interface RecipeScript {
  /** Unique name for the script (used as identifier) */
  name: string;
  /** Human-readable description */
  description: string;
  /** Overall timeout in milliseconds */
  timeoutMs: number;
  /** Sequential steps to execute */
  steps: RecipeScriptStep[];
}

export interface RecipeScriptStep {
  /** Step type — maps to RecipeStepType */
  type:
    | 'create_terminal'
    | 'setup_secrets'
    | 'send_input'
    | 'wait_for_agent'
    | 'read_output'
    | 'assert'
    | 'wait'
    | 'cleanup';
  /** Human-readable step name */
  name: string;
  /** Step-type-specific configuration */
  config: Record<string, unknown>;
  /** What to do on error (default: 'fail') */
  onError?: 'fail' | 'skip';
}

// ── Step Config Types ─────────────────────────────────────────────────

export interface CreateTerminalConfig {
  /** Alias to reference this terminal in subsequent steps */
  alias: string;
  /** Display name for the terminal */
  name?: string;
  /** Boot command: "gemini", "codex", "claude", or a shell command */
  bootCommand?: string;
}

export interface SetupSecretsConfig {
  /** Secrets to push to the sandbox session */
  secrets: Array<{
    name: string;
    /** Actual value, or use context variable reference like "${GEMINI_API_KEY}" */
    value: string;
    /** Whether to use broker protection (default: false) */
    brokerProtected?: boolean;
  }>;
}

export interface SendInputConfig {
  /** Terminal alias to send input to */
  alias: string;
  /** Text to send */
  text: string;
  /** Whether to use execute mode (default: true for agent terminals) */
  execute?: boolean;
}

export interface WaitForAgentConfig {
  /** Terminal alias to wait on */
  alias: string;
  /** Timeout in milliseconds (default: 300000 = 5 min) */
  timeoutMs?: number;
}

export interface ReadOutputConfig {
  /** Terminal alias to read output from */
  alias: string;
  /** Context variable name to save output to (for assertions) */
  saveAs?: string;
}

export interface AssertConfig {
  /** Context variable name to check */
  source: string;
  /** Pattern to match against */
  pattern: string;
  /** Match type */
  type: 'contains' | 'not_contains' | 'regex';
}

export interface WaitConfig {
  /** Duration in milliseconds */
  durationMs: number;
}

export interface CleanupConfig {
  /** Terminal aliases to clean up (default: all) */
  aliases?: string[];
}
