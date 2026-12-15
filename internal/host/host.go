package host

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	colabstudio "github.com/echohuhu/colab-studio"
	"github.com/echohuhu/colab-studio/internal/paths"
	"github.com/echohuhu/colab-studio/internal/proxy"
	"github.com/echohuhu/colab-studio/internal/types"
)

type Options struct {
	DataDir        string
	ColabBin       string
	ColabPython    string
	SshBin         string
	UvBin          string
	SshDir         string
	AssetsDir      string
	AssetsFS       fs.FS
	UseSystemProxy *bool
	ExtraEnv       map[string]string
}

type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type RunOptions struct {
	Context            context.Context
	Stdin              string
	Env                map[string]string
	Timeout            time.Duration
	AbortOnStderrMatch *regexp.Regexp
}

type HostToolchain struct {
	DataDir             string
	AssetsDir           string
	AssetsFS            fs.FS
	overrideColabBin    string
	overrideColabPython string
	overrideSshBin      string
	overrideUvBin       string
	overrideSshDir      string
	useSystemProxy      bool
	extraEnv            map[string]string

	mu            sync.Mutex
	proxySetting  string
	ownedChildren map[*exec.Cmd]struct{}
}

func New(opts Options) *HostToolchain {
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = paths.DataDir()
	}
	assetsFS := opts.AssetsFS
	if assetsFS == nil {
		assetsFS = colabstudio.EmbeddedFS
	}
	useProxy := true
	if opts.UseSystemProxy != nil {
		useProxy = *opts.UseSystemProxy
	}
	extra := make(map[string]string, len(opts.ExtraEnv))
	for k, v := range opts.ExtraEnv {
		extra[k] = v
	}
	return &HostToolchain{
		DataDir:             dataDir,
		AssetsDir:           opts.AssetsDir,
		AssetsFS:            assetsFS,
		overrideColabBin:    opts.ColabBin,
		overrideColabPython: opts.ColabPython,
		overrideSshBin:      opts.SshBin,
		overrideUvBin:       opts.UvBin,
		overrideSshDir:      opts.SshDir,
		useSystemProxy:      useProxy,
		extraEnv:            extra,
		proxySetting:        "auto",
		ownedChildren:       make(map[*exec.Cmd]struct{}),
	}
}

func (h *HostToolchain) SetProxySetting(value string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if value == "" {
		value = "auto"
	}
	h.proxySetting = value
}

func (h *HostToolchain) effectiveProxySetting() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.proxySetting
}

func (h *HostToolchain) homeDir() string {
	if home := strings.TrimSpace(h.extraEnv["HOME"]); home != "" {
		return home
	}
	return paths.HomeDir()
}

func (h *HostToolchain) BuildEnv(overrides map[string]string) []string {
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			envMap[kv[:idx]] = kv[idx+1:]
		}
	}

	home := h.homeDir()
	localBin := filepath.Join(home, ".local", "bin")
	cargoBin := filepath.Join(home, ".cargo", "bin")
	basePath := os.Getenv("PATH")
	if basePath == "" {
		basePath = "/usr/local/bin:/usr/bin:/bin"
	}
	fullPath := strings.Join([]string{localBin, cargoBin, "/opt/homebrew/bin", basePath}, string(os.PathListSeparator))

	var proxyURL string
	if h.useSystemProxy {
		proxyURL = proxy.ResolveEffectiveProxyURL(h.effectiveProxySetting())
	}
	hasExplicit := h.extraEnv["HTTPS_PROXY"] != "" || h.extraEnv["https_proxy"] != "" ||
		overrides["HTTPS_PROXY"] != "" || overrides["https_proxy"] != ""
	if proxyURL != "" && !hasExplicit {
		envMap["HTTP_PROXY"] = proxyURL
		envMap["HTTPS_PROXY"] = proxyURL
		envMap["http_proxy"] = proxyURL
		envMap["https_proxy"] = proxyURL
		envMap["NO_PROXY"] = "127.0.0.1,localhost"
		envMap["no_proxy"] = "127.0.0.1,localhost"
	}

	for k, v := range h.extraEnv {
		envMap[k] = v
	}
	for k, v := range overrides {
		envMap[k] = v
	}
	envMap["PATH"] = fullPath
	envMap["PYTHONIOENCODING"] = "utf-8"

	out := make([]string, 0, len(envMap))
	for k, v := range envMap {
		out = append(out, k+"="+v)
	}
	return out
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func (h *HostToolchain) Which(name string) string {
	home := h.homeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", name),
		filepath.Join("/opt/homebrew/bin", name),
		filepath.Join("/usr/local/bin", name),
		filepath.Join("/usr/bin", name),
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func (h *HostToolchain) ResolveColabBin() string {
	if h.overrideColabBin != "" {
		if fileExists(h.overrideColabBin) {
			return h.overrideColabBin
		}
		return ""
	}
	return h.Which("colab")
}

func (h *HostToolchain) ResolveColabPython() string {
	if h.overrideColabPython != "" {
		return h.overrideColabPython
	}
	bin := h.ResolveColabBin()
	if bin == "" {
		return ""
	}
	f, err := os.Open(bin)
	if err == nil {
		defer f.Close()
		scanner := bufio.NewScanner(f)
		if scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "#!") {
				parts := strings.Fields(strings.TrimSpace(line[2:]))
				if len(parts) > 0 {
					interp := parts[0]
					if !strings.HasSuffix(interp, "/env") && fileExists(interp) {
						return interp
					}
					if strings.HasSuffix(interp, "/env") && len(parts) > 1 {
						if p := h.Which(parts[1]); p != "" {
							return p
						}
						return parts[1]
					}
				}
			}
		}
	}
	return h.Which("python3")
}

