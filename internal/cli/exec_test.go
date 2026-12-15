//go:build !windows

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/echohuhu/colab-studio/internal/host"
	"github.com/echohuhu/colab-studio/internal/types"
)

func newExecClient(t *testing.T, script string) *Client {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "colab")
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	h := host.New(host.Options{DataDir: dir, ColabBin: bin})
	t.Cleanup(h.Dispose)
	return NewClient(h)
}

func TestNewSessionTimeout(t *testing.T) {
	client := newExecClient(t, `#!/bin/sh
case "$3" in
  deadline) exit 124 ;;
  read) echo "[colab] Allocation request for A100 timed out." >&2 ;;
  unavailable) echo "[colab] Backend returned HTTP 503 while allocating A100." >&2 ;;
esac
exit 1
`)
	for _, tc := range []struct {
		name string
		kind ErrorKind
		text string
	}{
		{"deadline", ErrAllocationTimeout, "10 分钟"},
		{"read", ErrAllocationTimeout, "请求超时"},
		{"unavailable", ErrAllocationRefused, "HTTP 503"},
	} {
		err := client.NewSession(tc.name, types.AcceleratorA100, false, "", "")
		var failure *ColabCliError
		if !errors.As(err, &failure) || failure.Kind != tc.kind || !strings.Contains(failure.Message, tc.text) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestExecKernelTimeout(t *testing.T) {
	const script = `#!/bin/sh
cat >/dev/null
echo "$REQUEST_TIMEOUT $*"
`
	client := newExecClient(t, script)
	for _, tc := range []struct{ configured, want string }{{"", "30"}, {"45", "45"}} {
		t.Setenv("REQUEST_TIMEOUT", tc.configured)
		res, err := client.ExecPython("demo", "pass", "sessions.json", "", nil, 20)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(res.Stdout); got != tc.want+" --config sessions.json exec -s demo --timeout 20" {
			t.Fatalf("REQUEST_TIMEOUT=%q: got %q", tc.configured, got)
		}
	}
}

func TestExecStopsHungCLI(t *testing.T) {
	const script = `#!/bin/sh
case "$3" in
  disconnect) echo "colab_cli/runtime.py in _execute_streaming" >&2
              echo "RuntimeError: Connection was lost." >&2 ;;
  auth) echo "To authorize colab-cli" >&2 ;;
  output) echo "RuntimeError: Connection was lost." >&2
          echo "done"
          exit 0 ;;
esac
exec sleep 30
`
	client := newExecClient(t, script)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for name, want := range map[string]ErrorKind{"disconnect": ErrConnectionLost, "auth": ErrAuthRequired} {
		res, err := client.ExecPythonContext(ctx, name, "", "", "", nil, 30)
		var failure *ColabCliError
		if !errors.As(err, &failure) || failure.Kind != want || res.ExitCode == 124 {
			t.Fatalf("%s: exit=%d err=%v", name, res.ExitCode, err)
		}
	}
	res, err := client.ExecPythonContext(ctx, "output", "", "", "", nil, 30)
	if err != nil || strings.TrimSpace(res.Stdout) != "done" {
		t.Fatalf("interrupted user code: %+v err=%v", res, err)
	}
}
