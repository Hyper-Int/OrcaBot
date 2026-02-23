// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary

// REVISION: recipe-executor-v7-stale-wake-guard
const MODULE_REVISION = 'recipe-executor-v7-stale-wake-guard';
console.log(`[recipe-executor] REVISION: ${MODULE_REVISION} loaded at ${new Date().toISOString()}`);

/**
 * RecipeExecutorDO — Durable Object for executing recipe steps sequentially.
 *
 * Each execution gets its own DO instance (keyed by executionId).
 * Uses alarms for step progression to avoid Worker timeout limits.
 * Supports async waits (wait_for_agent) via alarm polling + callback wake.
 *
 * Step types: create_terminal, setup_secrets, send_input, wait_for_agent,
 *             read_output, assert, wait, cleanup, run_agent
 */

import type { Env, RecipeStep } from '../types';
import { SandboxClient } from '../sandbox/client';
import { createPtyToken } from '../auth/pty-token';

// ── Types ─────────────────────────────────────────────────────────────

interface AliasEntry {
  sessionId: string;
  ptyId: string;
  machineId: string;
  dashboardItemId: string;
  /** DB sessions row ID (distinct from sandbox sessionId) */
  dbSessionId: string;
}

interface ExecutorState {
  executionId: string;
  recipeId: string;
  dashboardId: string;
  userId: string;
  steps: RecipeStep[];
  currentStepIndex: number;
  /** Key-value context that steps can read/write (e.g., read_output saves here) */
  context: Record<string, string>;
  /** Alias → terminal info mapping */
  aliases: Record<string, AliasEntry>;
  /** Sandbox session ID (shared for all terminals in this dashboard) */
  sandboxSessionId: string;
  sandboxMachineId: string;
  /** For wait_for_agent: tracks which alias we're waiting on */
  waitingForAlias?: string;
  waitStartedAt?: number;
  waitTimeoutMs?: number;
  /** Buffered wake callbacks keyed by alias — set when /wake arrives before wait_for_agent enters wait state */
  pendingWakeCallbacks?: Record<string, {
    ptyId?: string;
    status?: string;
    lastMessage?: string;
    error?: string;
  }>;
  /** Overall execution timeout */
  timeoutMs: number;
  startedAt: number;
  status: 'running' | 'completed' | 'failed';
  error?: string;
}

// ── Durable Object ────────────────────────────────────────────────────

export class RecipeExecutorDO implements DurableObject {
  private state: DurableObjectState;
  private env: Env;
  private executorState: ExecutorState | null = null;

  constructor(state: DurableObjectState, env: Env) {
    this.state = state;
    this.env = env;
  }