func (h *HostToolchain) ResolveSshBin() string {
	if h.overrideSshBin != "" {
		return h.overrideSshBin
	}
	return h.Which("ssh")
}

func (h *HostToolchain) ResolveUvBin() string {
	if h.overrideUvBin != "" {
		return h.overrideUvBin
	}
	return h.Which("uv")
}

func (h *HostToolchain) sshDir() string {
	if h.overrideSshDir != "" {
		return h.overrideSshDir
	}
	return filepath.Join(h.homeDir(), ".ssh")
}

func (h *HostToolchain) FindSshPublicKey() (bool, string) {
	dir := h.sshDir()
	for _, name := range []string{"id_ed25519.pub", "id_ecdsa.pub"} {
		p := filepath.Join(dir, name)
		if fileExists(p) {
			return true, p
		}
	}
	return false, ""
}

func (h *HostToolchain) GenerateSshKey() (bool, string, string, error) {
	dir := h.sshDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, "", "", err
	}
	priv := filepath.Join(dir, "id_ed25519")
	pub := priv + ".pub"
	if fileExists(pub) {
		return true, pub, "已存在 Ed25519 密钥", nil
	}
	res, err := h.RunCommand("ssh-keygen", []string{"-t", "ed25519", "-N", "", "-f", priv}, RunOptions{
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return false, pub, "", err
	}
	msg := strings.TrimSpace(res.Stderr)
	if msg == "" {
		msg = "已生成 Ed25519 SSH 密钥"
	}
	return fileExists(pub), pub, msg, nil
}

func (h *HostToolchain) ReadAsset(name string) ([]byte, error) {
	if h.AssetsDir != "" {
		return os.ReadFile(filepath.Join(h.AssetsDir, name))
	}
	return fs.ReadFile(h.AssetsFS, "assets/"+name)
}

func (h *HostToolchain) EnsureAccountHelperPath() (string, error) {
	return h.ensureScript("account_helper.py")
}

func (h *HostToolchain) EnsureDriveAPI() error {
	_, err := h.ensureScript("drive_api.py")
	return err
}

func (h *HostToolchain) ensureScript(name string) (string, error) {
	if h.AssetsDir != "" {
		p := filepath.Join(h.AssetsDir, name)
		if !fileExists(p) {
			return "", fmt.Errorf("缺失 %s: %s", name, p)
		}
		return p, nil
	}
	raw, err := h.ReadAsset(name)
	if err != nil {
		return "", fmt.Errorf("无法读取内置 %s: %w", name, err)
	}
	targetDir := filepath.Join(h.DataDir, "runtime")
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return "", err
	}
	target := filepath.Join(targetDir, name)
	if existing, err := os.ReadFile(target); err == nil && bytes.Equal(existing, raw) {
		return target, nil
	}
	tmp, err := os.CreateTemp(targetDir, ".script-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(raw)
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if writeErr != nil {
		return "", writeErr
	}
	return target, os.Rename(tmp.Name(), target)
}

// Both the interactive OAuth process and non-interactive CLI calls must load
// the same backend. Fail before starting Python if the module is unavailable.
func (h *HostToolchain) commandEnv(overrides map[string]string) ([]string, error) {
	env := h.BuildEnv(overrides)
	if runtime.GOOS != "linux" {
		return env, nil
	}
	enabled := false
	var pythonPath string
	for _, entry := range env {
		if entry == "COLAB_CONSOLE_KEYRING=1" {
			enabled = true
		}
		if value, ok := strings.CutPrefix(entry, "PYTHONPATH="); ok && value != "" {
			pythonPath = string(os.PathListSeparator) + value
		}
	}
	if !enabled {
		return env, nil
	}
	module, err := h.ensureScript("console_keyring.py")
	if err != nil {
		return nil, err
	}
	return append(env,
		"PYTHONPATH="+filepath.Dir(module)+pythonPath,
		"PYTHON_KEYRING_BACKEND=console_keyring.ConsoleKeyring",
		"COLAB_STUDIO_DATA_DIR="+h.DataDir,
	), nil
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	cp := s
	return &cp
}

