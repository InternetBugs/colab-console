export type BackendMode = "real";

export type Accelerator =
  | "NONE"
  | "T4"
  | "L4"
  | "G4"
  | "A100"
  | "H100"
  | "V5E1"
  | "V6E1";

export type MachineShape = "STANDARD" | "HIGH_RAM";

export type SubscriptionTier = "FREE" | "PRO" | "PRO_PLUS" | "UNKNOWN";

export type ExecutionTransport = "auto" | "colab-cli" | "colab-mcp";

export type HfEndpointPreference = "auto" | "huggingface" | "hf-mirror";

export interface HardwareSpecEligibility {
  accelerator: Accelerator;
  shape: MachineShape;
  eligible: boolean;
  reason?: string;
}

export interface UsageSummary {
  balance: number;
  rate: number;
  assignments: number;
  estimatedHoursLeft: number | null;
  fetchedAt: string;
  error?: string;
}

export interface AccountSummary {
  id: string;
  email: string;
  label?: string;
  isActive: boolean;
  tier: SubscriptionTier;
  apiStatus: "ok" | "fallback_cli" | "unverified";
  eligibleSpecs: HardwareSpecEligibility[];
  usage?: UsageSummary;
  error?: string;
}

export interface WatchdogState {
  deadlineEpoch: number | null;
  idleTimeoutS: number | null;
  graceS: number;
  startedEpoch: number;
  cancelled: boolean;
  winddownActive: boolean;
  lastHeartbeatEpoch?: number | null;
}

export interface SessionInfo {
  name: string;
  endpoint: string;
  accountId: string;
  accountEmail?: string;
  accelerator: Accelerator;
  variant: string;
  shape: MachineShape;
  isOrphan: boolean;
  managedByApp: boolean;
  gpuName?: string;
  vramTotalMib?: number;
  vramUsedMib?: number;
  startedAt?: string;
  spendEstimateCu?: number;
  watchdog?: WatchdogState | null;
  statusText?: string;
}

export interface ProvisionSpec {
  name?: string;
  accountId?: string;
  accelerator: Accelerator;
  highMem: boolean;
  minVramMib: number;
  maxAttempts: number;
  autoStopMinutes: number;
  idleStopMinutes: number;
}

export interface ProvisionProgressEvent {
  requestId: string;
  attempt: number;
  maxAttempts: number;
  stage: string;
  message: string;
  sessionName?: string;
}

export interface LocalTunnel {
  id: string;
  sessionName: string;
  accountId: string;
  vmPort: number;
  localPort: number;
  url: string;
  status: "starting" | "connected" | "error" | "closed";
  error?: string;
  createdAt: string;
}

export interface PublicTunnel {
  id: string;
  sessionName: string;
  accountId: string;
  vmPort: number;
  url: string;
  pid: number;
  status: "starting" | "connected" | "error" | "closed";
  error?: string;
  createdAt: string;
}

export type LocalizedText = Record<string, string> & { en: string };

export type PluginInputType =
  | "text"
  | "number"
  | "bool"
  | "select"
  | "secret"
  | "hf-model";

export interface PluginInputDef {
  id: string;
  type: PluginInputType;
  required?: boolean;
  default?: string | number | boolean;
  options?: string[];
  min?: number;
  max?: number;
  label: LocalizedText;
  help?: LocalizedText;
}

export interface PluginStageDef {
  id: string;
  label: LocalizedText;
}

export interface PluginEndpointDef {
  id: string;
  port?: number;
  port_input?: string;
  path?: string;
  health?: string;
  kind: string;
  label: LocalizedText;
}

export interface PluginKeepDef {
  path: string;
  label: LocalizedText;
}

export interface PluginManifest {
  api: 1;
  id: string;
  version: string;
  needs: string[];
  name: LocalizedText;
  description?: LocalizedText;
  provision: {
    accelerator: Accelerator;
    min_vram_mib: number;
    high_mem: boolean;
  };
  inputs: PluginInputDef[];
  run: {
    script: string;
  };
  stages: PluginStageDef[];
  endpoints: PluginEndpointDef[];
  keep: PluginKeepDef[];
  sourceDir: string;
  bundled: boolean;
  enabled: boolean;
}

