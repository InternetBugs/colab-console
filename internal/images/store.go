package images

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

var metadataName = regexp.MustCompile(`^[0-9a-f]{32}\.json$`)

// A result's name is always generated locally. Do not use the original upload
// name, the server's output name, or a user-supplied path to open a file.
func fileName(id string, index int, format string) string {
	return fmt.Sprintf("%s-%d.%s", id, index, format)
}

func (s *Service) save(record job) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return s.write(record.ID+".json", payload)
}

func (s *Service) write(name string, data []byte) error {
	temp, err := os.CreateTemp(s.dir, ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	err = temp.Close()
	if writeErr != nil {
		return writeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(s.dir, name))
}

func (s *Service) read(name string, limit int64) ([]byte, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name {
		return nil, os.ErrInvalid
	}
	path := filepath.Join(s.dir, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("文件无效或过大")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, errors.New("文件已更改")
	}
	return readLimited(file, limit)
}

func (s *Service) readImage(name string) ([]byte, error) {
	data, err := s.read(name, maxOutput)
	if err != nil {
		return nil, err
	}
	format, err := imageFormat(data)
	if err != nil || filepath.Ext(name) != "."+format {
		return nil, errors.New("图片格式无效")
	}
	return data, nil
}

func (j job) validFiles() bool {
	if len(j.Files) > maxCount {
		return false
	}
	for i, name := range j.Files {
		if name != fileName(j.ID, i, "png") && name != fileName(j.ID, i, "jpeg") {
			return false
		}
	}
	return true
}

func (s *Service) restore() {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return
	}
	entries, _ := os.ReadDir(s.dir)
	for _, entry := range entries {
		if !metadataName.MatchString(entry.Name()) {
			continue
		}
		data, err := s.read(entry.Name(), 512<<10)
		var record job
		if err != nil || json.Unmarshal(data, &record) != nil || record.ID+".json" != entry.Name() || !record.validFiles() {
			continue
		}
		if record.active() {
			// Never resubmit an interrupted prompt. The remote server may have run it.
			s.discardPartial(record.ID)
			record.Status, record.Stage = "failed", ""
			record.Error = "服务重启，任务已中断。可复用参数重试。"
			record.Finished = time.Now().Unix()
			record.Files = nil
			s.save(record)
		}
		s.jobs[record.ID] = &task{job: record}
	}
}

func (s *Service) discardPartial(id string) {
	os.Remove(filepath.Join(s.dir, id+".input"))
	for i := 0; i < maxCount; i++ {
		os.Remove(filepath.Join(s.dir, fileName(id, i, "png")))
		os.Remove(filepath.Join(s.dir, fileName(id, i, "jpeg")))
	}
}

// Called under the scheduler lock. Active jobs and ongoing downloads/exports
// retain their files until their last reader releases them.
func (s *Service) pruneLocked() {
	if s.retentionDays <= 0 {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -s.retentionDays).Unix()
	for id, t := range s.jobs {
		if t.active() || t.readers != 0 || t.Finished >= cutoff {
			continue
		}
		for _, name := range t.Files {
			os.Remove(filepath.Join(s.dir, name))
		}
		os.Remove(filepath.Join(s.dir, id+".json"))
		delete(s.jobs, id)
	}
}