func (h *HostToolchain) ProbeEnvironment(port int, keyringStatus string, keyringDetail string) types.EnvironmentReport {
	if port == 0 {
		port = 4780
	}
	if keyringStatus == "" {
		keyringStatus = "unprobed"
	}
	colabPath := h.ResolveColabBin()
	colabPython := h.ResolveColabPython()
	uvPath := h.ResolveUvBin()
	sshPath := h.ResolveSshBin()
	keyFound, keyPath := h.FindSshPublicKey()

	var colabVersion string
	// Importing the full CLI can exceed the probe timeout on a small VPS.
	// Use the entry point's own virtual environment when available.
	if colabPath != "" && colabPython != "" && filepath.Dir(colabPath) == filepath.Dir(colabPython) {
		args := []string{"-I", "-c", `from importlib.metadata import version; print(version("google-colab-cli"))`}
		if res, err := h.RunCommand(colabPython, args, RunOptions{Timeout: 5 * time.Second}); err == nil && res.ExitCode == 0 {
			colabVersion = strings.TrimSpace(res.Stdout)
		}
	}
	if colabPath != "" && colabVersion == "" {
		if res, err := h.RunCommand(colabPath, []string{"version"}, RunOptions{Timeout: 5 * time.Second}); err == nil && res.ExitCode == 0 {
			v := strings.TrimSpace(res.Stdout)
			if len(v) >= 8 && strings.EqualFold(v[:8], "version:") {
				v = strings.TrimSpace(v[8:])
			}
			colabVersion = v
		}
	}

	var detectedProxy string
	if h.useSystemProxy {
		detectedProxy = proxy.ResolveEffectiveProxyURL(h.effectiveProxySetting())
	}

	return types.EnvironmentReport{
		Mode:          types.BackendModeReal,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		ColabFound:    colabPath != "",
		ColabPath:     strPtrOrNil(colabPath),
		ColabVersion:  strPtrOrNil(colabVersion),
		ColabPython:   strPtrOrNil(colabPython),
		UvFound:       uvPath != "",
		UvPath:        strPtrOrNil(uvPath),
		SshFound:      sshPath != "",
		SshKeyFound:   keyFound,
		SshKeyPath:    strPtrOrNil(keyPath),
		KeyringStatus: keyringStatus,
		KeyringDetail: keyringDetail,
		DetectedProxy: strPtrOrNil(detectedProxy),
		DataDir:       h.DataDir,
		LocalMcpUrl:   fmt.Sprintf("http://127.0.0.1:%d/mcp", port),
	}
}

func (h *HostToolchain) InstallColabCli() (bool, []string) {
	logs := make([]string, 0)
	if uv := h.ResolveUvBin(); uv != "" {
		res, err := h.RunCommand(uv, []string{"tool", "install", "google-colab-cli"}, RunOptions{Timeout: 180 * time.Second})
		if err != nil {
			return false, []string{err.Error()}
		}
		if res.Stdout != "" {
			logs = append(logs, res.Stdout)
		}
		if res.Stderr != "" {
			logs = append(logs, res.Stderr)
		}
		return res.ExitCode == 0, logs
	}
	py := h.Which("python3")
	if py == "" {
		return false, []string{"未找到 uv 或 python3"}
	}
	res, err := h.RunCommand(py, []string{"-m", "pip", "install", "--user", "google-colab-cli"}, RunOptions{Timeout: 180 * time.Second})
	if err != nil {
		return false, []string{err.Error()}
	}
	if res.Stdout != "" {
		logs = append(logs, res.Stdout)
	}
	if res.Stderr != "" {
		logs = append(logs, res.Stderr)
	}
	return res.ExitCode == 0, logs
}

func (h *HostToolchain) trackChild(cmd *exec.Cmd) {
	h.mu.Lock()
	h.ownedChildren[cmd] = struct{}{}
	h.mu.Unlock()
}

func (h *HostToolchain) untrackChild(cmd *exec.Cmd) {
	h.mu.Lock()
	delete(h.ownedChildren, cmd)
	h.mu.Unlock()
}

func (h *HostToolchain) KillChild(cmd *exec.Cmd) {
	killProcessTree(cmd)
	h.untrackChild(cmd)
}

