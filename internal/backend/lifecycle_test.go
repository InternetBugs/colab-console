package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/echohuhu/colab-studio/internal/cli"
	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/settings"
	"github.com/echohuhu/colab-studio/internal/types"
)

// No process execution, network, keyring or external CLI is used by these tests.
type simulatedColab struct {
	colabClient
	account       string
	balance, rate float64
	config        map[string]map[string]string
	assignments   []map[string]string
	events        []string
	fail          string
	allocating    chan struct{}
	allocate      func(name, path string) error
	probe         func() error
	launch        chan struct{}
	resume        chan struct{}
	count         int
	runID         string
}

func (f *simulatedColab) RunAccountHelper(op string, args []string, _ string, out any) error {
	response := map[string]any{"ok": true}
	switch op {
	case "status":
		response["matches"] = f.account
	case "assignments":
		response["accounts"] = []any{map[string]any{"id": f.account, "ok": f.fail != "assignments", "assignments": f.assignments}}
	case "usage":
		response["accounts"] = []any{map[string]any{"id": f.account, "ok": f.fail != "usage", "balance": f.balance, "rate": f.rate, "assignments": len(f.assignments)}}
	case "unassign":
		f.events = append(f.events, "release "+args[1])
		if f.fail == "release" {
			response["ok"] = false
			break
		}
		for i, a := range f.assignments {
			if a["endpoint"] == args[1] {
				f.assignments = append(f.assignments[:i], f.assignments[i+1:]...)
				break
			}
		}
		for k, v := range f.config {
			if v["endpoint"] == args[1] {
				delete(f.config, k)
			}
		}
	case "secret-has", "history-redact":
	default:
		return fmt.Errorf("unexpected helper %s", op)
	}
	raw, err := json.Marshal(response)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}
func (f *simulatedColab) QueryAPICapabilities([]string) ([]cli.APICapabilityRow, error) {
	return nil, nil
}
func (f *simulatedColab) ListSessions(path, _ string) ([]cli.ParsedCliSession, error) {
	return nil, settings.WriteJSONAtomic(path, f.config)
}
func (f *simulatedColab) NewSession(name string, acc types.Accelerator, _ bool, path, _ string) error {
	f.count++
	if f.allocate != nil {
		return f.allocate(name, path)
	}
	if f.fail == "allocation" {
		return cli.ClassifyCliFailure("", "[colab] Backend returned HTTP 503 while allocating "+string(acc)+".", 1)
	}
	ep := fmt.Sprintf("vm-%d", f.count)
	f.events = append(f.events, "new "+ep)
	f.config[name] = map[string]string{"name": name, "endpoint": ep}
	f.assignments = append(f.assignments, map[string]string{"endpoint": ep, "accelerator": string(acc)})
	if f.allocating != nil {
		close(f.allocating)
		<-f.resume
	}
	return settings.WriteJSONAtomic(path, f.config)
}
func (f *simulatedColab) StopSession(string, string, string) error {
	return errors.New("unexpected stop by name")
}
func (f *simulatedColab) ExecPython(name, code, _, _ string, env map[string]string, _ int) (host.CommandResult, error) {
	var body string
	switch {
	case strings.Contains(code, "vram_mib"):
		if f.fail == "probe" {
			return host.CommandResult{}, errors.New("probe")
		}
		if f.probe != nil {
			if err := f.probe(); err != nil {
				return host.CommandResult{}, err
			}
		}
		body = `{"gpu":"A100","vram_mib":40960}`
	case strings.Contains(code, "watchdog.py"):
		if f.fail == "watchdog" {
			return host.CommandResult{}, errors.New("watchdog")
		}
		body = `{"pid":1234}`
	case strings.Contains(code, "script_path"):
		f.events = append(f.events, "launch")
		if f.launch != nil {
			close(f.launch)
			<-f.resume
		}
		if f.fail == "launch" {
			return host.CommandResult{}, errors.New("launch")
		}
		f.runID = env["PLUGIN_RUN_ID"]
		body = `{"pid":42}`
	case strings.Contains(code, "log_chunk"):
		body = `{"status":{"state":"ready"},"alive":true}`
		if f.fail == "poll" {
			body = `{"status":{"state":"failed"},"alive":false}`
		} else if f.fail == "pending" {
			body = `{"status":{"state":"running","stage":"download","progress":0.5},"alive":true}`
		}
	case strings.Contains(code, "cannot verify model PID"):
		f.events = append(f.events, "stop")
		if f.fail == "stop" {
			return host.CommandResult{}, errors.New("stop")
		}
		body = `{"stopped":true}`
	case strings.Contains(code, "import glob"):
		body = `{"watchdog":{"started":1},"vram_total":40960,"runs":[]}`
		if f.runID != "" {
			body = fmt.Sprintf(`{"watchdog":{"started":1},"vram_total":40960,"runs":[{"meta":{"runId":%q},"status":{"state":"ready"},"alive":%t}]}`, f.runID, f.fail != "exit")
		}
	case strings.Contains(code, ".touch()"):
		return host.CommandResult{}, nil
	default:
		return host.CommandResult{}, fmt.Errorf("unexpected exec %s", name)
	}
	return host.CommandResult{Stdout: markerJSON + body}, nil
}

