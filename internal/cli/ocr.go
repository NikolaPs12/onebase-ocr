package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/ocrqueue"
	"github.com/ivantit66/onebase/internal/project"
	"github.com/spf13/cobra"
)

var ocrCmd = &cobra.Command{
	Use:   "ocr <файл-или-папка>",
	Short: "Распознать первичные бухгалтерские документы (сканы/PDF) в Excel (.xlsx)",
	Long: `Распознаёт первичные бухгалтерские документы (УПД, ТОРГ-12, счёт-фактура,
счёт на оплату, акт, платёжное поручение, кассовый чек) из изображений
(PNG/JPEG/WEBP) и PDF, выполняет бухгалтерскую и арифметическую сверку и
выгружает структурированный отчёт в Excel (.xlsx).

Настройки ИИ-провайдера берутся из базы (--id / --sqlite / --db), из секции
llm в app.yaml (--project) или из отдельного JSON-файла (--llm-config).

Примеры:
  onebase ocr scan.pdf --project ./examples/trade -o result.xlsx
  onebase ocr ./inbox --recursive --sqlite data.db -o report.xlsx
  onebase ocr invoice.png --llm-config llm.json -o out.xlsx --json out.json`,
	Args: cobra.ExactArgs(1),
	RunE: runOCR,
}

func init() {
	addBaseFlags(ocrCmd)
	ocrCmd.Flags().StringP("out", "o", "ocr_result.xlsx", "путь к выходному файлу Excel (.xlsx)")
	ocrCmd.Flags().String("json", "", "сохранить структурированный JSON-отчёт в файл (или '-' для stdout)")
	ocrCmd.Flags().String("llm-config", "", "путь к JSON-файлу с конфигурацией llm.Config")
	ocrCmd.Flags().BoolP("recursive", "r", false, "рекурсивно обходить подкаталоги")
	ocrCmd.Flags().Int("concurrency", 2, "количество параллельных потоков распознавания")
	ocrCmd.Flags().Bool("force-vision", false, "принудительно отправлять PDF в Vision даже при наличии текстового слоя")
	ocrCmd.Flags().Bool("hybrid-pdf", false, "для векторных PDF передавать и текстовый слой, и PDF в Vision")
	ocrCmd.Flags().Bool("two-stage-ocr", false, "двухэтапный режим: специализированный OCR (документы) → разбор в JSON (анализ)")
	ocrCmd.Flags().Bool("algo", false, "алгоритмический разбор текста в JSON/Excel без второй нейросети (PDF/DOCX/XLSX/TXT вообще без ИИ)")
	ocrCmd.Flags().Bool("verify-ocr", false, "выполнять повторную OCR-перепроверку документов с ошибками сверки или неподтверждёнными полями")
	ocrCmd.Flags().String("profile", "", "профиль распознавания документов (ru, md, auto)")
	ocrCmd.Flags().String("registry", "", "путь к главной Excel-таблице очереди для автоматической регистрации результата со статусом «Загружено»")
	ocrCmd.Flags().Bool("strict", false, "завершаться с кодом 1 при ошибках сверки или чтения файлов")
	ocrCmd.Flags().BoolP("quiet", "q", false, "не выводить подробный отчёт в консоль")
	rootCmd.AddCommand(ocrCmd)
}

