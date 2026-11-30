// Package ocrqueue реализует файловую очередь обработки Excel-отчётов OCR:
//   - главную Excel-таблицу (реестр файлов со статусами «Загружено», «В обработке», «Обработано»);
//   - мониторинг каталога новых .xlsx (fsnotify + проверка завершённости записи + дедупликация);
//   - фоновый обработчик и cron-планировщик (каждые 10 минут) с безопасной блокировкой файла
//     и восстановлением зависших записей.
package ocrqueue

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"
)

// Допустимые значения колонки «Состояние» в главной Excel-таблице.
const (
	StatusLoaded     = "Загружено"
	StatusProcessing = "В обработке"
	StatusProcessed  = "Обработано"
)

const (
	registrySheetName    = "Реестр файлов"
	defaultLockTimeout   = 15 * time.Second
	defaultLockStale     = 2 * time.Minute
	defaultStaleJobLease = 30 * time.Minute
	defaultMaxAttempts   = 5
	timeLayout           = "2006-01-02 15:04:05"
)

var (
	// ErrLockTimeout возвращается, если не удалось получить блокировку реестра за отведённое время.
	ErrLockTimeout = errors.New("ocrqueue: таймаут ожидания блокировки главного Excel-файла")
)

// Entry — одна строка главного Excel-реестра файлов.
type Entry struct {
	ID        string `json:"id"`
	FileName  string `json:"file_name"`
	FilePath  string `json:"file_path"`
	FileSize  int64  `json:"file_size"`
	SHA256    string `json:"sha256"`
	AddedAt   string `json:"added_at"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
	Attempts  int    `json:"attempts"`
	Note      string `json:"note"`
}

// Registry управляет главной Excel-таблицей очереди с межпроцессной блокировкой
// и атомарной перезаписью файла.
type Registry struct {
	Path        string
	LockTimeout time.Duration
	LockStale   time.Duration
	nowFn       func() time.Time
}

// NewRegistry создаёт менеджер главного Excel-реестра по указанному пути.
func NewRegistry(path string) *Registry {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return &Registry{
		Path:        path,
		LockTimeout: defaultLockTimeout,
		LockStale:   defaultLockStale,
		nowFn:       time.Now,
	}
}

func (r *Registry) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// Ensure создаёт главную Excel-таблицу с заголовками, если она ещё не существует.
func (r *Registry) Ensure() error {
	return r.withLock(func() error {
		if _, err := os.Stat(r.Path); err == nil {
			return nil
		}
		return r.saveLocked(nil)
	})
}

// List возвращает текущие строки реестра.
func (r *Registry) List() ([]Entry, error) {
	var out []Entry
	err := r.withLock(func() error {
		entries, err := r.loadLocked()
		if err != nil {
			return err
		}
		out = entries
		return nil
	})
	return out, err
}

// Enqueue добавляет новый Excel-файл в главную таблицу со статусом «Загружено».
// Возвращает added=false, если файл с тем же путём или SHA-256 уже есть в реестре.
func (r *Registry) Enqueue(filePath string) (entry Entry, added bool, err error) {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: путь %q: %w", filePath, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: stat %q: %w", abs, err)
	}
	if info.IsDir() {
		return Entry{}, false, fmt.Errorf("ocrqueue: %q является каталогом", abs)
	}
	hash, err := fileSHA256(abs)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: хеш %q: %w", abs, err)
	}

	err = r.withLock(func() error {
		entries, loadErr := r.loadLocked()
		if loadErr != nil {
			return loadErr
		}
		normNew := normalizePathKey(abs)
		for _, e := range entries {
			if normalizePathKey(e.FilePath) == normNew || (hash != "" && e.SHA256 == hash) {
				entry = e
				added = false
				return nil
			}
		}

		nowStr := r.now().Format(timeLayout)
		entry = Entry{
			ID:        fmt.Sprintf("%d", len(entries)+1),
			FileName:  filepath.Base(abs),
			FilePath:  abs,
			FileSize:  info.Size(),
			SHA256:    hash,
			AddedAt:   nowStr,
			Status:    StatusLoaded,
			UpdatedAt: nowStr,
			Attempts:  0,
			Note:      "",
		}
		entries = append(entries, entry)
		if saveErr := r.saveLocked(entries); saveErr != nil {
			return saveErr
		}
		added = true
		return nil
	})
	return entry, added, err
}

// RecoverStale возвращает в статус «Загружено» записи, зависшие в статусе
// «В обработке» дольше staleAfter (например, после аварийного завершения процесса).
func (r *Registry) RecoverStale(staleAfter time.Duration) (int, error) {
	if staleAfter <= 0 {
		staleAfter = defaultStaleJobLease
	}
	recovered := 0
	err := r.withLock(func() error {
		entries, loadErr := r.loadLocked()
		if loadErr != nil {
			return loadErr
		}
		cutoff := r.now().Add(-staleAfter)
		changed := false
		for i := range entries {
			if entries[i].Status != StatusProcessing {
				continue
			}
			upd, parseErr := time.ParseInLocation(timeLayout, entries[i].UpdatedAt, r.now().Location())
			if parseErr != nil || upd.Before(cutoff) {
				entries[i].Status = StatusLoaded
				entries[i].UpdatedAt = r.now().Format(timeLayout)
				entries[i].Note = appendNote(entries[i].Note, "возвращено из зависшего состояния «В обработке»")
				recovered++
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return r.saveLocked(entries)
	})
	return recovered, err
}

// ClaimNext находит первую запись со статусом «Загружено» (и числом попыток < maxAttempts),
// переводит её в статус «В обработке», увеличивает счётчик попыток и сразу сохраняет
// главную Excel-таблицу на диск. Если подходящих записей нет — возвращает (Entry{}, false, nil).
func (r *Registry) ClaimNext(maxAttempts int) (claimed Entry, ok bool, err error) {
	return r.ClaimNextExcluding(maxAttempts, nil)
}

// ClaimNextExcluding работает аналогично ClaimNext, но пропускает пути из exclude
// (ключи — normalizePathKey), чтобы файл, упавший в текущем тике, не повторялся
// мгновенно в цикле, а ждал следующего запуска по расписанию.
func (r *Registry) ClaimNextExcluding(maxAttempts int, exclude map[string]bool) (claimed Entry, ok bool, err error) {
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxAttempts
	}
	err = r.withLock(func() error {
		entries, loadErr := r.loadLocked()
		if loadErr != nil {
			return loadErr
		}
		for i := range entries {
			if entries[i].Status != StatusLoaded {
				continue
			}
			if entries[i].Attempts >= maxAttempts {
				continue
			}
			if len(exclude) > 0 && exclude[normalizePathKey(entries[i].FilePath)] {
				continue
			}
			entries[i].Status = StatusProcessing
			entries[i].Attempts++
			entries[i].UpdatedAt = r.now().Format(timeLayout)
			if saveErr := r.saveLocked(entries); saveErr != nil {
				return saveErr
			}
			claimed = entries[i]
			ok = true
			return nil
		}
		return nil
	})
	return claimed, ok, err
}

// MarkProcessed переводит запись в статус «Обработано» и сохраняет главную таблицу.
func (r *Registry) MarkProcessed(filePath, note string) error {
	return r.updateStatus(filePath, StatusProcessed, note)
}

// ReleaseOnError возвращает запись в статус «Загружено» с текстом ошибки,
// чтобы она не зависла в «В обработке» и могла быть повторена при следующем запуске
// (в пределах maxAttempts).
func (r *Registry) ReleaseOnError(filePath, errMsg string) error {
	return r.updateStatus(filePath, StatusLoaded, "Ошибка: "+strings.TrimSpace(errMsg))
}

func (r *Registry) updateStatus(filePath, status, note string) error {
	if status != StatusLoaded && status != StatusProcessing && status != StatusProcessed {
		return fmt.Errorf("ocrqueue: недопустимый статус %q", status)
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		abs = filePath
	}
	targetKey := normalizePathKey(abs)

	return r.withLock(func() error {
		entries, loadErr := r.loadLocked()
		if loadErr != nil {
			return loadErr
		}
		found := false
		for i := range entries {
			if normalizePathKey(entries[i].FilePath) == targetKey {
				entries[i].Status = status
				entries[i].UpdatedAt = r.now().Format(timeLayout)
				if strings.TrimSpace(note) != "" {
					entries[i].Note = strings.TrimSpace(note)
				}
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("ocrqueue: файл %q не найден в реестре", abs)
		}
		return r.saveLocked(entries)
	})
}

func (r *Registry) loadLocked() ([]Entry, error) {
	if _, err := os.Stat(r.Path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	var f *excelize.File
	var openErr error
	// На Windows антивирус или Excel могут на миллисекунды держать файл открытым.
	for attempt := 0; attempt < 5; attempt++ {
		f, openErr = excelize.OpenFile(r.Path)
		if openErr == nil {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
	}
	if openErr != nil {
		return nil, fmt.Errorf("ocrqueue: открыть реестр %q: %w", r.Path, openErr)
	}
	defer func() { _ = f.Close() }()

	sheet := registrySheetName
	if idx, _ := f.GetSheetIndex(sheet); idx < 0 {
		sheets := f.GetSheetList()
		if len(sheets) == 0 {
			return nil, nil
		}
		sheet = sheets[0]
	}

	rows, err := f.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("ocrqueue: прочитать строки реестра: %w", err)
	}
	if len(rows) <= 1 {
		return nil, nil
	}

	entries := make([]Entry, 0, len(rows)-1)
	for _, row := range rows[1:] {
		get := func(i int) string {
			if i < len(row) {
				return strings.TrimSpace(row[i])
			}
			return ""
		}
		fp := get(2)
		if fp == "" {
			continue
		}
		size, _ := strconv.ParseInt(get(3), 10, 64)
		attempts, _ := strconv.Atoi(get(8))
		status := get(6)
		if status != StatusLoaded && status != StatusProcessing && status != StatusProcessed {
			status = StatusLoaded
		}
		entries = append(entries, Entry{
			ID:        get(0),
			FileName:  get(1),
			FilePath:  fp,
			FileSize:  size,
			SHA256:    get(4),
			AddedAt:   get(5),
			Status:    status,
			UpdatedAt: get(7),
			Attempts:  attempts,
			Note:      get(9),
		})
	}
	return entries, nil
}

func (r *Registry) saveLocked(entries []Entry) error {
	dir := filepath.Dir(r.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("ocrqueue: создать каталог %q: %w", dir, err)
	}

	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	if err := f.SetSheetName("Sheet1", registrySheetName); err != nil {
		return err
	}

	headers := []string{
		"ID", "Имя файла", "Путь к файлу", "Размер (байт)", "SHA-256",
		"Дата добавления", "Состояние", "Дата изменения", "Попыток", "Последняя ошибка / Комментарий",
	}

	borders := []excelize.Border{
		{Type: "left", Color: "CBD5E1", Style: 1},
		{Type: "right", Color: "CBD5E1", Style: 1},
		{Type: "top", Color: "CBD5E1", Style: 1},
		{Type: "bottom", Color: "CBD5E1", Style: 1},
	}
	headerStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"E2E8F0"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "0F172A"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center", WrapText: true},
		Border:    borders,
	})
	cellStyle, _ := f.NewStyle(&excelize.Style{
		Alignment: &excelize.Alignment{Vertical: "top"},
		Border:    borders,
	})
	loadedStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"DBEAFE"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "1E40AF"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})
	procStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"FEF3C7"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "92400E"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})
	doneStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"DCFCE7"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "166534"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})

	for ci, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(ci+1, 1)
		if err := f.SetCellValue(registrySheetName, cell, h); err != nil {
			return err
		}
		_ = f.SetCellStyle(registrySheetName, cell, cell, headerStyle)
	}
	_ = f.SetRowHeight(registrySheetName, 1, 24)
	_ = f.SetPanes(registrySheetName, &excelize.Panes{
		Freeze:      true,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})

	for i, e := range entries {
		row := i + 2
		vals := []any{
			e.ID, e.FileName, e.FilePath, e.FileSize, e.SHA256,
			e.AddedAt, e.Status, e.UpdatedAt, e.Attempts, e.Note,
		}
		for ci, v := range vals {
			cell, _ := excelize.CoordinatesToCellName(ci+1, row)
			if err := f.SetCellValue(registrySheetName, cell, v); err != nil {
				return err
			}
			st := cellStyle
			if ci == 6 {
				switch e.Status {
				case StatusLoaded:
					st = loadedStyle
				case StatusProcessing:
					st = procStyle
				case StatusProcessed:
					st = doneStyle
				}
			}
			_ = f.SetCellStyle(registrySheetName, cell, cell, st)
		}
		_ = f.SetRowHeight(registrySheetName, row, 20)
	}

	widths := map[string]float64{
		"A": 8, "B": 28, "C": 52, "D": 15, "E": 18,
		"F": 20, "G": 16, "H": 20, "I": 10, "J": 46,
	}
	for col, w := range widths {
		_ = f.SetColWidth(registrySheetName, col, col, w)
	}

	// Атомарная запись через временный файл в том же каталоге + retry на Windows.
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp.xlsx", filepath.Base(r.Path), randHex(6)))
	if err := f.SaveAs(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ocrqueue: сохранить временный файл реестра: %w", err)
	}

	var renameErr error
	for attempt := 0; attempt < 8; attempt++ {
		renameErr = os.Rename(tmpPath, r.Path)
		if renameErr == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 60 * time.Millisecond)
	}
	_ = os.Remove(tmpPath)
	return fmt.Errorf("ocrqueue: заменить главный Excel-файл %q: %w", r.Path, renameErr)
}

// withLock захватывает межпроцессную файловую блокировку <registry>.lock
// с ожиданием и очисткой устаревших lock-файлов.
func (r *Registry) withLock(fn func() error) error {
	dir := filepath.Dir(r.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("ocrqueue: создать каталог для блокировки %q: %w", dir, err)
	}
	lockPath := r.Path + ".lock"
	timeout := r.LockTimeout
	if timeout <= 0 {
		timeout = defaultLockTimeout
	}
	stale := r.LockStale
	if stale <= 0 {
		stale = defaultLockStale
	}

	deadline := time.Now().Add(timeout)
	for {
		lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintf(lf, "pid=%d time=%s\n", os.Getpid(), time.Now().Format(time.RFC3339))
			_ = lf.Close()
			defer func() { _ = os.Remove(lockPath) }()
			return fn()
		}
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("ocrqueue: ошибка создания блокировки %q: %w", lockPath, err)
		}
		// Проверяем, не остался ли lock-файл после аварийного падения процесса.
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > stale {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return ErrLockTimeout
		}
		time.Sleep(40 * time.Millisecond)
	}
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

func normalizePathKey(p string) string {
	clean := filepath.Clean(p)
	return strings.ToLower(clean)
}

func appendNote(existing, extra string) string {
	existing = strings.TrimSpace(existing)
	extra = strings.TrimSpace(extra)
	if existing == "" {
		return extra
	}
	if extra == "" {
		return existing
	}
	return existing + "; " + extra
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
