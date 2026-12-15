package interpreter

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
)

// AIImagePart — бинарное вложение (страница/изображение/PDF) для мультимодального AIRequest.
type AIImagePart struct {
	ImageB64 string
	MimeType string
}

// AIRequest — запрос к ИИ-помощнику из DSL. Если ImageB64 или Images непусты, это
// мультимодальный (vision) запрос распознавания.
type AIRequest struct {
	Task        string // профиль маршрутизации: "анализ" | "документы" | ...
	System      string // системная инструкция
	Prompt      string // пользовательский промпт
	JSON        bool   // запросить строгий JSON
	Temperature float64
	MaxTokens   int
	ImageB64    string        // base64 изображения/PDF (для vision)
	MimeType    string
	Images      []AIImagePart // все страницы/изображения при многостраничном документе
}

// AIAssistant — минимальный интерфейс ИИ-помощника для DSL-функций. Конкретная
// реализация (поверх internal/llm) строится в слое обвязки из конфига базы, так
// что пакет interpreter не зависит от llm/storage.
type AIAssistant interface {
	Ask(req AIRequest) (string, error)
	Configured() bool
}

// Профили задач по умолчанию для builtin'ов (соответствуют llm.Task*).
const (
	aiTaskAnalysis  = "анализ"
	aiTaskDocuments = "документы"
)

// NewLLMFunctions возвращает DSL-функции ИИ-помощника для инъекции в extraVars.
// При ai == nil (или не настроенном помощнике) функции дают понятную ошибку.
func NewLLMFunctions(ai AIAssistant) map[string]any {
	ensure := func() {
		if ai == nil || !ai.Configured() {
			panic(userError{Msg: "ИИ-помощник не настроен — укажите провайдера, модель и ключ в настройках базы"})
		}
	}

	// askParams читает необязательную Структуру параметров второго аргумента.
	askParams := func(args []any, prompt string, jsonMode bool) string {
		ensure()
		req := AIRequest{Task: aiTaskAnalysis, Prompt: prompt, JSON: jsonMode}
		if len(args) >= 2 {
			if p, ok := args[1].(*Struct); ok && p != nil {
				if v := p.Get("задача"); v != nil {
					req.Task = fmt.Sprintf("%v", v)
				}
				if v := p.Get("система"); v != nil {
					req.System = fmt.Sprintf("%v", v)
				}
				if v := p.Get("формат"); v != nil && strings.EqualFold(fmt.Sprintf("%v", v), "json") {
					req.JSON = true
				}
				if v := p.Get("температура"); v != nil {
					if f, ok := toFloat(v); ok {
						req.Temperature = f
					}
				}
			}
		}
		out, err := ai.Ask(req)
		if err != nil {
			panic(userError{Msg: "ЗапросИИ: " + err.Error()})
		}
		return out
	}

	запросИИ := BuiltinFunc(func(args []any, file string, line int) (any, error) {
		return askParams(args, strArg(args, 0), false), nil
	})

	запросИИДжейсон := BuiltinFunc(func(args []any, file string, line int) (any, error) {
		return askParams(args, strArg(args, 0), true), nil
	})

	// recognize выполняет vision-запрос по готовым данным изображения.
	recognize := func(b64, mime, prompt string) string {
		ensure()
		out, err := ai.Ask(AIRequest{Task: aiTaskDocuments, Prompt: prompt, ImageB64: b64, MimeType: mime})
		if err != nil {
			panic(userError{Msg: "РаспознатьДокумент: " + err.Error()})
		}
		return out
	}

	распознатьДокумент := BuiltinFunc(func(args []any, file string, line int) (any, error) {
		path := strArg(args, 0)
		prompt := strArg(args, 1)
		data, err := os.ReadFile(path) //nolint:gosec // G703: explicit trusted DSL file capability; DenyFile sandbox overlays RecognizeDocument
		if err != nil {
			panic(userError{Msg: "РаспознатьДокумент: не удалось прочитать файл: " + err.Error()})
		}
		return recognize(base64.StdEncoding.EncodeToString(data), mimeByExt(path), prompt), nil
	})

	// РаспознатьИзображение(ДанныеBase64, ТипMIME, Промпт) — vision по данным из
	// памяти (загруженный файл/вложение), без записи на диск. Нужна для умной
	// загрузки документов из UI (план 51, F6).
	распознатьИзображение := BuiltinFunc(func(args []any, file string, line int) (any, error) {
		b64 := strArg(args, 0)
		mime := strArg(args, 1)
		if mime == "" {
			mime = "image/png"
		}
		prompt := strArg(args, 2)
		return recognize(b64, mime, prompt), nil
	})

	распознатьПервичныйДокумент := BuiltinFunc(func(args []any, file string, line int) (any, error) {
		ensure()
		path := strArg(args, 0)
		if path == "" {
			panic(userError{Msg: "РаспознатьПервичныйДокумент: не указан путь к файлу"})
		}
		excelPath := ""
		if len(args) >= 2 {
			excelPath = strArg(args, 1)
		}
		rec := dococr.NewRecognizer(&aiDocClient{ai: ai}, dococr.Options{})
		doc, err := rec.RecognizeFile(context.Background(), path)
		if err != nil {
			panic(userError{Msg: "РаспознатьПервичныйДокумент: " + err.Error()})
		}
		if excelPath != "" {
			xlsxBytes, err := dococr.ExportDocumentExcel(doc)
			if err != nil {
				panic(userError{Msg: "РаспознатьПервичныйДокумент: ошибка формирования Excel: " + err.Error()})
			}
			if err := os.WriteFile(excelPath, xlsxBytes, 0o600); err != nil {
				panic(userError{Msg: "РаспознатьПервичныйДокумент: не удалось записать Excel: " + err.Error()})
			}
		}
		return docToStruct(doc, excelPath), nil
	})

	return map[string]any{
		"ЗапросИИ":                    запросИИ,
		"AIQuery":                     запросИИ,
		"ЗапросИИДжейсон":             запросИИДжейсон,
		"AIQueryJSON":                 запросИИДжейсон,
		"РаспознатьДокумент":          распознатьДокумент,
		"RecognizeDocument":           распознатьДокумент,
		"РаспознатьИзображение":       распознатьИзображение,
		"RecognizeImage":              распознатьИзображение,
		"РаспознатьПервичныйДокумент": распознатьПервичныйДокумент,
		"RecognizeAccountingDoc":      распознатьПервичныйДокумент,
	}
}

