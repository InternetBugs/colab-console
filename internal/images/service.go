// Package images schedules local image jobs backed by ComfyUI.
package images

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

type job struct {
	ID        string     `json:"id"`
	Params    parameters `json:"params"`
	Edit      bool       `json:"edit"`
	Status    string     `json:"status"`
	Stage     string     `json:"stage,omitempty"`
	Completed int        `json:"completed"`
	Created   int64      `json:"created"`
	Finished  int64      `json:"finished,omitempty"`
	Files     []string   `json:"files,omitempty"`
	Error     string     `json:"error,omitempty"`
}

func (j job) active() bool {
	return j.Status == "queued" || j.Status == "running" || j.Status == "canceling"
}

type task struct {
	job
	input   parameters
	target  Target
	cancel  context.CancelFunc
	done    chan struct{}
	readers int
}

type Service struct {
	dir     string
	resolve func(string) (Target, error)
	busy    func(string, bool)
	export  func(string) error

	mu            sync.Mutex
	jobs          map[string]*task
	queue         []*task
	closed        bool
	running       int
	concurrency   int
	retentionDays int

	sessionMu sync.Mutex
	sessions  map[string]int
}

func New(dir string, resolve func(alias string) (Target, error), busy func(session string, active bool), export func(filePath string) error) *Service {
	s := &Service{
		dir: dir, resolve: resolve, busy: busy, export: export,
		jobs: make(map[string]*task), sessions: make(map[string]int),
		concurrency: 1, retentionDays: 30,
	}
	s.restore()
	return s
}

// Close cancels queued work and lets running tasks finish remote cleanup
// before the backend, SSH connections and statistics store are closed.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	var pending []chan struct{}
	for _, t := range s.jobs {
		if t.active() {
			pending = append(pending, t.done)
			s.cancelLocked(t)
		}
	}
	s.mu.Unlock()
	for _, done := range pending {
		<-done
	}
}

// SetLimits applies to queued and future work. A zero retention period disables expiry.
func (s *Service) SetLimits(concurrency int, retentionDays int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.concurrency = max(1, concurrency)
	s.retentionDays = max(0, retentionDays)
	s.pruneLocked()
	s.scheduleLocked()
}

func (s *Service) enqueue(params parameters, data []byte, redact bool) (*task, int, error) {
	if s.resolve == nil {
		return nil, http.StatusServiceUnavailable, errors.New("图片服务尚未配置")
	}
	target, err := s.resolve(params.Model)
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}
	if target.Alias != "" {
		params.Model = target.Alias
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, http.StatusInternalServerError, err
	}
	id := hex.EncodeToString(random[:])
	reference := ""
	if len(data) > 0 {
		reference = id
	}
	if _, err := target.prompt(params, reference); err != nil {
		return nil, http.StatusBadRequest, err
	}
	t := &task{
		job:    job{ID: id, Params: params, Edit: reference != "", Status: "queued", Created: time.Now().Unix()},
		input:  params,
		target: target, done: make(chan struct{}),
	}
	if redact {
		t.Params.Prompt = ""
		t.Params.NegativePrompt = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, http.StatusServiceUnavailable, errors.New("图片服务正在关闭")
	}
	s.pruneLocked()
	if len(s.queue) >= 100 {
		return nil, http.StatusTooManyRequests, errors.New("图片队列已满，请稍后再试")
	}
	if err := s.save(t.job); err != nil {
		return nil, http.StatusInternalServerError, errors.New("无法保存任务，请检查图片目录")
	}
	if t.Edit {
		if err := s.write(id+".input", data); err != nil {
			os.Remove(filepath.Join(s.dir, id+".json"))
			return nil, http.StatusInternalServerError, errors.New("保存参考图失败")
		}
	}
	s.jobs[id] = t
	s.queue = append(s.queue, t)
	s.scheduleLocked()
	return t, 0, nil
}

