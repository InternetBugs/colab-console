package backend

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	colabstudio "github.com/echohuhu/colab-studio"
	"github.com/echohuhu/colab-studio/internal/cli"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/paths"
	"github.com/echohuhu/colab-studio/internal/plugins"
	"github.com/echohuhu/colab-studio/internal/settings"
	"github.com/echohuhu/colab-studio/internal/types"
)

const markerJSON = "__CST_JSON__ "

var (
	oauthURLRe  = regexp.MustCompile(`https://accounts\.google\.com/\S+`)
	tunnel429Re = regexp.MustCompile(`(?i)Already-active SSH session|HTTP 429`)
	cfURLRe     = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)
	nonSlugRe   = regexp.MustCompile(`[^a-z0-9-]+`)
)

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func makeAccountID(email string, existing map[string]bool) string {
	localPart := strings.SplitN(email, "@", 2)[0]
	localPart = strings.ToLower(localPart)
	localPart = nonSlugRe.ReplaceAllString(localPart, "-")
	localPart = strings.Trim(localPart, "-")
	if len(localPart) > 24 {
		localPart = localPart[:24]
	}
	if localPart == "" {
		localPart = "acct"
	}
	if !existing[localPart] {
		return localPart
	}
	for i := 2; i < 100; i++ {
		prefix := localPart
		if len(prefix) > 20 {
			prefix = prefix[:20]
		}
		cand := fmt.Sprintf("%s-%d", prefix, i)
		if !existing[cand] {
			return cand
		}
	}
	return "acct-" + randHex(3)
}

func redactText(text string, secrets []string) string {
	out := text
	for _, s := range secrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "***")
		}
	}
	return out
}

func copyFile(src, dst string) error {
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(path.Dir(dst), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o600)
}

func firstMarkerLine(stdout string) (string, bool) {
	for _, line := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, markerJSON) {
			return line[len(markerJSON):], true
		}
	}
	return "", false
}

type StateListener chan types.AppStateSnapshot

type tunnelEntry struct {
	mu   sync.Mutex
	info types.LocalTunnel
	cmd  *exec.Cmd
	kill func()
}

type tunnelFlight struct {
	done chan struct{}
	info types.LocalTunnel
	err  error
}

type pendingAddState struct {
	flowID    string
	authURL   string
	startedAt string
	stdin     io.WriteCloser
	cancel    func()
	done      chan error
}

type Options struct {
	Host      *host.HostToolchain
	Port      int
	BundledFS fs.FS
}

type RealBackend struct {
	Host       *host.HostToolchain
	cli        colabClient
	bundledFS  fs.FS
	serverPort int

	// Serialize account/session transitions, including remote side effects. mu
	// protects snapshots and is never held across a CLI call.
	lifecycleMu sync.Mutex
	deployMu    sync.Mutex
	runtimes    map[string]*runtimeRecord
	registryErr error

	subMu       sync.Mutex
	subscribers map[StateListener]struct{}

	tunnelMu        sync.Mutex
	inFlightTunnels map[string]*tunnelFlight

	mu                    sync.RWMutex
	busy                  map[string]int
	heartbeat             map[string]bool
	disposed              bool
	done                  chan struct{}
	accounts              []types.AccountSummary
	activeAccountID       *string
	sessions              []types.SessionInfo
	localTunnels          map[string]*tunnelEntry
	publicTunnels         map[string]types.PublicTunnel
	runs                  map[string]*types.PluginRun
	runLogOffsets         map[string]int64
	runPollCancels        map[string]context.CancelFunc
	runSecrets            map[string][]string
	provisionCancels      map[string]*bool
	pendingAdd            *pendingAddState
	keyringStatus         string
	keyringDetail         string
	hasHfToken            bool
	settings              types.AppSettings
	plugins               []types.PluginManifest
	lastSyncedAt          string
	costGuardAlerts       []string
	releaseAlerts         []string
	lastBudgetAlert       string
	mcpRuntimeIDBySession map[string]string
}

func NewRealBackend(opts Options) *RealBackend {
	h := opts.Host
	if h == nil {
		h = host.New(host.Options{})
	}
	port := opts.Port
	if port == 0 {
		port = 4780
	}
	bfs := opts.BundledFS
	if bfs == nil {
		bfs = colabstudio.EmbeddedFS
	}
	cfg := settings.LoadSettings(h.DataDir)
	h.SetProxySetting(cfg.ProxyURL)
	plugs, _ := plugins.LoadAllPlugins(bfs, paths.UserPluginsDir(h.DataDir))

	b := &RealBackend{
		busy:                  make(map[string]int),
		heartbeat:             make(map[string]bool),
		done:                  make(chan struct{}),
		Host:                  h,
		cli:                   cli.NewClient(h),
		bundledFS:             bfs,
		serverPort:            port,
		subscribers:           make(map[StateListener]struct{}),
		inFlightTunnels:       make(map[string]*tunnelFlight),
		accounts:              make([]types.AccountSummary, 0),
		sessions:              make([]types.SessionInfo, 0),
		localTunnels:          make(map[string]*tunnelEntry),
		publicTunnels:         make(map[string]types.PublicTunnel),
		runs:                  make(map[string]*types.PluginRun),
		runLogOffsets:         make(map[string]int64),
		runPollCancels:        make(map[string]context.CancelFunc),
		runSecrets:            make(map[string][]string),
		provisionCancels:      make(map[string]*bool),
		keyringStatus:         "unprobed",
		settings:              cfg,
		plugins:               plugs,
		lastSyncedAt:          time.Now().UTC().Format(time.RFC3339Nano),
		costGuardAlerts:       make([]string, 0),
		mcpRuntimeIDBySession: make(map[string]string),
	}
	b.mu.Lock()
	b.hydrateStoredAccountsLocked()
	b.loadRuntimes()
	b.mu.Unlock()
	return b
}

func (b *RealBackend) hydrateStoredAccountsLocked() {
	doc := settings.LoadStoredAccounts(b.Host.DataDir)
	b.activeAccountID = doc.ActiveID
	accounts := make([]types.AccountSummary, 0, len(doc.Accounts))
	for _, a := range doc.Accounts {
		tier := a.Tier
		if tier == "" {
			tier = types.TierUnknown
		}
		isAct := doc.ActiveID != nil && *doc.ActiveID == a.ID
		accounts = append(accounts, types.AccountSummary{
			ID:            a.ID,
			Email:         a.Email,
			Label:         a.Label,
			IsActive:      isAct,
			Tier:          tier,
			APIStatus:     "unverified",
			EligibleSpecs: make([]types.HardwareSpecEligibility, 0),
		})
	}
	b.accounts = accounts
}

func (b *RealBackend) Subscribe() (StateListener, func()) {
	ch := make(StateListener, 16)
	b.subMu.Lock()
	b.subscribers[ch] = struct{}{}
	b.subMu.Unlock()
	return ch, func() {
		b.subMu.Lock()
		delete(b.subscribers, ch)
		b.subMu.Unlock()
	}
}

func (b *RealBackend) buildSnapshotLocked() types.AppStateSnapshot {
	accounts := make([]types.AccountSummary, len(b.accounts))
	for i, a := range b.accounts {
		ac := a
		ac.EligibleSpecs = make([]types.HardwareSpecEligibility, len(a.EligibleSpecs))
		copy(ac.EligibleSpecs, a.EligibleSpecs)
		if a.Usage != nil {
			u := *a.Usage
			ac.Usage = &u
		}
		accounts[i] = ac
	}

	sessions := make([]types.SessionInfo, len(b.sessions))
	for i, s := range b.sessions {
		sc := s
		if s.Watchdog != nil {
			w := *s.Watchdog
			sc.Watchdog = &w
		}
		sessions[i] = sc
	}

	localTunnels := make([]types.LocalTunnel, 0, len(b.localTunnels))
	for _, e := range b.localTunnels {
		e.mu.Lock()
		localTunnels = append(localTunnels, e.info)
		e.mu.Unlock()
	}

	publicTunnels := make([]types.PublicTunnel, 0, len(b.publicTunnels))
	for _, pt := range b.publicTunnels {
		publicTunnels = append(publicTunnels, pt)
	}

	runs := make([]types.PluginRun, 0, len(b.runs))
	for _, r := range b.runs {
		rc := *r
		rc.Logs = append([]string(nil), r.Logs...)
		if rc.Logs == nil {
			rc.Logs = make([]string, 0)
		}
		rc.Endpoints = append([]types.RunEndpointInfo(nil), r.Endpoints...)
		if rc.Endpoints == nil {
			rc.Endpoints = make([]types.RunEndpointInfo, 0)
		}
		if r.Outputs != nil {
			rc.Outputs = make(map[string]any, len(r.Outputs))
			for k, v := range r.Outputs {
				rc.Outputs[k] = v
			}
		} else {
			rc.Outputs = make(map[string]any)
		}
		if r.Inputs != nil {
			rc.Inputs = make(map[string]any, len(r.Inputs))
			for k, v := range r.Inputs {
				rc.Inputs[k] = v
			}
		} else {
			rc.Inputs = make(map[string]any)
		}
		runs = append(runs, rc)
	}

	plugs := make([]types.PluginManifest, len(b.plugins))
	copy(plugs, b.plugins)

	alerts := make([]string, len(b.costGuardAlerts))
	copy(alerts, b.costGuardAlerts)

	var activePtr *string
	if b.activeAccountID != nil {
		s := *b.activeAccountID
		activePtr = &s
	}

	var pendingPtr *types.PendingAccountAdd
	if b.pendingAdd != nil {
		pendingPtr = &types.PendingAccountAdd{
			FlowID:    b.pendingAdd.flowID,
			AuthURL:   b.pendingAdd.authURL,
			StartedAt: b.pendingAdd.startedAt,
		}
	}

	return types.AppStateSnapshot{
		Mode:            types.BackendModeReal,
		ActiveAccountID: activePtr,
		Accounts:        accounts,
		Sessions:        sessions,
		LocalTunnels:    localTunnels,
		PublicTunnels:   publicTunnels,
		Runs:            runs,
		Plugins:         plugs,
		Settings:        b.settings,
		HasHfToken:      b.hasHfToken,
		PendingAdd:      pendingPtr,
		CostGuardAlerts: alerts,
		LastSyncedAt:    b.lastSyncedAt,
	}
}

func (b *RealBackend) emitState() {
	b.mu.RLock()
	snap := b.buildSnapshotLocked()
	b.mu.RUnlock()

	b.subMu.Lock()
	subs := make([]StateListener, 0, len(b.subscribers))
	for ch := range b.subscribers {
		subs = append(subs, ch)
	}
	b.subMu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- snap:
		default:
		}
	}
}

func (b *RealBackend) GetStateSnapshot() types.AppStateSnapshot {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.buildSnapshotLocked()
}

func (b *RealBackend) GetEnvironment() types.EnvironmentReport {
	b.mu.RLock()
	status := b.keyringStatus
	detail := b.keyringDetail
	b.mu.RUnlock()
	return b.Host.ProbeEnvironment(b.serverPort, status, detail)
}

func (b *RealBackend) sessionConfigFor(accountID string) string {
	id := accountID
	if id == "" {
		b.mu.RLock()
		if b.activeAccountID != nil {
			id = *b.activeAccountID
		}
		b.mu.RUnlock()
	}
	if id == "" {
		id = "default"
	}
	cfg := paths.AccountSessionConfigPath(id, b.Host.DataDir)
	_ = os.MkdirAll(path.Dir(cfg), 0o755)
	return cfg
}

func (b *RealBackend) checkSecretPresence() {
	var res struct {
		OK      bool `json:"ok"`
		Present bool `json:"present"`
	}
	err := b.cli.RunAccountHelper("secret-has", []string{"hf_token"}, "", &res)
	b.mu.Lock()
	b.hasHfToken = err == nil && res.OK && res.Present
	b.mu.Unlock()
}

func (b *RealBackend) GetOptionalSecret(name string) string {
	b.mu.RLock()
	hasHf := b.hasHfToken
	b.mu.RUnlock()
	if name == "hf_token" && !hasHf {
		return ""
	}
	var res struct {
		OK    bool    `json:"ok"`
		Value *string `json:"value"`
	}
	if err := b.cli.RunAccountHelper("secret-get", []string{name}, "", &res); err == nil && res.OK && res.Value != nil {
		return *res.Value
	}
	return ""
}

func (b *RealBackend) evaluateCostGuardsLocked() {
	alerts := make([]string, 0)
	for _, acc := range b.accounts {
		if acc.Usage == nil {
			continue
		}
		if b.settings.BalanceFloorCu > 0 && acc.Usage.Balance <= b.settings.BalanceFloorCu {
			alerts = append(alerts, fmt.Sprintf("账号 %s 余额 (%.1f CU) 已触及提醒值 (%.1f CU)", acc.Email, acc.Usage.Balance, b.settings.BalanceFloorCu))
		}
	}
	for _, s := range b.sessions {
		if s.IsOrphan {
			alerts = append(alerts, fmt.Sprintf("检测到未纳管运行时 [%s]（网页端或外部创建），正在持续计费！", s.Endpoint))
		}
		if wd := s.Watchdog; wd != nil && !wd.Cancelled && wd.DeadlineEpoch != nil && time.Now().Unix() >= *wd.DeadlineEpoch {
			alerts = append(alerts, fmt.Sprintf("会话 %s 已到运行时长提醒时间，仍在计费，可手动释放", s.Name))
		}
		if s.SpendEstimateCu != nil && b.settings.SpendCapCu > 0 && *s.SpendEstimateCu >= b.settings.SpendCapCu {
			alerts = append(alerts, fmt.Sprintf("会话 %s 所在账号预估消耗 (%.1f CU) 已达到消费提醒值", s.Name, *s.SpendEstimateCu))
		}
	}
	if b.lastBudgetAlert != "" {
		alerts = append(alerts, b.lastBudgetAlert)
	}
	b.costGuardAlerts = append(alerts, b.releaseAlerts...)
}

