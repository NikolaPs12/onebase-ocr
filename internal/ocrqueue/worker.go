package ocrqueue

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

// DefaultCronSpec — расписание регламентного задания по умолчанию (каждые 10 минут).
const DefaultCronSpec = "*/10 * * * *"

// Handler обрабатывает один Excel-файл из очереди (например, загружает его в OneBase)
// и возвращает краткий комментарий результата для записи в главный реестр.
type Handler func(ctx context.Context, entry Entry) (note string, err error)

// WorkerOptions задаёт параметры регламентного обработчика очереди.
type WorkerOptions struct {
	StaleTimeout time.Duration // через сколько «В обработке» считается зависшим (по умолчанию 30m)
	MaxAttempts  int           // максимум попыток для одного файла (по умолчанию 5)
	Logf         Logf
}

// RunStats — статистика одного прохода регламентного задания.
type RunStats struct {
	Recovered int
	Processed int
	Failed    int
}

// Worker исполняет регламентное задание по обработке очереди из главной Excel-таблицы.
type Worker struct {
	Registry *Registry
	Handler  Handler
	opts     WorkerOptions
	running  atomic.Bool
}

// NewWorker создаёт регламентный обработчик очереди.
func NewWorker(reg *Registry, handler Handler, opts WorkerOptions) *Worker {
	if opts.StaleTimeout <= 0 {
		opts.StaleTimeout = defaultStaleJobLease
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Worker{
		Registry: reg,
		Handler:  handler,
		opts:     opts,
	}
}

// RunOnce выполняет один полный проход регламентного задания:
//  1. восстанавливает зависшие «В обработке» записи старше StaleTimeout;
//  2. по одной забирает записи со статусом «Загружено», переводя в «В обработке»
//     с немедленным сохранением главной таблицы;
//  3. вызывает Handler; при успехе ставит «Обработано», при ошибке — логирует
//     и возвращает статус «Загружено» с текстом ошибки, не останавливая остальные файлы.
func (w *Worker) RunOnce(ctx context.Context) (RunStats, error) {
	if w.Handler == nil {
		return RunStats{}, fmt.Errorf("ocrqueue: не задан обработчик файлов")
	}
	// Защита от наложения тиков, если предыдущий запуск ещё работает.
	if !w.running.CompareAndSwap(false, true) {
		w.opts.Logf("ocrqueue: предыдущий прогон регламентного задания ещё выполняется — пропуск")
		return RunStats{}, nil
	}
	defer w.running.Store(false)

	var stats RunStats
	if err := w.Registry.Ensure(); err != nil {
		return stats, err
	}

	recovered, err := w.Registry.RecoverStale(w.opts.StaleTimeout)
	if err != nil {
		w.opts.Logf("ocrqueue: ошибка восстановления зависших записей: %v", err)
	} else if recovered > 0 {
		stats.Recovered = recovered
		w.opts.Logf("ocrqueue: восстановлено зависших записей из «В обработке»: %d", recovered)
	}

	attempted := make(map[string]bool)
	for {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		entry, ok, err := w.Registry.ClaimNextExcluding(w.opts.MaxAttempts, attempted)
		if err != nil {
			return stats, err
		}
		if !ok {
			break
		}
		attempted[normalizePathKey(entry.FilePath)] = true

		w.opts.Logf("ocrqueue: взято в работу [%s] %s (попытка %d/%d)", entry.ID, entry.FileName, entry.Attempts, w.opts.MaxAttempts)
		note, handleErr := w.safeHandle(ctx, entry)
		if handleErr != nil {
			stats.Failed++
			w.opts.Logf("ocrqueue: ошибка обработки %s: %v", entry.FileName, handleErr)
			if relErr := w.Registry.ReleaseOnError(entry.FilePath, handleErr.Error()); relErr != nil {
				w.opts.Logf("ocrqueue: не удалось вернуть статус для %s: %v", entry.FileName, relErr)
			}
			continue
		}

		if note == "" {
			note = "Успешно загружено в OneBase"
		}
		if markErr := w.Registry.MarkProcessed(entry.FilePath, note); markErr != nil {
			stats.Failed++
			w.opts.Logf("ocrqueue: не удалось поставить статус «Обработано» для %s: %v", entry.FileName, markErr)
			continue
		}
		stats.Processed++
		w.opts.Logf("ocrqueue: обработан %s — %s", entry.FileName, note)
	}

	return stats, nil
}

func (w *Worker) safeHandle(ctx context.Context, entry Entry) (note string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("паника при обработке %s: %v", entry.FileName, rec)
		}
	}()
	return w.Handler(ctx, entry)
}

// RunCron запускает RunOnce по cron-расписанию (по умолчанию каждые 10 минут: "*/10 * * * *")
// до отмены ctx. Если runImmediately == true, первый проход выполняется сразу при старте.
func (w *Worker) RunCron(ctx context.Context, cronSpec string, runImmediately bool) error {
	if cronSpec == "" {
		cronSpec = DefaultCronSpec
	}
	c := cron.New()
	_, err := c.AddFunc(cronSpec, func() {
		if ctx.Err() != nil {
			return
		}
		if _, runErr := w.RunOnce(ctx); runErr != nil && ctx.Err() == nil {
			w.opts.Logf("ocrqueue: ошибка регламентного запуска: %v", runErr)
		}
	})
	if err != nil {
		return fmt.Errorf("ocrqueue: некорректное расписание cron %q: %w", cronSpec, err)
	}

	if runImmediately {
		if _, runErr := w.RunOnce(ctx); runErr != nil && ctx.Err() == nil {
			w.opts.Logf("ocrqueue: ошибка первичного запуска: %v", runErr)
		}
	}

	c.Start()
	w.opts.Logf("ocrqueue: регламентное задание запущено по расписанию %q", cronSpec)
	<-ctx.Done()
	stopCtx := c.Stop()
	<-stopCtx.Done()
	return ctx.Err()
}