func (s *Service) scheduleLocked() {
	for s.running < s.concurrency && len(s.queue) > 0 {
		t := s.queue[0]
		s.queue = s.queue[1:]
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		t.Status, t.Stage, t.cancel = "running", "preparing", cancel
		s.running++
		go s.run(ctx, t)
	}
}

func (s *Service) cancelLocked(t *task) {
	switch t.Status {
	case "queued":
		s.queue = slices.DeleteFunc(s.queue, func(item *task) bool { return item == t })
		s.finishLocked(t, nil, context.Canceled)
	case "running":
		t.Status = "canceling"
		t.cancel()
	}
}

// Keep a session busy until the last concurrent image job finishes.
func (s *Service) markBusy(session string, active bool) {
	if s.busy == nil || session == "" {
		return
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	if active {
		s.sessions[session]++
		if s.sessions[session] == 1 {
			s.busy(session, true)
		}
	} else {
		s.sessions[session]--
		if s.sessions[session] == 0 {
			delete(s.sessions, session)
			s.busy(session, false)
		}
	}
}

func (s *Service) run(ctx context.Context, t *task) {
	s.markBusy(t.target.Session, true)
	started := time.Now()
	var files []string
	var err error
	if t.target.Begin != nil {
		err = t.target.Begin()
	}
	if err == nil {
		files, err = s.process(ctx, t)
	}
	if t.target.Complete != nil && err == nil {
		t.target.Complete(time.Since(started), len(files))
	}
	s.markBusy(t.target.Session, false)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	t.cancel()
	s.finishLocked(t, files, err)
	s.running--
	s.scheduleLocked()
}

func (s *Service) finishLocked(t *task, files []string, err error) {
	t.Finished, t.Stage = time.Now().Unix(), ""
	t.target = Target{}
	t.input = parameters{}
	t.cancel = nil
	if t.Edit {
		os.Remove(filepath.Join(s.dir, t.ID+".input"))
	}
	if err != nil {
		for _, name := range files {
			os.Remove(filepath.Join(s.dir, name))
		}
		t.Status, t.Error = "failed", err.Error()
		if errors.Is(err, context.Canceled) {
			t.Status, t.Error = "canceled", ""
		} else if errors.Is(err, context.DeadlineExceeded) {
			t.Error = "任务超时，请减少张数或采样步数再试"
		}
	} else {
		t.Status, t.Files = "succeeded", files
	}
	if err := s.save(t.job); err != nil {
		t.Error = "任务记录保存失败，请检查磁盘空间"
	}
	close(t.done)
}

func (s *Service) process(ctx context.Context, t *task) ([]string, error) {
	progress := func(stage string, completed int) {
		s.mu.Lock()
		t.Stage, t.Completed = stage, completed
		s.mu.Unlock()
	}
	var reference string
	if t.Edit {
		progress("uploading", 0)
		data, err := s.read(t.ID+".input", maxUpload)
		if err != nil {
			return nil, errors.New("无法读取参考图")
		}
		reference, err = t.target.upload(ctx, t.ID, data)
		if err != nil {
			return nil, err
		}
	}
	var files []string
	remaining := int64(maxBatch)
	p := t.input
	for i := 0; i < p.N; i++ {
		progress("generating", i)
		img, err := t.target.generate(ctx, p, reference)
		if err != nil {
			return files, err
		}
		progress("saving", i)
		data, err := t.target.download(ctx, img, remaining)
		if err != nil {
			return files, err
		}
		format, err := imageFormat(data)
		if err != nil {
			return files, err
		}
		name := fileName(t.ID, i, format)
		if err := s.write(name, data); err != nil {
			return files, errors.New("保存图片失败，请检查磁盘空间")
		}
		files = append(files, name)
		remaining -= int64(len(data))
		p.Seed = (p.Seed + 1) & maxSeed
	}
	progress("saving", len(files))
	return files, nil
}
