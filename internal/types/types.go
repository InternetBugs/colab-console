package types

type BackendMode string

const BackendModeReal BackendMode = "real"

type Accelerator string

const (
	AcceleratorNone Accelerator = "NONE"
	AcceleratorT4   Accelerator = "T4"
	AcceleratorL4   Accelerator = "L4"
	AcceleratorG4   Accelerator = "G4"
	AcceleratorA100 Accelerator = "A100"
	AcceleratorH100 Accelerator = "H100"
	AcceleratorV5E1 Accelerator = "V5E1"
	AcceleratorV6E1 Accelerator = "V6E1"
)

func (a Accelerator) Valid() bool {
	switch a {
	case AcceleratorNone, AcceleratorT4, AcceleratorL4, AcceleratorG4, AcceleratorA100, AcceleratorH100, AcceleratorV5E1, AcceleratorV6E1:
		return true
	}
	return false
}

type MachineShape string

const (
	ShapeStandard MachineShape = "STANDARD"
	ShapeHighRAM  MachineShape = "HIGH_RAM"
)

type SubscriptionTier string

const (
	TierFree    SubscriptionTier = "FREE"
	TierPro     SubscriptionTier = "PRO"
	TierProPlus SubscriptionTier = "PRO_PLUS"
	TierUnknown SubscriptionTier = "UNKNOWN"
)

type HardwareSpecEligibility struct {
	Accelerator Accelerator  `json:"accelerator"`
	Shape       MachineShape `json:"shape"`
	Eligible    bool         `json:"eligible"`
	Reason      string       `json:"reason,omitempty"`
}

type UsageSummary struct {
	Balance            float64  `json:"balance"`
	Rate               float64  `json:"rate"`
	Assignments        int      `json:"assignments"`
	EstimatedHoursLeft *float64 `json:"estimatedHoursLeft"`
	FetchedAt          string   `json:"fetchedAt"`
	Error              string   `json:"error,omitempty"`
}

type AccountSummary struct {
	ID            string                    `json:"id"`
	Email         string                    `json:"email"`
	Label         string                    `json:"label,omitempty"`
	IsActive      bool                      `json:"isActive"`
	Tier          SubscriptionTier          `json:"tier"`
	APIStatus     string                    `json:"apiStatus"`
	EligibleSpecs []HardwareSpecEligibility `json:"eligibleSpecs"`
	Usage         *UsageSummary             `json:"usage,omitempty"`
	Error         string                    `json:"error,omitempty"`
}

type WatchdogState struct {
	DeadlineEpoch      *int64 `json:"deadlineEpoch"`
	IdleTimeoutS       *int64 `json:"idleTimeoutS"`
	GraceS             int64  `json:"graceS"`
	StartedEpoch       int64  `json:"startedEpoch"`
	Cancelled          bool   `json:"cancelled"`
	WinddownActive     bool   `json:"winddownActive"`
	LastHeartbeatEpoch *int64 `json:"lastHeartbeatEpoch,omitempty"`
}

type SessionInfo struct {
	Name            string         `json:"name"`
	Endpoint        string         `json:"endpoint"`
	AccountID       string         `json:"accountId"`
	AccountEmail    string         `json:"accountEmail,omitempty"`
	Accelerator     Accelerator    `json:"accelerator"`
	Variant         string         `json:"variant"`
	Shape           MachineShape   `json:"shape"`
	IsOrphan        bool           `json:"isOrphan"`
	ManagedByApp    bool           `json:"managedByApp"`
	GpuName         string         `json:"gpuName,omitempty"`
	VramTotalMib    int            `json:"vramTotalMib,omitempty"`
	VramUsedMib     int            `json:"vramUsedMib,omitempty"`
	StartedAt       string         `json:"startedAt,omitempty"`
	SpendEstimateCu *float64       `json:"spendEstimateCu,omitempty"`
	Watchdog        *WatchdogState `json:"watchdog,omitempty"`
	StatusText      string         `json:"statusText,omitempty"`
}

type ProvisionSpec struct {
	Name            string      `json:"name,omitempty"`
	AccountID       string      `json:"accountId,omitempty"`
	Accelerator     Accelerator `json:"accelerator"`
	HighMem         bool        `json:"highMem"`
	MinVramMib      int         `json:"minVramMib"`
	MaxAttempts     int         `json:"maxAttempts"`
	AutoStopMinutes int         `json:"autoStopMinutes"`
	IdleStopMinutes int         `json:"idleStopMinutes"`
}

type ProvisionPatch struct {
	Name            *string      `json:"name,omitempty"`
	AccountID       *string      `json:"accountId,omitempty"`
	Accelerator     *Accelerator `json:"accelerator,omitempty"`
	HighMem         *bool        `json:"highMem,omitempty"`
	MinVramMib      *int         `json:"minVramMib,omitempty"`
	MaxAttempts     *int         `json:"maxAttempts,omitempty"`
	AutoStopMinutes *int         `json:"autoStopMinutes,omitempty"`
	IdleStopMinutes *int         `json:"idleStopMinutes,omitempty"`
}

