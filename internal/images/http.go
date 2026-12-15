package images

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const apiPath = "/v1/images/"

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	}
	writeJSON(w, status, map[string]any{"error": map[string]string{"message": message, "type": kind}})
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	endpoint, ok := strings.CutPrefix(r.URL.Path, apiPath)
	if !ok {
		writeError(w, 404, "图片接口不存在")
		return
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	switch {
	case endpoint == "jobs" && r.Method == http.MethodGet:
		s.list(w, r)
	case endpoint == "jobs" || endpoint == "generations" || endpoint == "edits":
		if r.Method != http.MethodPost {
			writeError(w, 405, "请使用 POST 提交图片任务")
			return
		}
		s.submit(w, r, endpoint)
	case strings.HasPrefix(endpoint, "jobs/"):
		s.handleJob(w, r, strings.TrimPrefix(endpoint, "jobs/"))
	default:
		writeError(w, 404, "图片接口不存在")
	}
}

func (s *Service) submit(w http.ResponseWriter, r *http.Request, endpoint string) {
	req, data, err := parseRequest(w, r)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			writeError(w, 413, "请求过大，参考图上限 16 MiB")
		} else {
			writeError(w, 400, err.Error())
		}
		return
	}
	if endpoint == "edits" && len(data) == 0 {
		writeError(w, 400, "编辑图片需要提供 image")
		return
	}
	if endpoint == "generations" && len(data) > 0 {
		writeError(w, 400, "带参考图的请求请使用 /v1/images/edits")
		return
	}
	t, status, err := s.enqueue(req.parameters, data, r.Header.Get("Authorization") != "")
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	if endpoint == "jobs" {
		s.mu.Lock()
		record := t.job
		s.mu.Unlock()
		writeJSON(w, http.StatusAccepted, record)
		return
	}
	select {
	case <-r.Context().Done():
		s.mu.Lock()
		s.cancelLocked(t)
		s.mu.Unlock()
		return
	case <-t.done:
	}
	if t.Status == "canceled" {
		writeError(w, 409, "任务已取消")
		return
	}
	if t.Status != "succeeded" {
		writeError(w, 502, t.Error)
		return
	}
	output := make([]map[string]string, 0, len(t.Files))
	for i, name := range t.Files {
		if req.ResponseFormat == "url" {
			link := fmt.Sprintf("%s%sjobs/%s/files/%d", origin(r), apiPath, t.ID, i)
			output = append(output, map[string]string{"url": link})
			continue
		}
		data, err := s.readImage(name)
		if err != nil {
			writeError(w, 500, "读取图片失败")
			return
		}
		output = append(output, map[string]string{"b64_json": base64.StdEncoding.EncodeToString(data)})
	}
	writeJSON(w, 200, map[string]any{"created": t.Created, "data": output})
}

func origin(r *http.Request) string {
	if base := strings.TrimRight(os.Getenv("CC_API_URL"), "/"); base != "" && !strings.HasPrefix(r.RequestURI, "/api/inference/") {
		return base
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	base := scheme + "://" + r.Host
	if strings.HasPrefix(r.RequestURI, "/api/inference"+apiPath) {
		base += "/api/inference"
	}
	return base
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 100 {
		limit = 50
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	s.mu.Lock()
	s.pruneLocked()
	items := make([]job, 0, len(s.jobs))
	for _, t := range s.jobs {
		items = append(items, t.job)
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].Created == items[j].Created {
			return items[i].ID > items[j].ID
		}
		return items[i].Created > items[j].Created
	})
	start := min(len(items), max(0, offset))
	writeJSON(w, 200, map[string]any{"data": items[start:min(len(items), start+limit)], "total": len(items)})
}

func (s *Service) handleJob(w http.ResponseWriter, r *http.Request, path string) {
	id, action, _ := strings.Cut(path, "/")
	s.mu.Lock()
	s.pruneLocked()
	t := s.jobs[id]
	if t == nil {
		s.mu.Unlock()
		writeError(w, 404, "任务不存在或已过期")
		return
	}
	cancel := (action == "cancel" && r.Method == http.MethodPost) || (action == "" && r.Method == http.MethodDelete)
	if cancel {
		s.cancelLocked(t)
	}
	record := t.job
	t.readers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		t.readers--
		s.mu.Unlock()
	}()
	switch {
	case cancel || (action == "" && r.Method == http.MethodGet):
		writeJSON(w, 200, record)
	case strings.HasPrefix(action, "files/") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.serveFile(w, r, record, strings.TrimPrefix(action, "files/"), false)
	case action == "export" && r.Method == http.MethodPost:
		index := r.URL.Query().Get("index")
		if index == "" {
			index = "0"
		}
		s.serveFile(w, r, record, index, true)
	default:
		writeError(w, 404, "任务操作不存在")
	}
}

func (s *Service) serveFile(w http.ResponseWriter, r *http.Request, record job, index string, export bool) {
	i, err := strconv.Atoi(index)
	if err != nil || record.Status != "succeeded" || i < 0 || i >= len(record.Files) {
		writeError(w, 404, "图片不存在")
		return
	}
	name := record.Files[i]
	data, err := s.readImage(name)
	if err != nil {
		writeError(w, 404, "图片已过期或无法读取")
		return
	}
	if export {
		if s.export == nil {
			writeError(w, 503, "请先配置 Drive 导出")
			return
		}
		if err := s.export(filepath.Join(s.dir, name)); err != nil {
			writeError(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	http.ServeContent(w, r, name, time.Unix(record.Finished, 0), bytes.NewReader(data))
}
