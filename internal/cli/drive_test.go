//go:build linux

package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/echohuhu/colab-studio/internal/host"
)

func TestDriveChallengeOnHeadlessHost(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "colab")
	const script = `#!/bin/sh
set -eu
test "$*" = "--config test.json drivemount -s demo /content/drive"
test "$PYTHON_KEYRING_BACKEND" = "console_keyring.ConsoleKeyring"
test -r "$COLAB_STUDIO_DATA_DIR/runtime/console_keyring.py"
echo "[colab] REQUIRED: Google Drive Authorization needed."
echo "https://accounts.google.com.example.invalid/"
echo "https://accounts.google.com/consent?a=b&c=d"
printf "Press Enter after you have granted access... "
read -r response
test -z "$response"
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	h := host.New(host.Options{DataDir: dir, ColabBin: bin, ExtraEnv: map[string]string{"COLAB_CONSOLE_KEYRING": "1"}})
	defer h.Dispose()
	client := NewClient(h)
	link, err := client.MountDrive("account:vm", "demo", RunColabOptions{ConfigPath: "test.json"})
	if err != nil || link != "https://accounts.google.com/consent?a=b&c=d" {
		t.Fatalf("consent link = %q, err = %v", link, err)
	}
	if err := client.FinishDrive("other:vm", false); err == nil {
		t.Fatal("accepted a different account")
	}
	if err := client.FinishDrive("account:vm", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := client.PendingDrive("account:vm"); ok {
		t.Fatal("finished prompt remains active")
	}
}