func (h *HostToolchain) SpawnManaged(bin string, args []string, envOverrides map[string]string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, io.ReadCloser, error) {
	return h.spawn(bin, args, envOverrides, setProcessGroup)
}

// Drive authorization reads /dev/tty before stdin. Detach the child so that
// the browser can acknowledge the prompt even when Studio runs in a terminal.
func (h *HostToolchain) SpawnInteractiveCLI(bin string, args []string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, io.ReadCloser, error) {
	return h.spawn(bin, args, map[string]string{"PYTHONUNBUFFERED": "1"}, detachTerminal)
}

func (h *HostToolchain) spawn(bin string, args []string, envOverrides map[string]string, configure func(*exec.Cmd)) (*exec.Cmd, io.WriteCloser, io.ReadCloser, io.ReadCloser, error) {
	cmd := exec.Command(bin, args...)
	env, err := h.commandEnv(envOverrides)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cmd.Env = env
	configure(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, nil, err
	}
	h.trackChild(cmd)
	return cmd, stdin, stdout, stderr, nil
}

func (h *HostToolchain) Untrack(cmd *exec.Cmd) {
	h.untrackChild(cmd)
}

func (h *HostToolchain) RunCommand(bin string, args []string, opts RunOptions) (CommandResult, error) {
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	env, err := h.commandEnv(opts.Env)
	if err != nil {
		return CommandResult{}, err
	}
	cmd.Env = env
	setProcessGroup(cmd)

	if opts.Stdin != "" {
		cmd.Stdin = strings.NewReader(opts.Stdin)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return CommandResult{}, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return CommandResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return CommandResult{}, err
	}
	h.trackChild(cmd)

	var stdoutBuf, stderrBuf bytes.Buffer
	var abortedMu sync.Mutex
	abortedByPattern := false

	var ioWG sync.WaitGroup
	ioWG.Add(2)

	go func() {
		defer ioWG.Done()
		_, _ = io.Copy(&stdoutBuf, stdoutPipe)
	}()

	go func() {
		defer ioWG.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := stderrPipe.Read(buf)
			if n > 0 {
				stderrBuf.Write(buf[:n])
				if opts.AbortOnStderrMatch != nil {
					abortedMu.Lock()
					already := abortedByPattern
					abortedMu.Unlock()
					if !already && opts.AbortOnStderrMatch.Match(stderrBuf.Bytes()) {
						abortedMu.Lock()
						abortedByPattern = true
						abortedMu.Unlock()
						h.KillChild(cmd)
					}
				}
			}
			if rerr != nil {
				break
			}
		}
	}()

	doneCh := make(chan error, 1)
	go func() {
		ioWG.Wait()
		doneCh <- cmd.Wait()
	}()

	var waitErr error
	timedOut := false
	if opts.Timeout > 0 {
		timer := time.NewTimer(opts.Timeout)
		defer timer.Stop()
		select {
		case waitErr = <-doneCh:
		case <-timer.C:
			timedOut = true
			h.KillChild(cmd)
			select {
			case waitErr = <-doneCh:
			case <-time.After(1500 * time.Millisecond):
			}
		}
	} else {
		waitErr = <-doneCh
	}

	h.untrackChild(cmd)

	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	abortedMu.Lock()
	wasAborted := abortedByPattern
	abortedMu.Unlock()

	if timedOut {
		return CommandResult{
			Stdout:   stdoutBuf.String(),
			Stderr:   stderrBuf.String() + fmt.Sprintf("\n[colab-studio] command timed out after %s", opts.Timeout),
			ExitCode: 124,
		}, nil
	}

	exitCode := 0
	if wasAborted {
		exitCode = 401
	} else if waitErr != nil {
		exitCode = 1
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}
	return CommandResult{
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
		ExitCode: exitCode,
	}, nil
}

func (h *HostToolchain) FindFreeLocalPort(preferred int) (int, error) {
	tryPort := func(p int) (int, error) {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			return 0, err
		}
		addr := ln.Addr().(*net.TCPAddr)
		chosen := addr.Port
		_ = ln.Close()
		return chosen, nil
	}
	if preferred > 0 && preferred != 8080 {
		if p, err := tryPort(preferred); err == nil {
			return p, nil
		}
	}
	return tryPort(0)
}

func (h *HostToolchain) Dispose() {
	h.mu.Lock()
	children := make([]*exec.Cmd, 0, len(h.ownedChildren))
	for c := range h.ownedChildren {
		children = append(children, c)
	}
	h.ownedChildren = make(map[*exec.Cmd]struct{})
	h.mu.Unlock()

	for _, c := range children {
		killProcessTree(c)
	}
}
