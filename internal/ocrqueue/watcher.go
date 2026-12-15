package ocrqueue

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/xuri/excelize/v2"
)

// Logf — функция логирования событий очереди и монитора.
type Logf func(format string, args ...any)

// WatcherOptions задаёт параметры мониторинга каталога новых Excel-файлов.
type WatcherOptions struct {
	StabilityDelay  time.Duration // пауза между проверками стабильности размера файла (по умолчанию 400ms)
	ReadyTimeout    time.Duration // максимум ожидания завершения записи файла на диск (по умолчанию 30s)
	RescanInterval  time.Duration // страховочный периодический скан каталога (по умолчанию 1m)
	Logf            Logf
}

// Watcher отслеживает появление новых .xlsx-файлов после OCR в каталоге InboxDir
// и автоматически добавляет их в главный Excel-реестр со статусом «Загружено».
type Watcher struct {
	InboxDir string
	Registry *Registry
	opts     WatcherOptions

	mu       sync.Mutex
	inFlight map[string]struct{}
	wg       sync.WaitGroup
}

// NewWatcher создаёт монитор каталога inboxDir, привязанный к реестру reg.
func NewWatcher(inboxDir string, reg *Registry, opts WatcherOptions) *Watcher {
	abs, err := filepath.Abs(inboxDir)
	if err == nil {
		inboxDir = abs
	}
	if opts.StabilityDelay <= 0 {
		opts.StabilityDelay = 400 * time.Millisecond
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = 30 * time.Second
	}
	if opts.RescanInterval <= 0 {
		opts.RescanInterval = time.Minute
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Watcher{
		InboxDir: inboxDir,
		Registry: reg,
		opts:     opts,
		inFlight: make(map[string]struct{}),
	}
}

// ScanOnce однократно сканирует InboxDir и регистрирует все готовые новые .xlsx-файлы.
func (w *Watcher) ScanOnce(ctx context.Context) (added int, err error) {
	if err := os.MkdirAll(w.InboxDir, 0o750); err != nil {
		return 0, fmt.Errorf("ocrqueue: создать каталог %q: %w", w.InboxDir, err)
	}
	entries, err := os.ReadDir(w.InboxDir)
	if err != nil {
		return 0, fmt.Errorf("ocrqueue: прочитать каталог %q: %w", w.InboxDir, err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		if ctx.Err() != nil {
			return added, ctx.Err()
		}
		full := filepath.Join(w.InboxDir, name)
		if !w.isCandidateFile(full) {
			continue
		}
		ok, handleErr := w.registerIfReady(ctx, full)
		if handleErr != nil {
			w.opts.Logf("ocrqueue: пропуск %s: %v", name, handleErr)
			continue
		}
		if ok {
			added++
		}
	}
	return added, nil
}

// Run запускает непрерывный мониторинг каталога через fsnotify и страховочный
// периодический скан до отмены ctx.
func (w *Watcher) Run(ctx context.Context) error {
	if err := os.MkdirAll(w.InboxDir, 0o750); err != nil {
		return fmt.Errorf("ocrqueue: создать каталог %q: %w", w.InboxDir, err)
	}
	if err := w.Registry.Ensure(); err != nil {
		return err
	}

	// Сначала регистрируем файлы, уже лежащие в папке.
	if added, err := w.ScanOnce(ctx); err != nil && ctx.Err() == nil {
		w.opts.Logf("ocrqueue: первичный скан: %v", err)
	} else if added > 0 {
		w.opts.Logf("ocrqueue: первичный скан добавил файлов: %d", added)
	}

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("ocrqueue: создать fsnotify watcher: %w", err)
	}
	defer w.wg.Wait()
	defer func() { _ = fw.Close() }()

	if err := fw.Add(w.InboxDir); err != nil {
		return fmt.Errorf("ocrqueue: подписаться на %q: %w", w.InboxDir, err)
	}

	ticker := time.NewTicker(w.opts.RescanInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case ev, ok := <-fw.Events:
			if !ok {
				return nil
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename) == 0 {
				continue
			}
			if !w.isCandidateFile(ev.Name) {
				continue
			}
			w.handleEventAsync(ctx, ev.Name)

		case watchErr, ok := <-fw.Errors:
			if !ok {
				return nil
			}
			w.opts.Logf("ocrqueue: ошибка fsnotify: %v", watchErr)

		case <-ticker.C:
			if added, scanErr := w.ScanOnce(ctx); scanErr != nil && ctx.Err() == nil {
				w.opts.Logf("ocrqueue: плановый скан: %v", scanErr)
			} else if added > 0 {
				w.opts.Logf("ocrqueue: плановый скан добавил файлов: %d", added)
			}
		}
	}
}