func (b *RealBackend) SyncAll() types.AppStateSnapshot {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	return b.syncAll()
}

func (b *RealBackend) syncAll() types.AppStateSnapshot {
	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	knownIDs := make([]string, 0, len(stored.Accounts))
	for _, a := range stored.Accounts {
		knownIDs = append(knownIDs, a.ID)
	}

	var status struct {
		OK       bool             `json:"ok"`
		HasToken bool             `json:"has_token"`
		Email    *string          `json:"email"`
		Matches  *string          `json:"matches"`
		Error    *cli.HelperError `json:"error"`
	}

	if err := b.cli.RunAccountHelper("status", knownIDs, "", &status); err != nil {
		b.monitorRuntimes()
		b.mu.Lock()
		var cliErr *cli.ColabCliError
		if errors.As(err, &cliErr) && cliErr.Kind == cli.ErrNotInstalled {
			b.keyringStatus = "unprobed"
		} else {
			b.keyringStatus = "unavailable"
			b.keyringDetail = err.Error()
		}
		b.lastSyncedAt = time.Now().UTC().Format(time.RFC3339Nano)
		b.evaluateCostGuardsLocked()
		snap := b.buildSnapshotLocked()
		b.mu.Unlock()
		b.emitState()
		return snap
	}

	if !status.OK {
		b.monitorRuntimes()
		b.mu.Lock()
		if status.Error != nil && status.Error.Kind == "keyring_unavailable" {
			b.keyringStatus = "unavailable"
			b.keyringDetail = status.Error.Detail
		}
		b.hydrateStoredAccountsLocked()
		b.evaluateCostGuardsLocked()
		b.lastSyncedAt = time.Now().UTC().Format(time.RFC3339Nano)
		snap := b.buildSnapshotLocked()
		b.mu.Unlock()
		b.emitState()
		return snap
	}

	if status.Matches != nil {
		m := *status.Matches
		stored.ActiveID = &m
		_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)
	} else if status.HasToken && status.Email != nil && len(stored.Accounts) == 0 {
		if snap, err := b.adoptActiveAccount(""); err == nil {
			return snap
		}
	} else {
		stored.ActiveID = nil
	}

	b.mu.Lock()
	b.keyringStatus = "ready"
	b.keyringDetail = ""
	b.activeAccountID = stored.ActiveID
	accounts := make([]types.AccountSummary, 0, len(stored.Accounts))
	for _, a := range stored.Accounts {
		tier := a.Tier
		if tier == "" {
			tier = types.TierUnknown
		}
		isAct := stored.ActiveID != nil && *stored.ActiveID == a.ID
		accounts = append(accounts, types.AccountSummary{
			ID:            a.ID,
			Email:         a.Email,
			Label:         a.Label,
			IsActive:      isAct,
			Tier:          tier,
			APIStatus:     "unverified",
			EligibleSpecs: make([]types.HardwareSpecEligibility, 0),
		})
	}
	b.accounts = accounts
	b.mu.Unlock()

	b.checkSecretPresence()
	b.refreshUsage()
	confirmed := b.syncSessionsFromAccounts()
	b.monitorRuntimes()
	if stored.ActiveID != nil && confirmed[*stored.ActiveID] {
		b.reattachSessions("")
	}

	b.mu.Lock()
	b.lastSyncedAt = time.Now().UTC().Format(time.RFC3339Nano)
	b.evaluateCostGuardsLocked()
	snap := b.buildSnapshotLocked()
	b.mu.Unlock()
	b.emitState()
	return snap
}

func (b *RealBackend) RefreshUsage() types.AppStateSnapshot {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.refreshUsage()
	b.monitorRuntimes()
	b.emitState()
	return b.GetStateSnapshot()
}

func (b *RealBackend) refreshUsage() types.AppStateSnapshot {
	b.mu.RLock()
	ids := make([]string, len(b.accounts))
	for i, a := range b.accounts {
		ids[i] = a.ID
	}
	b.mu.RUnlock()

	if len(ids) == 0 {
		return b.GetStateSnapshot()
	}

	type usageRow struct {
		ID          string           `json:"id"`
		OK          bool             `json:"ok"`
		Balance     float64          `json:"balance"`
		Rate        float64          `json:"rate"`
		Assignments int              `json:"assignments"`
		Error       *cli.HelperError `json:"error"`
	}
	var usageRes struct {
		OK       bool       `json:"ok"`
		Accounts []usageRow `json:"accounts"`
	}
	var capRows []cli.APICapabilityRow

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = b.cli.RunAccountHelper("usage", ids, "", &usageRes)
	}()
	go func() {
		defer wg.Done()
		capRows, _ = b.cli.QueryAPICapabilities(ids)
	}()
	wg.Wait()

	usageMap := make(map[string]usageRow, len(usageRes.Accounts))
	for _, u := range usageRes.Accounts {
		usageMap[u.ID] = u
	}
	capMap := make(map[string]cli.APICapabilityRow, len(capRows))
	for _, c := range capRows {
		capMap[c.ID] = c
	}

	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	b.mu.Lock()
	for i := range b.accounts {
		acc := &b.accounts[i]
		if u, ok := usageMap[acc.ID]; ok {
			if u.OK {
				var hrs *float64
				if u.Rate > 0 {
					v := u.Balance / u.Rate
					hrs = &v
				}
				acc.Usage = &types.UsageSummary{
					Balance:            u.Balance,
					Rate:               u.Rate,
					Assignments:        u.Assignments,
					EstimatedHoursLeft: hrs,
					FetchedAt:          now,
				}
				acc.Error = ""
			} else if u.Error != nil && u.Error.Detail != "" {
				acc.Error = u.Error.Detail
			} else {
				acc.Error = "读取余额失败"
			}
		}
		if c, ok := capMap[acc.ID]; ok {
			if c.OK {
				if c.Tier != "" {
					acc.Tier = c.Tier
				}
				if c.Specs != nil {
					acc.EligibleSpecs = c.Specs
				} else {
					acc.EligibleSpecs = make([]types.HardwareSpecEligibility, 0)
				}
				acc.APIStatus = "ok"
				for j := range stored.Accounts {
					if stored.Accounts[j].ID == acc.ID && c.Tier != "" {
						stored.Accounts[j].Tier = c.Tier
					}
				}
			} else {
				if c.Error != nil && c.Error.Kind == "api_not_enabled" {
					acc.APIStatus = "fallback_cli"
				} else {
					acc.APIStatus = "unverified"
				}
				if acc.Tier == types.TierUnknown && acc.Usage != nil {
					if acc.Usage.Balance >= 400 {
						acc.Tier = types.TierProPlus
					} else if acc.Usage.Balance > 0 {
						acc.Tier = types.TierPro
					} else {
						acc.Tier = types.TierFree
					}
				}
			}
		}
	}
	_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)
	b.lastSyncedAt = now
	b.evaluateCostGuardsLocked()
	snap := b.buildSnapshotLocked()
	b.mu.Unlock()
	b.emitState()
	return snap
}

func (b *RealBackend) syncSessionsFromAccounts() map[string]bool {
	b.mu.RLock()
	ids := make([]string, len(b.accounts))
	accEmails := make(map[string]string, len(b.accounts))
	var activeAcc *types.AccountSummary
	for i, a := range b.accounts {
		ids[i] = a.ID
		accEmails[a.ID] = a.Email
		if b.activeAccountID != nil && a.ID == *b.activeAccountID {
			cp := a
			activeAcc = &cp
		}
	}
	prevMap := make(map[string]types.SessionInfo, len(b.sessions))
	for _, s := range b.sessions {
		prevMap[s.AccountID+":"+s.Endpoint] = s
	}
	b.mu.RUnlock()

	if len(ids) == 0 {
		b.mu.Lock()
		b.sessions = make([]types.SessionInfo, 0)
		b.mu.Unlock()
		return nil
	}

	var assignRes struct {
		OK       bool `json:"ok"`
		Accounts []struct {
			ID          string `json:"id"`
			OK          bool   `json:"ok"`
			Assignments []struct {
				Endpoint    string `json:"endpoint"`
				Accelerator string `json:"accelerator"`
				Variant     string `json:"variant"`
				Shape       string `json:"shape"`
			} `json:"assignments"`
		} `json:"accounts"`
	}
	if err := b.cli.RunAccountHelper("assignments", ids, "", &assignRes); err != nil || !assignRes.OK {
		return nil
	}

	nextSessions := make([]types.SessionInfo, 0)
	confirmed := make(map[string]bool)
	for _, row := range assignRes.Accounts {
		if !row.OK || row.Assignments == nil {
			continue
		}
		confirmed[row.ID] = true
		cfgPath := b.sessionConfigFor(row.ID)
		localEntries := make(map[string]struct {
			Endpoint string `json:"endpoint"`
			Name     string `json:"name"`
		})
		if rawCfg, err := os.ReadFile(cfgPath); err == nil {
			_ = json.Unmarshal(rawCfg, &localEntries)
		}
		nameByEndpoint := make(map[string]string, len(localEntries))
		for k, v := range localEntries {
			if v.Endpoint != "" {
				nm := v.Name
				if nm == "" {
					nm = k
				}
				nameByEndpoint[v.Endpoint] = nm
			}
		}

		for _, a := range row.Assignments {
			localName := nameByEndpoint[a.Endpoint]
			sessName := localName
			if sessName == "" {
				sessName = "?"
			}
			acc := types.Accelerator(a.Accelerator)
			if a.Accelerator == "CPU" || a.Accelerator == "NONE" {
				acc = types.AcceleratorNone
			}
			shape := types.ShapeStandard
			if strings.Contains(strings.ToUpper(a.Shape), "HIGH") {
				shape = types.ShapeHighRAM
			}
			prev, hasPrev := prevMap[row.ID+":"+a.Endpoint]
			si := types.SessionInfo{
				Name:         sessName,
				Endpoint:     a.Endpoint,
				AccountID:    row.ID,
				AccountEmail: accEmails[row.ID],
				Accelerator:  acc,
				Variant:      a.Variant,
				Shape:        shape,
				IsOrphan:     localName == "",
				ManagedByApp: b.runtimes[runtimeKey(row.ID, a.Endpoint)] != nil,
			}
			if hasPrev {
				si.GpuName = prev.GpuName
				si.VramTotalMib = prev.VramTotalMib
				si.VramUsedMib = prev.VramUsedMib
				si.StartedAt = prev.StartedAt
				si.Watchdog = prev.Watchdog
				si.SpendEstimateCu = prev.SpendEstimateCu
			}
			if rec := b.runtimes[runtimeKey(row.ID, a.Endpoint)]; rec != nil {
				si.StartedAt = rec.StartedAt.Format(time.RFC3339Nano)
				if rec.Name != localName {
					si.IsOrphan = true // The current CLI binding cannot be trusted for exec.
				}
			}
			nextSessions = append(nextSessions, si)
		}
	}

	// Missing or failed rows are inconclusive. Keep ownership and live runs.
	for _, previous := range prevMap {
		if _, known := accEmails[previous.AccountID]; known && !confirmed[previous.AccountID] {
			nextSessions = append(nextSessions, previous)
		}
	}
	b.reconcileRuntimes(confirmed, nextSessions)
	activeSessionNames := make(map[string]bool)
	replaced := make(map[string]bool)
	for _, prev := range prevMap {
		if prev.IsOrphan || !confirmed[prev.AccountID] {
			continue
		}
		for _, current := range nextSessions {
			if current.Name == prev.Name && current.AccountID == prev.AccountID && current.Endpoint != prev.Endpoint {
				replaced[runtimeKey(prev.AccountID, prev.Name)] = true
			}
		}
	}
	for _, s := range nextSessions {
		if !s.IsOrphan {
			activeSessionNames[runtimeKey(s.AccountID, s.Name)] = true
		}
	}

	b.mu.Lock()
	b.sessions = nextSessions
	clear(b.mcpRuntimeIDBySession)
	for _, run := range b.runs {
		key := runtimeKey(run.AccountID, run.SessionName)
		if confirmed[run.AccountID] && (replaced[key] || !activeSessionNames[key]) && liveRun(run.State) {
			b.finishRunLocked(run, "failed", "运行时已离线，请手动重新部署")
		}
	}
	for k, pt := range b.publicTunnels {
		key := runtimeKey(pt.AccountID, pt.SessionName)
		if replaced[key] || !activeSessionNames[key] {
			delete(b.publicTunnels, k)
		}
	}
	var toKill []*tunnelEntry
	for id, entry := range b.localTunnels {
		entry.mu.Lock()
		sn := runtimeKey(entry.info.AccountID, entry.info.SessionName)
		entry.mu.Unlock()
		if replaced[sn] || !activeSessionNames[sn] {
			toKill = append(toKill, entry)
			delete(b.localTunnels, id)
		}
	}
	b.syncEndpointTunnelURLsLocked()
	b.mu.Unlock()

	for _, entry := range toKill {
		entry.kill()
	}

	if activeAcc != nil && activeAcc.APIStatus == "ok" {
		var rtRes struct {
			OK       bool `json:"ok"`
			Runtimes []struct {
				Name string `json:"name"`
			} `json:"runtimes"`
		}
		if err := b.cli.RunAccountHelper("api-runtimes", []string{activeAcc.ID}, "", &rtRes); err == nil && rtRes.OK {
			b.mu.Lock()
			for _, s := range b.sessions {
				if s.AccountID == activeAcc.ID && !s.IsOrphan {
					for _, rt := range rtRes.Runtimes {
						if path.Base(rt.Name) == s.Endpoint {
							b.mcpRuntimeIDBySession[s.Name] = rt.Name
							break
						}
					}
				}
			}
			b.mu.Unlock()
		}
	}
	return confirmed
}