type aiDocClient struct {
	ai AIAssistant
}

func (c *aiDocClient) Run(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
	var prompt, b64, mime string
	var images []AIImagePart
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.ImageB64 != "" {
				if b64 == "" {
					b64 = p.ImageB64
					mime = p.MimeType
				}
				images = append(images, AIImagePart{
					ImageB64: p.ImageB64,
					MimeType: p.MimeType,
				})
			} else if p.Text != "" {
				if prompt != "" {
					prompt += "\n"
				}
				prompt += p.Text
			}
		}
	}
	text, err := c.ai.Ask(AIRequest{
		Task:        task,
		System:      req.System,
		Prompt:      prompt,
		JSON:        req.JSON,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
		ImageB64:    b64,
		MimeType:    mime,
		Images:      images,
	})
	if err != nil {
		return llm.ChatResponse{}, err
	}
	return llm.ChatResponse{Text: text}, nil
}

func counterpartyToStruct(p dococr.Counterparty) *Struct {
	return NewStructFromMap(map[string]any{
		"Наименование":  p.Name,
		"ИНН":           p.INN,
		"КПП":           p.KPP,
		"ОГРН":          p.OGRN,
		"БИК":           p.BIK,
		"РасчетныйСчет": p.Account,
		"Банк":          p.BankName,
		"Адрес":         p.Address,
	})
}

func docToStruct(doc *dococr.Document, excelPath string) *Struct {
	items := make([]any, 0, len(doc.Items))
	for _, it := range doc.Items {
		items = append(items, NewStructFromMap(map[string]any{
			"НомерСтроки":      float64(it.LineNo),
			"Наименование":     it.Name,
			"Артикул":          it.Article,
			"ЕдиницаИзмерения": it.Unit,
			"Количество":       it.Quantity,
			"Цена":             it.Price,
			"СтавкаНДС":        it.VATRate,
			"СуммаБезНДС":      it.AmountWithoutVAT,
			"СуммаНДС":         it.VATAmount,
			"СуммаСНДС":        it.AmountWithVAT,
		}))
	}

	warnings := make([]any, 0, len(doc.Warnings))
	for _, w := range doc.Warnings {
		warnings = append(warnings, NewStructFromMap(map[string]any{
			"Уровень":   string(w.Severity),
			"Код":       w.Code,
			"Поле":      w.Field,
			"Строка":    float64(w.Row),
			"Сообщение": w.Message,
		}))
	}

	return NewStructFromMap(map[string]any{
		"ТипДокумента":      string(doc.Header.DocType),
		"Номер":             doc.Header.Number,
		"Дата":              doc.Header.Date,
		"Валюта":            doc.Header.Currency,
		"Продавец":          counterpartyToStruct(doc.Header.Seller),
		"Покупатель":        counterpartyToStruct(doc.Header.Buyer),
		"Договор":           doc.Header.Contract,
		"НазначениеПлатежа": doc.Header.PaymentPurpose,
		"Подразделение":     doc.Header.Department,
		"МОЛ":               doc.Header.MOL,
		"Телефон":           doc.Header.Phone,
		"Выдал":             doc.Header.IssuedBy,
		"ДокументОснование": doc.Header.BaseDocument,
		"СуммаБезНДС":       doc.Header.Totals.AmountWithoutVAT,
		"СуммаНДС":          doc.Header.Totals.VATAmount,
		"ВсегоСНДС":         doc.Header.Totals.TotalWithVAT,
		"Позиции":           NewArray(items),
		"СтатусСверки":      string(doc.ValidationStatus),
		"Предупреждения":    NewArray(warnings),
		"ФайлExcel":         excelPath,
	})
}

// mimeByExt угадывает MIME по расширению файла для vision-вызова.
func mimeByExt(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".pdf":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}
