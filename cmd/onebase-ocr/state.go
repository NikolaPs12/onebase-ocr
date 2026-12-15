package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ProcessedEntry фиксирует сведения об уже обработанном файле при отсутствии archive_dir.
type ProcessedEntry struct {
	RelPath     string `json:"rel_path"`
	SHA256      string `json:"sha256"`
	Size        int64  `json:"size"`
	ModTimeNano int64  `json:"mod_time_nano"`
	ProcessedAt string `json:"processed_at"`
	OutputFile  string `json:"output_file,omitempty"`
	Status      string `json:"status"`
}

// FailedEntry хранит метаданные исходного файла, завершившегося ошибкой при
// отсутствии (или ошибке записи) error_dir, чтобы не повторять сбой при перезапусках.
type FailedEntry struct {
	RelPath     string `json:"rel_path"`
	Size        int64  `json:"size"`
	ModTimeNano int64  `json:"mod_time_nano"`
	FailedAt    string `json:"failed_at"`
}

type processedStateFile struct {
	Version int                       `json:"version"`
	Files   map[string]ProcessedEntry `json:"files"`
	Failed  map[string]FailedEntry    `json:"failed,omitempty"`
}

// ProcessedStore ведёт лёгкий учёт обработанных и сбойных исходников в processed.json,
// чтобы при повторном запуске без archive_dir (или при сбое переноса) не тратить токены.
type ProcessedStore struct {
	mu      sync.Mutex
	path    string
	entries map[string]ProcessedEntry
	failed  map[string]FailedEntry
}

// LoadProcessedStore загружает существующий файл состояния или создаёт пустой в памяти.
func LoadProcessedStore(path string) (*ProcessedStore, error) {
	st := &ProcessedStore{
		path:    path,
		entries: make(map[string]ProcessedEntry),
		failed:  make(map[string]FailedEntry),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return nil, fmt.Errorf("не удалось прочитать файл состояния %q: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return st, nil
	}
	var disk processedStateFile
	if err := json.Unmarshal(raw, &disk); err != nil {
		return nil, fmt.Errorf("ошибка разбора файла состояния %q: %w", path, err)
	}
	for k, v := range disk.Files {
		st.entries[k] = v
	}
	for k, v := range disk.Failed {
		st.failed[k] = v
	}
	return st, nil
}

func stateKey(absPath, inputDir string) (key string, rel string) {
	rel = absPath
	if inputDir != "" {
		if r, err := filepath.Rel(inputDir, absPath); err == nil {
			rel = r
		}
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	key = rel
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key, rel
}

// IsProcessed возвращает true, если файл уже был успешно обработан и его содержимое
// (SHA-256) не изменилось.
func (s *ProcessedStore) IsProcessed(absPath, inputDir string) (bool, error) {
	if s == nil {
		return false, nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return false, err
	}

	key, _ := stateKey(absPath, inputDir)
	s.mu.Lock()
	entry, ok := s.entries[key]
	s.mu.Unlock()
	if !ok {
		return false, nil
	}

	if entry.Size == info.Size() && entry.ModTimeNano == info.ModTime().UnixNano() {
		return true, nil
	}

	sum, err := fileSHA256(absPath)
	if err != nil {
		return false, err
	}
	if sum != entry.SHA256 {
		return false, nil
	}

	// Содержимое то же (изменился только mtime) — обновляем кэш размера/времени.
	s.mu.Lock()
	entry.Size = info.Size()
	entry.ModTimeNano = info.ModTime().UnixNano()
	s.entries[key] = entry
	s.mu.Unlock()
	return true, nil
}

// MarkProcessed записывает хэш и метаданные файла и сохраняет файл состояния на диск.
func (s *ProcessedStore) MarkProcessed(absPath, inputDir, outputFile, status string, now time.Time) error {
	if s == nil {
		return nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	sum, err := fileSHA256(absPath)
	if err != nil {
		return err
	}
	key, rel := stateKey(absPath, inputDir)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.entries[key] = ProcessedEntry{
		RelPath:     rel,
		SHA256:      sum,
		Size:        info.Size(),
		ModTimeNano: info.ModTime().UnixNano(),
		ProcessedAt: now.UTC().Format(time.RFC3339),
		OutputFile:  outputFile,
		Status:      status,
	}
	delete(s.failed, key)

	return s.saveLocked()
}

// IsFailed возвращает true, если файл ранее упал с ошибкой и с тех пор не менялся.
func (s *ProcessedStore) IsFailed(absPath, inputDir string) bool {
	if s == nil {
		return false
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return false
	}
	key, _ := stateKey(absPath, inputDir)
	s.mu.Lock()
	entry, ok := s.failed[key]
	s.mu.Unlock()
	return ok && entry.Size == info.Size() && entry.ModTimeNano == info.ModTime().UnixNano()
}

// MarkFailed сохраняет на диск отпечаток сбойного файла, чтобы watch не зацикливался.
func (s *ProcessedStore) MarkFailed(absPath, inputDir string, now time.Time) error {
	if s == nil {
		return nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return err
	}
	key, rel := stateKey(absPath, inputDir)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed[key] = FailedEntry{
		RelPath:     rel,
		Size:        info.Size(),
		ModTimeNano: info.ModTime().UnixNano(),
		FailedAt:    now.UTC().Format(time.RFC3339),
	}
	return s.saveLocked()
}

func (s *ProcessedStore) saveLocked() error {
	disk := processedStateFile{
		Version: 1,
		Files:   s.entries,
		Failed:  s.failed,
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path, raw)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