func simulator(t *testing.T, dir string, f *simulatedColab) *RealBackend {
	t.Helper()
	stored := settings.StoredAccountsFile{ActiveID: &f.account, Accounts: []settings.StoredAccountRecord{{ID: f.account}}}
	if err := settings.SaveStoredAccounts(stored, dir); err != nil {
		t.Fatal(err)
	}
	b := NewRealBackend(Options{Host: host.New(host.Options{DataDir: dir})})
	b.cli = f
	b.settings.AutoForwardPorts = false
	t.Cleanup(b.Dispose)
	return b
}

func newSimulation() *simulatedColab {
	return &simulatedColab{assignments: []map[string]string{}, account: "test", balance: 100, rate: 12, config: make(map[string]map[string]string)}
}

func TestLifecycleTunnelBinding(t *testing.T) {
	config := filepath.Join(t.TempDir(), "sessions.json")
	data := `{"a":{"endpoint":"old","extra":123},"b":{"endpoint":"other"}}`
	if err := os.WriteFile(config, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	session := types.SessionInfo{Name: "a", Endpoint: "old"}
	single, err := tunnelConfig(config, session)
	if err != nil {
		t.Fatal(err)
	}
	if configuredEndpoint(single, "a") != "old" || configuredEndpoint(single, "b") != "" {
		t.Fatal("wrong SSH session binding")
	}
	session.Endpoint = "replacement"
	if _, err := tunnelConfig(config, session); err == nil {
		t.Fatal("accepted stale session")
	}
}

func TestLifecycleInvalidInputsBeforeAllocation(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	for _, inputs := range []map[string]any{
		{"models_json": "null"},
		{"models_json": `[{"drive_source":"model.gguf"}]`, "loras_json": "bad"},
		{"models_json": `[{}]`},
		{"requirements_json": `[{"invalid":true}]`},
		{"custom_nodes_json": `[{"repo":"https://example.org","revision":"main"}]`},
		{"workflow_json": `[]`},
		{"drive_source": "model.gguf", "model_url": "https://example.org/file"},
	} {
		_, err := b.StartRun(types.RunStartRequest{PluginID: "comfyui", Inputs: inputs})
		if err == nil || len(f.events) > 0 {
			t.Fatalf("invalid inputs reached allocation: %v %v", err, f.events)
		}
	}
}

func waitForRun(t *testing.T, b *RealBackend, id, state string) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		b.lifecycleMu.Lock()
		r := b.snapshotRun(id)
		b.lifecycleMu.Unlock()
		if r.State == state {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("expected %s, got %+v", state, b.snapshotRun(id))
}
func TestLifecycleSwitch(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	request := types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}}
	run, err := b.StartRun(request)
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, run.RunID, "ready")
	b.SetBusy(run.SessionName, true)
	b.SetBusy(run.SessionName, true)
	b.SetBusy(run.SessionName, false)
	if _, err = b.StartRun(request); err == nil {
		t.Fatal("switched during active request")
	}
	b.SetBusy(run.SessionName, false)
	f.fail = "stop"
	if _, err = b.StartRun(request); err == nil {
		t.Fatal("launched after failed stop")
	}
	f.fail = ""
	second, err := b.StartRun(request)
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, second.RunID, "ready")
	if second.AutoCreatedSession || second.SessionName != run.SessionName || b.snapshotRun(run.RunID).State != "cancelled" {
		t.Fatalf("bad reuse %+v", second)
	}
	if got := strings.Join(f.events, ","); got != "new vm-1,launch,stop,stop,launch" {
		t.Fatal(got)
	}
	f.fail = "exit"
	b.SyncAll()
	if b.snapshotRun(second.RunID).State != "failed" || f.count != 1 {
		t.Fatal("lost process must stay offline")
	}
}

