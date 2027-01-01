export interface ExecutorCapabilities {
  autoSession: boolean;
  steer: boolean;
  interrupt: boolean;
  questionModal: boolean;
}

export interface ExecutorModelInfo {
  id: string;
  provider?: string;
  display_name?: string;
  reasoning_efforts?: string[];
  default_effort?: string;
  is_default?: boolean;
}

export interface ExecutorGitIdentity {
  configured: boolean;
  name?: string;
  email?: string;
  source?: string;
}

export interface CreateSessionRequest {
  taskId: string;
  groupId: string;
  title: string;
  repoPath: string;
  worktreePath: string;
  prompt: string;
  model?: string;
  modelProvider?: string;
  reasoningEffort?: string;
  gitUserName?: string;
  gitUserEmail?: string;
}

export interface SendMessageRequest {
  sessionId: string;
  message: string;
  mode: 'steer' | 'queue';
}

export interface CancelTurnRequest {
  sessionId: string;
}

export interface ExecutorAdapter {
  id: string;
  displayName: string;
  kind: string;
  /** Optional DSH profile slug this executor belongs to (e.g. web / desktop). */
  profile?: string;
  capabilities: ExecutorCapabilities;
  createSession(req: CreateSessionRequest): Promise<{ sessionId: string }>;
  sendMessage(req: SendMessageRequest): Promise<boolean | void>;
  cancelTurn(req: CancelTurnRequest): Promise<boolean | void>;
  disposeSession?(req: CancelTurnRequest): Promise<void>;
  subscribeEvents(emit: (event: AdapterEvent) => void): () => void;
  listModels?(): Promise<ExecutorModelInfo[]> | ExecutorModelInfo[];
  getGitIdentity?(): Promise<ExecutorGitIdentity | null> | ExecutorGitIdentity | null;
  handleQuestion?(request: unknown, next?: () => unknown): Promise<unknown>;
  onManagedSessionChange?(sessionId: string, taskId: string | null): void | Promise<void>;
}

export interface HelperExecutorContext {
  signal: AbortSignal;
  emitEvent?: (event: unknown) => void;
}

export interface HelperRequest {
  runId: string;
  kind: 'inspect' | 'review' | 'test' | 'triage' | string;
  execMode: 'readonly' | 'test' | string;
  prompt: string;
  repoPath: string;
  worktreePath?: string;
  architectId?: string;
  executorId?: string;
  model?: string;
  modelId?: string;
  modelProvider?: string;
  provider?: string;
  reasoningEffort?: string;
  contextPaths?: string[];
  testCommands?: string[];
  groupId?: string;
  taskId?: string;
  timeoutSec?: number;
  timeoutMs?: number;
  claimTimeoutMs?: number;
  createdAt?: string;
}

export interface HelperAccessedFile {
  path: string;
  root?: string;
  operation?: string;
  lineStart?: number;
  lineEnd?: number;
  query?: string;
  rawId?: string;
  contentHash?: string;
  excerpt?: string;
  truncated?: boolean;
  originalBytes?: number;
}

export interface HelperCommandRecord {
  command: string;
  cwd?: string;
  exitCode: number;
  durationMs?: number;
  output?: string;
  stdout?: string;
  stderr?: string;
  truncated?: boolean;
  originalBytes?: number;
  rawId?: string;
}

export interface HelperTranscriptEvent {
  seq: number;
  timestamp?: string;
  type: string;
  toolName?: string;
  input?: unknown;
  output?: string;
  text?: string;
}

export interface HelperRawArtifact {
  id: string;
  kind?: string;
  label?: string;
  content?: string;
  truncated?: boolean;
  originalBytes?: number;
}

export interface HelperUsage {
  inputTokens: number;
  outputTokens: number;
  cachedInputTokens?: number;
  elapsedMs?: number;
}

export interface HelperArchiveContext {
  runId?: string;
  kind?: string;
  status?: string;
}

export interface HelperSessionArchiver {
  archive(sessionId: string, context?: HelperArchiveContext): Promise<void> | void;
}

export interface HelperResult {
  status: 'ok' | 'needs_clarification' | 'error' | 'timeout' | 'cancelled';
  answer: string;
  thinking?: string;
  transcript: HelperTranscriptEvent[];
  accessedFiles: HelperAccessedFile[];
  commands: HelperCommandRecord[];
  rawArtifacts: HelperRawArtifact[];
  usage?: HelperUsage;
  errorCode?: string;
  errorMessage?: string;
}