  async fetch(request: Request): Promise<Response> {
    const url = new URL(request.url);

    // POST /start — Begin execution of a recipe
    if (url.pathname === '/start' && request.method === 'POST') {
      const body = await request.json() as {
        executionId: string;
        recipeId: string;
        dashboardId: string;
        userId: string;
        steps: RecipeStep[];
        context?: Record<string, string>;
        sandboxSessionId: string;
        sandboxMachineId: string;
        timeoutMs?: number;
      };

      this.executorState = {
        executionId: body.executionId,
        recipeId: body.recipeId,
        dashboardId: body.dashboardId,
        userId: body.userId,
        steps: body.steps,
        currentStepIndex: 0,
        context: body.context || {},
        aliases: {},
        sandboxSessionId: body.sandboxSessionId,
        sandboxMachineId: body.sandboxMachineId,
        timeoutMs: body.timeoutMs || 300_000, // 5 min default
        startedAt: Date.now(),
        status: 'running',
      };

      await this.saveState();

      // Transition DB row from 'pending' to 'running' now that the DO has started
      await this.env.DB.prepare(
        `UPDATE executions SET status = 'running' WHERE id = ? AND status = 'pending'`
      ).bind(body.executionId).run();

      // Set alarm to execute first step immediately
      await this.state.storage.setAlarm(Date.now() + 100);

      return Response.json({ status: 'started', executionId: body.executionId });
    }

    // POST /wake — Callback from sandbox when agent stops
    if (url.pathname === '/wake' && request.method === 'POST') {
      await this.loadState();
      if (!this.executorState || this.executorState.status !== 'running') {
        return Response.json({ status: 'not_running' });
      }

      const data = await request.json() as {
        ptyId: string;
        status: string;
        lastMessage?: string;
        error?: string;
      };

      // Resolve ptyId to its alias
      const callbackAlias = data.ptyId
        ? Object.entries(this.executorState.aliases).find(([, e]) => e.ptyId === data.ptyId)?.[0]
        : undefined;

      // If not yet in wait_for_agent state for this alias (e.g., agent finished between
      // send_input and wait_for_agent), buffer the callback keyed by alias so the
      // corresponding stepWaitForAgent can consume it.
      const waitingAlias = this.executorState.waitingForAlias;
      const isWaitingForThis = waitingAlias && waitingAlias !== '_waitStep' && waitingAlias === callbackAlias;

      if (!isWaitingForThis) {
        if (callbackAlias) {
          if (!this.executorState.pendingWakeCallbacks) {
            this.executorState.pendingWakeCallbacks = {};
          }
          this.executorState.pendingWakeCallbacks[callbackAlias] = data;
          console.log(`[recipe-executor] /wake arrived early for alias "${callbackAlias}" — buffered (waiting: ${waitingAlias || 'none'}, execution: ${this.executorState.executionId})`);
          await this.saveState();
          return Response.json({ status: 'buffered', alias: callbackAlias });
        }
        // ptyId doesn't match any known alias — reject
        console.warn(`[recipe-executor] /wake from unknown ptyId ${data.ptyId} (execution: ${this.executorState.executionId})`);
        return Response.json({ status: 'unknown_pty' });
      }

      // Waiting for this exact alias — validate ptyId matches
      const waitingEntry = this.executorState.aliases[waitingAlias];
      if (waitingEntry && data.ptyId && data.ptyId !== waitingEntry.ptyId) {
        console.warn(`[recipe-executor] /wake ptyId mismatch: expected ${waitingEntry.ptyId} (alias "${waitingAlias}"), got ${data.ptyId}`);
        return Response.json({ status: 'pty_mismatch' });
      }

      // Store the callback data in context
      if (data.lastMessage) {
        this.executorState.context['_lastMessage'] = data.lastMessage;
      }
      if (data.status) {
        this.executorState.context['_callbackStatus'] = data.status;
      }

      // If the sandbox reported a failure, fail the execution rather than silently advancing
      const failureStatuses = new Set(['failed', 'timed_out', 'error', 'crashed']);
      if (data.status && failureStatuses.has(data.status)) {
        const errMsg = `Agent callback reported failure: status="${data.status}"${data.error ? ` error="${data.error}"` : ''}`;
        console.error(`[recipe-executor] ${errMsg} (alias: ${waitingAlias})`);
        this.executorState.waitingForAlias = undefined;
        this.executorState.waitStartedAt = undefined;
        this.executorState.waitTimeoutMs = undefined;
        await this.saveState();
        await this.failExecution(errMsg);
        return Response.json({ status: 'failed', error: errMsg });
      }

      // Clear the wait state and advance
      this.executorState.waitingForAlias = undefined;
      this.executorState.waitStartedAt = undefined;
      this.executorState.waitTimeoutMs = undefined;
      this.executorState.currentStepIndex++;

      await this.saveState();
      await this.syncProgressToDb();
      // Trigger next step
      await this.state.storage.setAlarm(Date.now() + 100);

      return Response.json({ status: 'woken' });
    }

    // GET /status — Check execution status
    if (url.pathname === '/status' && request.method === 'GET') {
      await this.loadState();
      if (!this.executorState) {
        return Response.json({ status: 'not_initialized' });
      }
      return Response.json({
        status: this.executorState.status,
        currentStep: this.executorState.currentStepIndex,
        totalSteps: this.executorState.steps.length,
        error: this.executorState.error,
      });
    }

    return Response.json({ error: 'Not found' }, { status: 404 });
  }

