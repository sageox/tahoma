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

interface StatusAnswer {
  at: number;
  since: number;
  name?: string;
  via?: string;
  needs: string;
}

interface StatusReply {
  at: number;
  name: string;
  via?: string;
}

interface StatusLast {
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
  GoalID?: number;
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

interface BoardTotals {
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
  goals?: boolean;
  goals_can_start?: boolean;
  goals_waiting?: number;
  version?: string;
  tag?: string;
  commit?: string;
  me?: Me;
  coworkers?: CoworkerSummary[];
  groups?: Group[];
  board?: BoardRow[];
  board_totals?: BoardTotals;
  board_page_size?: number;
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

interface AwsGrant {
  policies?: string[];
  statements?: unknown[];
}

interface TailnetDM {
  conversation: number;
  operator: string;
}

interface TailnetThread {
  id: number;
  title?: string;
  by: string;
  until: number;
}

interface TailnetUnverified {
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

interface Schedule {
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

interface SandboxMoving {
  text: string;
  at: number;
}

interface SandboxResize {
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

export interface MemoryStorage {
  limit_bytes: number;
  over_limit: boolean;
  saved_at: number;
  file_count: number;
  payload_bytes: number;
  estimated_tar_overhead: number;
  largest: MemoryFile[];
}

export interface Channel {
  id: string;
  name: string;
}

export interface SlackEventRow {
  event_id: string;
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

interface RunFile {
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
  goal_id?: number;
  goal_member?: string;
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
  goals_enabled?: boolean;
  goals_can_start?: boolean;
}

export type AccessTokenStatus = "active" | "stale_signin" | "expired" | "revoked";

export interface AccessTokenItem {
  id: number;
  name: string;
  owner: string;
  prefix: string;
  created_at: number;
  expires_at: number;
  last_used_at: number;
  revoked_at: number;
  revoked_by: string;
  owner_last_signin: number;
  status: AccessTokenStatus;
}

export interface AccessTokensResponse {
  mcp_url: string;
  tokens: AccessTokenItem[];
}

export interface CreateAccessTokenResponse {
  token: string;
  record: AccessTokenItem;
}

export type GoalState = "planning" | "working" | "checking" | "ready" | "needs_person" | "accepted" | "stopped";
export type GoalCheckState = "not_checked" | "pending" | "passed" | "failed" | "";

export interface GoalSummary {
  id: number;
  state: GoalState;
  request: string;
  coworker: string;
  coworker_name: string;
  ad_hoc: boolean;
  multi_sandbox?: boolean;
  parent_goal_id?: number;
  nesting_depth?: number;
  repo: string;
  branch: string;
  commit_sha: string;
  owner: string;
  source: string;
  waiting_on_me: boolean;
  check_state: GoalCheckState;
  pr_url: string;
  attempts: number;
  member_count: number;
  created_at: number;
  updated_at: number;
}

export interface GoalRecord {
  id: number;
  state: GoalState;
  request: string;
  context: string;
  source: string;
  coworker: string;
  coworker_name: string;
  ad_hoc: boolean;
  multi_sandbox?: boolean;
  parent_goal_id?: number;
  nesting_depth?: number;
  repo: string;
  base_ref: string;
  base_sha: string;
  submitted_sha: string;
  submitted_branch: string;
  submitted_pr: string;
  submitted_summary: string;
  plan_first?: boolean;
  plan_approved_at?: number;
  plan_summary?: string;
  owner: string;
  lead_conversation: number;
  lead_generation?: number;
  handover_sha?: string;
  handover_summary?: string;
  active_seconds: number;
  time_limit_secs: number;
  failed_attempts: number;
  max_attempts: number;
  needs_reason: string;
  stop_reason: string;
  cleanup_state: string;
  cleanup_note?: string;
  created_at: number;
  updated_at: number;
}

export interface GoalChecks {
  state: GoalCheckState;
  commit_sha: string;
  summary: string;
  url: string;
  checked_at: number;
}

export interface GoalPlanProposal {
  plan_seq: number;
  proposed_at: number;
  approach: string;
  proposed_checks?: string[];
  current_checks?: string[];
  open_questions?: string[];
  task_ids: number[];
}

export interface GoalTaskEdit {
  task_id: number;
  title?: string;
  brief?: string;
  check_cmd?: string;
}

export interface GoalPlanDecision {
  keep_task_ids?: number[];
  drop_task_ids?: number[];
  task_edits?: GoalTaskEdit[];
  checks?: string[];
  answers?: string;
  note?: string;
}

export interface GoalApproval {
  id: string;
  kind: "goal_question" | "goal_review" | "goal_plan";
  title: string;
  text: string;
  yes: string;
  no: string;
  style: string;
  asker: string;
  can_decide: boolean;
  plan?: GoalPlanProposal;
  expires_at: number;
}

export interface GoalMemberItem {
  id: number;
  name: string;
  role: string;
  coworker: string;
  placement_index?: number;
  conversation: number;
  harness: string;
  model: string;
  state: string;
  is_lead: boolean;
}

export type GoalTaskState = "proposed" | "approved" | "claimed" | "done" | "dropped";

export interface GoalTaskItem {
  id: number;
  title: string;
  brief: string;
  check_cmd?: string;
  state: GoalTaskState;
  assignee_member_id: number;
  assignee_name: string;
  verified_by: "tahoma" | "agent" | "";
  check_summary: string;
}

export interface GoalPlacementItem {
  coworker: string;
  placement_index: number;
  provider: string;
  image?: string;
  external_name?: string;
  sandbox_id?: string;
  sandbox_concurrency: number;
  oom_kills?: number;
  mem_pct?: number;
  resource_sample?: ResourceSample | null;
  cleanup_state?: string;
  removed_at?: number;
}

export interface GoalRelatedItem {
  id: number;
  state: GoalState;
  request: string;
  coworker: string;
  coworker_name: string;
  ad_hoc?: boolean;
  repo?: string;
  submitted_branch?: string;
  submitted_sha?: string;
  submitted_pr?: string;
  check_state?: GoalCheckState;
  needs_reason?: string;
  stop_reason?: string;
  created_at: number;
  updated_at: number;
}

export interface GoalHandoverItem {
  id: number;
  generation: number;
  from_conversation: number;
  to_conversation: number;
  initiated_by: string;
  milestone_summary: string;
  next_focus: string;
  commit_sha: string;
  created_at: number;
}

export interface GoalDetail {
  goal: GoalRecord;
  parent_goal?: GoalRelatedItem;
  subgoals?: GoalRelatedItem[];
  is_owner: boolean;
  can_decide: boolean;
  checks: GoalChecks;
  open_approvals: GoalApproval[];
  members: GoalMemberItem[];
  tasks: GoalTaskItem[];
  placements?: GoalPlacementItem[];
  handovers?: GoalHandoverItem[];
  board_count: number;
}

export interface GoalBoardPost {
  id: number;
  author: string;
  text: string;
  mentions: string[];
  created_at: number;
}

export interface GoalBoardResponse {
  posts: GoalBoardPost[];
  next_after: number;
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

export interface ImportState {
  files: Record<string, string>;
  settings: TahomaJSONResult["settings"];
  image: string;
}

export interface ImportedFolder extends Pick<ImportState, "files" | "settings"> {
  form: Record<string, string>;
  seen: string[];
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

interface XtermFitAddon {
  fit(): void;
}

declare global {
  interface Window {
    // External CDN globals loaded on demand by the Terminal tab
    Terminal?: new (opts: Record<string, unknown>) => XtermTerminal;
    FitAddon?: { FitAddon: new () => XtermFitAddon };
  }
}