export interface HelperExecutor {
  id: string;
  execute(request: HelperRequest, context: HelperExecutorContext): Promise<HelperResult> | HelperResult;
  archiveSession?(sessionId: string, context?: HelperArchiveContext): Promise<void> | void;
  sessionArchiver?: HelperSessionArchiver;
  dispose?(): void | Promise<void>;
}

export interface HelperNormalizeLimits {
  maxRawArtifactBytes?: number;
  maxTotalBytes?: number;
  maxCallbackBytes?: number;
}

export interface AdapterStatusEvent {
  type: 'status';
  sessionId: string;
  status: 'running' | 'idle';
}

export interface AdapterExcerptEvent {
  type: 'excerpt';
  sessionId: string;
  text: string;
}

export interface AdapterErrorEvent {
  type: 'error';
  sessionId: string;
  message?: string;
  error?: unknown;
}

export interface AdapterTurnErrorEvent {
  type: 'turn_error';
  sessionId: string;
  message?: string;
  error?: unknown;
}

export interface AdapterQuestionEvent {
  type: 'question';
  sessionId: string;
}

export interface AdapterUsageEvent {
  type: 'usage';
  sessionId: string;
  inputTokens?: number;
  outputTokens?: number;
  cachedInputTokens?: number;
}

export type AdapterEvent =
  | AdapterStatusEvent
  | AdapterExcerptEvent
  | AdapterErrorEvent
  | AdapterTurnErrorEvent
  | AdapterQuestionEvent
  | AdapterUsageEvent;

export interface RuntimeLogger {
  info?(message: string): void;
  warn?(message: string): void;
  debug?(message: string): void;
  error?(message: string): void;
}

export interface BridgeRuntimeConfig {
  /** MaesGate daemon origin, no trailing slash. Default: http://127.0.0.1:7420. */
  serverUrl?: string;
  /** Executor token file; supports ~ and MAESGATE_HOME. Default: ~/.maesgate/executor.token. */
  tokenPath?: string;
  /** First reconnect delay in milliseconds. Default: 1000. */
  reconnectBaseMs?: number;
  /** Reconnect delay ceiling in milliseconds. Default: 30000. */
  reconnectMaxMs?: number;
  /** Running-state heartbeat interval in milliseconds. Default: 30000. */
  heartbeatMs?: number;
  /** Managed question poll interval in milliseconds. Default: 1000. */
  questionPollMs?: number;
  /** Managed question wait timeout in milliseconds. Default: 300000. */
  questionTimeoutMs?: number;
  /** Optional logger used for diagnostics; tokens are never logged. */
  logger?: RuntimeLogger;
  /** Optional stable instance id; random UUID when omitted. */
  instanceId?: string;
  /** Environment map used by resolveTokenPath; process.env when omitted. */
  env?: Record<string, string | undefined>;
  /** Optional HelperExecutor; when provided the runtime registers capabilities.helper = true. */
  helperExecutor?: HelperExecutor;
  /** Local Helper concurrency pool size; never shares the formal task serial queue. Default: 3. */
  helperMaxConcurrency?: number;
  /** Optional explicit git identity snapshot reported on executor registration (auto-detected when omitted). */
  gitIdentity?: ExecutorGitIdentity | null;
  /** Local hub alias passed to `maesgate-agent` for pre-claim context injection. */
  hubAlias?: string;
  /** Local agent id passed to `maesgate-agent` for pre-claim context injection. */
  agentId?: string;
  /** Set false to skip local `maesgate-agent` pre-claim and keep the server prompt verbatim. Default: true. */
  preClaim?: boolean;
  /** Options for the built-in local `maesgate-agent` CLI runner (binary, timeout, env). */
  agentCli?: AgentCliRunnerOptions;
  /** Pluggable local `maesgate-agent` runner; overrides agentCli for offline unit tests. */
  agentRunner?: AgentCliRunner;
}

/** Options for the built-in local `maesgate-agent` CLI runner. */
export interface AgentCliRunnerOptions {
  /** Executable invoked for CLI calls. Default: maesgate-agent. */
  bin?: string;
  /** Leading arguments prepended to every CLI call. */
  argsPrefix?: string[];
  /** Per-call timeout in milliseconds. Default: 15000. */
  timeoutMs?: number;
}

/** Result of one local `maesgate-agent` CLI invocation. */
export interface AgentCliResult {
  ok: boolean;
  body?: unknown;
  error?: string;
  stderr?: string;
}

/** Pluggable local `maesgate-agent` CLI invoker used for idempotent pre-claim. */
export type AgentCliRunner = (args: string[], options?: { timeoutMs?: number }) => Promise<AgentCliResult>;

