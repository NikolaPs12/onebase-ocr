package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/ivantit66/onebase/internal/llm"
)

func main() {
	os.Exit(runMain(os.Args[1:], os.Stdout, os.Stderr))
}

func runMain(args []string, stdout, stderr io.Writer) int {
	var (
		configPath      string
		inPath          string
		outPath         string
		archivePath     string
		errorsPath      string
		llmConfigPath   string
		watchFlag       bool
		onceFlag        bool
		recursiveFlag   bool
		concurrencyFlag int
		pollFlag        int
		modeFlag        string
		writeJSONFlag   bool
		strictFlag      bool
		forceVisionFlag bool
		hybridPDFFlag   bool
		twoStageFlag    bool
		verifyOCRFlag   bool
		algoFlag        bool
		ocrQualityFlag  string
		profileFlag     string
		quietFlag       bool
		noPauseFlag     bool
		pauseFlag       bool
	)

	fs := flag.NewFlagSet("onebase-ocr", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", "", "путь к JSON-конфигурации (по умолчанию ocr-config.json рядом с .exe)")
	fs.StringVar(&inPath, "in", "", "папка (или файл) с входящими документами PNG/JPEG/WEBP/PDF")
	fs.StringVar(&outPath, "out", "", "папка для готовых отчётов .xlsx (и .json)")
	fs.StringVar(&archivePath, "archive", "", "папка архива для успешно обработанных исходников")
	fs.StringVar(&errorsPath, "errors", "", "папка для ошибочных исходников")
	fs.StringVar(&llmConfigPath, "llm-config", "", "путь к JSON-файлу конфигурации llm.Config")
	fs.BoolVar(&watchFlag, "watch", false, "режим постоянного мониторинга папки")
	fs.BoolVar(&onceFlag, "once", false, "выполнить один прогон и завершиться (переопределяет watch: true)")
	fs.BoolVar(&recursiveFlag, "recursive", false, "рекурсивно обходить подкаталоги")
	fs.IntVar(&concurrencyFlag, "concurrency", defaultConcurrency, "количество параллельных потоков распознавания")
	fs.IntVar(&pollFlag, "poll-interval", defaultPollSec, "интервал опроса папки в режиме watch (сек)")
	fs.StringVar(&modeFlag, "mode", modePerFile, "режим экспорта Excel: per_file или batch")
	fs.BoolVar(&writeJSONFlag, "write-json", false, "сохранять структурированный .json рядом с .xlsx")
	fs.BoolVar(&strictFlag, "strict", false, "допускать к импорту только документы со StatusOK (отклонять StatusWarnings/StatusErrors, код выхода 1)")
	fs.BoolVar(&forceVisionFlag, "force-vision", false, "принудительно отправлять PDF в Vision даже при наличии текстового слоя")
	fs.BoolVar(&hybridPDFFlag, "hybrid-pdf", false, "для векторных PDF передавать и текст, и PDF в Vision")
	fs.BoolVar(&twoStageFlag, "two-stage-ocr", false, "двухэтапный режим: OCR (документы) -> JSON (анализ)")
	fs.BoolVar(&verifyOCRFlag, "verify-ocr", false, "повторная OCR-перепроверка при ошибках сверки или неподтверждённых полях")
	fs.BoolVar(&algoFlag, "algo", false, "алгоритмический разбор в JSON/Excel без второй нейросети")
	fs.StringVar(&ocrQualityFlag, "ocr-quality", "", "качество и разрешение обработки: fast, medium, slow")
	fs.StringVar(&profileFlag, "profile", "", "профиль распознавания документов: ru, md, auto")
	fs.BoolVar(&quietFlag, "quiet", false, "не выводить подробный прогресс и логи фолбэка")
	fs.BoolVar(&noPauseFlag, "no-pause", false, "не ждать нажатия Enter при ошибке")
	fs.BoolVar(&pauseFlag, "pause", false, "ждать нажатия Enter перед завершением")

	fs.Usage = func() {
		_, _ = fmt.Fprintf(stderr, `onebase-ocr — автономный распознаватель первичных бухгалтерских документов (OCR/Vision -> Excel)

Использование:
  onebase-ocr.exe                        (ищет ocr-config.json рядом с .exe)
  onebase-ocr.exe --config my-ocr.json
  onebase-ocr.exe --in ./inbox --out ./out --llm-config ./llm.json --once

Флаги:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		maybePause(false, true, noPauseFlag, pauseFlag, stderr)
		return 2
	}

	ov := CLIOverrides{ConfigPath: configPath}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "in":
			ov.InputDir = &inPath
		case "out":
			ov.OutputDir = &outPath
		case "archive":
			ov.ArchiveDir = &archivePath
		case "errors":
			ov.ErrorDir = &errorsPath
		case "llm-config":
			ov.LLMConfigFile = &llmConfigPath
		case "watch":
			ov.Watch = &watchFlag
		case "once":
			ov.Once = &onceFlag
		case "recursive":
			ov.Recursive = &recursiveFlag
		case "concurrency":
			ov.Concurrency = &concurrencyFlag
		case "poll-interval":
			ov.PollIntervalSec = &pollFlag
		case "mode":
			ov.Mode = &modeFlag
		case "write-json":
			ov.WriteJSON = &writeJSONFlag
		case "strict":
			ov.Strict = &strictFlag
		case "force-vision":
			ov.ForceVision = &forceVisionFlag
		case "hybrid-pdf":
			ov.HybridPDF = &hybridPDFFlag
		case "two-stage-ocr":
			ov.TwoStageOCR = &twoStageFlag
		case "verify-ocr":
			ov.VerifyOCR = &verifyOCRFlag
		case "algo":
			ov.AlgoParse = &algoFlag
		case "ocr-quality":
			ov.OCRQuality = &ocrQualityFlag
		case "profile":
			ov.Profile = &profileFlag
		}
	})

	if ov.InputDir == nil && fs.NArg() > 0 {
		if fs.NArg() > 1 {
			_, _ = fmt.Fprintf(stderr, "Ошибка: ожидается не более одного позиционного пути, получено %d\n", fs.NArg())
			maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
			return 2
		}
		arg0 := fs.Arg(0)
		ov.InputDir = &arg0
	}

	exeDir, err := executableDir()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Ошибка определения каталога программы: %v\n", err)
		maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
		return 1
	}

	rc, err := LoadAndResolveConfig(exeDir, ov)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Ошибка конфигурации: %v\n", err)
		maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
		return 1
	}

	var logMu sync.Mutex
	var llmLog llm.Logf
	if !quietFlag {
		llmLog = func(format string, a ...any) {
			logMu.Lock()
			defer logMu.Unlock()
			_, _ = fmt.Fprintf(stdout, "  "+format+"\n", a...)
		}
	}

	runner := llm.New(rc.LLM, llmLog)
	proc, err := NewProcessor(rc, runner, stdout, stderr, quietFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Ошибка инициализации: %v\n", err)
		maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
		return 1
	}

	if !quietFlag {
		printStartupBanner(stdout, rc)
	}

	stopCtx, stopNotify := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopNotify()

	workCtx, cancelWork := context.WithCancel(context.Background())
	defer cancelWork()

	go func() {
		<-stopCtx.Done()
		stopNotify()
		if !quietFlag {
			_, _ = fmt.Fprintln(stderr, "\nПолучен сигнал завершения — дожидаюсь окончания текущего документа (повторный Ctrl+C прервёт немедленно)...")
		}
		forceCh := make(chan os.Signal, 1)
		signal.Notify(forceCh, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(forceCh)
		select {
		case <-forceCh:
			cancelWork()
		case <-workCtx.Done():
		}
	}()

	if rc.Config.Scan.Watch {
		if err := proc.RunWatch(stopCtx, workCtx); err != nil {
			_, _ = fmt.Fprintf(stderr, "Ошибка выполнения: %v\n", err)
			maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
			return 1
		}
		maybePause(len(args) == 0, false, noPauseFlag, pauseFlag, stderr)
		return 0
	}

	summary, err := proc.RunOnce(stopCtx, workCtx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "Ошибка выполнения: %v\n", err)
		maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
		return 1
	}
	if summary.Found > 0 {
		proc.printSummary(summary)
	}

	if rc.Config.Export.Strict && summary.HasErrors() {
		maybePause(len(args) == 0, true, noPauseFlag, pauseFlag, stderr)
		return 1
	}
	maybePause(len(args) == 0, false, noPauseFlag, pauseFlag, stderr)
	return 0
}

func executableDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return filepath.Dir(exe), nil
}

func printStartupBanner(w io.Writer, rc ResolvedConfig) {
	if rc.ConfigPath != "" {
		_, _ = fmt.Fprintf(w, "Конфигурация: %s\n", rc.ConfigPath)
	}
	_, _ = fmt.Fprintf(w, "Входящие:     %s\n", rc.Config.Paths.InputDir)
	_, _ = fmt.Fprintf(w, "Готовые:      %s (режим: %s)\n", rc.Config.Paths.OutputDir, rc.Config.Export.Mode)
	if rc.Config.Paths.ArchiveDir != "" {
		_, _ = fmt.Fprintf(w, "Архив:        %s\n", rc.Config.Paths.ArchiveDir)
	} else if rc.UseStateFile {
		_, _ = fmt.Fprintf(w, "Архив:        не задан (защита от повторов: %s)\n", rc.StateFile)
	}
	if rc.Config.Paths.ErrorDir != "" {
		_, _ = fmt.Fprintf(w, "Ошибки:       %s\n", rc.Config.Paths.ErrorDir)
	}
	if rc.Config.OCR.Profile != "" {
		_, _ = fmt.Fprintf(w, "Профиль OCR:  %s\n", rc.Config.OCR.Profile)
	}
	_, _ = fmt.Fprintf(w, "LLM-профиль:  %s\n", rc.LLMSource)
}

func maybePause(noArgs, isError, noPause, forcePause bool, w io.Writer) {
	if noPause {
		return
	}
	if !forcePause {
		if !isError || !noArgs {
			return
		}
		if !isInteractiveStdin() || !launchedWithOwnConsole() {
			return
		}
	}
	_, _ = fmt.Fprint(w, "\nНажмите Enter для выхода...")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

func isInteractiveStdin() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (st.Mode() & os.ModeCharDevice) != 0
}