func TestLifecycleConcurrentDeployment(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	f.launch = make(chan struct{})
	f.resume = make(chan struct{})
	req := types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}}
	started := make(chan error, 1)
	go func() { _, err := b.StartRun(req); started <- err }()
	select {
	case <-f.launch:
	case err := <-started:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("launch timed out")
	}
	_, err := b.StartRun(req)
	close(f.resume)
	if !errors.Is(err, errDeploying) {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, f.runID, "ready")
}

func TestRetryAfterAllocationFailure(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	gpu := types.AcceleratorL4
	req := types.RunStartRequest{
		PluginID:  "llama-cpp",
		Provision: &types.ProvisionPatch{Accelerator: &gpu},
		Inputs:    map[string]any{"repo": "test/model"},
	}
	f.fail = "allocation"
	_, err := b.StartRun(req)
	var failure *cli.ColabCliError
	if !errors.As(err, &failure) || failure.Kind != cli.ErrAllocationRefused {
		t.Fatalf("expected allocation failure, got %v", err)
	}
	snapshot := b.GetStateSnapshot()
	if len(snapshot.Sessions) != 0 || len(snapshot.Runs) != 1 || snapshot.Runs[0].State != "failed" {
		t.Fatalf("unexpected state after failed allocation: %+v", snapshot.Runs)
	}
	message := snapshot.Runs[0].Message
	if !strings.Contains(message, "L4") || !strings.Contains(message, "HTTP 503") || !strings.Contains(message, "当前没有运行实例") {
		t.Fatalf("unexpected allocation message: %s", message)
	}
	f.fail = ""
	run, err := b.StartRun(req)
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, run.RunID, "ready")
}

func TestAllocationTimeout(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		message  string
	}{
		{"empty", "当前没有运行实例"},
		{"unknown", "自动同步失败"},
		{"unbound", "请在「运行实例」中确认"},
		{"bound", ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			f := newSimulation()
			b := simulator(t, t.TempDir(), f)
			f.allocate = func(name, path string) error {
				switch tc.scenario {
				case "unknown":
					f.fail = "assignments"
				case "bound", "unbound":
					f.assignments = append(f.assignments, map[string]string{"endpoint": "vm-1", "accelerator": "A100"})
					if tc.scenario == "bound" {
						f.config[name] = map[string]string{"name": name, "endpoint": "vm-1"}
						if err := settings.WriteJSONAtomic(path, f.config); err != nil {
							t.Fatal(err)
						}
					}
				}
				return &cli.ColabCliError{Kind: cli.ErrAllocationTimeout, Message: "分配超时"}
			}
			run, err := b.StartRun(types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}})
			if f.count != 1 {
				t.Fatalf("made %d allocation requests", f.count)
			}
			if tc.scenario == "bound" {
				if err != nil {
					t.Fatal(err)
				}
				waitForRun(t, b, run.RunID, "ready")
				sessions := b.GetStateSnapshot().Sessions
				if len(sessions) != 1 || sessions[0].Endpoint != "vm-1" || !sessions[0].ManagedByApp || strings.Join(f.events, ",") != "launch" {
					t.Fatalf("sessions=%+v events=%v", sessions, f.events)
				}
				return
			}
			snap := b.GetStateSnapshot()
			if err == nil || len(snap.Runs) != 1 || snap.Runs[0].State != "failed" || !strings.Contains(snap.Runs[0].Message, tc.message) {
				t.Fatalf("err=%v tasks=%+v", err, snap.Runs)
			}
			if len(f.events) != 0 || len(b.runtimes) != 0 {
				t.Fatalf("acted on an unverified instance: %v", f.events)
			}
			if tc.scenario == "unbound" && (len(snap.Sessions) != 1 || !snap.Sessions[0].IsOrphan || len(snap.CostGuardAlerts) == 0) {
				t.Fatalf("missing unbound assignment or alert: %+v", snap.Sessions)
			}
		})
	}
}