type LocalTunnel struct {
	ID          string `json:"id"`
	SessionName string `json:"sessionName"`
	AccountID   string `json:"accountId"`
	VMPort      int    `json:"vmPort"`
	LocalPort   int    `json:"localPort"`
	URL         string `json:"url"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	CreatedAt   string `json:"createdAt"`
}

type PublicTunnel struct {
	ID          string `json:"id"`
	SessionName string `json:"sessionName"`
	AccountID   string `json:"accountId"`
	VMPort      int    `json:"vmPort"`
	URL         string `json:"url"`
	PID         int    `json:"pid"`
	Status      string `json:"status"`
	Error       string `json:"error,omitempty"`
	CreatedAt   string `json:"createdAt"`
}

type LocalizedText map[string]string

type PluginInputDef struct {
	ID       string        `json:"id"`
	Type     string        `json:"type"`
	Required bool          `json:"required,omitempty"`
	Default  any           `json:"default,omitempty"`
	Options  []string      `json:"options,omitempty"`
	Min      *float64      `json:"min,omitempty"`
	Max      *float64      `json:"max,omitempty"`
	Label    LocalizedText `json:"label"`
	Help     LocalizedText `json:"help,omitempty"`
}

type PluginStageDef struct {
	ID    string        `json:"id"`
	Label LocalizedText `json:"label"`
}

type PluginEndpointDef struct {
	ID        string        `json:"id"`
	Port      *int          `json:"port,omitempty"`
	PortInput string        `json:"port_input,omitempty"`
	Path      string        `json:"path,omitempty"`
	Health    string        `json:"health,omitempty"`
	Kind      string        `json:"kind"`
	Label     LocalizedText `json:"label"`
}

type PluginKeepDef struct {
	Path  string        `json:"path"`
	Label LocalizedText `json:"label"`
}

type PluginProvisionDef struct {
	Accelerator Accelerator `json:"accelerator"`
	MinVramMib  int         `json:"min_vram_mib"`
	HighMem     bool        `json:"high_mem"`
}

type PluginRunDef struct {
	Script string `json:"script"`
}

type PluginManifest struct {
	API           int                 `json:"api"`
	ID            string              `json:"id"`
	Version       string              `json:"version"`
	Needs         []string            `json:"needs"`
	Name          LocalizedText       `json:"name"`
	Description   LocalizedText       `json:"description,omitempty"`
	Provision     PluginProvisionDef  `json:"provision"`
	Inputs        []PluginInputDef    `json:"inputs"`
	Run           PluginRunDef        `json:"run"`
	Stages        []PluginStageDef    `json:"stages"`
	Endpoints     []PluginEndpointDef `json:"endpoints"`
	Keep          []PluginKeepDef     `json:"keep"`
	SourceDir     string              `json:"sourceDir"`
	Bundled       bool                `json:"bundled"`
	Enabled       bool                `json:"enabled"`
	ScriptContent string              `json:"-"`
}

type RunEndpointInfo struct {
	ID            string        `json:"id"`
	Label         LocalizedText `json:"label"`
	Kind          string        `json:"kind"`
	VMPort        int           `json:"vmPort"`
	Path          string        `json:"path"`
	Health        string        `json:"health,omitempty"`
	LocalTunnelID string        `json:"localTunnelId,omitempty"`
	LocalURL      string        `json:"localUrl,omitempty"`
	PublicURL     string        `json:"publicUrl,omitempty"`
}

type PluginRun struct {
	RunID              string            `json:"runId"`
	TemplateName       string            `json:"templateName,omitempty"`
	PluginID           string            `json:"pluginId"`
	PluginName         LocalizedText     `json:"pluginName"`
	SessionName        string            `json:"sessionName"`
	AccountID          string            `json:"accountId"`
	State              string            `json:"state"`
	Stage              string            `json:"stage"`
	Progress           *float64          `json:"progress"`
	Message            string            `json:"message"`
	Outputs            map[string]any    `json:"outputs"`
	Logs               []string          `json:"logs"`
	Inputs             map[string]any    `json:"inputs"`
	Endpoints          []RunEndpointInfo `json:"endpoints"`
	StartedAt          string            `json:"startedAt"`
	UpdatedAt          string            `json:"updatedAt"`
	Reattached         bool              `json:"reattached,omitempty"`
	AutoCreatedSession bool              `json:"autoCreatedSession,omitempty"`
}

type AppSettings struct {
	Language               string  `json:"language"`
	Theme                  string  `json:"theme"`
	DefaultAutoStopMinutes int     `json:"defaultAutoStopMinutes"`
	DefaultIdleStopMinutes int     `json:"defaultIdleStopMinutes"`
	SpendCapCu             float64 `json:"spendCapCu"`
	BalanceFloorCu         float64 `json:"balanceFloorCu"`
	TrialBudgetCu          float64 `json:"trialBudgetCu"`
	ExecutionTransport     string  `json:"executionTransport"`
	OAuthClientPath        string  `json:"oauthClientPath"`
	HfEndpoint             string  `json:"hfEndpoint"`
	ProxyURL               string  `json:"proxyUrl"`
	AutoForwardPorts       bool    `json:"autoForwardPorts"`
}

type EnvironmentReport struct {
	Mode          BackendMode `json:"mode"`
	Platform      string      `json:"platform"`
	ColabFound    bool        `json:"colabFound"`
	ColabPath     *string     `json:"colabPath"`
	ColabVersion  *string     `json:"colabVersion"`
	ColabPython   *string     `json:"colabPython"`
	UvFound       bool        `json:"uvFound"`
	UvPath        *string     `json:"uvPath"`
	SshFound      bool        `json:"sshFound"`
	SshKeyFound   bool        `json:"sshKeyFound"`
	SshKeyPath    *string     `json:"sshKeyPath"`
	KeyringStatus string      `json:"keyringStatus"`
	KeyringDetail string      `json:"keyringDetail,omitempty"`
	DetectedProxy *string     `json:"detectedProxy"`
	DataDir       string      `json:"dataDir"`
	LocalMcpUrl   string      `json:"localMcpUrl"`
}

type PendingAccountAdd struct {
	FlowID    string `json:"flowId"`
	AuthURL   string `json:"authUrl"`
	StartedAt string `json:"startedAt"`
}

type AppStateSnapshot struct {
	Mode            BackendMode        `json:"mode"`
	ActiveAccountID *string            `json:"activeAccountId"`
	Accounts        []AccountSummary   `json:"accounts"`
	Sessions        []SessionInfo      `json:"sessions"`
	LocalTunnels    []LocalTunnel      `json:"localTunnels"`
	PublicTunnels   []PublicTunnel     `json:"publicTunnels"`
	Runs            []PluginRun        `json:"runs"`
	Plugins         []PluginManifest   `json:"plugins"`
	Settings        AppSettings        `json:"settings"`
	HasHfToken      bool               `json:"hasHfToken"`
	PendingAdd      *PendingAccountAdd `json:"pendingAdd"`
	CostGuardAlerts []string           `json:"costGuardAlerts"`
	LastSyncedAt    string             `json:"lastSyncedAt"`
}

type GgufFileEntry struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type GgufVariant struct {
	Quant string   `json:"quant"`
	Files []string `json:"files"`
	Size  int64    `json:"size"`
}

type GgufMetadata struct {
	Architecture    string         `json:"architecture,omitempty"`
	ContextLength   *int           `json:"contextLength,omitempty"`
	KvBytesPerToken *int64         `json:"kvBytesPerToken,omitempty"`
	HasMtp          bool           `json:"hasMtp"`
	Raw             map[string]any `json:"raw,omitempty"`
}

type QuantFitResult struct {
	Quant       string   `json:"quant"`
	Kv          string   `json:"kv"`
	Ctx         int      `json:"ctx"`
	EstimateMib int      `json:"estimateMib"`
	BudgetMib   int      `json:"budgetMib"`
	CtxReduced  bool     `json:"ctxReduced"`
	KvReduced   bool     `json:"kvReduced"`
	Files       []string `json:"files"`
	Reason      string   `json:"reason"`
}

type GpuFitEstimate struct {
	GpuLabel    string          `json:"gpuLabel"`
	Accelerator Accelerator     `json:"accelerator"`
	VramMib     int             `json:"vramMib"`
	Fit         *QuantFitResult `json:"fit"`
	Error       string          `json:"error,omitempty"`
}

type HfRepoInspection struct {
	Repo           string           `json:"repo"`
	Source         string           `json:"source"`
	Gated          bool             `json:"gated,omitempty"`
	Files          []GgufFileEntry  `json:"files"`
	Variants       []GgufVariant    `json:"variants"`
	MmprojFiles    []GgufFileEntry  `json:"mmprojFiles"`
	SelectedMmproj *string          `json:"selectedMmproj"`
	Metadata       GgufMetadata     `json:"metadata"`
	GpuMatrix      []GpuFitEstimate `json:"gpuMatrix"`
	Warning        string           `json:"warning,omitempty"`
}

type RunStartRequest struct {
	TemplateName     string          `json:"-"`
	FallbackDownload bool            `json:"fallbackDownload,omitempty"`
	PluginID         string          `json:"pluginId"`
	SessionName      string          `json:"sessionName,omitempty"`
	AccountID        string          `json:"accountId,omitempty"`
	Provision        *ProvisionPatch `json:"provision,omitempty"`
	Inputs           map[string]any  `json:"inputs"`
	AutoForwardLocal *bool           `json:"autoForwardLocal,omitempty"`
	OpenPublicTunnel bool            `json:"openPublicTunnel,omitempty"`
}