  async alarm(): Promise<void> {
    await this.loadState();
    if (!this.executorState || this.executorState.status !== 'running') {
      return;
    }

    // Check overall timeout
    if (Date.now() - this.executorState.startedAt > this.executorState.timeoutMs) {
      await this.failExecution('Overall execution timeout exceeded');
      return;
    }

    // Check if we're in a wait state
    if (this.executorState.waitingForAlias) {
      // _waitStep is a simple timed delay (stepWait) — when the alarm fires, the wait is done
      if (this.executorState.waitingForAlias === '_waitStep') {
        this.executorState.waitingForAlias = undefined;
        this.executorState.waitStartedAt = undefined;
        this.executorState.waitTimeoutMs = undefined;
        this.executorState.currentStepIndex++;
        await this.saveState();
        await this.syncProgressToDb();
        await this.state.storage.setAlarm(Date.now() + 100);
        return;
      }

      // wait_for_agent — poll until callback or timeout
      const elapsed = Date.now() - (this.executorState.waitStartedAt || 0);
      const timeout = this.executorState.waitTimeoutMs || 300_000;
      if (elapsed > timeout) {
        await this.failExecution(`wait_for_agent timed out after ${timeout}ms for alias "${this.executorState.waitingForAlias}"`);
        return;
      }
      // Still waiting — poll again in 5 seconds
      await this.state.storage.setAlarm(Date.now() + 5_000);
      return;
    }

    // Execute next step
    const stepIndex = this.executorState.currentStepIndex;
    if (stepIndex >= this.executorState.steps.length) {
      await this.completeExecution();
      return;
    }

    const step = this.executorState.steps[stepIndex];
    console.log(`[recipe-executor] Executing step ${stepIndex + 1}/${this.executorState.steps.length}: ${step.type} "${step.name}"`);

    try {
      await this.executeStep(step);
    } catch (err) {
      const errorMsg = err instanceof Error ? err.message : String(err);
      const onError = step.onError || 'fail';
      console.error(`[recipe-executor] Step "${step.name}" failed: ${errorMsg}`);

      // Store step error as artifact
      await this.storeArtifact(step.id, 'log', `step-error-${step.id}`, `Error: ${errorMsg}`);

      if (onError === 'skip') {
        this.executorState.currentStepIndex++;
        await this.saveState();
        await this.syncProgressToDb();
        await this.state.storage.setAlarm(Date.now() + 100);
      } else {
        await this.failExecution(`Step "${step.name}" failed: ${errorMsg}`);
      }
      return;
    }

    // If we didn't enter a wait state, advance to next step
    if (!this.executorState.waitingForAlias) {
      this.executorState.currentStepIndex++;
      await this.saveState();
      await this.syncProgressToDb();
      await this.state.storage.setAlarm(Date.now() + 100);
    }
  }

  // ── Step Execution ──────────────────────────────────────────────────

  private async executeStep(step: RecipeStep): Promise<void> {
    const config = step.config as Record<string, unknown>;

    switch (step.type) {
      case 'create_terminal':
        await this.stepCreateTerminal(step, config);
        break;
      case 'setup_secrets':
        await this.stepSetupSecrets(config);
        break;
      case 'send_input':
        await this.stepSendInput(config);
        break;
      case 'wait_for_agent':
        await this.stepWaitForAgent(config);
        break;
      case 'read_output':
        await this.stepReadOutput(step, config);
        break;
      case 'assert':
        await this.stepAssert(step, config);
        break;
      case 'wait':
        await this.stepWait(config);
        break;
      case 'cleanup':
        await this.stepCleanup(config);
        break;
      default:
        throw new Error(`Unknown step type: ${step.type}`);
    }
  }

  private async stepCreateTerminal(step: RecipeStep, config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const alias = config.alias as string;
    const name = (config.name as string) || alias;
    const bootCommand = config.bootCommand as string | undefined;

    if (!alias) throw new Error('create_terminal requires "alias" in config');

    // Pre-generate IDs so we can register the alias early.
    // This ensures cleanup can find partially-created resources if any step below fails.
    const itemId = crypto.randomUUID();
    const ptyId = crypto.randomUUID();
    const sessionId = crypto.randomUUID();

    // Register alias immediately so failExecution cleanup can find these resources
    st.aliases[alias] = {
      sessionId: st.sandboxSessionId,
      ptyId,
      machineId: st.sandboxMachineId,
      dashboardItemId: itemId,
      dbSessionId: sessionId,
    };
    await this.saveState();

    // Create dashboard item for the terminal
    await this.env.DB.prepare(`
      INSERT INTO dashboard_items (id, dashboard_id, type, content, position_x, position_y, width, height, created_at, updated_at)
      VALUES (?, ?, 'terminal', ?, 100, 100, 600, 400, datetime('now'), datetime('now'))
    `).bind(itemId, st.dashboardId, JSON.stringify({ label: name })).run();

    // Create PTY with execution ID so callbacks route back here
    const integrationToken = await createPtyToken(
      ptyId,
      st.sandboxSessionId,
      st.dashboardId,
      st.userId,
      this.env.INTERNAL_API_TOKEN,
    );

    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);
    await sandbox.createPty(
      st.sandboxSessionId,
      'system',
      bootCommand,
      st.sandboxMachineId,
      {
        ptyId,
        integrationToken,
        executionId: st.executionId,
      },
    );

