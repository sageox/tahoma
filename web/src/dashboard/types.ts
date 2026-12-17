export type LightState = "stuck" | "waiting" | "moving";

export interface StatusStop {
  title: string;
  sub?: string;
  state: string;
}

export interface Status {
  light?: string;
  headline: string;
  needs?: string;
  next?: string;
  who?: string;
  stops?: StatusStop[];
}

export interface StatusAnswer {
  at: number;
  since: number;
  name?: string;
  via?: string;
  needs: string;
}

export interface StatusReply {
  at: number;
  name: string;
  via?: string;
}

export interface StatusLast {
  at: number;
  headline: string;
}

export interface StatusCardData {
  status?: Status | null;
  status_at?: number;
  status_since?: number;
  status_answer?: StatusAnswer | null;
  status_reply?: StatusReply | null;
  status_last?: StatusLast | null;
  check_back?: CheckBack | null;
}

export interface CoworkerSummary {
  ID: string;
  Name: string;
  Picture?: string;
  State: string;
  Group: number;
  Running: number;
  Queued?: number;
  Harness?: string;
  Model?: string;
  TurnModel?: string;
  Sandbox?: string;
  Doing?: string;
  Slack?: string;
  LastActive?: number;
  Failed24h: number;
  Flagged: number;
}

export interface Group {
  ID: number;
  Name: string;
}

export interface BoardRow {
  ID: number;
  Coworker: string;
  Name: string;
  Title: string;
  Status: Status;
  StatusAt: number;
  StatusSince?: number;
  InSlack?: boolean;
  SlackWhere?: string;
  SlackLink?: string;
}

export interface Problem {
  Kind: string;
  Href: string;
  Words: string;
  Failures: number;
  OpenedAt: number;
  Whose: string;
}

export interface OverviewTotals {
  runs24h?: number;
  cost24h?: number;
  failed24h?: number;
  flagged?: number;
}

export interface BoardTotals {
  stuck?: number;
  waiting?: number;
  moving?: number;
}

export interface Me {
  email?: string;
  name?: string;
  picture?: string;
}

export interface OverviewResponse {
  auth?: string;
  voice?: boolean;
  me?: Me;
  coworkers?: CoworkerSummary[];
  groups?: Group[];
  board?: BoardRow[];
  board_totals?: BoardTotals;
  totals?: OverviewTotals;
  problems?: Problem[];
}

export interface Connection {
  id: string;
  kind?: string;
  url?: string;
  app?: string;
  headers?: Record<string, string>;
  asker?: boolean;
}

export interface AwsGrant {
  policies?: string[];
  statements?: unknown[];
}

export interface TailnetDM {
  conversation: number;
  operator: string;
}

export interface TailnetThread {
  id: number;
  title?: string;
  by: string;
  until: number;
}

export interface TailnetUnverified {
  run_id: number;
  node_hash?: string;
}

export interface CoworkerConfig {
  skill_versions?: Record<string, number>;
  instructions?: string;
  files?: Record<string, string>;
  voice?: string;
  handle?: string;
  harness: string;
  model?: string;
  sandbox: string;
  image?: string;
  repos?: string[];
  watch?: string[];
  call_people?: boolean;
  connections?: Connection[];
  aws?: Record<string, AwsGrant>;
  aws_role?: string;
  tailnet_dm?: TailnetDM;
  args?: string[];
  [key: string]: unknown;
}

export interface CoworkerRecord {
  ID: string;
  Name: string;
  Revision: number;
  SlackState?: string;
  PausedAt?: number;
  PausedBy?: string;
}

export interface Grant {
  Conn: string;
  GrantedBy: string;
  GrantedAt: number;
  LastUsed?: number;
  Ended?: boolean;
  EndedError?: string;
  EndedAt?: number;
}

export interface SignInStatus {
  Conn: string;
  Status?: string;
  Failed?: string;
  FailedBy?: string;
  FailedAt?: number;
  LinkFor?: string;
  LinkEnds: number;
  Revocable?: boolean;
}

export interface Schedule {
  ID: number;
  Cron: string;
  TZ: string;
  Prompt: string;
  Channel?: string;
  ChannelLabel?: string;
  LastFire?: number;
  Next?: number;
  Enabled: boolean;
}

export interface SandboxMoving {
  text: string;
  at: number;
}

export interface SandboxResize {
  has: string;
  wants: string;
}

export interface CoworkerDetail {
  coworker: CoworkerRecord;
  config: CoworkerConfig;
  turn_model?: string;
  voice?: string;
  voices?: Record<string, string[]>;
  reinstall?: boolean;
  install_url?: string;
  slack_ready?: boolean;
  sandbox_moving?: SandboxMoving | null;
  sandbox_resize?: SandboxResize | null;
  sandbox_note?: string;
  sandbox_from?: string;
  schedules?: Schedule[];
  watch_names?: Record<string, string>;
  secrets?: string[];
  global_secrets?: string[];
  sandbox_env?: string[];
  grants?: Grant[];
  sign_ins?: SignInStatus[];
  not_ready?: string[];
  repo_links: Record<string, string>;
  aws_last_issued?: string;
  tailnet_enabled?: boolean;
  tailnet_operator?: string;
  tailnet_threads?: TailnetThread[];
  tailnet_unverified?: TailnetUnverified[];
}

