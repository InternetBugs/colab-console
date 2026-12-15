package settings

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/echohuhu/colab-studio/internal/paths"
	"github.com/echohuhu/colab-studio/internal/types"
)

type StoredAccountRecord struct {
	ID      string                 `json:"id"`
	Email   string                 `json:"email"`
	Label   string                 `json:"label,omitempty"`
	Tier    types.SubscriptionTier `json:"tier,omitempty"`
	AddedAt string                 `json:"addedAt"`
}

type StoredAccountsFile struct {
	ActiveID *string               `json:"activeId"`
	Accounts []StoredAccountRecord `json:"accounts"`
}

func DefaultSettings() types.AppSettings {
	return types.AppSettings{
		Language:               "zh-CN",
		Theme:                  "dark",
		DefaultAutoStopMinutes: 120,
		DefaultIdleStopMinutes: 30,
		SpendCapCu:             20,
		TrialBudgetCu:          10,
		BalanceFloorCu:         30,
		ExecutionTransport:     "auto",
		OAuthClientPath:        "",
		HfEndpoint:             "auto",
		ProxyURL:               "auto",
		AutoForwardPorts:       true,
	}
}

func WriteJSONAtomic(filePath string, val any) error {
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(val, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", filePath, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filePath)
}

func LoadSettings(dataDir string) types.AppSettings {
	def := DefaultSettings()
	p := paths.SettingsPath(dataDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		return def
	}
	_ = json.Unmarshal(raw, &def)
	return def
}

func SaveSettingsPatch(patchJSON []byte, dataDir string) (types.AppSettings, error) {
	cur := LoadSettings(dataDir)
	if len(patchJSON) > 0 {
		if err := json.Unmarshal(patchJSON, &cur); err != nil {
			return cur, err
		}
	}
	if cur.TrialBudgetCu < 0 {
		return cur, fmt.Errorf("验证预算必须大于或等于 0 CU")
	}
	if err := WriteJSONAtomic(paths.SettingsPath(dataDir), cur); err != nil {
		return cur, err
	}
	return cur, nil
}

func LoadStoredAccounts(dataDir string) StoredAccountsFile {
	empty := StoredAccountsFile{
		ActiveID: nil,
		Accounts: make([]StoredAccountRecord, 0),
	}
	raw, err := os.ReadFile(paths.AccountsConfigPath(dataDir))
	if err != nil {
		return empty
	}
	var parsed StoredAccountsFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return empty
	}
	if parsed.Accounts == nil {
		parsed.Accounts = make([]StoredAccountRecord, 0)
	}
	return parsed
}

func SaveStoredAccounts(doc StoredAccountsFile, dataDir string) error {
	if doc.Accounts == nil {
		doc.Accounts = make([]StoredAccountRecord, 0)
	}
	return WriteJSONAtomic(paths.AccountsConfigPath(dataDir), doc)
}