func runOCR(cmd *cobra.Command, args []string) error {
	target := args[0]
	outPath, _ := cmd.Flags().GetString("out")
	jsonPath, _ := cmd.Flags().GetString("json")
	llmConfigPath, _ := cmd.Flags().GetString("llm-config")
	recursive, _ := cmd.Flags().GetBool("recursive")
	concurrency, _ := cmd.Flags().GetInt("concurrency")
	forceVision, _ := cmd.Flags().GetBool("force-vision")
	hybridPDF, _ := cmd.Flags().GetBool("hybrid-pdf")
	twoStageOCR, _ := cmd.Flags().GetBool("two-stage-ocr")
	algoParse, _ := cmd.Flags().GetBool("algo")
	verifyOCR, _ := cmd.Flags().GetBool("verify-ocr")
	profileRaw, _ := cmd.Flags().GetString("profile")
	registryPath, _ := cmd.Flags().GetString("registry")
	strict, _ := cmd.Flags().GetBool("strict")
	quiet, _ := cmd.Flags().GetBool("quiet")

	profile, err := dococr.NormalizeProfile(profileRaw)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	var runner dococr.LLMClient
	cfg, err := resolveOCRLLMConfig(ctx, cmd, llmConfigPath)
	if err != nil {
		if !algoParse {
			return err
		}
	} else if cfg.Enabled && len(cfg.Models) > 0 {
		var logf llm.Logf
		if !quiet {
			logf = func(format string, a ...any) {
				outf("  "+format+"\n", a...)
			}
		}
		runner = llm.New(cfg, logf)
	} else if !algoParse {
		return fmt.Errorf("ИИ-помощник не настроен или выключен — укажите провайдера, модель (vision: true) и профиль %q", llm.TaskDocuments)
	}

	files, err := dococr.CollectFiles(target, recursive)
	if err != nil {
		return err
	}

	rec := dococr.NewRecognizer(runner, dococr.Options{
		Profile:         profile,
		TwoStageOCR:     twoStageOCR,
		AlgoParse:       algoParse,
		VerifyWithOCR:   verifyOCR,
		ForceVision:     forceVision,
		HybridPDFVision: hybridPDF,
	})

	if !quiet {
		outf("Найдено файлов для распознавания: %d\n", len(files))
	}

	res, err := rec.RecognizeBatch(ctx, files, dococr.BatchOptions{Concurrency: concurrency})
	if err != nil {
		return err
	}

	if outPath != "" {
		xlsxBytes, err := dococr.ExportExcel(res)
		if err != nil {
			return fmt.Errorf("ошибка генерации Excel: %w", err)
		}
		if err := os.WriteFile(outPath, xlsxBytes, 0o600); err != nil {
			return fmt.Errorf("не удалось записать %q: %w", outPath, err)
		}
		if !quiet {
			outf("Excel-отчёт сохранён: %s\n", outPath)
		}
		if strings.TrimSpace(registryPath) != "" {
			reg := ocrqueue.NewRegistry(registryPath)
			if _, added, regErr := reg.Enqueue(outPath); regErr != nil {
				return fmt.Errorf("не удалось зарегистрировать %q в реестре %q: %w", outPath, registryPath, regErr)
			} else if !quiet {
				if added {
					outf("Файл зарегистрирован в реестре очереди (%s): %s\n", ocrqueue.StatusLoaded, registryPath)
				} else {
					outf("Файл уже присутствует в реестре очереди: %s\n", registryPath)
				}
			}
		}
	}

	if jsonPath != "" {
		raw, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return fmt.Errorf("ошибка сериализации JSON: %w", err)
		}
		if jsonPath == "-" {
			outln(string(raw))
		} else {
			if err := os.WriteFile(jsonPath, raw, 0o600); err != nil {
				return fmt.Errorf("не удалось записать JSON %q: %w", jsonPath, err)
			}
			if !quiet {
				outf("JSON-отчёт сохранён: %s\n", jsonPath)
			}
		}
	}

	hasErrors := len(res.Errors) > 0
	if !quiet {
		for _, d := range res.Documents {
			outf("  [%s] %s | %s №%s от %s | %s | %s %s (замечаний: %d)\n",
				d.ValidationStatus,
				d.Quality.SourceFile,
				d.Header.DocType,
				d.Header.Number,
				d.Header.Date,
				d.Header.Seller.Name,
				d.Header.Totals.TotalWithVAT.StringFixed(2),
				d.Header.Currency,
				len(d.Warnings),
			)
			for _, w := range d.Warnings {
				outf("      - [%s] %s: %s\n", w.Severity, w.Code, w.Message)
			}
		}
		for _, fe := range res.Errors {
			outf("  [error] %s: %s\n", fe.File, fe.Error)
		}
	}
	for _, d := range res.Documents {
		if d.ValidationStatus == dococr.StatusErrors {
			hasErrors = true
			break
		}
	}

	if strict && hasErrors {
		return errSilentExit
	}
	return nil
}

func resolveOCRLLMConfig(ctx context.Context, cmd *cobra.Command, llmConfigPath string) (llm.Config, error) {
	if strings.TrimSpace(llmConfigPath) != "" {
		raw, err := os.ReadFile(llmConfigPath)
		if err != nil {
			return llm.Config{}, fmt.Errorf("не удалось прочитать --llm-config %q: %w", llmConfigPath, err)
		}
		return llm.ParseConfig(string(raw))
	}

	bc, err := resolveBase(cmd)
	if err != nil {
		return llm.Config{}, err
	}
	defer bc.Cleanup()

	// Если явно указана БД (--id / --sqlite / --db), пробуем взять llm.config из _settings.
	hasExplicitDB := bc.SQLitePath != "" || bc.DSN != "" || cmd.Flags().Changed("id")
	if hasExplicitDB {
		db, err := bc.OpenDB(ctx)
		if err != nil {
			return llm.Config{}, err
		}
		defer db.Close()

		cfg, err := db.GetLLMConfig(ctx)
		if err != nil {
			return llm.Config{}, err
		}
		if cfg.Enabled && len(cfg.Models) > 0 {
			return cfg, nil
		}
	}

	// Фолбэк на app.yaml в каталоге проекта.
	if appCfg, cfgErr := project.LoadConfig(bc.Dir); cfgErr == nil && appCfg.LLM != nil {
		return *appCfg.LLM, nil
	}

	return llm.Config{}, fmt.Errorf("не найден активный llm.Config: укажите --sqlite/--db/--id, секцию llm в app.yaml (--project) или --llm-config")
}