func (b *RealBackend) AdoptActiveAccount(label string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	return b.adoptActiveAccount(label)
}

func (b *RealBackend) adoptActiveAccount(label string) (types.AppStateSnapshot, error) {
	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	known := make([]string, len(stored.Accounts))
	for i, a := range stored.Accounts {
		known[i] = a.ID
	}
	var status struct {
		OK       bool             `json:"ok"`
		HasToken bool             `json:"has_token"`
		Email    *string          `json:"email"`
		Matches  *string          `json:"matches"`
		Error    *cli.HelperError `json:"error"`
	}
	if err := b.cli.RunAccountHelper("status", known, "", &status); err != nil {
		return types.AppStateSnapshot{}, err
	}
	if !status.OK {
		detail := "无法读取当前 CLI 登录状态"
		if status.Error != nil && status.Error.Detail != "" {
			detail = status.Error.Detail
		}
		return types.AppStateSnapshot{}, errors.New(detail)
	}
	if !status.HasToken || status.Email == nil || *status.Email == "" {
		return types.AppStateSnapshot{}, errors.New("当前 Colab CLI 尚未登录，请先添加账号或运行 colab 登录")
	}
	if status.Matches != nil {
		m := *status.Matches
		stored.ActiveID = &m
		_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)
		return b.syncAll(), nil
	}

	existingIDs := make(map[string]bool, len(stored.Accounts))
	for _, a := range stored.Accounts {
		existingIDs[a.ID] = true
	}
	id := makeAccountID(*status.Email, existingIDs)
	var adoptRes struct {
		OK    bool             `json:"ok"`
		Email string           `json:"email"`
		Error *cli.HelperError `json:"error"`
	}
	if err := b.cli.RunAccountHelper("adopt", []string{id}, "", &adoptRes); err != nil {
		return types.AppStateSnapshot{}, err
	}
	if !adoptRes.OK {
		detail := "纳管账号失败"
		if adoptRes.Error != nil && adoptRes.Error.Detail != "" {
			detail = adoptRes.Error.Detail
		}
		return types.AppStateSnapshot{}, errors.New(detail)
	}

	defaultCfg := paths.DefaultCliSessionsPath()
	targetCfg := paths.AccountSessionConfigPath(id, b.Host.DataDir)
	if _, err := os.Stat(defaultCfg); err == nil {
		if _, err2 := os.Stat(targetCfg); err2 != nil {
			_ = copyFile(defaultCfg, targetCfg)
		}
	}

	email := adoptRes.Email
	if email == "" {
		email = *status.Email
	}
	stored.Accounts = append(stored.Accounts, settings.StoredAccountRecord{
		ID:      id,
		Email:   email,
		Label:   label,
		AddedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	stored.ActiveID = &id
	if err := settings.SaveStoredAccounts(stored, b.Host.DataDir); err != nil {
		return types.AppStateSnapshot{}, err
	}
	return b.syncAll(), nil
}

func (b *RealBackend) BeginAddAccount() (flowID string, authURL string, err error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.RLock()
	if b.pendingAdd != nil {
		fid, aurl := b.pendingAdd.flowID, b.pendingAdd.authURL
		b.mu.RUnlock()
		return fid, aurl, nil
	}
	oauthPath := b.settings.OAuthClientPath
	b.mu.RUnlock()

	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	known := make([]string, len(stored.Accounts))
	for i, a := range stored.Accounts {
		known[i] = a.ID
	}
	var begin struct {
		OK    bool             `json:"ok"`
		Error *cli.HelperError `json:"error"`
	}
	if err := b.cli.RunAccountHelper("begin-add", known, "", &begin); err != nil {
		return "", "", err
	}
	if !begin.OK {
		detail := "无法启动添加账号流程"
		if begin.Error != nil && begin.Error.Detail != "" {
			detail = begin.Error.Detail
		}
		return "", "", errors.New(detail)
	}

	bin := b.Host.ResolveColabBin()
	if bin == "" {
		_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
		return "", "", errors.New("未找到 colab CLI")
	}

	var args []string
	if oauthPath != "" {
		args = append(args, "-c", oauthPath)
	}
	args = append(args, "whoami")

	cmd, stdin, stdout, stderr, err := b.Host.SpawnManaged(bin, args, nil)
	if err != nil {
		_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
		return "", "", err
	}

	urlCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	var bufMu sync.Mutex
	var outBuf strings.Builder
	var foundOnce sync.Once

	scan := func(r io.Reader) {
		tmp := make([]byte, 2048)
		for {
			n, rerr := r.Read(tmp)
			if n > 0 {
				bufMu.Lock()
				outBuf.Write(tmp[:n])
				txt := outBuf.String()
				bufMu.Unlock()
				if m := oauthURLRe.FindString(txt); m != "" {
					foundOnce.Do(func() { urlCh <- m })
				}
			}
			if rerr != nil {
				return
			}
		}
	}

	var ioWG sync.WaitGroup
	ioWG.Add(2)
	go func() { defer ioWG.Done(); scan(stdout) }()
	go func() { defer ioWG.Done(); scan(stderr) }()
	go func() {
		ioWG.Wait()
		werr := cmd.Wait()
		b.Host.Untrack(cmd)
		if werr != nil {
			doneCh <- fmt.Errorf("OAuth 授权失败: %w", werr)
		} else {
			doneCh <- nil
		}
	}()

	select {
	case aurl := <-urlCh:
		fid := randHex(16)
		b.mu.Lock()
		b.pendingAdd = &pendingAddState{
			flowID:    fid,
			authURL:   aurl,
			startedAt: time.Now().UTC().Format(time.RFC3339Nano),
			stdin:     stdin,
			cancel:    func() { b.Host.KillChild(cmd) },
			done:      doneCh,
		}
		b.mu.Unlock()
		b.emitState()
		return fid, aurl, nil
	case werr := <-doneCh:
		_ = stdin.Close()
		_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
		return "", "", fmt.Errorf("colab 登录进程提前退出: %v", werr)
	case <-time.After(20 * time.Second):
		b.Host.KillChild(cmd)
		_ = stdin.Close()
		_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
		return "", "", errors.New("等待 Colab OAuth 登录链接超时")
	}
}

func (b *RealBackend) SubmitAddAccountCode(flowID, code, label string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.RLock()
	flow := b.pendingAdd
	b.mu.RUnlock()

	if flow == nil || flow.flowID != flowID {
		return types.AppStateSnapshot{}, errors.New("没有匹配的待完成账号授权流程")
	}

	cleanupFail := func(err error) (types.AppStateSnapshot, error) {
		flow.cancel()
		_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
		b.mu.Lock()
		b.pendingAdd = nil
		b.mu.Unlock()
		b.emitState()
		return types.AppStateSnapshot{}, err
	}

	_, _ = io.WriteString(flow.stdin, strings.TrimSpace(code)+"\n")
	_ = flow.stdin.Close()

	select {
	case err := <-flow.done:
		if err != nil {
			return cleanupFail(err)
		}
	case <-time.After(60 * time.Second):
		return cleanupFail(errors.New("等待 OAuth 授权确认超时"))
	}

	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	existing := make(map[string]bool, len(stored.Accounts))
	for _, a := range stored.Accounts {
		existing[a.ID] = true
	}
	id := makeAccountID(fmt.Sprintf("acct-%d", len(stored.Accounts)+1), existing)

	var fin struct {
		OK    bool             `json:"ok"`
		Email string           `json:"email"`
		Error *cli.HelperError `json:"error"`
	}
	if err := b.cli.RunAccountHelper("finish-add", []string{id}, "", &fin); err != nil {
		return cleanupFail(err)
	}
	if !fin.OK {
		detail := "校验新账号凭证失败"
		if fin.Error != nil && fin.Error.Detail != "" {
			detail = fin.Error.Detail
		}
		return cleanupFail(errors.New(detail))
	}

	cleanID := makeAccountID(fin.Email, existing)
	if cleanID != id {
		_ = b.cli.RunAccountHelper("use", []string{id, id}, "", &struct{}{})
		_ = b.cli.RunAccountHelper("adopt", []string{cleanID}, "", &struct{}{})
		_ = b.cli.RunAccountHelper("remove", []string{id, id, cleanID}, "", &struct{}{})
	}

	stored.Accounts = append(stored.Accounts, settings.StoredAccountRecord{
		ID:      cleanID,
		Email:   fin.Email,
		Label:   label,
		AddedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	stored.ActiveID = &cleanID
	_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)

	b.mu.Lock()
	b.pendingAdd = nil
	b.mu.Unlock()
	return b.syncAll(), nil
}

func (b *RealBackend) CancelAddAccount() types.AppStateSnapshot {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	b.mu.Lock()
	flow := b.pendingAdd
	b.pendingAdd = nil
	b.mu.Unlock()
	if flow != nil {
		flow.cancel()
	}
	_ = b.cli.RunAccountHelper("rollback-add", nil, "", &struct{}{})
	return b.syncAll()
}

func (b *RealBackend) UseAccount(accountID string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if err := b.checkDeployment(); err != nil && errors.Is(err, errDeploying) {
		return b.GetStateSnapshot(), err
	}
	return b.useAccount(accountID)
}

func (b *RealBackend) useAccount(accountID string) (types.AppStateSnapshot, error) {
	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	known := make([]string, len(stored.Accounts))
	found := false
	for i, a := range stored.Accounts {
		known[i] = a.ID
		if a.ID == accountID {
			found = true
		}
	}
	if !found {
		return types.AppStateSnapshot{}, fmt.Errorf("账号不存在: %s", accountID)
	}

	b.mu.Lock()
	var toKill []*tunnelEntry
	for id, entry := range b.localTunnels {
		toKill = append(toKill, entry)
		delete(b.localTunnels, id)
	}
	b.mu.Unlock()
	for _, e := range toKill {
		e.kill()
	}

	var res struct {
		OK    bool             `json:"ok"`
		Error *cli.HelperError `json:"error"`
	}
	args := append([]string{accountID}, known...)
	if err := b.cli.RunAccountHelper("use", args, "", &res); err != nil {
		return types.AppStateSnapshot{}, err
	}
	if !res.OK {
		detail := "切换账号失败"
		if res.Error != nil && res.Error.Detail != "" {
			detail = res.Error.Detail
		}
		return types.AppStateSnapshot{}, errors.New(detail)
	}

	stored.ActiveID = &accountID
	_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)
	return b.syncAll(), nil
}

func (b *RealBackend) RemoveAccount(accountID string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	stored := settings.LoadStoredAccounts(b.Host.DataDir)
	known := make([]string, len(stored.Accounts))
	for i, a := range stored.Accounts {
		known[i] = a.ID
	}
	var res struct {
		OK    bool             `json:"ok"`
		Error *cli.HelperError `json:"error"`
	}
	args := append([]string{accountID}, known...)
	for _, rec := range b.runtimes {
		if rec.AccountID == accountID {
			return b.GetStateSnapshot(), errors.New("请先释放该账号下的应用实例，再移除账号")
		}
	}
	if err := b.cli.RunAccountHelper("remove", args, "", &res); err != nil {
		return types.AppStateSnapshot{}, err
	}
	if !res.OK {
		detail := "移除账号失败"
		if res.Error != nil && res.Error.Detail != "" {
			detail = res.Error.Detail
		}
		return types.AppStateSnapshot{}, errors.New(detail)
	}
	filtered := make([]settings.StoredAccountRecord, 0, len(stored.Accounts))
	for _, a := range stored.Accounts {
		if a.ID != accountID {
			filtered = append(filtered, a)
		}
	}
	stored.Accounts = filtered
	if stored.ActiveID != nil && *stored.ActiveID == accountID {
		if len(filtered) > 0 {
			nextID := filtered[0].ID
			stored.ActiveID = &nextID
		} else {
			stored.ActiveID = nil
		}
	}
	_ = settings.SaveStoredAccounts(stored, b.Host.DataDir)
	return b.syncAll(), nil
}

func (b *RealBackend) SetSecret(name, value string) error {
	var res struct {
		OK    bool             `json:"ok"`
		Error *cli.HelperError `json:"error"`
	}
	if err := b.cli.RunAccountHelper("secret-set", []string{name}, value, &res); err != nil {
		return err
	}
	if !res.OK {
		detail := "保存密钥失败"
		if res.Error != nil && res.Error.Detail != "" {
			detail = res.Error.Detail
		}
		return errors.New(detail)
	}
	b.checkSecretPresence()
	b.emitState()
	return nil
}

func (b *RealBackend) DeleteSecret(name string) error {
	_ = b.cli.RunAccountHelper("secret-delete", []string{name}, "", &struct{}{})
	b.checkSecretPresence()
	b.emitState()
	return nil
}

func (b *RealBackend) ProvisionSession(spec types.ProvisionSpec) (types.SessionInfo, error) {
	if !b.deployMu.TryLock() {
		return types.SessionInfo{}, errDeploying
	}
	defer b.deployMu.Unlock()
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if err := b.checkDeployment(); err != nil {
		return types.SessionInfo{}, err
	}
	return b.provisionSession(spec)
}

func (b *RealBackend) provisionSession(spec types.ProvisionSpec) (created types.SessionInfo, err error) {
	if b.registryErr != nil {
		return created, b.registryErr
	}
	b.mu.RLock()
	activeID := b.activeAccountID
	oauthPath := b.settings.OAuthClientPath
	defAutoStop := b.settings.DefaultAutoStopMinutes
	defIdleStop := b.settings.DefaultIdleStopMinutes
	trialBudget := b.settings.TrialBudgetCu
	b.mu.RUnlock()

	if spec.AccountID != "" && (activeID == nil || *activeID != spec.AccountID) {
		if _, err := b.useAccount(spec.AccountID); err != nil {
			return types.SessionInfo{}, err
		}
		b.mu.RLock()
		activeID = b.activeAccountID
		b.mu.RUnlock()
	}
	if activeID == nil || *activeID == "" {
		return types.SessionInfo{}, errors.New("请先在「账号管理」页纳管或登录一个 Google 账号")
	}

	cfgPath := b.sessionConfigFor(*activeID)
	baseName := strings.TrimSpace(spec.Name)
	if baseName == "" {
		baseName = "cst-" + randHex(3)
	}

	existing, err := b.cli.ListSessions(cfgPath, oauthPath)
	if err != nil {
		return types.SessionInfo{}, err
	}
	for _, s := range existing {
		if s.Name == baseName {
			return types.SessionInfo{}, fmt.Errorf("会话名 %q 已存在，请换一个名称避免覆盖旧实例", baseName)
		}
	}

	cancelled := false
	b.mu.Lock()
	b.provisionCancels[baseName] = &cancelled
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.provisionCancels, baseName)
		b.mu.Unlock()
	}()

	isCancelled := func() bool {
		b.mu.RLock()
		defer b.mu.RUnlock()
		return cancelled
	}

	maxAttempts := spec.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 3
	} else if maxAttempts > 10 {
		maxAttempts = 10
	}

	var baseline *float64
	if trialBudget > 0 {
		var usage struct {
			Accounts []struct {
				ID      string   `json:"id"`
				OK      bool     `json:"ok"`
				Balance *float64 `json:"balance"`
			} `json:"accounts"`
		}
		if err := b.cli.RunAccountHelper("usage", []string{*activeID}, "", &usage); err != nil {
			return created, fmt.Errorf("获取验证预算起始余额失败，%w", err)
		}
		if len(usage.Accounts) != 1 || !usage.Accounts[0].OK || usage.Accounts[0].ID != *activeID || usage.Accounts[0].Balance == nil {
			return created, errors.New("无法读取验证预算起始余额，已取消申请")
		}
		baseline = usage.Accounts[0].Balance
	} else {
		for _, acc := range b.GetStateSnapshot().Accounts {
			if acc.ID == *activeID && acc.Usage != nil {
				baseline = &acc.Usage.Balance
			}
		}
	}
	var allocated *runtimeRecord
	defer func() {
		if err != nil && allocated != nil {
			err = errors.Join(err, b.releaseRuntime(allocated.AccountID, allocated.Endpoint, "创建实例失败"))
		}
	}()
	var gpu struct {
		Name    string `json:"gpu"`
		VramMib int    `json:"vram_mib"`
	}
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if isCancelled() {
			return created, errors.New("用户已取消创建会话")
		}
		if configuredEndpoint(cfgPath, baseName) != "" {
			return created, fmt.Errorf("会话 %q 已被占用", baseName)
		}
		start := time.Now().UTC()
		newErr := b.cli.NewSession(baseName, spec.Accelerator, spec.HighMem, cfgPath, oauthPath)
		endpoint := configuredEndpoint(cfgPath, baseName)
		if endpoint == "" {
			if newErr != nil {
				return created, newErr
			}
			return created, errors.Join(errors.New("新实例缺少地址，无法确认归属"), b.cli.StopSession(baseName, cfgPath, oauthPath))
		}
		for _, old := range existing {
			if old.Endpoint == endpoint {
				return created, errors.New("CLI 返回了已有实例，无法确认新实例归属")
			}
		}
		allocated = &runtimeRecord{AccountID: *activeID, Endpoint: endpoint, Name: baseName, StartedAt: start, SampledAt: start, TrialBudget: trialBudget, StartBalance: baseline}
		b.runtimes[runtimeKey(*activeID, endpoint)] = allocated
		if err := b.saveRuntimes(); err != nil {
			return created, err
		}
		if newErr != nil {
			return created, newErr
		}
		if isCancelled() {
			return created, errors.New("用户已取消创建会话")
		}
		probeCode := strings.TrimSpace(`
import json, subprocess
name, mem = None, 0
try:
    out = subprocess.run(["nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits"], capture_output=True, text=True, check=True).stdout.strip().splitlines()[0]
    p = [x.strip() for x in out.split(",")[:2]]
    name, mem = p[0], int(float(p[1]))
except Exception:
    pass
print("` + markerJSON + `" + json.dumps({"gpu": name, "vram_mib": mem}))
`)
		probeRes, err := b.cli.ExecPython(baseName, probeCode, cfgPath, oauthPath, nil, 30)
		if err != nil {
			return types.SessionInfo{}, err
		}
		line, ok := firstMarkerLine(probeRes.Stdout)
		if !ok || json.Unmarshal([]byte(line), &gpu) != nil {
			return created, errors.New("读取实例硬件信息失败")
		}
		if gpu.VramMib >= spec.MinVramMib {
			break
		}
		// Keep the allocation registered when stopping fails. Never request a
		// replacement until Colab has acknowledged this stop.
		allocated = nil
		if err := b.releaseRuntime(*activeID, endpoint, "显存不足"); err != nil {
			return created, err
		}
		if attempt == maxAttempts {
			return created, fmt.Errorf("连续 %d 次分配的显存低于 %d MiB，已释放实例", attempt, spec.MinVramMib)
		}
		if _, err := b.cli.ListSessions(cfgPath, oauthPath); err != nil {
			return created, err
		}
	}

	autoStop := spec.AutoStopMinutes
	if autoStop == 0 {
		autoStop = defAutoStop
	}
	idleStop := spec.IdleStopMinutes
	if idleStop == 0 {
		idleStop = defIdleStop
	}
	watchdog, err := b.deployWatchdog(baseName, cfgPath, oauthPath, autoStop, idleStop)
	if err != nil {
		return types.SessionInfo{}, err
	}

	if isCancelled() {
		return created, errors.New("用户已取消创建会话")
	}
	b.syncSessionsFromAccounts()
	b.mu.Lock()
	for i := range b.sessions {
		s := &b.sessions[i]
		if s.AccountID == *activeID && s.Endpoint == allocated.Endpoint && s.Name == baseName && !s.IsOrphan {
			s.GpuName = gpu.Name
			s.VramTotalMib = gpu.VramMib
			s.Watchdog = &watchdog
			created = *s
			break
		}
	}
	b.evaluateCostGuardsLocked()
	b.mu.Unlock()
	if created.Endpoint == "" {
		return created, fmt.Errorf("会话 %s 创建后未在列表中出现", baseName)
	}
	if isCancelled() {
		return types.SessionInfo{}, errors.New("用户已取消创建会话")
	}
	if trialBudget > 0 {
		b.refreshUsage()
		b.monitorRuntimes()
		if allocated.StopReason != "" {
			allocated = nil // monitorRuntimes already attempted release.
			return types.SessionInfo{}, errors.New("验证预算已触发，请查看实例释放状态")
		}
	}
	b.emitState()
	return created, nil
}