    // Create session record for tracking
    await this.env.DB.prepare(`
      INSERT INTO sessions (id, dashboard_id, item_id, owner_user_id, owner_name, sandbox_session_id, sandbox_machine_id, pty_id, status, created_at)
      VALUES (?, ?, ?, ?, 'recipe-executor', ?, ?, ?, 'active', datetime('now'))
    `).bind(sessionId, st.dashboardId, itemId, st.userId, st.sandboxSessionId, st.sandboxMachineId, ptyId).run();

    await this.saveState();
    await this.storeArtifact(step.id, 'log', `created-${alias}`, `Terminal "${name}" created (pty: ${ptyId})`);

    // Give the terminal a moment to boot
    await new Promise(r => setTimeout(r, 2000));
  }

  private async stepSetupSecrets(config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const secrets = config.secrets as Array<{ name: string; value: string; brokerProtected?: boolean }> | undefined;

    if (!secrets || secrets.length === 0) return;

    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);
    const secretsPayload: Record<string, { value: string; brokerProtected: boolean }> = {};
    for (const s of secrets) {
      secretsPayload[s.name] = {
        value: s.value,
        brokerProtected: s.brokerProtected ?? false,
      };
    }

    await sandbox.updateEnv(st.sandboxSessionId, { secrets: secretsPayload }, st.sandboxMachineId);
  }

  private async stepSendInput(config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const alias = config.alias as string;
    const text = config.text as string;
    const execute = config.execute !== false; // default true for agent terminals

    if (!alias) throw new Error('send_input requires "alias" in config');
    if (!text) throw new Error('send_input requires "text" in config');

    const entry = st.aliases[alias];
    if (!entry) throw new Error(`send_input: unknown alias "${alias}"`);

    // Clear any stale buffered callback for this alias — a new command cycle
    // invalidates callbacks from the previous cycle.
    if (st.pendingWakeCallbacks?.[alias]) {
      console.log(`[recipe-executor] send_input clearing stale buffered wake for alias "${alias}"`);
      delete st.pendingWakeCallbacks[alias];
      if (Object.keys(st.pendingWakeCallbacks).length === 0) {
        st.pendingWakeCallbacks = undefined;
      }
      await this.saveState();
    }

    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);
    await sandbox.writePty(
      entry.sessionId,
      entry.ptyId,
      text,
      entry.machineId,
      st.executionId,
      execute,
    );
  }

  private async stepWaitForAgent(config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const alias = config.alias as string;
    const timeoutMs = (config.timeoutMs as number) || 300_000;

    if (!alias) throw new Error('wait_for_agent requires "alias" in config');
    if (!st.aliases[alias]) throw new Error(`wait_for_agent: unknown alias "${alias}"`);

    // Check for a buffered wake callback for THIS alias (agent finished before we entered wait state)
    const pending = st.pendingWakeCallbacks?.[alias];
    if (pending) {
      delete st.pendingWakeCallbacks![alias];
      if (Object.keys(st.pendingWakeCallbacks!).length === 0) {
        st.pendingWakeCallbacks = undefined;
      }
      console.log(`[recipe-executor] wait_for_agent consuming buffered wake callback for alias "${alias}"`);

      // Store callback data in context
      if (pending.lastMessage) {
        st.context['_lastMessage'] = pending.lastMessage;
      }
      if (pending.status) {
        st.context['_callbackStatus'] = pending.status;
      }

      // Check for failure statuses
      const failureStatuses = new Set(['failed', 'timed_out', 'error', 'crashed']);
      if (pending.status && failureStatuses.has(pending.status)) {
        const errMsg = `Agent callback reported failure: status="${pending.status}"${pending.error ? ` error="${pending.error}"` : ''}`;
        await this.saveState();
        throw new Error(errMsg);
      }

      // Agent already stopped successfully — no need to enter wait state
      await this.saveState();
      return;
    }

    // Enter wait state — alarm will poll, or /wake callback will advance
    st.waitingForAlias = alias;
    st.waitStartedAt = Date.now();
    st.waitTimeoutMs = timeoutMs;

    await this.saveState();
    // Set alarm to check for timeout
    await this.state.storage.setAlarm(Date.now() + 5_000);
  }

  private async stepReadOutput(step: RecipeStep, config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const alias = config.alias as string;
    const saveAs = config.saveAs as string | undefined;

    if (!alias) throw new Error('read_output requires "alias" in config');

    const entry = st.aliases[alias];
    if (!entry) throw new Error(`read_output: unknown alias "${alias}"`);

    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);
    const output = await sandbox.readScrollback(entry.sessionId, entry.ptyId, entry.machineId);

    // Store as artifact
    await this.storeArtifact(step.id, 'output', `output-${alias}`, output);

    // Optionally save to context for assertions
    if (saveAs) {
      st.context[saveAs] = output;
      await this.saveState();
    }
  }

  private async stepAssert(step: RecipeStep, config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const source = config.source as string;
    const pattern = config.pattern as string;
    const assertType = (config.type as string) || 'contains';

    if (!source) throw new Error('assert requires "source" in config');
    if (!pattern) throw new Error('assert requires "pattern" in config');

    const value = st.context[source];
    if (value === undefined) {
      throw new Error(`assert: context variable "${source}" not found. Available: ${Object.keys(st.context).join(', ')}`);
    }

    let passed = false;
    switch (assertType) {
      case 'contains':
        passed = value.includes(pattern);
        break;
      case 'not_contains':
        passed = !value.includes(pattern);
        break;
      case 'regex': {
        const re = new RegExp(pattern);
        passed = re.test(value);
        break;
      }
      default:
        throw new Error(`assert: unknown type "${assertType}"`);
    }

    const resultText = passed
      ? `PASS: "${source}" ${assertType} "${pattern}"`
      : `FAIL: "${source}" ${assertType} "${pattern}"\n\nActual value (last 500 chars):\n${value.slice(-500)}`;

    await this.storeArtifact(step.id, 'output', `assert-${step.id}`, resultText);

    if (!passed) {
      throw new Error(`Assertion failed: "${source}" ${assertType} "${pattern}"`);
    }
  }

  private async stepWait(config: Record<string, unknown>): Promise<void> {
    const durationMs = (config.durationMs as number) || 1000;

    // Use alarm scheduling so we don't block the Worker and honor the full duration.
    // The alarm handler will see no waitingForAlias, so it advances to the next step.
    // We set waitStartedAt/waitTimeoutMs so the alarm knows this is a timed wait,
    // and use a special sentinel (_waitStep) to distinguish from wait_for_agent.
    this.executorState!.waitingForAlias = '_waitStep';
    this.executorState!.waitStartedAt = Date.now();
    this.executorState!.waitTimeoutMs = durationMs;
    await this.saveState();
    await this.state.storage.setAlarm(Date.now() + durationMs);
  }

  private async stepCleanup(config: Record<string, unknown>): Promise<void> {
    const st = this.executorState!;
    const aliases = config.aliases as string[] | undefined;
    const toCleanup = aliases || Object.keys(st.aliases);

    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);

    for (const alias of toCleanup) {
      const entry = st.aliases[alias];
      if (!entry) continue;

      try {
        await sandbox.deletePty(entry.sessionId, entry.ptyId, entry.machineId);
      } catch (err) {
        console.warn(`[recipe-executor] cleanup: failed to delete PTY ${entry.ptyId}: ${err}`);
      }

      try {
        await this.env.DB.prepare(`DELETE FROM dashboard_items WHERE id = ?`).bind(entry.dashboardItemId).run();
      } catch (err) {
        console.warn(`[recipe-executor] cleanup: failed to delete item ${entry.dashboardItemId}: ${err}`);
      }

      try {
        await this.env.DB.prepare(
          `UPDATE sessions SET status = 'closed', ended_at = datetime('now') WHERE id = ?`
        ).bind(entry.dbSessionId).run();
      } catch (err) {
        console.warn(`[recipe-executor] cleanup: failed to close session ${entry.dbSessionId}: ${err}`);
      }

      delete st.aliases[alias];
    }

    await this.saveState();
  }

  // ── State Management ────────────────────────────────────────────────

  private async loadState(): Promise<void> {
    if (!this.executorState) {
      this.executorState = await this.state.storage.get<ExecutorState>('state') || null;
    }
  }

  private async saveState(): Promise<void> {
    if (this.executorState) {
      await this.state.storage.put('state', this.executorState);
    }
  }

  /** Sync current step index and context to the DB so external readers see progress. */
  private async syncProgressToDb(): Promise<void> {
    const st = this.executorState;
    if (!st) return;
    const nextStep = st.steps[st.currentStepIndex];
    const stepId = nextStep?.id || null;
    await this.env.DB.prepare(
      `UPDATE executions SET current_step_id = ?, context = ? WHERE id = ?`
    ).bind(stepId, JSON.stringify(st.context), st.executionId).run();
  }

  // ── Completion ──────────────────────────────────────────────────────

  private async completeExecution(): Promise<void> {
    const st = this.executorState!;
    st.status = 'completed';
    await this.saveState();

    await this.env.DB.prepare(`
      UPDATE executions SET status = 'completed', completed_at = datetime('now') WHERE id = ?
    `).bind(st.executionId).run();

    console.log(`[recipe-executor] Execution ${st.executionId} completed successfully (${st.steps.length} steps)`);
  }

  private async failExecution(error: string): Promise<void> {
    const st = this.executorState!;

    // Clean up all created resources (PTYs, dashboard items, sessions) before marking failed.
    // This prevents orphaned resources when failures happen before the cleanup step.
    await this.cleanupAllAliases();

    st.status = 'failed';
    st.error = error;
    await this.saveState();

    await this.env.DB.prepare(`
      UPDATE executions SET status = 'failed', completed_at = datetime('now'), error = ? WHERE id = ?
    `).bind(error, st.executionId).run();

    console.error(`[recipe-executor] Execution ${st.executionId} failed: ${error}`);
  }

  /**
   * Best-effort cleanup of all aliases created during execution.
   * Errors are logged but don't propagate — we don't want cleanup failures to mask the original error.
   */
  private async cleanupAllAliases(): Promise<void> {
    const st = this.executorState!;
    const aliasKeys = Object.keys(st.aliases);
    if (aliasKeys.length === 0) return;

    console.log(`[recipe-executor] Cleaning up ${aliasKeys.length} alias(es) after failure`);
    const sandbox = new SandboxClient(this.env.SANDBOX_URL, this.env.SANDBOX_INTERNAL_TOKEN);

    for (const alias of aliasKeys) {
      const entry = st.aliases[alias];
      if (!entry) continue;

      try {
        await sandbox.deletePty(entry.sessionId, entry.ptyId, entry.machineId);
      } catch (err) {
        console.warn(`[recipe-executor] failCleanup: failed to delete PTY ${entry.ptyId}: ${err}`);
      }

      try {
        await this.env.DB.prepare(`DELETE FROM dashboard_items WHERE id = ?`).bind(entry.dashboardItemId).run();
      } catch (err) {
        console.warn(`[recipe-executor] failCleanup: failed to delete item ${entry.dashboardItemId}: ${err}`);
      }

      try {
        await this.env.DB.prepare(
          `UPDATE sessions SET status = 'closed', ended_at = datetime('now') WHERE id = ?`
        ).bind(entry.dbSessionId).run();
      } catch (err) {
        console.warn(`[recipe-executor] failCleanup: failed to close session ${entry.dbSessionId}: ${err}`);
      }

      delete st.aliases[alias];
    }
  }

  private async storeArtifact(stepId: string, type: string, name: string, content: string): Promise<void> {
    const st = this.executorState!;
    await this.env.DB.prepare(`
      INSERT INTO artifacts (id, execution_id, step_id, type, name, content, created_at)
      VALUES (?, ?, ?, ?, ?, ?, datetime('now'))
    `).bind(crypto.randomUUID(), st.executionId, stepId, type, name, content).run();
  }
}
