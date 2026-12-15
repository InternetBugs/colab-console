package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/types"
)

type ErrorKind string

const (
	ErrNotInstalled      ErrorKind = "NotInstalled"
	ErrAuthRequired      ErrorKind = "AuthRequired"
	ErrNotEntitled       ErrorKind = "NotEntitled"
	ErrAllocationRefused ErrorKind = "AllocationRefused"
	ErrAllocationTimeout ErrorKind = "AllocationTimeout"
	ErrSshBusy           ErrorKind = "SshBusy"
	ErrConnectionLost    ErrorKind = "ConnectionLost"
	ErrSessionGone       ErrorKind = "SessionGone"
	ErrOther             ErrorKind = "Other"
)

type ColabCliError struct {
	Kind    ErrorKind
	Message string
}

func (e *ColabCliError) Error() string { return e.Message }

const helperMarker = "__CST_RESULT__ "

var oauthPromptRe = regexp.MustCompile(`(?i)To authorize colab-cli`)
var sessionLineRe = regexp.MustCompile(`^\[([^\]]+)\]\s+(\S+)\s*\|\s*(.+)$`)

var (
	reNotEntitled  = regexp.MustCompile(`(?i)Backend rejected accelerator|not have quota|entitlement`)
	reAllocRef     = regexp.MustCompile(`(?i)Allocation refused|TooManyAssignments|412`)
	reAllocHTTP    = regexp.MustCompile(`(?i)Backend returned HTTP (502|503|504) while allocating(?: ([a-z0-9]+))?`)
	reAllocTimeout = regexp.MustCompile(`(?i)Allocation request for .+ timed out`)
	reSshBusy      = regexp.MustCompile(`(?i)429|Already-active SSH session`)
	reConnLost     = regexp.MustCompile(`(?m)^RuntimeError: Connection was lost\.\r?$`)
	reSessionGone  = regexp.MustCompile(`(?i)appears to be lost|Session .+ not found|404|401`)
)

type ParsedCliSession struct {
	Name        string
	Endpoint    string
	Accelerator types.Accelerator
	Shape       types.MachineShape
	Variant     string
	StatusText  string
	IsOrphan    bool
}

type HelperError struct {
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
	Field  string `json:"field,omitempty"`
	Status int    `json:"status,omitempty"`
}

func ParseSessionsOutput(stdout string) []ParsedCliSession {
	out := make([]ParsedCliSession, 0)
	for _, rawLine := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.Contains(line, "No active sessions found") || strings.Contains(line, "No active sessions.") {
			continue
		}
		m := sessionLineRe.FindStringSubmatch(line)
		if len(m) != 4 {
			continue
		}
		name, endpoint, rest := m[1], m[2], m[3]
		parts := make(map[string]string)
		for _, seg := range strings.Split(rest, "|") {
			if idx := strings.IndexByte(seg, ':'); idx > 0 {
				parts[strings.ToLower(strings.TrimSpace(seg[:idx]))] = strings.TrimSpace(seg[idx+1:])
			}
		}
		rawHw := strings.ToUpper(parts["hardware"])
		if rawHw == "" {
			rawHw = "CPU"
		}
		acc := types.Accelerator(rawHw)
		if rawHw == "CPU" {
			acc = types.AcceleratorNone
		}
		rawShape := strings.ToLower(parts["shape"])
		shape := types.ShapeStandard
		if strings.Contains(rawShape, "high") {
			shape = types.ShapeHighRAM
		}
		variant := strings.ToUpper(parts["variant"])
		if variant == "" {
			variant = "DEFAULT"
		}
		out = append(out, ParsedCliSession{
			Name:        name,
			Endpoint:    endpoint,
			Accelerator: acc,
			Shape:       shape,
			Variant:     variant,
			StatusText:  parts["status"],
			IsOrphan:    name == "?",
		})
	}
	return out
}