func TestHardwareProbeConnectionLoss(t *testing.T) {
	const trace = "runtime.py:305\nRuntimeError: Connection was lost.\n\n[colab-studio] command timed out after 1m0s"
	for _, tc := range []struct {
		scenario string
		probes   int
		state    string
		events   string
	}{
		{"reconnect", 2, "ready", "new vm-1,launch"},
		{"disconnected", 2, "failed", "new vm-1,release vm-1"},
		{"cancel", 1, "cancelled", "new vm-1,release vm-1"},
		{"rebound", 1, "failed", "new vm-1,release vm-1"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			f := newSimulation()
			b := simulator(t, t.TempDir(), f)
			probes := 0
			f.probe = func() error {
				probes++
				switch tc.scenario {
				case "reconnect":
					if probes == 2 {
						return nil
					}
				case "cancel":
					if _, err := b.CancelDeployment(b.GetStateSnapshot().Runs[0].RunID); err != nil {
						t.Fatal(err)
					}
				case "rebound":
					for _, session := range f.config {
						session["endpoint"] = "foreign"
					}
					if err := settings.WriteJSONAtomic(b.sessionConfigFor(f.account), f.config); err != nil {
						t.Fatal(err)
					}
				}
				return cli.ClassifyCliFailure("", trace, 124)
			}
			run, err := b.StartRun(types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}})
			if (err != nil) != (tc.state == "failed") {
				t.Fatalf("expected %s, got error %v", tc.state, err)
			}
			if tc.state == "ready" {
				waitForRun(t, b, run.RunID, "ready")
			} else if len(f.assignments) != 0 {
				t.Fatal("allocated instance was not released")
			}
			task := b.GetStateSnapshot().Runs[0]
			if task.State != tc.state || probes != tc.probes || strings.Join(f.events, ",") != tc.events {
				t.Fatalf("state=%s probes=%d events=%v", task.State, probes, f.events)
			}
			if tc.scenario == "disconnected" && (!strings.Contains(task.Message, "连接中断") || strings.Contains(task.Message, "RuntimeError")) {
				t.Fatalf("unexpected failure message: %s", task.Message)
			}
		})
	}
}

