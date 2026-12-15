package ocrqueue

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRegistry_StatusErrorExhaustion_And_LockedShowcaseFallback(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "master.xlsx")
	reg := NewRegistry(regPath)
	baseTime := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	reg.nowFn = func() time.Time { return baseTime }
	require.NoError(t, reg.Ensure())

	badDoc := filepath.Join(dir, "doc_fail.xlsx")
	createSampleXLSX(t, badDoc, "payload")
	_, added, err := reg.Enqueue(badDoc)
	require.NoError(t, err)
	require.True(t, added)

	// Блокируем витринный master.xlsx открытым дескриптором (эмуляция открытого Excel на Windows).
	fLock, openErr := os.OpenFile(regPath, os.O_RDONLY, 0)
	require.NoError(t, openErr)
	defer func() { _ = fLock.Close() }()

	// 1-я попытка падает -> StatusLoaded, Attempts=1.
	claimed, ok, err := reg.ClaimNext(2)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, 1, claimed.Attempts)
	require.NoError(t, reg.ReleaseOnError(badDoc, "network timeout"))

	list, err := reg.List()
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, StatusLoaded, list[0].Status)

	// 2-я попытка достигает maxAttempts=2 -> переход в терминальный StatusError ("Ошибка").
	claimed2, ok2, err := reg.ClaimNext(2)
	require.NoError(t, err)
	require.True(t, ok2)
	require.Equal(t, 2, claimed2.Attempts)
	require.NoError(t, reg.ReleaseOnError(badDoc, "fatal schema error"))

	list, err = reg.List()
	require.NoError(t, err)
	require.Equal(t, StatusError, list[0].Status)

	// ClaimNext больше не должен брать исчерпанную запись.
	_, ok3, err := reg.ClaimNext(2)
	require.NoError(t, err)
	require.False(t, ok3)

	// Повторная постановка того же файла не должна плодить дубль даже при заблокированном .xlsx.
	_, addedAgain, err := reg.Enqueue(badDoc)
	require.NoError(t, err)
	require.False(t, addedAgain)

	// Проверка RecoverStale при исчерпанном лимите попыток:
	stuckDoc := filepath.Join(dir, "stuck_exhausted.xlsx")
	createSampleXLSX(t, stuckDoc, "stuck-2")
	_, added, err = reg.Enqueue(stuckDoc)
	require.NoError(t, err)
	require.True(t, added)
	_, ok, err = reg.ClaimNext(1)
	require.NoError(t, err)
	require.True(t, ok)

	reg.nowFn = func() time.Time { return baseTime.Add(2 * time.Hour) }
	recovered, err := reg.RecoverStale(30 * time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)

	list, err = reg.List()
	require.NoError(t, err)
	require.Equal(t, StatusError, list[1].Status)
}

func TestRegistry_ConcurrentClaimAndMarkProcessed(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(filepath.Join(dir, "concurrent_master.xlsx"))
	require.NoError(t, reg.Ensure())

	const total = 12
	for i := 0; i < total; i++ {
		p := filepath.Join(dir, fmt.Sprintf("item_%02d.xlsx", i))
		createSampleXLSX(t, p, fmt.Sprintf("data-%d", i))
		_, added, err := reg.Enqueue(p)
		require.NoError(t, err)
		require.True(t, added)
	}

	var mu sync.Mutex
	claimedCount := 0
	var wg sync.WaitGroup
	errs := make(chan error, 6)

	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				e, ok, err := reg.ClaimNext(3)
				if err != nil {
					errs <- err
					return
				}
				if !ok {
					return
				}
				if err := reg.MarkProcessed(e.FilePath, "ok"); err != nil {
					errs <- err
					return
				}
				mu.Lock()
				claimedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, total, claimedCount)
}