export interface Revision {
  N: number;
  Author: string;
  Note?: string;
  CreatedAt: number;
  Config: string;
}

export interface MemoryFile {
  Path: string;
  Size: number;
}

export interface Channel {
  id: string;
  name: string;
}

export interface SlackEventRow {
  updated_at: number;
  channel?: string;
  channel_name?: string;
  thread_ts?: string;
  ts?: string;
  event_type?: string;
  subtype?: string;
  state: string;
  attempts?: number;
  error?: string;
}

export interface ResourceStats {
  disk_free: number;
  disk_total: number;
  memory_free: number;
  memory_total: number;
  inodes_free: number;
  inodes_total: number;
  worktrees: number;
  busy: number;
  clean_idle: number;
  kept?: number;
  partial?: boolean;
}

export interface ResourceSample {
  at: number;
  sandbox?: string;
  stats: ResourceStats;
}

export interface ResourceHistoryResponse {
  latest: ResourceSample | null;
  history: ResourceSample[];
  end: number;
}

export interface ConversationMeta {
  Kind: string;
  ID: number;
  Coworker: string;
  Title: string;
  Harness: string;
  Channel?: string;
  SessionID?: string;
}

export interface RunFile {
  id?: string;
  name?: string;
}

export interface Run {
  ID: number;
  Conversation: number;
  Coworker: string;
  Revision: number;
  TriggerKind: string;
  TriggerUser: string;
  Prompt: string;
  State: string;
  Attempts: number;
  StartedAt?: number;
  EndedAt?: number;
  CreatedAt: number;
  CostUSD?: number;
  TokensIn?: number;
  TokensOut?: number;
  SandboxID?: string;
  Flagged?: string;
  FlagHits?: number;
  FlagReviewedAt?: number;
  FlagReviewedBy?: string;
  Continues?: number;
  Quiet?: boolean;
  Result?: string;
  Error?: string;
  Files?: RunFile[];
}

export interface RunEventRow {
  RowID: number;
  Run: number;
  Attempt: number;
  Seq: number;
  Kind: string;
  Data: string;
  At: number;
}

export interface EventData {
  kind?: string;
  tool?: string;
  tool_id?: string;
  input?: string;
  text?: string;
  link?: string;
  is_error?: boolean;
  quiet?: boolean;
  session_id?: string;
  cost_usd?: number;
  tokens_in?: number;
  tokens_out?: number;
  approval?: string;
  id?: string;
  title?: string;
  asker?: string;
  style?: string;
  yes?: string;
  no?: string;
  secret?: boolean;
  change?: boolean;
  expires_at?: number;
  [key: string]: unknown;
}

// What an open change question's card shows of it (apiApprovalChange): each field's old
// value and new one (fieldChange), and why the change can no longer be made, if it can't.
export interface ChangeView {
  changes?: { Field: string; Old: string; New: string; File: boolean }[];
  stale?: string;
}

export interface Handoff {
  ID: number;
  Kind: "asked" | "from" | string;
  Run: number;
  ReturnRun?: number;
  AskedRun?: number;
  Conversation: number;
  Coworker: string;
  Title: string;
  State: string;
  At: number;
}

export interface CheckBack {
  due_at: number;
  until: string;
  note: string;
}

export interface ConversationResponse extends StatusCardData {
  conversation: ConversationMeta;
  channel_name?: string;
  slack_where?: string;
  runs: Run[];
  events: RunEventRow[];
  handoffs?: Handoff[];
  names?: Record<string, string>;
  next: string;
  after: number;
}

export interface ConversationListItem {
  ID: number;
  Coworker: string;
  Title: string;
  Channel?: string;
  ChannelName?: string;
  Runs: number;
  Cost: number;
  LastState?: string;
  Updated: number;
  Status?: Status | null;
}

export interface AuditRow {
  id: number;
  at: number;
  actor: string;
  coworker: string;
  action: string;
  detail: unknown;
}

export interface SettingsResponse {
  sageox_recording: boolean;
  off_by?: string;
  off_at?: number;
}

export interface AnalyticsSummaryRow {
  coworker: string;
  cur: boolean;
  conversations: number;
  recovered: number;
  turns: number;
  succeeded: number;
  failed: number;
  cost: number;
  seconds: number;
  people: number;
  peer: number;
  p50?: number | null;
  p90?: number | null;
}

export interface AnalyticsDetail {
  triggers: Array<{ kind: string; n: number; cost: number }> | null;
  examples: Array<{
    id: number; coworker: string; conversation: number; created_at: number;
    state: string; cost: number; attempts: number; n: number;
  }>;
}

