package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ivantit66/onebase/internal/ocrqueue"
	"github.com/ivantit66/onebase/internal/project"
	"github.com/ivantit66/onebase/internal/ui"
	"github.com/spf13/cobra"
)

var ocrWatchCmd = &cobra.Command{
	Use:   "watch",
	Short: "Мониторинг папки OCR Excel-файлов + регламентная загрузка в OneBase (каждые 10 минут)",
	Long: `Запускает автоматический пайплайн учёта и загрузки Excel-файлов после OCR:
1. Отслеживает появление новых .xlsx в каталоге --inbox (fsnotify + проверка
   завершённости записи + защита от дублей) и сразу вносит их в главную
   Excel-таблицу (--registry) со статусом «Загружено».
2. По расписанию (по умолчанию каждые 10 минут: "*/10 * * * *") берёт строки
   со статусом «Загружено», переводит в «В обработке» с сохранением реестра,
   запускает обработку загрузки в OneBase и по завершении ставит «Обработано».

Примеры:
  onebase ocr watch --inbox ./ocr_out --registry ./ocr_registry.xlsx \
    --project ./examples/trade --sqlite data.db --set ПроводитьДокументы=true

  # Однократный проход (скан папки + обработка всех «Загружено»):
  onebase ocr watch --inbox ./ocr_out --registry ./ocr_registry.xlsx \
    --project ./examples/trade --sqlite data.db --run-once`,
	RunE: runOCRWatch,
}

func init() {
	addBaseFlags(ocrWatchCmd)
	ocrWatchCmd.Flags().String("inbox", "", "каталог с поступающими Excel-файлами после OCR (обязательно)")
	ocrWatchCmd.Flags().String("registry", "", "путь к главной Excel-таблице реестра (по умолчанию <inbox>/ocr_registry.xlsx)")
	ocrWatchCmd.Flags().String("proc", "ЗагрузкаНакладныхИзExcel", "имя обработки OneBase для загрузки файла")
	ocrWatchCmd.Flags().String("file-param", "ФайлExcel", "имя двоичного параметра обработки для передачи пути .xlsx")
	ocrWatchCmd.Flags().StringArray("set", nil, "дополнительный параметр обработки: ключ=значение (можно несколько)")
	ocrWatchCmd.Flags().String("schedule", ocrqueue.DefaultCronSpec, "cron-расписание регламентного задания (по умолчанию каждые 10 минут)")
	ocrWatchCmd.Flags().Int("stale-minutes", 30, "таймаут (мин), после которого запись «В обработке» считается зависшей и возвращается в «Загружено»")
	ocrWatchCmd.Flags().Int("max-attempts", 5, "максимум попыток обработки одного файла")
	ocrWatchCmd.Flags().Bool("run-once", false, "выполнить один скан каталога и один проход обработки очереди, затем завершиться")
	ocrCmd.AddCommand(ocrWatchCmd)
}

func runOCRWatch(cmd *cobra.Command, _ []string) error {
	inboxDir, _ := cmd.Flags().GetString("inbox")
	if strings.TrimSpace(inboxDir) == "" {
		return fmt.Errorf("укажите --inbox <каталог с Excel-файлами OCR>")
	}
	registryPath, _ := cmd.Flags().GetString("registry")
	if strings.TrimSpace(registryPath) == "" {
		registryPath = filepath.Join(inboxDir, "ocr_registry.xlsx")
	}
	procName, _ := cmd.Flags().GetString("proc")
	fileParam, _ := cmd.Flags().GetString("file-param")
	schedule, _ := cmd.Flags().GetString("schedule")
	staleMinutes, _ := cmd.Flags().GetInt("stale-minutes")
	maxAttempts, _ := cmd.Flags().GetInt("max-attempts")
	runOnce, _ := cmd.Flags().GetBool("run-once")
	strParams := parseKeyVals(cmd, "set")

	bc, err := resolveBase(cmd)
	if err != nil {
		return err
	}
	defer bc.Cleanup()

	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := bc.OpenDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()

	proj, err := project.Load(bc.Dir)
	if err != nil {
		return fmt.Errorf("load project: %w", err)
	}
	defer proj.Close()

	if appCfg, cfgErr := project.LoadConfig(bc.Dir); cfgErr == nil {
		if err := applyFileStorageS3(db, appCfg); err != nil {
			return err
		}
	}
	if err := db.EnsureAuditSchema(ctx); err != nil {
		return fmt.Errorf("audit schema: %w", err)
	}
	if err := db.EnsureStageHistorySchema(ctx); err != nil {
		return fmt.Errorf("stage history schema: %w", err)
	}

	logf := func(format string, args ...any) {
		outf("[%s] "+format+"\n", append([]any{time.Now().Format("15:04:05")}, args...)...)
	}

	reg := ocrqueue.NewRegistry(registryPath)
	if err := reg.Ensure(); err != nil {
		return err
	}

	srv, srvReg, err := ui.NewOfflineServer(proj, db)
	if err != nil {
		return fmt.Errorf("init offline runtime: %w", err)
	}
	defer srv.Close()

	var runMu sync.Mutex
	handler := func(callCtx context.Context, entry ocrqueue.Entry) (string, error) {
		fileParams := map[string]string{fileParam: entry.FilePath}
		runMu.Lock()
		msgs, runErr, callErr := srv.RunProcessor(callCtx, srvReg, procName, strParams, fileParams, nil)
		runMu.Unlock()
		if callErr != nil {
			return "", callErr
		}
		if runErr != nil {
			return "", runErr
		}
		for _, m := range msgs {
			logf("  %s: %s", entry.FileName, m)
		}
		if len(msgs) > 0 {
			return msgs[len(msgs)-1], nil
		}
		return "Успешно загружено в OneBase", nil
	}

	watcher := ocrqueue.NewWatcher(inboxDir, reg, ocrqueue.WatcherOptions{Logf: logf})
	worker := ocrqueue.NewWorker(reg, handler, ocrqueue.WorkerOptions{
		StaleTimeout: time.Duration(staleMinutes) * time.Minute,
		MaxAttempts:  maxAttempts,
		Logf:         logf,
	})

	if runOnce {
		added, err := watcher.ScanOnce(ctx)
		if err != nil {
			return err
		}
		logf("Сканирование %q: добавлено новых файлов %d", inboxDir, added)
		stats, err := worker.RunOnce(ctx)
		if err != nil {
			return err
		}
		logf("Проход завершён: обработано %d, ошибок %d, восстановлено зависших %d", stats.Processed, stats.Failed, stats.Recovered)
		return nil
	}

	logf("Старт OCR-пайплайна: inbox=%q, registry=%q, proc=%q, schedule=%q", inboxDir, registryPath, procName, schedule)
	errCh := make(chan error, 2)
	go func() { errCh <- watcher.Run(ctx) }()
	go func() { errCh <- worker.RunCron(ctx, schedule, true) }()

	err = <-errCh
	stop()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
