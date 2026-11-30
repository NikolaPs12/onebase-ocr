package interpreter

import (
	"context"
	"strings"
	"time"

	"github.com/ivantit66/onebase/internal/i18n/i18nerr"
	"github.com/ivantit66/onebase/internal/ocrqueue"
)

func init() {
	builtins["очередьexcelocr"] = builtinOCRExcelQueue
	builtins["ocrexcelqueue"] = builtinOCRExcelQueue
}

// OCRQueueObj — DSL-обёртка над ocrqueue.Registry для работы с главным Excel-реестром
// очереди из регламентных заданий и обработок OneBase.
type OCRQueueObj struct {
	reg       *ocrqueue.Registry
	attempted map[string]bool
}

func builtinOCRExcelQueue(args []any, file string, line int) (any, error) {
	if len(args) < 1 {
		return nil, i18nerr.New("ОчередьExcelOCR: ожидается аргумент ПутьКРеестру (Строка)")
	}
	path, ok := args[0].(string)
	if !ok || strings.TrimSpace(path) == "" {
		return nil, i18nerr.New("ОчередьExcelOCR: путь к главному Excel-файлу должен быть непустой строкой")
	}
	safe := safePathOrRaise("ОчередьExcelOCR", path)
	reg := ocrqueue.NewRegistry(safe)
	if err := reg.Ensure(); err != nil {
		return nil, i18nerr.Wrapf(err, "ОчередьExcelOCR")
	}
	return &OCRQueueObj{reg: reg, attempted: make(map[string]bool)}, nil
}

func (q *OCRQueueObj) CallMethod(method string, args []any) any {
	switch strings.ToLower(method) {
	case "зарегистрировать", "enqueue":
		path := safePathOrRaise("ОчередьExcelOCR.Зарегистрировать", strArg(args, 0))
		_, added, err := q.reg.Enqueue(path)
		if err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.Зарегистрировать: " + err.Error()})
		}
		return added

	case "сканироватьпапку", "scandir":
		dir := safePathOrRaise("ОчередьExcelOCR.СканироватьПапку", strArg(args, 0))
		w := ocrqueue.NewWatcher(dir, q.reg, ocrqueue.WatcherOptions{
			StabilityDelay: 100 * time.Millisecond,
			ReadyTimeout:   5 * time.Second,
		})
		added, err := w.ScanOnce(context.Background())
		if err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.СканироватьПапку: " + err.Error()})
		}
		return float64(added)

	case "восстановитьзависшие", "recoverstale":
		minutes := 30
		if len(args) >= 1 {
			if f, ok := toFloat(args[0]); ok && f > 0 {
				minutes = int(f)
			}
		}
		n, err := q.reg.RecoverStale(time.Duration(minutes) * time.Minute)
		if err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.ВосстановитьЗависшие: " + err.Error()})
		}
		return float64(n)

	case "взятьвработу", "claimnext":
		maxAttempts := 5
		if len(args) >= 1 {
			if f, ok := toFloat(args[0]); ok && f > 0 {
				maxAttempts = int(f)
			}
		}
		entry, ok, err := q.reg.ClaimNextExcluding(maxAttempts, q.attempted)
		if err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.ВзятьВРаботу: " + err.Error()})
		}
		if !ok {
			return nil
		}
		q.attempted[strings.ToLower(entry.FilePath)] = true
		return NewStructFromMap(map[string]any{
			"ID":        entry.ID,
			"ИмяФайла":  entry.FileName,
			"Путь":      entry.FilePath,
			"Попыток":   float64(entry.Attempts),
			"Состояние": entry.Status,
		})

	case "завершить", "markprocessed":
		path := safePathOrRaise("ОчередьExcelOCR.Завершить", strArg(args, 0))
		note := ""
		if len(args) >= 2 {
			note = strArg(args, 1)
		}
		if err := q.reg.MarkProcessed(path, note); err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.Завершить: " + err.Error()})
		}
		return nil

	case "вернутьприошибке", "releaseonerror":
		path := safePathOrRaise("ОчередьExcelOCR.ВернутьПриОшибке", strArg(args, 0))
		errMsg := strArg(args, 1)
		if err := q.reg.ReleaseOnError(path, errMsg); err != nil {
			panic(userError{Msg: "ОчередьExcelOCR.ВернутьПриОшибке: " + err.Error()})
		}
		return nil

	default:
		panic(userError{Msg: "ОчередьExcelOCR: неизвестный метод " + method})
	}
}