func (b *RealBackend) CancelProvision(requestID string) {
	b.mu.Lock()
	if ptr, ok := b.provisionCancels[requestID]; ok {
		*ptr = true
	}
	b.mu.Unlock()
}

func (b *RealBackend) deployWatchdog(sessionName, cfgPath, oauthPath string, autoStopMinutes, idleStopMinutes int) (types.WatchdogState, error) {
	watchdogPy, err := b.Host.ReadAsset("watchdog.py")
	if err != nil {
		return types.WatchdogState{}, fmt.Errorf("读取 watchdog.py 失败: %w", err)
	}
	nowEpoch := time.Now().Unix()
	var deadlineEpoch *int64
	deadlinePy := "None"
	if autoStopMinutes > 0 {
		d := nowEpoch + int64(autoStopMinutes)*60
		deadlineEpoch = &d
		deadlinePy = fmt.Sprintf("%d", d)
	}
	var idleTimeoutS *int64
	idlePy := "None"
	if idleStopMinutes > 0 {
		it := int64(idleStopMinutes) * 60
		idleTimeoutS = &it
		idlePy = fmt.Sprintf("%d", it)
	}

	b64, _ := json.Marshal(base64.StdEncoding.EncodeToString(watchdogPy))
	launchScript := strings.TrimSpace(fmt.Sprintf(`
import base64, json, os, subprocess, sys, time
os.makedirs("/root/.colab-studio/watchdog", exist_ok=True)
with open("/root/.colab-studio/watchdog/watchdog.py", "w") as fh:
    fh.write(base64.b64decode(%s).decode("utf-8"))
cfg = {
    "deadline_epoch": %s,
    "idle_timeout_s": %s,
    "cancelled": False,
    "runtime_addr": os.environ.get("TBE_RUNTIME_ADDR"),
    "heartbeat": "/root/.colab-studio/heartbeat",
    "log": "/root/.colab-studio/watchdog/watchdog.log",
    "poll_s": 15,
    "grace_s": 300,
    "started": time.time(),
}
with open("/root/.colab-studio/watchdog/watchdog.json", "w") as fh:
    json.dump(cfg, fh)
subprocess.run(["pkill", "-f", "/root/.colab-studio/watchdog/watchdog.py"], check=False)
p = subprocess.Popen(
    [sys.executable, "/root/.colab-studio/watchdog/watchdog.py", "--config", "/root/.colab-studio/watchdog/watchdog.json"],
    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL, start_new_session=True,
)
print(%q + json.dumps({"pid": p.pid, "deadline_epoch": cfg["deadline_epoch"], "idle_timeout_s": cfg["idle_timeout_s"], "started": cfg["started"]}))
`, string(b64), deadlinePy, idlePy, markerJSON))

	result, err := b.cli.ExecPython(sessionName, launchScript, cfgPath, oauthPath, nil, 30)
	if err != nil {
		return types.WatchdogState{}, err
	}
	line, ok := firstMarkerLine(result.Stdout)
	var launched struct {
		PID int `json:"pid"`
	}
	if !ok || json.Unmarshal([]byte(line), &launched) != nil || launched.PID <= 1 {
		return types.WatchdogState{}, errors.New("无法确认闲置自动释放服务已启动")
	}
	return types.WatchdogState{
		DeadlineEpoch:  deadlineEpoch,
		IdleTimeoutS:   idleTimeoutS,
		GraceS:         300,
		StartedEpoch:   nowEpoch,
		Cancelled:      false,
		WinddownActive: false,
	}, nil
}

func (b *RealBackend) ExtendWatchdog(sessionName string, addMinutes int) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	if addMinutes < 1 {
		addMinutes = 1
	}
	code := strings.TrimSpace(fmt.Sprintf(`
import json, os, time
p = "/root/.colab-studio/watchdog/watchdog.json"
cfg = {}
if os.path.exists(p):
    with open(p) as fh:
        cfg = json.load(fh)
base = max(time.time(), float(cfg.get("deadline_epoch") or time.time()))
cfg["deadline_epoch"] = base + %d
cfg["cancelled"] = False
with open(p + ".tmp", "w") as fh:
    json.dump(cfg, fh)
os.replace(p + ".tmp", p)
print(%q + json.dumps(cfg))
`, addMinutes*60, markerJSON))

	res, err := b.ExecuteCodeOnSession(sessionName, code, 20)
	if err != nil {
		return types.AppStateSnapshot{}, err
	}
	if line, ok := firstMarkerLine(res.Stdout); ok {
		var cfg struct {
			DeadlineEpoch *float64 `json:"deadline_epoch"`
			IdleTimeoutS  *float64 `json:"idle_timeout_s"`
			Started       *float64 `json:"started"`
		}
		if json.Unmarshal([]byte(line), &cfg) == nil {
			b.mu.Lock()
			for i := range b.sessions {
				if b.sessions[i].Name == sessionName {
					var dlPtr, idlePtr *int64
					if cfg.DeadlineEpoch != nil {
						v := int64(*cfg.DeadlineEpoch)
						dlPtr = &v
					}
					if cfg.IdleTimeoutS != nil {
						v := int64(*cfg.IdleTimeoutS)
						idlePtr = &v
					}
					started := time.Now().Unix()
					if cfg.Started != nil {
						started = int64(*cfg.Started)
					}
					b.sessions[i].Watchdog = &types.WatchdogState{
						DeadlineEpoch:  dlPtr,
						IdleTimeoutS:   idlePtr,
						GraceS:         300,
						StartedEpoch:   started,
						Cancelled:      false,
						WinddownActive: false,
					}
				}
			}
			b.evaluateCostGuardsLocked()
			b.mu.Unlock()
		}
	}
	b.emitState()
	return b.GetStateSnapshot(), nil
}

