package images

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mockResolver(server *httptest.Server) func(string) (Target, error) {
	graph := json.RawMessage(`{"1":{"class_type":"Mock","inputs":{"text":"original","fixed":1234567890123456789}}}`)
	return func(alias string) (Target, error) {
		return Target{
			URL: server.URL, Alias: "mock", Session: "test", Client: server.Client(),
			Workflow: graph, EditWorkflow: graph,
			Mapping:     map[string]string{"prompt": "1.text", "seed": "1.seed", "height": "1.h"},
			EditMapping: map[string]string{"prompt": "1.text", "image": "1.src", "lora_name": "1.lora", "lora_strength": "1.weight"},
		}, nil
	}
}

func invoke(t *testing.T, s *Service, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(method, apiPath+path, strings.NewReader(body)))
	if rec.Code != status {
		t.Fatalf("%s %s: want %d, got %d: %s", method, path, status, rec.Code, rec.Body)
	}
	return rec
}

func TestGenerationAndEdit(t *testing.T) {
	var sample bytes.Buffer
	if err := png.Encode(&sample, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload/image":
			file, info, err := r.FormFile("image")
			if err != nil {
				t.Error(err)
				return
			}
			defer file.Close()
			data, _ := io.ReadAll(file)
			if info.Filename == "unsafe.png" || !bytes.Equal(data, sample.Bytes()) {
				t.Error("original filename or invalid upload")
			}
			fmt.Fprint(w, `{"name":"ref.png","subfolder":"inputs"}`)
		case "/prompt":
			n := count.Add(1)
			raw, _ := io.ReadAll(r.Body)
			want := []string{`"text":"sky"`, `"fixed":1234567890123456789`}
			if n <= 2 {
				want = append(want, `"h":768`, fmt.Sprintf(`"seed":%d`, 41+n))
			} else {
				want = append(want, `"src":"inputs/ref.png"`, `"lora":"film"`, `"weight":0`)
			}
			for _, part := range want {
				if !strings.Contains(string(raw), part) {
					t.Errorf("missing %s in %s", part, raw)
				}
			}
			fmt.Fprint(w, `{"prompt_id":"result"}`)
		case "/history/result":
			fmt.Fprint(w, `{"result":{"outputs":{"9":{"images":[{"type":"output","filename":"sky #1.png","subfolder":"mock"}]}}}}`)
		case "/view":
			if r.URL.Query().Get("filename") != "sky #1.png" {
				t.Error("incorrect ComfyUI filename")
			}
			w.Write(sample.Bytes())
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	s := New(dir, mockResolver(server), nil, nil)
	rec := invoke(t, s, "POST", "generations", `{"prompt":"sky","seed":42,"size":"512x768","n":2,"response_format":"b64_json"}`, 200)
	if strings.Count(rec.Body.String(), base64.StdEncoding.EncodeToString(sample.Bytes())) != 2 {
		t.Fatalf("expected two images, got %s", rec.Body)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("prompt", "sky")
	form.WriteField("lora_name", "film")
	form.WriteField("lora_strength", "0")
	part, _ := form.CreateFormFile("image", "unsafe.png")
	part.Write(sample.Bytes())
	form.Close()
	req := httptest.NewRequest("POST", apiPath+"edits", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var result struct{ Data []struct{ URL string } }
	if json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Data) != 1 {
		t.Fatalf("edit failed: %s", rec.Body)
	}
	link, err := url.Parse(result.Data[0].URL)
	if err != nil || !link.IsAbs() {
		t.Fatalf("bad URL: %v", link)
	}
	if inputs, _ := filepath.Glob(filepath.Join(dir, "*.input")); len(inputs) != 0 {
		t.Fatal("reference left on disk")
	}
	exported := ""
	reloaded := New(dir, nil, nil, func(file string) error { exported = file; return nil })
	path := strings.TrimPrefix(link.Path, apiPath)
	rec = invoke(t, reloaded, "GET", path+"?download=1", "", 200)
	if !bytes.Equal(sample.Bytes(), rec.Body.Bytes()) || rec.Header().Get("Content-Disposition") == "" {
		t.Error("download mismatch")
	}
	base := strings.TrimSuffix(path, "/files/0")
	invoke(t, reloaded, "POST", base+"/export", "", 200)
	if filepath.Dir(exported) != dir {
		t.Fatalf("wrong export path: %s", exported)
	}
	invoke(t, reloaded, "GET", base+"/files/../config", "", 404)
	invoke(t, reloaded, "GET", base+"/files/-1", "", 404)
	if err := os.WriteFile(exported, []byte("<html>"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(t, reloaded, "GET", path, "", 404)
	invoke(t, reloaded, "POST", base+"/export", "", 404)
}

func TestQueueCancel(t *testing.T) {
	started := make(chan struct{}, 2)
	var interrupted, submitted, active atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/prompt":
			submitted.Add(1)
			fmt.Fprint(w, `{"prompt_id":"pending"}`)
		case "/history/pending":
			started <- struct{}{}
			fmt.Fprint(w, `{}`)
		case "/queue":
			fmt.Fprint(w, `{"queue_running":[[0,"pending"]]}`)
		case "/interrupt":
			interrupted.Add(1)
		}
	}))
	defer server.Close()
	s := New(t.TempDir(), mockResolver(server), func(_ string, busy bool) {
		if busy {
			active.Add(1)
		} else {
			active.Add(-1)
		}
	}, nil)
	submit := func() job {
		var j job
		rec := invoke(t, s, "POST", "jobs", `{"prompt":"test"}`, 202)
		if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	first := submit()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not start")
	}
	second := submit()
	if second.Status != "queued" || active.Load() != 1 {
		t.Fatal("expected one queued and one active")
	}
	invoke(t, s, "DELETE", "jobs/"+second.ID, "", 200)
	invoke(t, s, "POST", "jobs/"+first.ID+"/cancel", "", 200)
	select {
	case <-s.jobs[first.ID].done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation timed out")
	}
	rec := invoke(t, s, "GET", "jobs", "", 200)
	if strings.Count(rec.Body.String(), `"status":"canceled"`) != 2 || submitted.Load() != 1 || interrupted.Load() != 1 || active.Load() != 0 {
		t.Fatalf("incorrect cancellation: %s", rec.Body)
	}
	submit()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not restart")
	}
	submit()
	s.Close()
	if submitted.Load() != 2 || interrupted.Load() != 2 || active.Load() != 0 {
		t.Fatal("shutdown did not cancel pending work")
	}
	invoke(t, s, "POST", "jobs", `{"prompt":"test"}`, 503)
}

func TestValidationAndExpiry(t *testing.T) {
	dir := t.TempDir()
	s := New(dir, nil, nil, nil)
	for _, body := range []string{`{"prompt":""}`, `{"prompt":"x","n":-1}`, `{"prompt":"x","size":"128x99999"}`, `{"prompt":"x","image":"YQ=="}`, `{"prompt":"x","lora_name":"../secret"}`} {
		invoke(t, s, "POST", "jobs", body, 400)
	}
	invoke(t, s, "POST", "edits", `{"prompt":"x"}`, 400)
	id := strings.Repeat("a", 32)
	file := fileName(id, 0, "png")
	if err := s.write(file, []byte("expired")); err != nil {
		t.Fatal(err)
	}
	if err := s.save(job{ID: id, Status: "succeeded", Files: []string{file}, Finished: 1}); err != nil {
		t.Fatal(err)
	}
	s = New(dir, nil, nil, nil)
	s.SetLimits(2, 1)
	invoke(t, s, "GET", "jobs/"+id, "", 404)
	if _, err := os.Stat(filepath.Join(dir, file)); !os.IsNotExist(err) {
		t.Fatal("expired output retained")
	}
}
