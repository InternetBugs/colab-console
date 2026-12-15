// Package updates checks public releases and queues confirmed changes for the
// host worker. The console never needs access to systemd, Docker or backups.
package updates

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const latestURL = "https://api.github.com/repos/InternetBugs/colab-console/releases/latest"

var stable = regexp.MustCompile(`^v(0|[1-9][0-9]{0,5})(\.(0|[1-9][0-9]{0,5})){2}$`)

type hostState struct {
	Version  string `json:"version"`
	Mode     string `json:"mode"`
	Previous string `json:"previous"`
	Phase    string `json:"phase"`
}

type report struct {
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	Available  bool   `json:"available"`
	CheckedAt  string `json:"checkedAt"`
	Checking   bool   `json:"checking"`
	CheckError string `json:"checkError"`
	Mode       string `json:"mode"`
	Previous   string `json:"previous"`
	Phase      string `json:"phase"`
}

type handler struct {
	root    string
	current string
	client  *http.Client

	mu        sync.Mutex
	latest    string
	checkedAt time.Time
	checking  bool
	checkErr  string
	submitted time.Time
}

// Handler is mounted at both /api/updates and /api/updates/ by the admin mux.
func Handler(ctx context.Context, dir string, version string) http.Handler {
	root := os.Getenv("CC_UPDATE_DIR")
	if root == "" {
		root = filepath.Join(dir, "updates")
	}
	if stable.MatchString("v" + version) {
		version = "v" + version
	}
	h := &handler{
		root:    root,
		current: version,
		client:  &http.Client{Timeout: 12 * time.Second},
	}
	// Only installed services run a periodic check. Standalone binaries can
	// check on demand without a host worker or outbound traffic at startup.
	if os.Getenv("CC_UPDATE_DIR") != "" {
		go func() {
			ticker := time.NewTicker(6 * time.Hour)
			defer ticker.Stop()
			for {
				h.check(ctx)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	return h
}

func newer(candidate, current string) bool {
	if !stable.MatchString(candidate) || !stable.MatchString(current) {
		return false
	}
	base := strings.Split(current[1:], ".")
	for i, part := range strings.Split(candidate[1:], ".") {
		a, _ := strconv.Atoi(part)
		b, _ := strconv.Atoi(base[i])
		if a != b {
			return a > b
		}
	}
	return false
}

func (h *handler) fetch(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return ""
	}
	response, err := h.client.Do(req)
	if err != nil {
		return ""
	}
	defer response.Body.Close()
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if response.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&release) != nil ||
		release.Draft || release.Prerelease || !stable.MatchString(release.Tag) {
		return ""
	}
	return release.Tag
}

func (h *handler) check(ctx context.Context) {
	h.mu.Lock()
	if h.checking || time.Since(h.checkedAt) < 30*time.Second {
		h.mu.Unlock()
		return
	}
	h.checking = true
	h.mu.Unlock()

	latest := h.fetch(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checking = false
	h.latest = latest
	h.checkedAt = time.Now()
	h.checkErr = ""
	if latest == "" {
		h.checkErr = "无法获取 GitHub 正式版本，请稍后重试。"
	}
}

// Caller holds h.mu. Only expose selected host fields, never filesystem paths.
func (h *handler) report() report {
	out := report{
		Current: h.current, Latest: h.latest, Checking: h.checking, CheckError: h.checkErr,
		Available: newer(h.latest, h.current), Phase: "idle",
	}
	if !h.checkedAt.IsZero() {
		out.CheckedAt = h.checkedAt.UTC().Format(time.RFC3339)
	}
	var host hostState
	raw, err := os.ReadFile(filepath.Join(h.root, "state", "status.json"))
	if err != nil || json.Unmarshal(raw, &host) != nil ||
		(host.Mode != "docker" && host.Mode != "systemd") {
		return out
	}
	out.Phase = host.Phase
	if host.Version == h.current && stable.MatchString(host.Version) {
		out.Mode = host.Mode
		if newer(h.current, host.Previous) {
			out.Previous = host.Previous
		}
	}
	if _, err := os.Lstat(filepath.Join(h.root, "requests", "request")); err == nil ||
		time.Since(h.submitted) < time.Second {
		out.Phase = "queued"
	}
	return out
}

func trustedRequest(r *http.Request) bool {
	content, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || content != "application/json" {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

// Link a complete private file into the watched slot, atomically refusing to
// replace another request even if multiple console processes share the inbox.
func (h *handler) enqueue(action, target string) error {
	inbox := filepath.Join(h.root, "requests")
	f, err := os.CreateTemp(inbox, ".request-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(action + " " + target + "\n")
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(f.Name(), filepath.Join(inbox, "request"))
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	encoder := json.NewEncoder(w)
	fail := func(code int, message string) {
		w.WriteHeader(code)
		_ = encoder.Encode(map[string]string{"error": message})
	}
	var action string
	switch r.URL.Path {
	case "/api/updates", "/api/updates/":
		if r.Method != http.MethodGet {
			fail(http.StatusMethodNotAllowed, "请使用 GET 查询更新状态。")
			return
		}
	case "/api/updates/check", "/api/updates/upgrade", "/api/updates/rollback":
		if r.Method != http.MethodPost {
			fail(http.StatusMethodNotAllowed, "请使用 POST 提交操作。")
			return
		}
		if !trustedRequest(r) {
			fail(http.StatusForbidden, "请从本控制台提交 JSON 请求。")
			return
		}
		action = strings.TrimPrefix(r.URL.Path, "/api/updates/")
	default:
		fail(http.StatusNotFound, "未知更新操作。")
		return
	}
	if action == "check" {
		h.check(r.Context())
	}
	if action == "" || action == "check" {
		h.mu.Lock()
		out := h.report()
		h.mu.Unlock()
		_ = encoder.Encode(out)
		return
	}
	var input struct {
		Version string `json:"version"`
		Confirm bool   `json:"confirm"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF ||
		!input.Confirm || !stable.MatchString(input.Version) {
		fail(http.StatusBadRequest, "请确认具体的正式版本。")
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.report()
	if out.Mode == "" || out.Phase == "queued" || out.Phase == "upgrading" || out.Phase == "rolling_back" {
		fail(http.StatusConflict, "宿主机暂时无法接收更新请求。")
		return
	}
	if (action == "upgrade" && (!out.Available || input.Version != out.Latest)) ||
		(action == "rollback" && input.Version != out.Previous) {
		fail(http.StatusConflict, "目标版本已变化，请重新检查并确认。")
		return
	}
	if err := h.enqueue(action, input.Version); err != nil {
		if errors.Is(err, os.ErrExist) {
			fail(http.StatusConflict, "已有待处理的更新请求。")
		} else {
			fail(http.StatusServiceUnavailable, "无法提交请求，请检查宿主机更新服务和目录权限。")
		}
		return
	}
	h.submitted = time.Now()
	out.Phase = "queued"
	w.WriteHeader(http.StatusAccepted)
	_ = encoder.Encode(out)
}