func ClassifyCliFailure(stdout string, stderr string, exitCode int) *ColabCliError {
	combined := stderr + "\n" + stdout
	if oauthPromptRe.MatchString(combined) || exitCode == 401 {
		return &ColabCliError{
			Kind:    ErrAuthRequired,
			Message: "Colab CLI 未登录或令牌失效，请在账号页完成登录/授权",
		}
	}
	if reConnLost.MatchString(stderr) {
		return &ColabCliError{
			Kind:    ErrConnectionLost,
			Message: "与 Colab 实例的连接中断，请稍后重试。",
		}
	}
	if match := reAllocHTTP.FindStringSubmatch(combined); match != nil {
		hardware := ""
		if match[2] != "" {
			hardware = " " + match[2] + " "
		}
		return &ColabCliError{
			Kind:    ErrAllocationRefused,
			Message: fmt.Sprintf("Colab 暂时无法分配%s实例（HTTP %s）", hardware, match[1]),
		}
	}
	if reNotEntitled.MatchString(combined) {
		return &ColabCliError{
			Kind:    ErrNotEntitled,
			Message: "当前 Google 账号暂无该 GPU/TPU 配额或订阅权限",
		}
	}
	if reAllocRef.MatchString(combined) {
		return &ColabCliError{
			Kind:    ErrAllocationRefused,
			Message: "Colab 拒绝分配，可能已达到并发上限或暂时没有空闲卡",
		}
	}
	if reSshBusy.MatchString(combined) {
		return &ColabCliError{
			Kind:    ErrSshBusy,
			Message: "该运行时的 SSH 连接数已占满（Colab 限制单实例仅 1 个并发 SSH 隧道）",
		}
	}
	if reSessionGone.MatchString(combined) {
		return &ColabCliError{
			Kind:    ErrSessionGone,
			Message: "目标 Colab 运行时已过期或被释放",
		}
	}
	msg := strings.TrimSpace(combined)
	if len(msg) > 400 {
		msg = msg[len(msg)-400:]
	}
	if msg == "" {
		msg = fmt.Sprintf("colab 退出码 %d", exitCode)
	}
	return &ColabCliError{Kind: ErrOther, Message: msg}
}

type Client struct {
	host    *host.HostToolchain
	driveMu sync.Mutex
	mounts  map[string]*driveMount
}

func NewClient(h *host.HostToolchain) *Client {
	return &Client{host: h, mounts: make(map[string]*driveMount)}
}

type RunColabOptions struct {
	Context         context.Context
	ConfigPath      string
	OAuthClientPath string
	Stdin           string
	Timeout         time.Duration
}

func colabArgs(args []string, opts RunColabOptions) []string {
	var fullArgs []string
	if opts.OAuthClientPath != "" {
		fullArgs = append(fullArgs, "-c", opts.OAuthClientPath)
	}
	if opts.ConfigPath != "" {
		fullArgs = append(fullArgs, "--config", opts.ConfigPath)
	}
	return append(fullArgs, args...)
}

func (c *Client) runColab(args []string, opts RunColabOptions) (host.CommandResult, error) {
	bin := c.host.ResolveColabBin()
	if bin == "" {
		return host.CommandResult{}, &ColabCliError{
			Kind:    ErrNotInstalled,
			Message: "未找到 colab CLI，请先点击安装 google-colab-cli",
		}
	}
	fullArgs := colabArgs(args, opts)

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	isExec := len(args) > 0 && args[0] == "exec"
	command := host.RunOptions{
		Context: opts.Context,
		Stdin:   opts.Stdin,
		Timeout: timeout,
		AbortOnStderr: func(stderr []byte) int {
			if oauthPromptRe.Match(stderr) {
				return 401
			}
			// A failed kernel startup can leave the CLI's socket thread running.
			// Require the CLI traceback before interrupting an active command.
			if isExec && bytes.Contains(stderr, []byte("_execute_streaming")) && reConnLost.Match(stderr) {
				return 1
			}
			return 0
		},
	}
	// The local Jupyter client waits only 10s for a cold kernel's WebSocket.
	// colab exec --timeout applies to messages after the connection opens.
	if isExec && os.Getenv("REQUEST_TIMEOUT") == "" {
		command.Env = map[string]string{"REQUEST_TIMEOUT": "30"}
	}
	res, err := c.host.RunCommand(bin, fullArgs, command)
	if err != nil {
		return host.CommandResult{}, err
	}
	if res.ExitCode != 0 {
		return res, ClassifyCliFailure(res.Stdout, res.Stderr, res.ExitCode)
	}
	return res, nil
}

func (c *Client) ListSessions(configPath string, oauthClientPath string) ([]ParsedCliSession, error) {
	res, err := c.runColab([]string{"sessions"}, RunColabOptions{
		ConfigPath:      configPath,
		OAuthClientPath: oauthClientPath,
	})
	if err != nil {
		return nil, err
	}
	return ParseSessionsOutput(res.Stdout), nil
}