func TestCancelDeploymentDuringAllocation(t *testing.T) {
	f := newSimulation()
	f.allocating = make(chan struct{})
	f.resume = make(chan struct{})
	b := simulator(t, t.TempDir(), f)
	req := types.RunStartRequest{
		PluginID:     "llama-cpp",
		TemplateName: "Test Model",
		Inputs:       map[string]any{"repo": "test/model", "api_key": "private-key"},
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.StartRun(req)
		done <- err
	}()
	select {
	case <-f.allocating:
	case err := <-done:
		t.Fatalf("deployment ended before allocation: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("allocation timed out")
	}
	runs := b.GetStateSnapshot().Runs
	if len(runs) != 1 || runs[0].State != "preparing" || runs[0].TemplateName != req.TemplateName ||
		runs[0].Inputs["repo"] != "test/model" || runs[0].Inputs["api_key"] != nil {
		close(f.resume)
		t.Fatal("expected a visible deployment with only public inputs")
	}
	id := runs[0].RunID
	cancelled := make(chan error, 1)
	go func() {
		_, err := b.CancelDeployment(id)
		cancelled <- err
	}()
	select {
	case err := <-cancelled:
		if err != nil || b.snapshotRun(id).State != "cancelling" {
			t.Errorf("cancel: %v, state: %s", err, b.snapshotRun(id).State)
		}
	case <-time.After(3 * time.Second):
		t.Error("cancel blocked on allocation")
	}
	close(f.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if b.snapshotRun(id).State != "cancelled" || len(f.assignments) != 0 || strings.Join(f.events, ",") != "new vm-1,release vm-1" {
		t.Fatalf("unexpected state %s, events %v", b.snapshotRun(id).State, f.events)
	}
}

func TestCancelDeploymentDuringDownload(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			f := newSimulation()
			f.fail = "pending"
			b := simulator(t, t.TempDir(), f)
			req := types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}}
			want := "new vm-1,launch,release vm-1"
			if reuse {
				s, err := b.ProvisionSession(types.ProvisionSpec{Accelerator: types.AcceleratorA100})
				if err != nil {
					t.Fatal(err)
				}
				req.SessionName = s.Name
				want = "new vm-1,launch,stop"
			}
			run, err := b.StartRun(req)
			if err != nil {
				t.Fatal(err)
			}
			waitForRun(t, b, run.RunID, "running")
			for range 2 {
				if _, err := b.CancelDeployment(run.RunID); err != nil {
					t.Fatal(err)
				}
			}
			if b.snapshotRun(run.RunID).State != "cancelled" || strings.Join(f.events, ",") != want {
				t.Fatalf("unexpected state %s, events %v", b.snapshotRun(run.RunID).State, f.events)
			}
		})
	}
}

func TestCancelDeploymentAfterReady(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	run, err := b.StartRun(types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}})
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, run.RunID, "ready")
	if _, err := b.CancelDeployment(run.RunID); err == nil || b.snapshotRun(run.RunID).State != "ready" {
		t.Fatal("a late cancellation must leave the ready model running")
	}
	if _, err := b.CancelRun(run.RunID); err != nil || b.snapshotRun(run.RunID).State != "cancelled" {
		t.Fatalf("explicit stop failed: %v", err)
	}
}

func TestLifecycleRollback(t *testing.T) {
	for _, failure := range []string{"probe", "watchdog", "launch", "poll"} {
		t.Run(failure, func(t *testing.T) {
			f := newSimulation()
			f.fail = failure
			f.config["external"] = map[string]string{"endpoint": "foreign"}
			f.assignments = []map[string]string{{"endpoint": "foreign", "accelerator": "A100"}}
			b := simulator(t, t.TempDir(), f)
			if err := settings.WriteJSONAtomic(b.sessionConfigFor(f.account), f.config); err != nil {
				t.Fatal(err)
			}
			run, err := b.StartRun(types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}})
			if err == nil {
				waitForRun(t, b, run.RunID, "failed")
			}
			if len(f.assignments) != 1 || f.assignments[0]["endpoint"] != "foreign" || f.count != 1 {
				t.Fatalf("unexpected VM state %+v", f)
			}
		})
	}
}

func TestLifecycleBudgetRetry(t *testing.T) {
	f := newSimulation()
	dir := t.TempDir()
	b := simulator(t, dir, f)
	if _, err := b.UpdateSettings([]byte(`{"trialBudgetCu":1,"autoForwardPorts":false}`)); err != nil {
		t.Fatal(err)
	}
	s, err := b.ProvisionSession(types.ProvisionSpec{Accelerator: types.AcceleratorA100})
	if err != nil {
		t.Fatal(err)
	}
	f.fail = "assignments"
	if snap := b.SyncAll(); len(snap.Sessions) != 1 || !snap.Sessions[0].ManagedByApp {
		t.Fatal("transient API error dropped ownership")
	}
	f.fail = "release"
	f.balance = 98.75
	snap := b.SyncAll()
	if len(snap.CostGuardAlerts) == 0 || len(snap.Sessions) != 1 || snap.Sessions[0].Endpoint != s.Endpoint {
		t.Fatalf("pending stop missing %+v", snap.CostGuardAlerts)
	}
	b.Dispose()
	f.fail = ""
	other := simulator(t, dir, f)
	if snap := other.SyncAll(); len(snap.Sessions) != 0 || f.count != 1 {
		t.Fatal("pending stop lost after restart")
	}
	if got := strings.Join(f.events, ","); got != "new vm-1,release vm-1,release vm-1" {
		t.Fatal(got)
	}
}