func (b *RealBackend) OpenLocalTunnel(sessionName string, vmPort int, localPort int) (types.LocalTunnel, error) {
	if vmPort == 8080 {
		return types.LocalTunnel{}, errors.New("VM 端口 8080 被 Colab 系统保留，禁止转发")
	}

	b.mu.RLock()
	var sess *types.SessionInfo
	for _, s := range b.sessions {
		if s.Name == sessionName && b.activeAccountID != nil && s.AccountID == *b.activeAccountID {
			cp := s
			sess = &cp
			break
		}
	}
	activeID := b.activeAccountID
	for _, entry := range b.localTunnels {
		entry.mu.Lock()
		inf := entry.info
		entry.mu.Unlock()
		if sess != nil && inf.AccountID == sess.AccountID && inf.SessionName == sessionName && inf.VMPort == vmPort && inf.Status == "connected" {
			b.mu.RUnlock()
			return inf, nil
		}
	}
	b.mu.RUnlock()

	if sess == nil || sess.IsOrphan {
		return types.LocalTunnel{}, fmt.Errorf("未在当前账号记录中找到可连接会话 %q", sessionName)
	}
	if activeID == nil || sess.AccountID != *activeID {
		lbl := sess.AccountEmail
		if lbl == "" {
			lbl = sess.AccountID
		}
		return types.LocalTunnel{}, fmt.Errorf("会话 %q 属于账号 %s，请先切换账号再开启本地转发", sessionName, lbl)
	}

	cfgPath := b.sessionConfigFor(sess.AccountID)
	if configuredEndpoint(cfgPath, sessionName) != sess.Endpoint || sess.Endpoint == "" {
		return types.LocalTunnel{}, fmt.Errorf("会话 %q 的实例地址已改变，请刷新后重试", sessionName)
	}

	key := fmt.Sprintf("%s:%d", sessionName, vmPort)
	b.tunnelMu.Lock()
	if fl, inFlight := b.inFlightTunnels[key]; inFlight {
		b.tunnelMu.Unlock()
		<-fl.done
		return fl.info, fl.err
	}
	fl := &tunnelFlight{done: make(chan struct{})}
	b.inFlightTunnels[key] = fl
	b.tunnelMu.Unlock()

	defer func() {
		close(fl.done)
		b.tunnelMu.Lock()
		delete(b.inFlightTunnels, key)
		b.tunnelMu.Unlock()
	}()

	info, err := b.spawnLocalTunnelOnce(sessionName, vmPort, localPort, sess.AccountID, cfgPath)
	if err == nil && info.Status != "connected" && tunnel429Re.MatchString(info.Error) {
		b.mu.RLock()
		hasOtherConnected := false
		for _, t := range b.localTunnels {
			t.mu.Lock()
			if t.info.SessionName == sessionName && t.info.Status == "connected" {
				hasOtherConnected = true
			}
			t.mu.Unlock()
		}
		b.mu.RUnlock()

		if !hasOtherConnected {
			b.mu.Lock()
			if entry, ok := b.localTunnels[info.ID]; ok {
				delete(b.localTunnels, info.ID)
				b.mu.Unlock()
				entry.kill()
			} else {
				b.mu.Unlock()
			}
			time.Sleep(3500 * time.Millisecond)
			info, err = b.spawnLocalTunnelOnce(sessionName, vmPort, localPort, sess.AccountID, cfgPath)
		}
	}

	fl.info = info
	fl.err = err
	return info, err
}

func quoteArgForSSHProxy(a string) string {
	if !strings.ContainsAny(a, " \t\n\"") {
		return a
	}
	b, _ := json.Marshal(a)
	return string(b)
}

func (b *RealBackend) spawnLocalTunnelOnce(sessionName string, vmPort, preferredLocalPort int, accountID, cfgPath string) (types.LocalTunnel, error) {
	b.mu.Lock()
	var stale []*tunnelEntry
	for id, entry := range b.localTunnels {
		entry.mu.Lock()
		match := entry.info.SessionName == sessionName && entry.info.VMPort == vmPort &&
			(entry.info.Status == "error" || entry.info.Status == "closed")
		entry.mu.Unlock()
		if match {
			stale = append(stale, entry)
			delete(b.localTunnels, id)
		}
	}
	oauthPath := b.settings.OAuthClientPath
	b.mu.Unlock()
	for _, e := range stale {
		e.kill()
	}

	sshBin := b.Host.ResolveSshBin()
	colabPy := b.Host.ResolveColabPython()
	if sshBin == "" || colabPy == "" {
		return types.LocalTunnel{}, errors.New("缺少本地 ssh 客户端或 colab Python 环境")
	}
	if found, _ := b.Host.FindSshPublicKey(); !found {
		return types.LocalTunnel{}, errors.New("未找到 ~/.ssh/id_ed25519.pub 或 id_ecdsa.pub，请先生成 SSH 密钥")
	}

	localPort, err := b.Host.FindFreeLocalPort(preferredLocalPort)
	if err != nil {
		return types.LocalTunnel{}, err
	}

	proxyArgs := []string{colabPy, "-m", "colab_cli.cli"}
	if oauthPath != "" {
		proxyArgs = append(proxyArgs, "-c", oauthPath)
	}
	proxyArgs = append(proxyArgs, "--config", cfgPath, "ssh", "--proxy-mode", "-s", sessionName, "--colab-internal-mode", "proxy")
	quotedProxy := make([]string, len(proxyArgs))
	for i, a := range proxyArgs {
		quotedProxy[i] = quoteArgForSSHProxy(a)
	}
	proxyCmd := strings.Join(quotedProxy, " ")

	knownHosts := "/dev/null"
	if os.PathSeparator == '\\' {
		knownHosts = "NUL"
	}
	sshArgs := []string{
		"-N",
		"-L", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", localPort, vmPort),
		"-o", "ProxyCommand=" + proxyCmd,
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=20",
		"-o", "ServerAliveCountMax=3",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=" + knownHosts,
		"-o", "LogLevel=ERROR",
		"root@colab-runtime",
	}

	cmd, stdin, stdout, stderr, err := b.Host.SpawnManaged(sshBin, sshArgs, nil)
	if err != nil {
		return types.LocalTunnel{}, err
	}
	_ = stdin.Close()

	tunnelID := "tun-" + randHex(4)
	entry := &tunnelEntry{
		info: types.LocalTunnel{
			ID:          tunnelID,
			SessionName: sessionName,
			AccountID:   accountID,
			VMPort:      vmPort,
			LocalPort:   localPort,
			URL:         fmt.Sprintf("http://127.0.0.1:%d", localPort),
			Status:      "starting",
			CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
		},
		cmd:  cmd,
		kill: func() { b.Host.KillChild(cmd) },
	}

	b.mu.Lock()
	b.localTunnels[tunnelID] = entry
	b.mu.Unlock()

	var stderrBuf strings.Builder
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(io.Discard, stdout)
	}()
	go func() {
		defer wg.Done()
		buf := make([]byte, 2048)
		for {
			n, rerr := stderr.Read(buf)
			if n > 0 {
				entry.mu.Lock()
				stderrBuf.Write(buf[:n])
				entry.mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		werr := cmd.Wait()
		b.Host.Untrack(cmd)

		entry.mu.Lock()
		changed := false
		if entry.info.Status != "closed" && entry.info.Status != "error" {
			entry.info.Status = "closed"
			if werr != nil {
				code := 1
				if ee, ok := werr.(*exec.ExitError); ok {
					code = ee.ExitCode()
				}
				entry.info.Status = "error"
				msg := strings.TrimSpace(stderrBuf.String())
				if msg == "" {
					msg = fmt.Sprintf("SSH 隧道退出 (%d)", code)
				}
				entry.info.Error = msg
			}
			changed = true
		}
		entry.mu.Unlock()
		if changed {
			b.mu.Lock()
			b.syncEndpointTunnelURLsLocked()
			b.mu.Unlock()
			b.emitState()
		}
	}()

	// Probe local forwarded port up to 15s
	deadline := time.Now().Add(15 * time.Second)
	connected := false
	addr := fmt.Sprintf("127.0.0.1:%d", localPort)
	for time.Now().Before(deadline) {
		entry.mu.Lock()
		st := entry.info.Status
		entry.mu.Unlock()
		if st == "error" || st == "closed" {
			break
		}
		conn, derr := net.DialTimeout("tcp", addr, 400*time.Millisecond)
		if derr == nil {
			_ = conn.Close()
			connected = true
			break
		}
		time.Sleep(250 * time.Millisecond)
	}

	entry.mu.Lock()
	if connected {
		entry.info.Status = "connected"
	} else {
		if entry.info.Status == "starting" {
			entry.info.Status = "error"
			msg := strings.TrimSpace(stderrBuf.String())
			if msg == "" {
				msg = "隧道建立超时（请检查是否已被另一个 SSH 会话占满 429）"
			}
			entry.info.Error = msg
		}
	}
	resInfo := entry.info
	entry.mu.Unlock()

	if !connected {
		b.Host.KillChild(cmd)
	}

	b.mu.Lock()
	b.syncEndpointTunnelURLsLocked()
	b.mu.Unlock()
	b.emitState()
	return resInfo, nil
}

func (b *RealBackend) CloseLocalTunnel(tunnelID string) types.AppStateSnapshot {
	b.mu.Lock()
	entry, ok := b.localTunnels[tunnelID]
	if ok {
		delete(b.localTunnels, tunnelID)
		b.syncEndpointTunnelURLsLocked()
	}
	b.mu.Unlock()
	if ok {
		entry.kill()
		b.emitState()
	}
	return b.GetStateSnapshot()
}

func (b *RealBackend) OpenPublicTunnel(sessionName string, vmPort int) (types.PublicTunnel, error) {
	if vmPort == 8080 {
		return types.PublicTunnel{}, errors.New("VM 端口 8080 被 Colab 系统保留")
	}
	b.mu.RLock()
	var sess *types.SessionInfo
	for _, s := range b.sessions {
		if s.Name == sessionName && b.activeAccountID != nil && s.AccountID == *b.activeAccountID {
			cp := s
			sess = &cp
			break
		}
	}
	b.mu.RUnlock()
	if sess == nil {
		return types.PublicTunnel{}, fmt.Errorf("未找到会话 %s", sessionName)
	}

	code := strings.TrimSpace(fmt.Sprintf(`
import json, os, re, shutil, subprocess, time, urllib.request
port = %d
os.makedirs("/content/bin", exist_ok=True)
os.makedirs("/root/.colab-studio/public-tunnels", exist_ok=True)
cf = shutil.which("cloudflared") or "/content/bin/cloudflared"
if not os.path.exists(cf):
    urllib.request.urlretrieve(
        "https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64",
        cf,
    )
    os.chmod(cf, 0o755)
log_path = "/root/.colab-studio/public-tunnels/%%d.log" %% port
meta_path = "/root/.colab-studio/public-tunnels/%%d.json" %% port
if os.path.exists(meta_path):
    try:
        old = json.load(open(meta_path))
        if old.get("pid"):
            os.kill(int(old["pid"]), 15)
    except Exception:
        pass
p = subprocess.Popen(
    [cf, "tunnel", "--url", "http://127.0.0.1:%%d" %% port, "--no-autoupdate"],
    stdout=open(log_path, "w"),
    stderr=subprocess.STDOUT,
    stdin=subprocess.DEVNULL,
    start_new_session=True,
)
url = None
deadline = time.time() + 30
while time.time() < deadline:
    if p.poll() is not None:
        break
    try:
        txt = open(log_path, errors="replace").read()
        m = re.search(r"https://[a-zA-Z0-9-]+\.trycloudflare\.com", txt)
        if m:
            url = m.group(0)
            break
    except Exception:
        pass
    time.sleep(1)
meta = {"vm_port": port, "pid": p.pid, "url": url, "created_at": time.strftime("%%Y-%%m-%%dT%%H:%%M:%%SZ", time.gmtime())}
if url:
    with open(meta_path, "w") as fh:
        json.dump(meta, fh)
print(%q + json.dumps(meta))
`, vmPort, markerJSON))

	res, err := b.ExecuteCodeOnSession(sessionName, code, 90)
	if err != nil {
		return types.PublicTunnel{}, err
	}
	line, ok := firstMarkerLine(res.Stdout)
	if !ok {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		return types.PublicTunnel{}, fmt.Errorf("创建公网隧道失败: %s", msg)
	}
	var meta struct {
		URL       *string `json:"url"`
		PID       int     `json:"pid"`
		CreatedAt string  `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(line), &meta); err != nil {
		return types.PublicTunnel{}, err
	}
	if meta.URL == nil || *meta.URL == "" {
		return types.PublicTunnel{}, errors.New("cloudflared 未返回 trycloudflare.com 公网地址")
	}

	key := fmt.Sprintf("%s:%d", sessionName, vmPort)
	tunnel := types.PublicTunnel{
		ID:          fmt.Sprintf("pub-%s-%d", sessionName, vmPort),
		SessionName: sessionName,
		AccountID:   sess.AccountID,
		VMPort:      vmPort,
		URL:         *meta.URL,
		PID:         meta.PID,
		Status:      "connected",
		CreatedAt:   meta.CreatedAt,
	}

	b.mu.Lock()
	b.publicTunnels[key] = tunnel
	b.syncEndpointTunnelURLsLocked()
	b.mu.Unlock()
	b.emitState()
	return tunnel, nil
}

func (b *RealBackend) ClosePublicTunnel(sessionName string, vmPort int) types.AppStateSnapshot {
	code := strings.TrimSpace(fmt.Sprintf(`
import json, os, signal
meta_path = "/root/.colab-studio/public-tunnels/%%d.json" %% %d
if os.path.exists(meta_path):
    try:
        meta = json.load(open(meta_path))
        if meta.get("pid"):
            os.kill(int(meta["pid"]), signal.SIGTERM)
    except Exception:
        pass
    try:
        os.remove(meta_path)
    except OSError:
        pass
`, vmPort))
	_, _ = b.ExecuteCodeOnSession(sessionName, code, 20)

	b.mu.Lock()
	delete(b.publicTunnels, fmt.Sprintf("%s:%d", sessionName, vmPort))
	b.syncEndpointTunnelURLsLocked()
	b.mu.Unlock()
	b.emitState()
	return b.GetStateSnapshot()
}

func (b *RealBackend) syncEndpointTunnelURLsLocked() {
	for _, run := range b.runs {
		for i := range run.Endpoints {
			ep := &run.Endpoints[i]
			var found *types.LocalTunnel
			for _, entry := range b.localTunnels {
				entry.mu.Lock()
				inf := entry.info
				entry.mu.Unlock()
				if run.State == "ready" && inf.AccountID == run.AccountID && inf.SessionName == run.SessionName && inf.VMPort == ep.VMPort && inf.Status == "connected" {
					cp := inf
					found = &cp
					break
				}
			}
			if found != nil {
				ep.LocalTunnelID = found.ID
				ep.LocalURL = found.URL + ep.Path
			} else {
				ep.LocalTunnelID = ""
				ep.LocalURL = ""
			}
			if pub, ok := b.publicTunnels[fmt.Sprintf("%s:%d", run.SessionName, ep.VMPort)]; ok && run.State == "ready" && pub.AccountID == run.AccountID {
				ep.PublicURL = pub.URL + ep.Path
			} else {
				ep.PublicURL = ""
			}
		}
	}
}

func (b *RealBackend) ListPlugins() []types.PluginManifest {
	plugs, _ := plugins.LoadAllPlugins(b.bundledFS, paths.UserPluginsDir(b.Host.DataDir))
	b.mu.Lock()
	b.plugins = plugs
	out := make([]types.PluginManifest, len(plugs))
	copy(out, plugs)
	b.mu.Unlock()
	return out
}

func (b *RealBackend) ImportPlugin(sourceDir string) (types.PluginManifest, error) {
	manifest, err := plugins.InstallLocalPlugin(sourceDir, paths.UserPluginsDir(b.Host.DataDir))
	if err != nil {
		return types.PluginManifest{}, err
	}
	b.ListPlugins()
	b.emitState()
	return manifest, nil
}

func (b *RealBackend) ExecuteCodeOnSession(sessionName, code string, timeoutS int) (host.CommandResult, error) {
	b.mu.RLock()
	var accountID, endpoint string
	for _, s := range b.sessions {
		if s.Name == sessionName && !s.IsOrphan && b.activeAccountID != nil && s.AccountID == *b.activeAccountID {
			accountID, endpoint = s.AccountID, s.Endpoint
			break
		}
	}
	var acc *types.AccountSummary
	for _, a := range b.accounts {
		if a.ID == accountID {
			cp := a
			acc = &cp
			break
		}
	}
	transport := b.settings.ExecutionTransport
	oauthPath := b.settings.OAuthClientPath
	mcpTarget := b.mcpRuntimeIDBySession[sessionName]
	b.mu.RUnlock()

	if accountID == "" || endpoint == "" || configuredEndpoint(b.sessionConfigFor(accountID), sessionName) != endpoint {
		return host.CommandResult{}, errors.New("当前账号的实例地址已失效，请同步后手动重试")
	}

	if (transport == "colab-mcp" || (transport == "auto" && acc != nil && acc.APIStatus == "ok")) && mcpTarget != "" {
		payloadJSON, _ := json.Marshal(map[string]string{
			"code":        code,
			"sessionId":   "cst-" + sessionName,
			"executionId": randHex(16),
		})
		var res struct {
			OK        bool `json:"ok"`
			McpResult *struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"mcpResult"`
		}
		if err := b.cli.RunAccountHelper("mcp-exec", []string{accountID, mcpTarget}, string(payloadJSON), &res); err == nil && res.OK && res.McpResult != nil {
			parts := make([]string, len(res.McpResult.Content))
			for i, c := range res.McpResult.Content {
				parts[i] = c.Text
			}
			txt := strings.Join(parts, "\n")
			if res.McpResult.IsError {
				return host.CommandResult{Stdout: txt, Stderr: txt, ExitCode: 1}, nil
			}
			return host.CommandResult{Stdout: txt, ExitCode: 0}, nil
		}
		if transport == "colab-mcp" {
			return host.CommandResult{}, errors.New("Colab Hosted MCP 执行失败")
		}
	}

	cfgPath := b.sessionConfigFor(accountID)
	return b.cli.ExecPython(sessionName, code, cfgPath, oauthPath, nil, timeoutS)
}