func (w *Watcher) handleEventAsync(ctx context.Context, path string) {
	if ctx.Err() != nil {
		return
	}
	key := normalizePathKey(path)
	w.mu.Lock()
	if _, busy := w.inFlight[key]; busy {
		w.mu.Unlock()
		return
	}
	w.inFlight[key] = struct{}{}
	w.mu.Unlock()

	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		defer func() {
			w.mu.Lock()
			delete(w.inFlight, key)
			w.mu.Unlock()
		}()
		added, err := w.registerIfReady(ctx, path)
		if err != nil && ctx.Err() == nil {
			w.opts.Logf("ocrqueue: файл %s не добавлен: %v", filepath.Base(path), err)
			return
		}
		if added {
			w.opts.Logf("ocrqueue: добавлен новый файл в реестр (%s): %s", StatusLoaded, filepath.Base(path))
		}
	}()
}

func (w *Watcher) isCandidateFile(path string) bool {
	base := filepath.Base(path)
	if base == "" || strings.HasPrefix(base, "~$") || strings.HasPrefix(base, ".") {
		return false
	}
	if !strings.EqualFold(filepath.Ext(base), ".xlsx") {
		return false
	}
	if strings.HasSuffix(strings.ToLower(base), ".tmp.xlsx") {
		return false
	}
	abs, err := filepath.Abs(path)
	if err == nil && normalizePathKey(abs) == normalizePathKey(w.Registry.Path) {
		// Никогда не добавляем сам главный Excel-реестр в очередь.
		return false
	}
	return true
}

func (w *Watcher) registerIfReady(ctx context.Context, path string) (bool, error) {
	if err := waitForCompleteXLSX(ctx, path, w.opts.StabilityDelay, w.opts.ReadyTimeout); err != nil {
		return false, err
	}
	_, added, err := w.Registry.Enqueue(path)
	return added, err
}

// waitForCompleteXLSX ожидает, пока файл перестанет расти в размере и сможет
// корректно открыться как валидный ZIP/XLSX (гарантия завершённости записи на диск).
func waitForCompleteXLSX(ctx context.Context, path string, stabilityDelay, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var prevSize int64 = -1
	var prevMod time.Time
	stableHits := 0

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("файл исчез до завершения записи: %w", err)
			}
		} else if info.Size() > 0 {
			if info.Size() == prevSize && info.ModTime().Equal(prevMod) {
				stableHits++
			} else {
				prevSize = info.Size()
				prevMod = info.ModTime()
				stableHits = 0
			}
			if stableHits >= 1 && isReadableXLSX(path) {
				return nil
			}
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("файл %q не стал валидным .xlsx за %s", filepath.Base(path), timeout)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stabilityDelay):
		}
	}
}

func isReadableXLSX(path string) bool {
	f, err := excelize.OpenFile(path, excelize.Options{
		UnzipSizeLimit:    32 << 20,
		UnzipXMLSizeLimit: 32 << 20,
	})
	if err != nil {
		return false
	}
	sheets := f.GetSheetList()
	_ = f.Close()
	return len(sheets) > 0
}
