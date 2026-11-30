package ocrqueue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func createSampleXLSX(t *testing.T, path, marker string) {
	t.Helper()
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()
	require.NoError(t, f.SetCellValue("Sheet1", "A1", marker))
	require.NoError(t, f.SaveAs(path))
}

func TestRegistry_LifecycleAndDeduplication(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "master_queue.xlsx")
	doc1 := filepath.Join(dir, "ocr_01.xlsx")
	doc1Copy := filepath.Join(dir, "ocr_01_copy.xlsx")
	createSampleXLSX(t, doc1, "doc-1")
	raw, err := os.ReadFile(doc1)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(doc1Copy, raw, 0o600))

	reg := NewRegistry(regPath)
	require.NoError(t, reg.Ensure())

	// 1. Первичное добавление → «Загружено».
	e1, added, err := reg.Enqueue(doc1)
	require.NoError(t, err)
	require.True(t, added)
	require.Equal(t, StatusLoaded, e1.Status)

	// 2. Повторное добавление того же пути → дубль отклонён.
	_, addedAgain, err := reg.Enqueue(doc1)
	require.NoError(t, err)
	require.False(t, addedAgain)

	// 3. Другой путь с тем же SHA-256 → дубль отклонён.
	_, addedCopy, err := reg.Enqueue(doc1Copy)
	require.NoError(t, err)
	require.False(t, addedCopy)

	// 4. Взятие в работу → «В обработке» и немедленное сохранение в Excel.
	claimed, ok, err := reg.ClaimNext(3)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StatusProcessing, claimed.Status)
	require.Equal(t, 1, claimed.Attempts)

	// Второй вызов ClaimNext не должен взять тот же файл повторно.
	_, ok2, err := reg.ClaimNext(3)
	require.NoError(t, err)
	require.False(t, ok2)

	// 5. Завершение → «Обработано».
	require.NoError(t, reg.MarkProcessed(doc1, "Создана накладная ПТ-000001"))

	entries, err := reg.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, StatusProcessed, entries[0].Status)
	require.Equal(t, "Создана накладная ПТ-000001", entries[0].Note)
}

func TestRegistry_RecoverStaleProcessing(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(filepath.Join(dir, "master.xlsx"))
	baseTime := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local)
	reg.nowFn = func() time.Time { return baseTime }

	f1 := filepath.Join(dir, "stuck.xlsx")
	createSampleXLSX(t, f1, "stuck")
	_, added, err := reg.Enqueue(f1)
	require.NoError(t, err)
	require.True(t, added)

	_, ok, err := reg.ClaimNext(5)
	require.NoError(t, err)
	require.True(t, ok)

	// Спустя 45 минут (lease = 30m) зависшая запись должна вернуться в «Загружено».
	reg.nowFn = func() time.Time { return baseTime.Add(45 * time.Minute) }
	recovered, err := reg.RecoverStale(30 * time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)

	entries, err := reg.List()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, StatusLoaded, entries[0].Status)
	require.Contains(t, entries[0].Note, "зависшего")
}

func TestRegistry_ConcurrentEnqueueSafety(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(filepath.Join(dir, "master.xlsx"))
	require.NoError(t, reg.Ensure())

	const n = 8
	paths := make([]string, n)
	for i := 0; i < n; i++ {
		paths[i] = filepath.Join(dir, fmt.Sprintf("f_%02d.xlsx", i))
		createSampleXLSX(t, paths[i], fmt.Sprintf("payload-%d", i))
	}

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(p string) {
			defer wg.Done()
			if _, _, err := reg.Enqueue(p); err != nil {
				errs <- err
			}
		}(paths[i])
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	entries, err := reg.List()
	require.NoError(t, err)
	require.Len(t, entries, n)
}

func TestWorker_RunOnce_PersistsProcessingAndIsolatesErrors(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(filepath.Join(dir, "master.xlsx"))
	badFile := filepath.Join(dir, "01_bad.xlsx")
	goodFile := filepath.Join(dir, "02_good.xlsx")
	createSampleXLSX(t, badFile, "bad")
	createSampleXLSX(t, goodFile, "good")

	_, _, err := reg.Enqueue(badFile)
	require.NoError(t, err)
	_, _, err = reg.Enqueue(goodFile)
	require.NoError(t, err)

	var seenStatusDuringHandle string
	w := NewWorker(reg, func(_ context.Context, entry Entry) (string, error) {
		if entry.FileName == "02_good.xlsx" {
			// Проверяем, что прямо во время обработки статус уже сохранён на диск как «В обработке».
			list, listErr := reg.List()
			require.NoError(t, listErr)
			for _, it := range list {
				if it.FileName == "02_good.xlsx" {
					seenStatusDuringHandle = it.Status
				}
			}
			return "Загружено накладных: 1", nil
		}
		return "", errors.New("ошибка сети OneBase")
	}, WorkerOptions{MaxAttempts: 2})

	stats, err := w.RunOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, stats.Processed)
	require.Equal(t, 1, stats.Failed)
	require.Equal(t, StatusProcessing, seenStatusDuringHandle)

	entries, err := reg.List()
	require.NoError(t, err)
	require.Len(t, entries, 2)
	// Файл с ошибкой не завис в «В обработке», а вернулся в «Загружено» с текстом ошибки и Attempts=1.
	require.Equal(t, StatusLoaded, entries[0].Status)
	require.Equal(t, 1, entries[0].Attempts)
	require.Contains(t, entries[0].Note, "ошибка сети OneBase")
	// Второй файл успешно обработан, несмотря на падение первого.
	require.Equal(t, StatusProcessed, entries[1].Status)
}

func TestWatcher_DetectsNewXLSXAndIgnoresTempAndMaster(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "master.xlsx")
	reg := NewRegistry(regPath)
	require.NoError(t, reg.Ensure())

	watcher := NewWatcher(dir, reg, WatcherOptions{
		StabilityDelay: 50 * time.Millisecond,
		ReadyTimeout:   3 * time.Second,
		RescanInterval: 200 * time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watcher.Run(ctx) }()

	// Временный файл Excel (~$) должен игнорироваться.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "~$lock.xlsx"), []byte("tmp"), 0o600))

	// Записываем полноценный .xlsx после старта watcher.
	time.Sleep(120 * time.Millisecond)
	incoming := filepath.Join(dir, "ocr_invoice.xlsx")
	createSampleXLSX(t, incoming, "invoice-data")

	require.Eventually(t, func() bool {
		list, err := reg.List()
		return err == nil && len(list) == 1 && list[0].FileName == "ocr_invoice.xlsx" && list[0].Status == StatusLoaded
	}, 4*time.Second, 80*time.Millisecond)

	cancel()
	<-done
}