func (b *RealBackend) StartRun(req types.RunStartRequest) (types.PluginRun, error) {
	if req.OpenPublicTunnel {
		return types.PluginRun{}, errors.New("匿名公网隧道已禁用")
	}
	if !b.deployMu.TryLock() {
		return types.PluginRun{}, errDeploying
	}
	defer b.deployMu.Unlock()
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	plugs := b.ListPlugins()
	var manifest *types.PluginManifest
	for i := range plugs {
		if plugs[i].ID == req.PluginID {
			manifest = &plugs[i]
			break
		}
	}
	if manifest == nil {
		return types.PluginRun{}, fmt.Errorf("未找到插件 %q", req.PluginID)
	}
	validated, err := plugins.ValidateRunInputs(*manifest, req.Inputs)
	if err != nil {
		return types.PluginRun{}, err
	}

	b.mu.RLock()
	defAutoStop := b.settings.DefaultAutoStopMinutes
	defIdleStop := b.settings.DefaultIdleStopMinutes
	defAutoForward := b.settings.AutoForwardPorts
	oauthPath := b.settings.OAuthClientPath
	b.mu.RUnlock()

	spec := types.ProvisionSpec{
		AccountID:       req.AccountID,
		Accelerator:     manifest.Provision.Accelerator,
		HighMem:         manifest.Provision.HighMem,
		MinVramMib:      manifest.Provision.MinVramMib,
		MaxAttempts:     3,
		AutoStopMinutes: defAutoStop,
		IdleStopMinutes: defIdleStop,
	}
	if req.Provision != nil {
		if req.Provision.AccountID != nil {
			spec.AccountID = *req.Provision.AccountID
		}
		if req.Provision.Name != nil {
			spec.Name = *req.Provision.Name
		}
		if req.Provision.Accelerator != nil {
			spec.Accelerator = *req.Provision.Accelerator
		}
		if req.Provision.HighMem != nil {
			spec.HighMem = *req.Provision.HighMem
		}
		if req.Provision.MinVramMib != nil {
			spec.MinVramMib = *req.Provision.MinVramMib
		}
		if req.Provision.MaxAttempts != nil {
			spec.MaxAttempts = *req.Provision.MaxAttempts
		}
		if req.Provision.AutoStopMinutes != nil {
			spec.AutoStopMinutes = *req.Provision.AutoStopMinutes
		}
		if req.Provision.IdleStopMinutes != nil {
			spec.IdleStopMinutes = *req.Provision.IdleStopMinutes
		}
	}
	sess, autoCreatedSession, err := b.sessionForRun(req, spec)
	if err != nil {
		return types.PluginRun{}, err
	}
	sessionName := sess.Name
	rec := b.runtimes[runtimeKey(sess.AccountID, sess.Endpoint)]
	if rec != nil && rec.AwaitDrive {
		autoCreatedSession = true
		rec.AwaitDrive = false
	}
	needsSource, err := driveInputs(validated)
	if err == nil && (needsSource || validated["drive_cache"] == true) {
		err = b.EnsureDrive(sessionName)
		if err != nil && req.FallbackDownload && !needsSource {
			validated["drive_cache"] = false
			err = nil
		}
	}
	if err != nil {
		if autoCreatedSession && rec != nil {
			if errors.Is(err, driveRequired) {
				rec.AwaitDrive = true
				if saveErr := b.saveRuntimes(); saveErr == nil {
					return types.PluginRun{}, fmt.Errorf("实例 %s 正在等待 Drive 授权，仍在计费。%w", sessionName, err)
				} else {
					err = errors.Join(err, saveErr)
				}
			}
			err = errors.Join(err, b.releaseRuntime(sess.AccountID, sess.Endpoint, "准备 Drive 失败"))
		}
		return types.PluginRun{}, err
	}
	runID := "run-" + randHex(4)
	if rec != nil {
		rec.CurrentRun = runID
		if autoCreatedSession {
			rec.DeployingRun = runID
		}
		if err := b.saveRuntimes(); err != nil {
			rec.CurrentRun = ""
			if autoCreatedSession {
				err = errors.Join(err, b.releaseRuntime(sess.AccountID, sess.Endpoint, "部署记录写入失败"))
			}
			return types.PluginRun{}, err
		}
	}
	runDir := "/root/.colab-studio/runs/" + runID
	scriptB64 := base64.StdEncoding.EncodeToString([]byte(manifest.ScriptContent))

	endpoints := make([]types.RunEndpointInfo, 0, len(manifest.Endpoints))
	for _, ep := range manifest.Endpoints {
		vmPort := 8000
		if ep.Port != nil {
			vmPort = *ep.Port
		} else if ep.PortInput != "" {
			if v, ok := validated[ep.PortInput]; ok {
				switch pv := v.(type) {
				case int64:
					vmPort = int(pv)
				case int:
					vmPort = pv
				case float64:
					vmPort = int(pv)
				}
			}
		}
		epPath := ep.Path
		if epPath == "" {
			epPath = "/"
		}
		endpoints = append(endpoints, types.RunEndpointInfo{
			ID:     ep.ID,
			Label:  ep.Label,
			Kind:   ep.Kind,
			VMPort: vmPort,
			Path:   epPath,
			Health: ep.Health,
		})
	}

	secretIDs := make(map[string]bool)
	for _, inp := range manifest.Inputs {
		if inp.Type == "secret" {
			secretIDs[inp.ID] = true
		}
	}

	nonSecretInputs := make(map[string]any)
	envVars := map[string]string{
		"PLUGIN_ID":          manifest.ID,
		"PLUGIN_RUN_ID":      runID,
		"PLUGIN_RUN_DIR":     runDir,
		"PLUGIN_STATUS_FILE": runDir + "/status.json",
		"PLUGIN_HEARTBEAT":   "/root/.colab-studio/heartbeat",
	}
	secretValues := make([]string, 0)

	for k, v := range validated {
		envKey := "PLUGIN_INPUT_" + strings.ReplaceAll(strings.ToUpper(k), "-", "_")
		if bv, isBool := v.(bool); isBool {
			if bv {
				envVars[envKey] = "1"
			} else {
				envVars[envKey] = "0"
			}
		} else {
			envVars[envKey] = fmt.Sprint(v)
		}
		if secretIDs[k] {
			secretValues = append(secretValues, fmt.Sprint(v))
		} else {
			nonSecretInputs[k] = v
		}
	}

	for _, need := range manifest.Needs {
		if need == "hf_token" {
			if tok := b.GetOptionalSecret("hf_token"); tok != "" {
				envVars["PLUGIN_HF_TOKEN"] = tok
				secretValues = append(secretValues, tok)
			}
		}
	}

	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	firstStage := "detect"
	if len(manifest.Stages) > 0 {
		firstStage = manifest.Stages[0].ID
	}

	meta := map[string]any{
		"runId":              runID,
		"pluginId":           manifest.ID,
		"pluginName":         manifest.Name,
		"sessionName":        sessionName,
		"accountId":          sess.AccountID,
		"inputs":             nonSecretInputs,
		"endpoints":          endpoints,
		"startedAt":          nowISO,
		"autoCreatedSession": autoCreatedSession,
	}

	runObj := &types.PluginRun{
		RunID:              runID,
		PluginID:           manifest.ID,
		PluginName:         manifest.Name,
		SessionName:        sessionName,
		AccountID:          sess.AccountID,
		State:              "starting",
		Stage:              firstStage,
		Progress:           nil,
		Message:            "正在向 Colab VM 下发运行脚本...",
		Outputs:            make(map[string]any),
		Logs:               make([]string, 0),
		Inputs:             nonSecretInputs,
		Endpoints:          endpoints,
		StartedAt:          nowISO,
		UpdatedAt:          nowISO,
		AutoCreatedSession: autoCreatedSession,
	}

	b.mu.Lock()
	b.runSecrets[runID] = secretValues
	b.runs[runID] = runObj
	b.runLogOffsets[runID] = 0
	b.mu.Unlock()
	b.emitState()

	metaJSONBytes, _ := json.Marshal(meta)
	doubleEncodedMeta, _ := json.Marshal(string(metaJSONBytes))
	runDirLit, _ := json.Marshal(runDir)
	scriptBaseLit, _ := json.Marshal(path.Base(manifest.Run.Script))
	scriptB64Lit, _ := json.Marshal(scriptB64)

	launcherCode := strings.TrimSpace(fmt.Sprintf(`
import base64, json, os, subprocess, sys
run_dir = %s
os.makedirs(run_dir, exist_ok=True)
script_path = os.path.join(run_dir, %s)
with open(script_path, "wb") as fh:
    fh.write(base64.b64decode(%s))
env = dict(os.environ)
wd_path = "/root/.colab-studio/watchdog/watchdog.json"
if os.path.exists(wd_path):
    with open(wd_path) as fh:
        cfg = json.load(fh)
    cfg["comfy_port"] = int(env.get("PLUGIN_INPUT_PORT", 8188)) if env.get("PLUGIN_ID") == "comfyui" else None
    with open(wd_path + ".tmp", "w") as fh:
        json.dump(cfg, fh)
    os.replace(wd_path + ".tmp", wd_path)
    with open("/root/.colab-studio/heartbeat", "a") as fh:
        os.utime(fh.name, None)
cmd = [sys.executable, "-u", script_path] if script_path.endswith(".py") else ["bash", script_path]
p = subprocess.Popen(
    cmd,
    cwd=run_dir,
    env=env,
    stdout=open(os.path.join(run_dir, "run.log"), "w"),
    stderr=subprocess.STDOUT,
    stdin=subprocess.DEVNULL,
    start_new_session=True,
)
meta = json.loads(%s)
meta["pid"] = p.pid
with open(os.path.join(run_dir, "meta.json"), "w") as fh:
    json.dump(meta, fh)
for k in list(os.environ.keys()):
    if k.startswith("PLUGIN_"):
        os.environ.pop(k, None)
print(%q + json.dumps({"pid": p.pid}))
`, string(runDirLit), string(scriptBaseLit), string(scriptB64Lit), string(doubleEncodedMeta), markerJSON))

	cfgPath := b.sessionConfigFor(sess.AccountID)
	launched, launchErr := b.cli.ExecPython(sessionName, launcherCode, cfgPath, oauthPath, envVars, 30)
	var proc struct {
		PID int `json:"pid"`
	}
	line, ok := firstMarkerLine(launched.Stdout)
	if launchErr == nil && (!ok || json.Unmarshal([]byte(line), &proc) != nil || proc.PID <= 1) {
		launchErr = errors.New("无法确认部署进程已启动")
	}

	if len(secretValues) > 0 {
		secBytes, _ := json.Marshal(secretValues)
		var redRes struct {
			OK bool `json:"ok"`
		}
		if err := b.cli.RunAccountHelper("history-redact", []string{sessionName}, string(secBytes), &redRes); err != nil || !redRes.OK {
			b.mu.Lock()
			runObj.Logs = append(runObj.Logs, "[warn] 未能脱敏本地 Colab CLI 历史记录文件（不影响部署）")
			b.mu.Unlock()
		}
	}

	if launchErr != nil {
		b.mu.Lock()
		b.finishRunLocked(runObj, "failed", redactText(launchErr.Error(), secretValues))
		b.mu.Unlock()
		b.deploymentFinished(runID, false)
		b.emitState()
		return b.snapshotRun(runID), nil
	}
	autoForward := defAutoForward
	if req.AutoForwardLocal != nil {
		autoForward = *req.AutoForwardLocal
	}
	b.startRunPolling(runID, autoForward)
	return b.snapshotRun(runID), nil
}