func TestLifecycleRateAndReminders(t *testing.T) {
	now := time.Now().UTC()
	rec := runtimeRecord{SampledAt: now.Add(-2 * time.Hour)}
	rec.sample(now, &types.UsageSummary{Rate: 10, Balance: 30})
	rec.sample(now, &types.UsageSummary{Rate: 10, Balance: 29})
	if rec.Spent != 20 {
		t.Fatal(rec.Spent)
	}
	deadline := now.Unix() - 1
	b := &RealBackend{settings: settings.DefaultSettings(), accounts: []types.AccountSummary{{Usage: &types.UsageSummary{Balance: 30}}}, sessions: []types.SessionInfo{{Watchdog: &types.WatchdogState{DeadlineEpoch: &deadline}, SpendEstimateCu: &rec.Spent}}}
	b.evaluateCostGuardsLocked()
	if len(b.costGuardAlerts) != 3 || b.settings.TrialBudgetCu != 10 || b.settings.DefaultIdleStopMinutes != 30 {
		t.Fatal(b.costGuardAlerts)
	}
}

func TestLifecycleReattachAndReplace(t *testing.T) {
	f := newSimulation()
	dir := t.TempDir()
	b := simulator(t, dir, f)
	req := types.RunStartRequest{PluginID: "llama-cpp", Inputs: map[string]any{"repo": "test/model"}}
	first, err := b.StartRun(req)
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, b, first.RunID, "ready")
	b.Dispose()
	other := simulator(t, dir, f)
	recovered := other.SyncAll()
	if len(recovered.Runs) != 1 || !recovered.Runs[0].Reattached || f.count != 1 {
		t.Fatal("restart did not reconnect")
	}
	acc := types.AcceleratorT4
	req.Provision = &types.ProvisionPatch{Accelerator: &acc}
	next, err := other.StartRun(req)
	if err != nil {
		t.Fatal(err)
	}
	waitForRun(t, other, next.RunID, "ready")
	if got := strings.Join(f.events, ","); got != "new vm-1,launch,stop,release vm-1,new vm-2,launch" {
		t.Fatal(got)
	}
	// A different endpoint using the same local name is an external runtime.
	f.config[next.SessionName]["endpoint"] = "foreign"
	f.assignments[0]["endpoint"] = "foreign"
	f.runID = ""
	if err := settings.WriteJSONAtomic(other.sessionConfigFor(f.account), f.config); err != nil {
		t.Fatal(err)
	}
	state := other.SyncAll()
	if len(state.Sessions) != 1 || state.Sessions[0].ManagedByApp || other.snapshotRun(next.RunID).State != "failed" {
		t.Fatal("ownership transferred to a new endpoint")
	}
}

func TestLifecycleBudgetRequiresBaseline(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	if _, err := b.UpdateSettings([]byte(`{"trialBudgetCu":-1}`)); err == nil {
		t.Fatal("negative budget accepted")
	}
	if _, err := b.UpdateSettings([]byte(`{"trialBudgetCu":1}`)); err != nil {
		t.Fatal(err)
	}
	f.fail = "usage"
	if _, err := b.ProvisionSession(types.ProvisionSpec{Accelerator: types.AcceleratorA100}); err == nil || f.count != 0 {
		t.Fatal("unmonitored trial allocation")
	}
}

func TestLifecycleInsufficientVRAM(t *testing.T) {
	f := newSimulation()
	b := simulator(t, t.TempDir(), f)
	f.fail = "release"
	_, err := b.ProvisionSession(types.ProvisionSpec{Accelerator: types.AcceleratorA100, MinVramMib: 70000, MaxAttempts: 3})
	if err == nil || f.count != 1 || len(b.GetStateSnapshot().CostGuardAlerts) == 0 {
		t.Fatal("allocated again after unconfirmed release")
	}
	f.fail = ""
	b.SyncAll()
	if len(f.assignments) != 0 {
		t.Fatal("failed release was not retried")
	}
}