/** Session modes supported by managed bridge prompt injection. */
export const MANAGED_SESSION_MODES: Readonly<{
  task: 'task';
  waveConflict: 'wave_conflict';
  stageRepair: 'stage_repair';
}>;

/** Compact execution context extracted from `maesgate-agent task claim` / `task-info`. */
export interface PreClaimContext {
  task_id: string;
  group_id: string;
  title: string;
  status: string;
  executor: string;
  target_executor: string;
  branch_name: string;
  worktree_path: string;
  effective_base_commit: string;
  wave_base: string;
  coding_profile: string;
  purpose: string;
  goal: string;
  impact_scope: string;
  contract: string;
  approval_id: string;
  conflict_approval_id: string;
  repair_approval_id: string;
  session_id: string;
  lease_epoch: number;
}

/** Normalize raw pre-claim payload into a compact prompt context. */
export function normalizePreClaimContext(raw: unknown): PreClaimContext;

/** Resolve the managed session mode (task / wave_conflict / stage_repair) from a launch payload. */
export function resolveManagedSessionMode(raw: unknown): 'task' | 'wave_conflict' | 'stage_repair';

/** Build the first-turn prompt with pre-claim context and mode-specific guidance. */
export function buildManagedSessionPrompt(options?: {
  basePrompt?: string;
  claim?: unknown;
  mode?: 'task' | 'wave_conflict' | 'stage_repair' | string;
  hubAlias?: string;
  agentId?: string;
}): string;

export interface BridgeHttpResult {
  ok: boolean;
  status: number;
  body: unknown;
  aborted?: boolean;
}

export interface BridgeRuntime {
  start(): () => void;
  dispose(): Promise<void>;
  refreshRegistration(): Promise<void>;
  handleQuestion(request: unknown, next?: () => unknown): Promise<unknown>;
  request(
    method: string,
    path: string,
    payload?: unknown,
    options?: { timeoutMs?: number; signal?: AbortSignal },
  ): Promise<BridgeHttpResult>;
  isManagedSession(sessionId: string): boolean;
  getManagedTaskId(sessionId: string): string | undefined;
}

export const DEFAULT_SERVER_URL: string;
export const DEFAULT_HEARTBEAT_MS: number;

/** Probe host git commit identity (user.name / user.email) without synthetic fallback. */
export function detectHostGitIdentity(env?: Record<string, string | undefined>): ExecutorGitIdentity;

/** Validate the single ExecutorAdapter contract; throws TypeError on malformed adapters. */
export function validateAdapter(adapter: unknown): ExecutorAdapter;

/** Create the generic MaesGate bridge runtime backed by one ExecutorAdapter. */
export function createBridgeRuntime(adapter: ExecutorAdapter, config?: BridgeRuntimeConfig): BridgeRuntime;

/** Create a pluggable local `maesgate-agent` CLI runner (Node built-ins only, never throws). */
export function createAgentCliRunner(options?: AgentCliRunnerOptions): AgentCliRunner;

/** Expand ~ and rebase the default ~/.maesgate root onto MAESGATE_HOME. */
export function resolveTokenPath(rawPath?: string, env?: Record<string, string | undefined>): string;

/** Validate the independent HelperExecutor contract; throws TypeError on malformed executors. */
export function validateHelperExecutor(executor: unknown): HelperExecutor;

/** Validate the shared HelperSessionArchiver interface; throws TypeError on malformed archivers. */
export function validateHelperSessionArchiver(archiver: unknown): HelperSessionArchiver;

/** Format a consistent human-readable session title for helper conversations before archiving. */
export function formatHelperSessionTitle(kind: unknown, runId?: unknown): string;

/** Best-effort archive helper session without deleting it. */
export function archiveHelperSession(
  archiver: HelperSessionArchiver | null | undefined,
  sessionId: string,
  context?: HelperArchiveContext,
  logger?: RuntimeLogger | null,
  timeoutMs?: number,
): Promise<boolean>;

/** Build the shared discipline prompt for a helper request (kind + exec mode). */
export function buildHelperPrompt(request: HelperRequest | Record<string, unknown>): string;

/** Normalize and bound a helper result (single raw artifact <= 256KB, total payload capped). */
export function normalizeHelperResult(raw: unknown, limits?: HelperNormalizeLimits): HelperResult;

/** Shared sensitive credential path predicate (.env*, *.key, *.pem, .ssh/.aws/.gnupg, ~/.maesgate/*.token). */
export function isSensitivePath(filePath: unknown): boolean;