func (b *RealBackend) snapshotRun(runID string) types.PluginRun {
	b.mu.RLock()
	defer b.mu.RUnlock()
	snap := b.buildSnapshotLocked()
	for _, r := range snap.Runs {
		if r.RunID == runID {
			return r
		}
	}
	return types.PluginRun{}
}

func (b *RealBackend) startRunPolling(runID string, autoForwardLocal bool) {
	ctx, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	if b.runPollCancels[runID] != nil || b.disposed {
		b.mu.Unlock()
		cancel()
		return
	}
	b.runPollCancels[runID] = cancel
	b.mu.Unlock()

	pollOnce := func() (done bool) {
		b.lifecycleMu.Lock()
		defer b.lifecycleMu.Unlock()
		if ctx.Err() != nil {
			return true
		}
		b.mu.RLock()
		run, exists := b.runs[runID]
		if !exists || b.disposed || (run.State != "starting" && run.State != "running") {
			b.mu.RUnlock()
			return true
		}
		if b.activeAccountID == nil || *b.activeAccountID != run.AccountID {
			b.mu.RUnlock()
			return false
		}
		sessName := run.SessionName
		offset := b.runLogOffsets[runID]
		secrets := append([]string(nil), b.runSecrets[runID]...)
		b.mu.RUnlock()

		runDirLit, _ := json.Marshal("/root/.colab-studio/runs/" + runID)
		code := strings.TrimSpace(fmt.Sprintf(`
import json, os
run_dir = %s
st, meta, log_chunk, new_off, alive = None, None, "", %d, False
try:
    st = json.load(open(os.path.join(run_dir, "status.json")))
except Exception:
    pass
try:
    meta = json.load(open(os.path.join(run_dir, "meta.json")))
    pid = meta.get("pid")
    if pid:
        os.kill(int(pid), 0)
        with open(f"/proc/{int(pid)}/stat") as fh:
            alive = fh.read().rsplit(")", 1)[1].split()[0] not in ("Z", "X")
except Exception:
    pass
lp = os.path.join(run_dir, "run.log")
if os.path.exists(lp):
    with open(lp, "rb") as fh:
        fh.seek(%d)
        data = fh.read(65536)
        new_off = fh.tell()
        log_chunk = data.decode("utf-8", "replace")
print(%q + json.dumps({"status": st, "alive": alive, "log": log_chunk, "offset": new_off}))
`, string(runDirLit), offset, offset, markerJSON))

		res, err := b.ExecuteCodeOnSession(sessName, code, 20)
		if ctx.Err() != nil {
			return true
		}
		if err != nil {
			var cliErr *cli.ColabCliError
			if errors.As(err, &cliErr) && cliErr.Kind == cli.ErrSessionGone {
				b.mu.Lock()
				if r, ok := b.runs[runID]; ok {
					b.finishRunLocked(r, "failed", "运行时已离线，请手动重新部署")
				}
				b.mu.Unlock()
				b.deploymentFinished(runID, false)
				b.emitState()
				return true
			}
			return false
		}

		line, ok := firstMarkerLine(res.Stdout)
		if !ok {
			return false
		}
		var payload struct {
			Status *struct {
				State    string         `json:"state"`
				Stage    string         `json:"stage"`
				Message  string         `json:"message"`
				Progress *float64       `json:"progress"`
				Outputs  map[string]any `json:"outputs"`
			} `json:"status"`
			Alive  bool   `json:"alive"`
			Log    string `json:"log"`
			Offset int64  `json:"offset"`
		}
		if json.Unmarshal([]byte(line), &payload) != nil {
			return false
		}

		needReadyTunnels := false
		var epsSnapshot []types.RunEndpointInfo

		b.mu.Lock()
		r, ok := b.runs[runID]
		if !ok {
			b.mu.Unlock()
			return true
		}
		if payload.Log != "" {
			b.runLogOffsets[runID] = payload.Offset
			cleanLog := redactText(payload.Log, secrets)
			for _, ln := range strings.Split(strings.ReplaceAll(cleanLog, "\r\n", "\n"), "\n") {
				if ln != "" {
					r.Logs = append(r.Logs, ln)
				}
			}
			if len(r.Logs) > 400 {
				r.Logs = r.Logs[len(r.Logs)-400:]
			}
		}

		if payload.Status != nil {
			st := payload.Status
			if st.Stage != "" {
				r.Stage = st.Stage
			}
			if st.Progress != nil {
				p := *st.Progress
				r.Progress = &p
			}
			if st.Message != "" {
				r.Message = redactText(st.Message, secrets)
			}
			if st.Outputs != nil {
				r.Outputs = st.Outputs
			}

			if st.State == "ready" && payload.Alive {
				r.State = "ready"
				needReadyTunnels = true
				epsSnapshot = append([]types.RunEndpointInfo(nil), r.Endpoints...)
				done = true
			} else if st.State == "failed" || !payload.Alive {
				r.State = "failed"
				done = true
			} else {
				r.State = "running"
			}
		} else if !payload.Alive {
			r.State = "failed"
			r.Message = "工作进程在写入就绪状态前已退出"
			done = true
		}
		r.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		if done {
			delete(b.runSecrets, runID)
			delete(b.runLogOffsets, runID)
		}
		b.mu.Unlock()

		if done {
			b.deploymentFinished(runID, needReadyTunnels)
		}
		if needReadyTunnels {
			if autoForwardLocal {
				seenPorts := make(map[int]bool)
				for _, ep := range epsSnapshot {
					if !seenPorts[ep.VMPort] {
						seenPorts[ep.VMPort] = true
						_, _ = b.OpenLocalTunnel(sessName, ep.VMPort, 0)
					}
				}
			}

			b.mu.Lock()
			b.syncEndpointTunnelURLsLocked()
			b.mu.Unlock()
		}

		b.emitState()
		return done
	}

	go func() {
		defer func() {
			b.mu.Lock()
			delete(b.runPollCancels, runID)
			b.mu.Unlock()
			cancel()
		}()
		if pollOnce() {
			return
		}
		ticker := time.NewTicker(6 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if pollOnce() {
					return
				}
			}
		}
	}()
}

func (b *RealBackend) CancelRun(runID string) (types.AppStateSnapshot, error) {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	run := b.snapshotRun(runID)
	if run.RunID == "" {
		return b.GetStateSnapshot(), fmt.Errorf("未找到部署任务 %s", runID)
	}
	if !liveRun(run.State) {
		return b.GetStateSnapshot(), nil
	}
	if run.AutoCreatedSession && run.State != "ready" {
		for _, s := range b.GetStateSnapshot().Sessions {
			if s.AccountID == run.AccountID && s.Name == run.SessionName && s.ManagedByApp {
				err := b.releaseRuntime(s.AccountID, s.Endpoint, "取消部署")
				return b.GetStateSnapshot(), err
			}
		}
	}
	err := b.stopModel(run)
	return b.GetStateSnapshot(), err
}

func (b *RealBackend) ReattachSessions(targetSession string) types.AppStateSnapshot {
	b.lifecycleMu.Lock()
	defer b.lifecycleMu.Unlock()
	return b.reattachSessions(targetSession)
}