// colab new can spend 4 × 120s on allocation requests and 10+20+40s
// backing off. Allow time for startup and the CLI's same-request checks too.
const AllocationTimeout = 10 * time.Minute

func (c *Client) NewSession(name string, acc types.Accelerator, highMem bool, configPath string, oauthClientPath string) error {
	args := []string{"new", "-s", name}
	if acc == types.AcceleratorV5E1 || acc == types.AcceleratorV6E1 {
		args = append(args, "--tpu", string(acc))
	} else if acc != types.AcceleratorNone && acc != "" {
		args = append(args, "--gpu", string(acc))
	}
	if highMem {
		args = append(args, "--high-mem")
	}
	res, err := c.runColab(args, RunColabOptions{
		ConfigPath:      configPath,
		OAuthClientPath: oauthClientPath,
		Timeout:         AllocationTimeout,
	})
	if res.ExitCode == 124 {
		return &ColabCliError{
			Kind:    ErrAllocationTimeout,
			Message: fmt.Sprintf("等待 Colab 分配实例超时（%d 分钟）", AllocationTimeout/time.Minute),
		}
	}
	if err != nil && reAllocTimeout.MatchString(res.Stderr) {
		return &ColabCliError{
			Kind:    ErrAllocationTimeout,
			Message: "Colab 分配请求超时",
		}
	}
	return err
}

func (c *Client) StopSession(name string, configPath string, oauthClientPath string) error {
	_, err := c.runColab([]string{"stop", "-s", name}, RunColabOptions{
		ConfigPath:      configPath,
		OAuthClientPath: oauthClientPath,
		Timeout:         45 * time.Second,
	})
	return err
}

func (c *Client) ExecPython(sessionName string, code string, configPath string, oauthClientPath string, env map[string]string, timeoutS int) (host.CommandResult, error) {
	return c.ExecPythonContext(context.Background(), sessionName, code, configPath, oauthClientPath, env, timeoutS)
}

func (c *Client) ExecPythonContext(ctx context.Context, sessionName string, code string, configPath string, oauthClientPath string, env map[string]string, timeoutS int) (host.CommandResult, error) {
	args := []string{"exec", "-s", sessionName}
	if timeoutS > 0 {
		args = append(args, "--timeout", strconv.Itoa(timeoutS))
	}
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--env", k+"="+env[k])
		}
	}
	t := timeoutS
	if t <= 0 {
		t = 60
	}
	return c.runColab(args, RunColabOptions{
		Context:         ctx,
		ConfigPath:      configPath,
		OAuthClientPath: oauthClientPath,
		Stdin:           code,
		Timeout:         time.Duration(t+30) * time.Second,
	})
}

func (c *Client) RunAccountHelper(op string, args []string, stdin string, out any) error {
	py := c.host.ResolveColabPython()
	if py == "" {
		return &ColabCliError{
			Kind:    ErrNotInstalled,
			Message: "无法定位 colab CLI 的 Python 解释器",
		}
	}
	helperPath, err := c.host.EnsureAccountHelperPath()
	if err != nil {
		return err
	}
	fullArgs := append([]string{helperPath, op}, args...)
	res, err := c.host.RunCommand(py, fullArgs, host.RunOptions{
		Stdin:   stdin,
		Timeout: 60 * time.Second,
	})
	if err != nil {
		return err
	}
	var markerLine string
	for _, line := range strings.Split(strings.ReplaceAll(res.Stdout, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, helperMarker) {
			markerLine = line[len(helperMarker):]
			break
		}
	}
	if markerLine == "" {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		return fmt.Errorf("account_helper(%s) 输出异常: %s", op, detail)
	}
	return json.Unmarshal([]byte(markerLine), out)
}

type APICapabilityRow struct {
	ID    string                          `json:"id"`
	OK    bool                            `json:"ok"`
	Tier  types.SubscriptionTier          `json:"tier,omitempty"`
	Specs []types.HardwareSpecEligibility `json:"specs,omitempty"`
	Error *HelperError                    `json:"error,omitempty"`
}

func (c *Client) QueryAPICapabilities(accountIDs []string) ([]APICapabilityRow, error) {
	if len(accountIDs) == 0 {
		return nil, nil
	}
	var resp struct {
		OK       bool               `json:"ok"`
		Accounts []APICapabilityRow `json:"accounts"`
	}
	if err := c.RunAccountHelper("api-capabilities", accountIDs, "", &resp); err != nil {
		return nil, err
	}
	return resp.Accounts, nil
}