export interface AnalyticsResponse {
  slack: Array<{ n: number }>;
  highlight?: {
    asker: string; asked: string; n: number; title: string;
    conversation: number; parent: number; sent: number; returned: number;
  };
  tz: string;
  summary: AnalyticsSummaryRow[];
  peak: Array<{ n: number; at: number }>;
  buckets: string[];
  columns: Array<{ bucket: string; n: number; recovered: number; succeeded: number; failed: number; cost: number }>;
  heat: Array<{ day: number; hour: number; n: number }>;
  spark: Array<{ coworker: string; bucket: string; n: number }>;
  records: Array<{ record: string; coworker: string; conversation: number; seconds: number; cost: number; prompt: string }>;
  triggers: Array<{ kind: string; n: number }>;
  people: Array<{ name: string; coworker: string; n: number }>;
  channels: Array<{ name: string; n: number }>;
  pairs: Array<{ asker: string; asked: string; n: number }>;
  services: Array<{ coworker: string; service: string; n: number }>;
  usedTogether: Array<{ first: string; second: string; n: number }>;
  tools: Array<{ tool: string; coworker: string; n: number; total?: number }>;
  errors: Array<{ conversation: number; coworker: string; n: number; error: string }>;
}

export interface ModelOption {
  ID: string;
  Description?: string;
}

export interface VoiceTurn {
  Conversation: number;
  State: string;
  Name: string;
  Doing: string;
  Since: number;
}

export interface VoiceAnswer {
  id: string;
  sdp: string;
}

export interface PagedResponse<T> {
  rows?: T[];
  next: string;
}

export interface Pager<T> {
  rows: T[];
  next: string | undefined;
  pages: number;
  busy: boolean;
  refresh: () => Promise<void>;
  draw: () => void;
}

export interface StreamLike {
  close(): void;
}

export interface ImportedFolder {
  form: Record<string, string>;
  files: Record<string, string>;
  settings: Record<string, unknown> & { args?: string[] };
  seen: string[];
}

export interface ImportState {
  form?: Record<string, string>;
  files: Record<string, string>;
  settings: Record<string, unknown> & { args?: string[] };
  seen?: string[];
  image: string;
}

export interface TahomaJSONFields {
  name?: string;
  handle?: string;
  harness?: string;
  model?: string;
  sandbox?: string;
  image?: string;
  repos?: string[];
  channel?: string;
}

export interface TahomaJSONResult {
  fields: TahomaJSONFields;
  settings: Record<string, unknown> & { args?: string[] };
}

export interface XtermTerminal {
  cols: number;
  rows: number;
  loadAddon(addon: unknown): void;
  open(el: HTMLElement): void;
  write(data: Uint8Array | string): void;
  onData(cb: (input: string) => void): void;
  onResize(cb: (size: { cols: number; rows: number }) => void): void;
  focus(): void;
  dispose(): void;
}

export interface XtermFitAddon {
  fit(): void;
}

declare global {
  interface Window {
    // External CDN globals loaded on demand by the Terminal tab
    Terminal?: new (opts: Record<string, unknown>) => XtermTerminal;
    FitAddon?: { FitAddon: new () => XtermFitAddon };
    // Dashboard action handlers invoked from HTML onclick / onchange attributes
    setNavigation?: (open: boolean) => void;
    groupDialog?: (id?: number) => void;
    newCoworker?: () => void;
    pickTheme?: () => void;
    go?: (path: string) => void;
    nav?: () => Promise<void>;
    fold?: (id: number) => void;
    moveToGroup?: (id: string, group: number) => void;
    startCall?: (id: string, name: string) => Promise<void>;
    muteCall?: () => void;
    hangUp?: () => void;
    setRecording?: (on: boolean) => Promise<void>;
    reviewFlag?: (id: number, reviewed: boolean, hits: number, btn: HTMLButtonElement) => Promise<void>;
    cancelRun?: (id: number) => Promise<void>;
    answerApproval?: (
      btn: HTMLButtonElement | HTMLElement,
      id: string,
      yes: boolean,
      value?: string
    ) => Promise<boolean>;
    saveSecret?: (e: SubmitEvent, id: string) => Promise<void>;
    loadChange?: (id: string) => Promise<void>;
    renameCoworker?: (id: string, name: string, handle?: string) => void;
    pause?: (id: string, name: string, paused: boolean) => Promise<void>;
    deleteCoworker?: (btn: HTMLButtonElement, id: string, name: string) => Promise<void>;
    startChat?: (id: string) => Promise<void>;
    revise?: (id: string, noteOverride?: string) => Promise<void>;
    rollback?: (id: string, n: number) => Promise<void>;
    sched?: (id: number, action: string) => Promise<void>;
    revokeGrant?: (id: string, conn: string) => Promise<void>;
    setSecret?: (id: string) => Promise<void>;
    createApp?: (id: string) => Promise<void>;
    askRoot?: (id: string, name: string) => Promise<void>;
    markTailnetDeviceGone?: (id: string, runId: number) => Promise<void>;
    replaceSandbox?: (id: string, name: string, note?: string, from?: string, to?: string) => Promise<void>;
    restartSandbox?: (id: string, name: string, wants: string) => Promise<void>;
    showDiff?: (n: number) => Promise<void>;
    addFile?: () => void;
    openFile?: (a: HTMLAnchorElement) => void;
  }
}