func (b *RealBackend) reattachSessions(targetSession string) types.AppStateSnapshot {
	b.mu.RLock()
	autoForward := b.settings.AutoForwardPorts
	candidates := make([]types.SessionInfo, 0)
	for _, s := range b.sessions {
		if !s.IsOrphan && b.activeAccountID != nil && s.AccountID == *b.activeAccountID {
			if rec := b.runtimes[runtimeKey(s.AccountID, s.Endpoint)]; rec != nil && rec.StopReason != "" {
				continue
			}
			if targetSession == "" || s.Name == targetSession {
				candidates = append(candidates, s)
			}
		}
	}
	b.mu.RUnlock()

	discoverCode := strings.TrimSpace(fmt.Sprintf(`
import glob, json, os
res = {"watchdog": None, "winddown": False, "runs": [], "public_tunnels": [], "gpu": None, "vram_total": 0, "vram_used": 0}
try:
    import subprocess
    out = subprocess.run(["nvidia-smi", "--query-gpu=name,memory.total,memory.used", "--format=csv,noheader,nounits"], capture_output=True, text=True, check=True).stdout.strip().splitlines()[0]
    p = [x.strip() for x in out.split(",")[:3]]
    res["gpu"], res["vram_total"], res["vram_used"] = p[0], int(float(p[1])), int(float(p[2]))
except Exception:
    pass
wd = "/root/.colab-studio/watchdog/watchdog.json"
if os.path.exists(wd):
    try:
        res["watchdog"] = json.load(open(wd))
    except Exception:
        pass
res["winddown"] = os.path.exists("/root/.colab-studio/watchdog/winddown")
for mp in sorted(glob.glob("/root/.colab-studio/runs/*/meta.json")):
    rdir = os.path.dirname(mp)
    try:
        meta = json.load(open(mp))
        if meta.get("stopped"):
            continue
    except Exception:
        continue
    st = None
    try:
        st = json.load(open(os.path.join(rdir, "status.json")))
    except Exception:
        pass
    alive = False
    pid = meta.get("pid")
    if pid:
        try:
            os.kill(int(pid), 0)
            with open(f"/proc/{int(pid)}/stat") as fh:
                alive = fh.read().rsplit(")", 1)[1].split()[0] not in ("Z", "X")
        except Exception:
            pass
    tail = []
    lp = os.path.join(rdir, "run.log")
    if os.path.exists(lp):
        try:
            tail = open(lp, errors="replace").read().splitlines()[-80:]
        except Exception:
            pass
    res["runs"].append({"meta": meta, "status": st, "alive": alive, "tail": tail})
for tp in sorted(glob.glob("/root/.colab-studio/public-tunnels/*.json")):
    try:
        t = json.load(open(tp))
        alive = False
        if t.get("pid"):
            try:
                os.kill(int(t["pid"]), 0)
                alive = True
            except Exception:
                pass
        if alive and t.get("url"):
            res["public_tunnels"].append(t)
    except Exception:
        pass
print(%q + json.dumps(res))
`, markerJSON))

	for _, sess := range candidates {
		out, err := b.ExecuteCodeOnSession(sess.Name, discoverCode, 20)
		if err != nil {
			continue
		}
		line, ok := firstMarkerLine(out.Stdout)
		if !ok {
			continue
		}
		var info struct {
			Watchdog *struct {
				DeadlineEpoch *float64 `json:"deadline_epoch"`
				IdleTimeoutS  *float64 `json:"idle_timeout_s"`
				GraceS        *int64   `json:"grace_s"`
				Started       *float64 `json:"started"`
				Cancelled     bool     `json:"cancelled"`
			} `json:"watchdog"`
			Winddown  bool    `json:"winddown"`
			GPU       *string `json:"gpu"`
			VramTotal int     `json:"vram_total"`
			VramUsed  int     `json:"vram_used"`
			Runs      []struct {
				Meta struct {
					RunID              string                  `json:"runId"`
					PluginID           string                  `json:"pluginId"`
					PluginName         types.LocalizedText     `json:"pluginName"`
					Inputs             map[string]any          `json:"inputs"`
					Endpoints          []types.RunEndpointInfo `json:"endpoints"`
					StartedAt          string                  `json:"startedAt"`
					AutoCreatedSession bool                    `json:"autoCreatedSession"`
				} `json:"meta"`
				Status *struct {
					State    string         `json:"state"`
					Stage    string         `json:"stage"`
					Message  string         `json:"message"`
					Progress *float64       `json:"progress"`
					Outputs  map[string]any `json:"outputs"`
				} `json:"status"`
				Alive bool     `json:"alive"`
				Tail  []string `json:"tail"`
			} `json:"runs"`
			PublicTunnels []struct {
				VMPort    int    `json:"vm_port"`
				PID       int    `json:"pid"`
				URL       string `json:"url"`
				CreatedAt string `json:"created_at"`
			} `json:"public_tunnels"`
		}
		if json.Unmarshal([]byte(line), &info) != nil {
			continue
		}

		rec := b.runtimes[runtimeKey(sess.AccountID, sess.Endpoint)]
		if rec != nil {
			rec.discovered = true
			if rec.DeployingRun != "" {
				found := false
				for _, remote := range info.Runs {
					if remote.Meta.RunID == rec.DeployingRun {
						found = true
						break
					}
				}
				if !found {
					b.deploymentFinished(rec.DeployingRun, false)
					continue
				}
			}
		}
		var runningToPoll []string
		completed := make(map[string]bool)
		var readyTunnelPorts []int

		b.mu.Lock()
		for i := range b.sessions {
			if b.sessions[i].AccountID == sess.AccountID && b.sessions[i].Endpoint == sess.Endpoint {
				if info.GPU != nil && *info.GPU != "" {
					b.sessions[i].GpuName = *info.GPU
				}
				if info.VramTotal > 0 {
					b.sessions[i].VramTotalMib = info.VramTotal
				}
				if info.VramUsed > 0 {
					b.sessions[i].VramUsedMib = info.VramUsed
				}
				if info.Watchdog != nil {
					var dlPtr, idlePtr *int64
					if info.Watchdog.DeadlineEpoch != nil {
						v := int64(*info.Watchdog.DeadlineEpoch)
						dlPtr = &v
					}
					if info.Watchdog.IdleTimeoutS != nil {
						v := int64(*info.Watchdog.IdleTimeoutS)
						idlePtr = &v
					}
					grace := int64(300)
					if info.Watchdog.GraceS != nil {
						grace = *info.Watchdog.GraceS
					}
					started := time.Now().Unix()
					if info.Watchdog.Started != nil {
						started = int64(*info.Watchdog.Started)
					}
					b.sessions[i].Watchdog = &types.WatchdogState{
						DeadlineEpoch:  dlPtr,
						IdleTimeoutS:   idlePtr,
						GraceS:         grace,
						StartedEpoch:   started,
						Cancelled:      info.Watchdog.Cancelled,
						WinddownActive: info.Winddown,
					}
				}
			}
		}

		for _, pt := range info.PublicTunnels {
			createdAt := pt.CreatedAt
			if createdAt == "" {
				createdAt = time.Now().UTC().Format(time.RFC3339Nano)
			}
			key := fmt.Sprintf("%s:%d", sess.Name, pt.VMPort)
			b.publicTunnels[key] = types.PublicTunnel{
				ID:          fmt.Sprintf("pub-%s-%d", sess.Name, pt.VMPort),
				SessionName: sess.Name,
				AccountID:   sess.AccountID,
				VMPort:      pt.VMPort,
				URL:         pt.URL,
				PID:         pt.PID,
				Status:      "connected",
				CreatedAt:   createdAt,
			}
		}

		for _, r := range info.Runs {
			runID := r.Meta.RunID
			if runID == "" || path.Base(runID) != runID || runID == ".." {
				continue
			}
			var resolvedState string
			statusState := ""
			if r.Status != nil {
				statusState = r.Status.State
			}
			switch statusState {
			case "ready":
				if r.Alive {
					resolvedState = "ready"
				} else {
					resolvedState = "failed"
				}
			case "failed":
				resolvedState = "failed"
			default:
				if r.Alive {
					resolvedState = "running"
				} else {
					resolvedState = "failed"
				}
			}

			if rec != nil && rec.CurrentRun == "" && liveRun(resolvedState) {
				rec.CurrentRun = runID
			}
			restored, exists := b.runs[runID]
			if exists && (!liveRun(restored.State) || b.runPollCancels[runID] != nil || restored.AccountID != sess.AccountID || restored.SessionName != sess.Name) {
				continue
			}
			if resolvedState != "running" {
				completed[runID] = resolvedState == "ready"
			}
			if !exists {
				pName := r.Meta.PluginName
				if pName == nil {
					pName = types.LocalizedText{"en": r.Meta.PluginID}
				}
				stage := "detect"
				var progress *float64
				var msg string
				outputs := make(map[string]any)
				if r.Status != nil {
					if r.Status.Stage != "" {
						stage = r.Status.Stage
					}
					progress = r.Status.Progress
					msg = r.Status.Message
					if r.Status.Outputs != nil {
						outputs = r.Status.Outputs
					}
				}
				if resolvedState == "failed" && statusState != "failed" {
					msg = "模型进程已退出，请手动重新部署"
				} else if msg == "" {
					msg = "已从 VM 自动恢复接管"
				}
				tail := r.Tail
				if tail == nil {
					tail = make([]string, 0)
				}
				inps := r.Meta.Inputs
				if inps == nil {
					inps = make(map[string]any)
				}
				eps := r.Meta.Endpoints
				if eps == nil {
					eps = make([]types.RunEndpointInfo, 0)
				}
				startedAt := r.Meta.StartedAt
				if startedAt == "" {
					startedAt = time.Now().UTC().Format(time.RFC3339Nano)
				}
				restored = &types.PluginRun{
					RunID:              runID,
					PluginID:           r.Meta.PluginID,
					PluginName:         pName,
					SessionName:        sess.Name,
					AccountID:          sess.AccountID,
					State:              resolvedState,
					Stage:              stage,
					Progress:           progress,
					Message:            msg,
					Outputs:            outputs,
					Logs:               tail,
					Inputs:             inps,
					Endpoints:          eps,
					StartedAt:          startedAt,
					UpdatedAt:          time.Now().UTC().Format(time.RFC3339Nano),
					Reattached:         true,
					AutoCreatedSession: r.Meta.AutoCreatedSession,
				}
				b.runs[runID] = restored
			} else {
				if resolvedState == "failed" {
					b.finishRunLocked(restored, "failed", "模型进程已退出，请手动重新部署")
				} else {
					restored.State = resolvedState
				}
				if len(r.Tail) > 0 && len(restored.Logs) == 0 {
					restored.Logs = append([]string(nil), r.Tail...)
				}
				restored.Reattached = true
			}

			if resolvedState == "running" {
				runningToPoll = append(runningToPoll, runID)
			} else if resolvedState == "ready" && autoForward {
				for _, ep := range restored.Endpoints {
					readyTunnelPorts = append(readyTunnelPorts, ep.VMPort)
				}
			}
		}
		b.mu.Unlock()

		for rid, ready := range completed {
			b.deploymentFinished(rid, ready)
		}
		for _, rid := range runningToPoll {
			b.startRunPolling(rid, autoForward)
		}
		seenPorts := make(map[int]bool)
		for _, p := range readyTunnelPorts {
			if !seenPorts[p] {
				seenPorts[p] = true
				_, _ = b.OpenLocalTunnel(sess.Name, p, 0)
			}
		}
	}

	b.mu.Lock()
	b.syncEndpointTunnelURLsLocked()
	b.evaluateCostGuardsLocked()
	snap := b.buildSnapshotLocked()
	b.mu.Unlock()
	b.emitState()
	return snap
}

func (b *RealBackend) ProxyRunRequest(w http.ResponseWriter, r *http.Request, runID string, subPath string) {
	b.mu.RLock()
	run, exists := b.runs[runID]
	exists = exists && run.State == "ready" && b.activeAccountID != nil && *b.activeAccountID == run.AccountID
	var ep *types.RunEndpointInfo
	if exists {
		for i := range run.Endpoints {
			if run.Endpoints[i].Kind == "openai" {
				cp := run.Endpoints[i]
				ep = &cp
				break
			}
		}
		if ep == nil && len(run.Endpoints) > 0 {
			cp := run.Endpoints[0]
			ep = &cp
		}
	}
	var sessionName string
	if exists {
		sessionName = run.SessionName
	}
	var local *types.LocalTunnel
	if ep != nil {
		for _, entry := range b.localTunnels {
			entry.mu.Lock()
			inf := entry.info
			entry.mu.Unlock()
			if inf.AccountID == run.AccountID && inf.SessionName == sessionName && inf.VMPort == ep.VMPort && inf.Status == "connected" {
				cp := inf
				local = &cp
				break
			}
		}
	}
	b.mu.RUnlock()

	if !exists {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Run not found"})
		return
	}
	if ep == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Run has no endpoint"})
		return
	}
	b.SetBusy(sessionName, true)
	defer b.SetBusy(sessionName, false)
	if local == nil {
		opened, err := b.OpenLocalTunnel(sessionName, ep.VMPort, 0)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		local = &opened
	}
	if local.Status != "connected" {
		msg := local.Error
		if msg == "" {
			msg = "Local SSH tunnel unavailable"
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
		return
	}

	cleanSub := subPath
	if !strings.HasPrefix(cleanSub, "/") {
		cleanSub = "/" + cleanSub
	}
	targetURL := local.URL + cleanSub
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}

	var bodyReader io.Reader
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		bodyReader = r.Body
	}
	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bodyReader)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" {
			continue
		}
		for _, v := range vals {
			upReq.Header.Add(k, v)
		}
	}

	client := &http.Client{
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Do(upReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 8192)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

func (b *RealBackend) UpdateSettings(patchJSON []byte) (types.AppSettings, error) {
	b.mu.Lock()
	next, err := settings.SaveSettingsPatch(patchJSON, b.Host.DataDir)
	if err != nil {
		b.mu.Unlock()
		return types.AppSettings{}, err
	}
	b.settings = next
	b.Host.SetProxySetting(next.ProxyURL)
	b.evaluateCostGuardsLocked()
	b.mu.Unlock()
	b.emitState()
	return next, nil
}

func (b *RealBackend) InstallColabCli() (bool, []string) {
	return b.Host.InstallColabCli()
}

func (b *RealBackend) GenerateSshKey() (bool, string, string, error) {
	return b.Host.GenerateSshKey()
}

func (b *RealBackend) Dispose() {
	b.mu.Lock()
	if b.disposed {
		b.mu.Unlock()
		return
	}
	b.disposed = true
	close(b.done)
	for id, cancel := range b.runPollCancels {
		cancel()
		delete(b.runPollCancels, id)
	}
	var toKill []*tunnelEntry
	for id, entry := range b.localTunnels {
		toKill = append(toKill, entry)
		delete(b.localTunnels, id)
	}
	pending := b.pendingAdd
	b.pendingAdd = nil
	b.mu.Unlock()

	for _, e := range toKill {
		e.kill()
	}
	if pending != nil {
		pending.cancel()
	}
	b.Host.Dispose()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