export interface RunEndpointInfo {
  id: string;
  label: LocalizedText;
  kind: string;
  vmPort: number;
  path: string;
  health?: string;
  localTunnelId?: string;
  localUrl?: string;
  publicUrl?: string;
}

export interface PluginRun {
  runId: string;
  templateName?: string;
  pluginId: string;
  pluginName: LocalizedText;
  sessionName: string;
  accountId: string;
  state: "preparing" | "starting" | "running" | "cancelling" | "ready" | "failed" | "cancelled";
  stage: string;
  progress: number | null;
  message: string;
  outputs: Record<string, unknown>;
  logs: string[];
  inputs: Record<string, string | number | boolean>;
  endpoints: RunEndpointInfo[];
  startedAt: string;
  updatedAt: string;
  reattached?: boolean;
  autoCreatedSession?: boolean;
}

export interface AppSettings {
  language: "zh-CN" | "en";
  theme: "dark" | "light";
  defaultAutoStopMinutes: number;
  defaultIdleStopMinutes: number;
  spendCapCu: number;
  trialBudgetCu: number;
  balanceFloorCu: number;
  executionTransport: ExecutionTransport;
  oauthClientPath: string;
  hfEndpoint: HfEndpointPreference;
  proxyUrl: string;
  autoForwardPorts: boolean;
}

export interface EnvironmentReport {
  mode: BackendMode;
  platform: string;
  colabFound: boolean;
  colabPath: string | null;
  colabVersion: string | null;
  colabPython: string | null;
  uvFound: boolean;
  uvPath: string | null;
  sshFound: boolean;
  sshKeyFound: boolean;
  sshKeyPath: string | null;
  keyringStatus: "unprobed" | "ready" | "unavailable";
  keyringDetail?: string;
  detectedProxy: string | null;
  dataDir: string;
  localMcpUrl: string;
}

export interface PendingAccountAdd {
  flowId: string;
  authUrl: string;
  startedAt: string;
}

export interface AppStateSnapshot {
  mode: BackendMode;
  activeAccountId: string | null;
  accounts: AccountSummary[];
  sessions: SessionInfo[];
  localTunnels: LocalTunnel[];
  publicTunnels: PublicTunnel[];
  runs: PluginRun[];
  plugins: PluginManifest[];
  settings: AppSettings;
  hasHfToken: boolean;
  pendingAdd: PendingAccountAdd | null;
  costGuardAlerts: string[];
  lastSyncedAt: string;
}

export interface GgufFileEntry {
  path: string;
  size: number;
}

export interface GgufVariant {
  quant: string;
  files: string[];
  size: number;
}

export interface GgufMetadata {
  architecture?: string;
  contextLength?: number;
  kvBytesPerToken?: number;
  hasMtp: boolean;
  raw?: Record<string, unknown>;
}

export interface QuantFitResult {
  quant: string;
  kv: "f16" | "q8_0" | "q4_0";
  ctx: number;
  estimateMib: number;
  budgetMib: number;
  ctxReduced: boolean;
  kvReduced: boolean;
  files: string[];
  reason: string;
}

export interface GpuFitEstimate {
  gpuLabel: string;
  accelerator: Accelerator;
  vramMib: number;
  fit: QuantFitResult | null;
  error?: string;
}

export interface HfRepoInspection {
  repo: string;
  source: "huggingface" | "hf-mirror" | "curated-offline";
  gated?: boolean;
  files: GgufFileEntry[];
  variants: GgufVariant[];
  mmprojFiles: GgufFileEntry[];
  selectedMmproj: string | null;
  metadata: GgufMetadata;
  gpuMatrix: GpuFitEstimate[];
  warning?: string;
}

export interface RunStartRequest {
  pluginId: string;
  sessionName?: string;
  accountId?: string;
  provision?: Partial<ProvisionSpec>;
  inputs: Record<string, string | number | boolean>;
  autoForwardLocal?: boolean;
  openPublicTunnel?: boolean;
}
