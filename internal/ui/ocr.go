package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ivantit66/onebase/internal/auth"
	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/entityservice"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/metadata"
	"github.com/ivantit66/onebase/internal/runtime"
	"github.com/ivantit66/onebase/internal/storage"
	"github.com/shopspring/decimal"
	"golang.org/x/net/idna"
)

type localModelOption struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Live   bool   `json:"live"`
}

// discoverLocalModels опрашивает локальные серверы моделей (LM Studio, Ollama)
// и объединяет найденные модели с уже известными локальными моделями ПК.
func (s *Server) discoverLocalModels(ctx context.Context, stored llm.Config, probeLocal bool) []localModelOption {
	seen := make(map[string]int)
	var out []localModelOption
	add := func(id, source string, live bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		key := strings.ToLower(id)
		if strings.Contains(key, "embed") {
			return
		}
		if idx, exists := seen[key]; exists {
			if live && !out[idx].Live {
				out[idx].Live = true
				out[idx].Source = source
			}
			return
		}
		seen[key] = len(out)
		out = append(out, localModelOption{ID: id, Source: source, Live: live})
	}

	if probeLocal {
		probeCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		defer cancel()
		client := &http.Client{Timeout: 800 * time.Millisecond}

		// 1. LM Studio (OpenAI-compatible /v1/models)
		if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:1234/v1/models", nil); err == nil {
			if resp, err := client.Do(req); err == nil {
				var payload struct {
					Data []struct {
						ID string `json:"id"`
					} `json:"data"`
				}
				if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&payload) == nil {
					for _, m := range payload.Data {
						add(m.ID, "LM Studio", true)
					}
				}
				_ = resp.Body.Close()
			}
		}

		// 2. Ollama (/api/tags)
		if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:11434/api/tags", nil); err == nil {
			if resp, err := client.Do(req); err == nil {
				var payload struct {
					Models []struct {
						Name string `json:"name"`
					} `json:"models"`
				}
				if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&payload) == nil {
					for _, m := range payload.Models {
						add(m.Name, "Ollama", true)
					}
				}
				_ = resp.Body.Close()
			}
		}
	}

	// 3. Локальные модели из настроек базы (KindCompatible)
	epKinds := make(map[string]llm.Kind, len(stored.Endpoints))
	for _, ep := range stored.Endpoints {
		epKinds[ep.Name] = ep.Kind
	}
	for _, m := range stored.Models {
		if epKinds[m.Endpoint] == llm.KindCompatible {
			add(m.Name, "настройки базы", false)
		}
	}

	// 4. Известные локальные модели ПК (LM Studio)
	add("qwen/qwen3-4b-2507", "локально (ПК)", false)
	add("gemma-4-e2b-uncensored-hauhaucs-aggressive", "локально (ПК)", false)
	add("glm-ocr", "локально (ПК)", false)

	// Для 2-го этапа ставим наверх qwen/qwen3-4b-2507 (быстрая instruct-модель для JSON),
	// а специализированный glm-ocr опускаем вниз, чтобы он не выбирался по умолчанию для этапа анализа.
	modelPriority := func(id string) int {
		low := strings.ToLower(id)
		switch {
		case low == "qwen/qwen3-4b-2507":
			return 0
		case strings.Contains(low, "qwen3-4b") || strings.Contains(low, "qwen3-1.7b"):
			return 1
		case low == "glm-ocr":
			return 9
		default:
			return 5
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := modelPriority(out[i].ID), modelPriority(out[j].ID)
		if pi != pj {
			return pi < pj
		}
		return out[i].Live && !out[j].Live
	})
	return out
}

// ocrLocalModels возвращает JSON со списком локальных моделей на ПК.
func (s *Server) ocrLocalModels(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Доступ к OCR ограничен"})
		return
	}
	cfg, _ := s.store.GetLLMConfig(r.Context())
	models := s.discoverLocalModels(r.Context(), cfg, s.isAdmin(r))
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

// ocrPage отображает страницу загрузки первичных документов (сканов/PDF),
// настройки локального/API режимов для выписки текста и обработки данных,
// предпросмотра и выгрузки результата в Excel (.xlsx) или создания черновика в базе.
func (s *Server) ocrPage(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		s.renderForbidden(w, r)
		return
	}
	cfg, err := s.store.GetLLMConfig(r.Context())
	configured := err == nil && cfg.Enabled && len(cfg.Models) > 0

	isAdmin := s.isAdmin(r)
	canDraft := s.aiDataAllowed(r)
	var docEntities []string
	if canDraft {
		docEntities = s.writableDocEntities(r)
	}

	s.render(w, r, "page-ocr", map[string]any{
		"CurrentSubsystem": "__ocr__",
		"Configured":       configured,
		"IsAdmin":          isAdmin,
		"LocalModels":      s.discoverLocalModels(r.Context(), cfg, isAdmin),
		"CanCreateDraft":   canDraft && len(docEntities) > 0,
		"DocumentEntities": docEntities,
	})
}

func (s *Server) writableDocEntities(r *http.Request) []string {
	if s.reg == nil {
		return nil
	}
	var docEntities []string
	for _, e := range s.reg.Entities() {
		if e.Kind == metadata.KindDocument && s.can(r, string(e.Kind), e.Name, "write") {
			docEntities = append(docEntities, e.Name)
		}
	}
	sort.Strings(docEntities)
	return docEntities
}

type ocrEntitySuggestion struct {
	Entity string `json:"entity"`
	Source string `json:"source"` // "algo" | "ai" | "manual"
	Reason string `json:"reason,omitempty"`
}

type ocrRecognizeResponse struct {
	*dococr.BatchResult
	Suggestions   []ocrEntitySuggestion `json:"suggestions,omitempty"`
	SavedJSONPath string                `json:"saved_json_path,omitempty"`
	SavedXLSXPath string                `json:"saved_xlsx_path,omitempty"`
}

// ocrRecognize принимает один или несколько файлов (PNG/JPEG/WEBP/PDF) через
// multipart/form-data, распознаёт их через dococr.Recognizer и возвращает JSON.
func (s *Server) ocrRecognize(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Распознавание документов (OCR) вам недоступно"})
		return
	}

	user := auth.UserFromContext(r.Context())
	limitKey := "anon"
	if user != nil {
		limitKey = user.ID
	}
	if !s.aiChatLimit.Allow(limitKey) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": "Слишком много запросов к ИИ — подождите минуту.",
		})
		return
	}

	dailyCap := s.store.GetAIDailyTokenCap(r.Context())
	checkCapExceeded := func() bool {
		if dailyCap <= 0 {
			return false
		}
		now := time.Now()
		midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		used, err := s.store.AITokensUsedSince(r.Context(), midnight)
		return err == nil && used >= dailyCap
	}
	if checkCapExceeded() {
		writeJSON(w, http.StatusOK, map[string]any{
			"error": "Суточный лимит токенов ИИ исчерпан — попробуйте завтра или увеличьте ai.daily_token_cap.",
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, int64(dococr.MaxFileSize)*4)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Не удалось разобрать загруженные файлы: " + err.Error()})
		return
	}

	isAdmin := s.isAdmin(r)
	if !isAdmin {
		if rawOCRURL := strings.TrimSpace(r.FormValue("ocr_base_url")); rawOCRURL != "" {
			if err := validateOCRBaseURL(r.Context(), rawOCRURL); err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
				return
			}
		}
		if rawAnURL := strings.TrimSpace(r.FormValue("analysis_base_url")); rawAnURL != "" {
			if err := validateOCRBaseURL(r.Context(), rawAnURL); err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
				return
			}
		}
		if hasCustomOCREndpointParams(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "Указание произвольных URL, провайдеров и API-ключей OCR разрешено только администратору",
			})
			return
		}
	} else {
		for _, field := range []string{"ocr_base_url", "analysis_base_url"} {
			if rawURL := strings.TrimSpace(r.FormValue(field)); rawURL != "" {
				if err := validateOCRAdminURL(rawURL); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
					return
				}
			}
		}
	}

	var cfg llm.Config
	var customPipeline, algoParse bool
	var cfgErr error
	if isAdmin {
		cfg, customPipeline, algoParse, cfgErr = buildOCRConfigFromRequest(r)
		if cfgErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": cfgErr.Error()})
			return
		}
	} else {
		anMode := strings.ToLower(strings.TrimSpace(r.FormValue("analysis_mode")))
		algoParse = anMode == "algo"
	}

	if !customPipeline {
		storedCfg, err := s.store.GetLLMConfig(r.Context())
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"error": "Конфиг ИИ повреждён: " + err.Error()})
			return
		}
		if !storedCfg.Enabled || len(storedCfg.Models) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{
				"error": "ИИ-помощник не настроен — укажите провайдера, модель (vision) и профиль «документы» в настройках.",
			})
			return
		}
		cfg = storedCfg
	}

	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		files = r.MultipartForm.File["document"]
	}
	if len(files) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Выберите хотя бы один файл для обработки"})
		return
	}

	forceVision := r.FormValue("force_vision") == "1" || strings.EqualFold(r.FormValue("force_vision"), "true")
	hybridPDF := r.FormValue("hybrid_pdf") == "1" || strings.EqualFold(r.FormValue("hybrid_pdf"), "true")
	twoStageOCR := r.FormValue("two_stage_ocr") == "1" || strings.EqualFold(r.FormValue("two_stage_ocr"), "true")
	verifyOCR := r.FormValue("verify_ocr") == "1" || strings.EqualFold(r.FormValue("verify_ocr"), "true")
	ocrQuality := strings.ToLower(strings.TrimSpace(r.FormValue("ocr_quality")))

	runner := llm.New(cfg, nil)
	rec := dococr.NewRecognizer(runner, dococr.Options{
		TwoStageOCR:     twoStageOCR,
		AlgoParse:       algoParse,
		VerifyWithOCR:   verifyOCR,
		OCRQuality:      ocrQuality,
		ForceVision:     forceVision,
		HybridPDFVision: hybridPDF,
	})

	result := &dococr.BatchResult{
		Documents: make([]*dococr.Document, 0, len(files)),
	}

	for _, fh := range files {
		if checkCapExceeded() {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: "суточный лимит токенов ИИ исчерпан",
			})
			continue
		}
		if fh.Size > dococr.MaxFileSize {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: "файл превышает лимит 25 МБ",
			})
			continue
		}

		f, err := fh.Open()
		if err != nil {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: "не удалось открыть файл: " + err.Error(),
			})
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, dococr.MaxFileSize+1))
		_ = f.Close()
		if readErr != nil {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: "ошибка чтения файла: " + readErr.Error(),
			})
			continue
		}
		if len(data) > dococr.MaxFileSize {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: "файл превышает лимит 25 МБ",
			})
			continue
		}

		doc, recErr := rec.RecognizeBytes(r.Context(), fh.Filename, data)
		if recErr != nil {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  fh.Filename,
				Error: safeOCRError(recErr),
			})
			continue
		}
		result.Documents = append(result.Documents, doc)

		entry := storage.AIAuditEntry{
			Task:         llm.TaskDocuments,
			Model:        doc.Quality.Model,
			Query:        "ocr:" + fh.Filename,
			Rows:         len(doc.Items),
			InputTokens:  doc.Quality.InputTokens,
			OutputTokens: doc.Quality.OutputTokens,
		}
		if user != nil {
			entry.UserID, entry.UserLogin = user.ID, user.Login
		}
		s.store.LogAIQuery(r.Context(), entry)
	}

	resp := ocrRecognizeResponse{BatchResult: result}
	if s.aiDataAllowed(r) {
		docEntities := s.writableDocEntities(r)
		if len(docEntities) > 0 && len(result.Documents) > 0 {
			entityMode := strings.ToLower(strings.TrimSpace(r.FormValue("entity_mode")))
			if entityMode == "" {
				entityMode = "algo"
			}
			manualEntity := strings.TrimSpace(r.FormValue("manual_entity"))
			ourOrgINNs := s.collectOurOrgINNs(r.Context())

			var aiRunner *llm.Runner
			aiTask := llm.TaskAnalysis
			if entityMode == "ai" {
				if !algoParse && len(cfg.Models) > 0 {
					aiRunner = runner
				} else if storedCfg, err := s.store.GetLLMConfig(r.Context()); err == nil && storedCfg.Enabled && len(storedCfg.Models) > 0 {
					aiRunner = llm.New(storedCfg, nil)
				} else if len(cfg.Models) > 0 {
					aiRunner = runner
					aiTask = llm.TaskDocuments
				}
			}

			resp.Suggestions = make([]ocrEntitySuggestion, len(result.Documents))
			for i, doc := range result.Documents {
				docRunner := aiRunner
				if docRunner != nil && checkCapExceeded() {
					docRunner = nil
				}
				sug, usage := resolveOCREntitySuggestion(r.Context(), entityMode, manualEntity, doc, docEntities, ourOrgINNs, docRunner, aiTask)
				resp.Suggestions[i] = sug
				if usage.UsedAI {
					aiEntry := storage.AIAuditEntry{
						Task:         aiTask,
						Model:        usage.Model,
						Query:        "ocr-classify:" + doc.Quality.SourceFile,
						Rows:         1,
						InputTokens:  usage.InputTokens,
						OutputTokens: usage.OutputTokens,
					}
					if user != nil {
						aiEntry.UserID, aiEntry.UserLogin = user.ID, user.Login
					}
					s.store.LogAIQuery(r.Context(), aiEntry)
				}
			}
		}
	}

	s.saveOCRArchiveFiles(&resp)
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) ocrArchiveDir() string {
	if s == nil {
		return ""
	}
	dbLoc := strings.TrimSpace(s.cfg.DatabaseLocation)
	if s.cfg.DatabaseType == "sqlite" && dbLoc != "" && !strings.HasPrefix(dbLoc, ":") {
		return filepath.Join(filepath.Dir(dbLoc), "ocr_results")
	}
	cfgLoc := strings.TrimSpace(s.cfg.ConfigLocation)
	if s.cfg.ConfigSource == "file" && cfgLoc != "" {
		return filepath.Join(cfgLoc, "ocr_results")
	}
	return ""
}

func sanitizeOCRFileStem(name string) string {
	base := strings.TrimSuffix(filepath.Base(strings.TrimSpace(name)), filepath.Ext(strings.TrimSpace(name)))
	if base == "" {
		return "ocr"
	}
	var b strings.Builder
	for _, r := range base {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r >= 'а' && r <= 'я', r >= 'А' && r <= 'Я', r == 'ё', r == 'Ё',
			r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= 60 {
			break
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "ocr"
	}
	return out
}

// saveOCRArchiveFiles автоматически сохраняет распознанный результат в .json и .xlsx
// в папку ocr_results рядом с базой (или проектом), если путь известен.
func (s *Server) saveOCRArchiveFiles(resp *ocrRecognizeResponse) {
	if resp == nil || resp.BatchResult == nil {
		return
	}
	if len(resp.Documents) == 0 && len(resp.Errors) == 0 {
		return
	}
	dir := s.ocrArchiveDir()
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return
	}

	stem := "ocr"
	if len(resp.Documents) > 0 && resp.Documents[0].Quality.SourceFile != "" {
		stem = sanitizeOCRFileStem(resp.Documents[0].Quality.SourceFile)
	} else if len(resp.Errors) > 0 && resp.Errors[0].File != "" {
		stem = sanitizeOCRFileStem(resp.Errors[0].File)
	}
	prefix := fmt.Sprintf("%s_%s", time.Now().Format("20060102_150405"), stem)

	jsonPath := filepath.Join(dir, prefix+".json")
	if raw, err := json.MarshalIndent(resp, "", "  "); err == nil {
		if err := os.WriteFile(jsonPath, raw, 0o600); err == nil {
			resp.SavedJSONPath = jsonPath
		}
	}

	xlsxPath := filepath.Join(dir, prefix+".xlsx")
	if xlsxBytes, err := dococr.ExportExcel(resp.BatchResult); err == nil {
		if err := os.WriteFile(xlsxPath, xlsxBytes, 0o600); err == nil {
			resp.SavedXLSXPath = xlsxPath
		}
	}
}

// ocrExportExcel принимает JSON BatchResult и отдаёт сформированный .xlsx.
func (s *Server) ocrExportExcel(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Выгрузка отчёта OCR вам недоступна"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<20)
	var batch dococr.BatchResult
	if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Некорректный JSON отчёта: " + err.Error()})
		return
	}

	xlsxBytes, err := dococr.ExportExcel(&batch)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Ошибка генерации Excel: " + err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="ocr_documents.xlsx"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(xlsxBytes)
}

// ocrCreateDraft создаёт черновик документа в базе из распознанного результата OCR
// (с соблюдением RBAC и row-access, без проведения документа).
func (s *Server) ocrCreateDraft(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Создание документов из ИИ/OCR вам недоступно"})
		return
	}
	var req struct {
		Entity   string          `json:"entity"`
		Document dococr.Document `json:"document"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Некорректный запрос: " + err.Error()})
		return
	}
	entity := s.reg.GetEntity(req.Entity)
	if entity == nil || entity.Kind != metadata.KindDocument {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Документ конфигурации не найден"})
		return
	}

	fields, tpRows := s.prepareOCRDraftFields(r.Context(), entity, &req.Document)
	if dupID, dupNum, ok := s.findDuplicateOCRDraft(r.Context(), entity, fields, &req.Document); ok {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":       fmt.Sprintf("Дубликат документа: %s с входящим номером %q от %s уже загружен (№%s)", entity.Name, req.Document.Header.Number, ocrNormalizeDateString(req.Document.Header.Date), dupNum),
			"duplicate":   true,
			"existing_id": dupID,
		})
		return
	}
	s.executeAIDraft(w, r, metadata.KindDocument, entity.Name, fields, tpRows)
}

type ocrDraftResolver struct {
	s     *Server
	ctx   context.Context
	cache map[string]string
}

func newOCRDraftResolver(s *Server, ctx context.Context) *ocrDraftResolver {
	return &ocrDraftResolver{
		s:     s,
		ctx:   ctx,
		cache: make(map[string]string),
	}
}

// prepareOCRDraftFields сопоставляет распознанные реквизиты документа с полями
// конфигурации, разделяя роли Контрагента и нашей Организации, и при необходимости
// находит или создаёт недостающие элементы справочников (с соблюдением RBAC и RLS).
func (s *Server) prepareOCRDraftFields(ctx context.Context, entity *metadata.Entity, doc *dococr.Document) (map[string]any, map[string][]map[string]any) {
	fields := make(map[string]any)
	outgoing := s.isOCROutgoingEntity(ctx, entity, doc)
	counterparty := doc.Header.Seller
	ourOrg := doc.Header.Buyer
	if outgoing {
		counterparty = doc.Header.Buyer
		ourOrg = doc.Header.Seller
	}

	resolver := newOCRDraftResolver(s, ctx)

	if f := findOCRField(entity.Fields, "Дата", "ДатаДокумента", "Date"); f != nil {
		if normDate := ocrNormalizeDateString(doc.Header.Date); normDate != "" {
			fields[f.Name] = normDate
		}
	}

	// Для документов с автонумерацией не перетираем внутренний Номер входящим номером,
	// если есть отдельное поле ВходящийНомер (входящий номер в любом случае попадает в Комментарий).
	if doc.Header.Number != "" {
		if f := findOCRField(entity.Fields, "ВходящийНомер"); f != nil {
			fields[f.Name] = doc.Header.Number
		} else if entity.Numerator == nil {
			if f := findOCRField(entity.Fields, "НомерДокумента", "Номер", "Number"); f != nil {
				fields[f.Name] = doc.Header.Number
			}
		}
	}

	if f := findOCRField(entity.Fields, "Организация", "НашаОрганизация", "Organization"); f != nil {
		if val, ok := resolver.resolveOrganization(*f, ourOrg); ok {
			fields[f.Name] = val
		}
	}

	var cpCandidates []string
	if outgoing {
		cpCandidates = []string{"Покупатель", "Заказчик", "Клиент", "Контрагент", "Counterparty"}
	} else {
		cpCandidates = []string{"Поставщик", "Продавец", "Исполнитель", "Контрагент", "Counterparty"}
	}
	if f := findOCRField(entity.Fields, cpCandidates...); f != nil {
		if _, already := fields[f.Name]; !already {
			if val, ok := resolver.resolveCounterparty(*f, counterparty, outgoing); ok {
				fields[f.Name] = val
			}
		}
	}

	if f := findOCRField(entity.Fields, "Склад", "СкладНазначения", "Warehouse"); f != nil {
		if val, ok := resolver.resolveWarehouse(*f); ok {
			fields[f.Name] = val
		}
	}

	setNumIfNonZero := func(val float64, candidates ...string) {
		if val == 0 {
			return
		}
		if f := findOCRField(entity.Fields, candidates...); f != nil {
			if _, exists := fields[f.Name]; !exists {
				fields[f.Name] = val
			}
		}
	}
	setNumIfNonZero(doc.Header.Totals.TotalWithVAT.InexactFloat64(), "Сумма", "СуммаДокумента", "Всего", "Итого", "Amount")
	setNumIfNonZero(doc.Header.Totals.AmountWithoutVAT.InexactFloat64(), "СуммаБезНДС", "AmountWithoutVAT")
	setNumIfNonZero(doc.Header.Totals.VATAmount.InexactFloat64(), "СуммаНДС", "НДС", "VATAmount")

	if f := findOCRField(entity.Fields, "СпособУчетаНДС"); f != nil {
		vatMode := detectOCRVATMode(doc.Items)
		if metadata.IsEnum(f.Type) {
			enumName := f.EnumName
			if enumName == "" {
				enumName = metadata.EnumTypeName(f.Type)
			}
			if en := s.reg.GetEnum(enumName); en != nil {
				for _, v := range en.Values {
					if strings.EqualFold(v, vatMode) {
						fields[f.Name] = v
						break
					}
				}
			}
		} else {
			fields[f.Name] = vatMode
		}
	}

	if doc.Header.Contract != "" {
		if f := findOCRField(entity.Fields, "Договор", "Основание", "Contract"); f != nil {
			if val, ok := resolver.resolveOptionalTextOrRef(*f, doc.Header.Contract); ok {
				fields[f.Name] = val
			}
		}
	}

	commentParts := []string{"OCR (" + string(doc.Header.DocType) + ")"}
	if doc.Header.Number != "" {
		commentParts = append(commentParts, "№"+doc.Header.Number)
	}
	if doc.Header.Date != "" {
		commentParts = append(commentParts, "от "+doc.Header.Date)
	}
	if counterparty.Name != "" {
		commentParts = append(commentParts, counterparty.Name)
	}
	if counterparty.INN != "" {
		commentParts = append(commentParts, "ИНН "+counterparty.INN)
	}
	if f := findOCRField(entity.Fields, "Комментарий", "Примечание", "НазначениеПлатежа", "Comment"); f != nil {
		fields[f.Name] = strings.Join(commentParts, " ")
	}

	tpRows := make(map[string][]map[string]any)
	if len(entity.TableParts) > 0 && len(doc.Items) > 0 {
		tp := entity.TableParts[0]
		rows := make([]map[string]any, 0, len(doc.Items))
		for _, it := range doc.Items {
			row := make(map[string]any)
			if f := findOCRField(tp.Fields, "Номенклатура", "Товар", "Услуга", "Наименование", "Содержание", "Item"); f != nil {
				if val, ok := resolver.resolveItem(*f, it); ok {
					row[f.Name] = val
				}
			}
			if f := findOCRField(tp.Fields, "ЕдиницаИзмерения", "ЕдИзм", "Unit"); f != nil {
				if val, ok := resolver.resolveUnit(*f, it.Unit); ok {
					row[f.Name] = val
				}
			}
			if f := findOCRField(tp.Fields, "СтавкаНДС", "VATRate"); f != nil {
				if val, ok := resolver.resolveVATRate(*f, it.VATRate); ok {
					row[f.Name] = val
				}
			}
			setRowNum := func(val float64, candidates ...string) {
				if val == 0 {
					return
				}
				if f := findOCRField(tp.Fields, candidates...); f != nil {
					if _, exists := row[f.Name]; !exists {
						row[f.Name] = val
					}
				}
			}
			setRowNum(it.Quantity.InexactFloat64(), "Количество", "КолВо", "Quantity")
			setRowNum(it.Price.InexactFloat64(), "Цена", "Price")
			setRowNum(it.AmountWithoutVAT.InexactFloat64(), "СуммаБезНДС", "AmountWithoutVAT")
			setRowNum(it.VATAmount.InexactFloat64(), "СуммаНДС", "НДС", "VATAmount")
			rowTotal := it.AmountWithVAT.InexactFloat64()
			if rowTotal == 0 {
				rowTotal = it.AmountWithoutVAT.InexactFloat64()
			}
			setRowNum(rowTotal, "Сумма", "Всего", "СуммаСНДС", "Amount")
			if len(row) > 0 {
				rows = append(rows, row)
			}
		}
		if len(rows) > 0 {
			tpRows[tp.Name] = rows
		}
	}

	return fields, tpRows
}

func findOCRField(fields []metadata.Field, candidates ...string) *metadata.Field {
	for _, c := range candidates {
		for i := range fields {
			if strings.EqualFold(fields[i].Name, c) {
				return &fields[i]
			}
		}
	}
	return nil
}

func (s *Server) isOCROutgoingEntity(ctx context.Context, entity *metadata.Entity, doc *dococr.Document) bool {
	hasBuyer := findOCRField(entity.Fields, "Покупатель", "Заказчик", "Клиент") != nil
	hasSupplier := findOCRField(entity.Fields, "Поставщик", "Продавец", "Исполнитель") != nil
	if hasBuyer && !hasSupplier {
		return true
	}
	if hasSupplier && !hasBuyer {
		return false
	}
	low := strings.ToLower(entity.Name)
	for _, p := range []string{"реализац", "продаж", "отгрузк", "заказпокупател", "счетнаоплату", "возвратотпокупател"} {
		if strings.Contains(low, p) {
			return true
		}
	}
	if doc != nil && doc.Header.Seller.INN != "" {
		ourINNs := s.collectOurOrgINNs(ctx)
		if ourINNs[doc.Header.Seller.INN] && !ourINNs[doc.Header.Buyer.INN] {
			return true
		}
	}
	return false
}

func ocrNormalizeDateString(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	layouts := []string{
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
		"2006-01-02",
		"02.01.2006 15:04:05",
		"02.01.2006 15:04",
		"02.01.2006",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return ""
}

func ocrNormalizeMatchText(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	replacer := strings.NewReplacer("«", `"`, "»", `"`, "„", `"`, "“", `"`, "”", `"`, "'", `"`)
	s = replacer.Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

func (r *ocrDraftResolver) matchCatalog(refEntity *metadata.Entity, fieldCandidates []string, value string) string {
	val := strings.TrimSpace(value)
	if refEntity == nil || val == "" || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return ""
	}
	normTarget := ocrNormalizeMatchText(val)
	cacheKey := refEntity.Name + "|" + strings.Join(fieldCandidates, ",") + "|" + normTarget
	if id, ok := r.cache[cacheKey]; ok {
		return id
	}

	restricted := r.s.rowAccessRestricted(r.ctx, refEntity, "read")
	if !restricted {
		for _, fc := range fieldCandidates {
			f := findOCRField(refEntity.Fields, fc)
			if f == nil {
				continue
			}
			id, _, count, err := r.s.store.MatchCatalogByField(r.ctx, refEntity, f.Name, val)
			if err == nil && count == 1 && id != "" {
				r.cache[cacheKey] = id
				return id
			}
		}
	}

	params, err := r.s.rowFilterFor(r.ctx, refEntity, "read", storage.ListParams{Limit: 250})
	if err != nil {
		return ""
	}
	rows, err := r.s.store.List(r.ctx, refEntity.Name, refEntity, params)
	if err != nil {
		return ""
	}
	for _, fc := range fieldCandidates {
		f := findOCRField(refEntity.Fields, fc)
		if f == nil {
			continue
		}
		for _, row := range rows {
			rawVal, exists := row[f.Name]
			if !exists || rawVal == nil {
				continue
			}
			cand := ocrNormalizeMatchText(fmt.Sprint(rawVal))
			if cand != "" && cand == normTarget {
				id := strings.TrimSpace(fmt.Sprint(row["id"]))
				if id != "" {
					r.cache[cacheKey] = id
					return id
				}
			}
		}
	}
	return ""
}

func (r *ocrDraftResolver) firstCatalogID(refEntity *metadata.Entity) string {
	if refEntity == nil || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return ""
	}
	cacheKey := refEntity.Name + "|__first__"
	if id, ok := r.cache[cacheKey]; ok {
		return id
	}
	params, err := r.s.rowFilterFor(r.ctx, refEntity, "read", storage.ListParams{Limit: 1})
	if err != nil {
		return ""
	}
	rows, err := r.s.store.List(r.ctx, refEntity.Name, refEntity, params)
	if err != nil || len(rows) == 0 {
		return ""
	}
	id := strings.TrimSpace(fmt.Sprint(rows[0]["id"]))
	if id != "" && id != "<nil>" {
		r.cache[cacheKey] = id
		return id
	}
	return ""
}

func (r *ocrDraftResolver) createCatalogRecord(refEntity *metadata.Entity, candidateFields map[string]any) (string, error) {
	if refEntity == nil {
		return "", fmt.Errorf("nil refEntity")
	}
	if !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "write") {
		return "", fmt.Errorf("no write permission for %s", refEntity.Name)
	}
	fields := make(map[string]any)
	for k, v := range candidateFields {
		if v == nil {
			continue
		}
		if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
			continue
		}
		if f := findOCRField(refEntity.Fields, k); f != nil {
			fields[f.Name] = v
		}
	}
	svc := r.s.entityService()
	newRes, err := svc.NewObject(r.ctx, entityservice.NewObjectRequest{
		Entity: refEntity,
		Fields: fields,
	})
	if err != nil {
		return "", err
	}
	if newRes.DSLError != "" {
		return "", errors.New(newRes.DSLError)
	}
	obj := newRes.Object
	var rowAccessErr error
	res, err := svc.Save(r.ctx, entityservice.SaveRequest{
		Entity:        refEntity,
		ID:            obj.ID,
		IsNew:         true,
		Fields:        obj.Fields,
		TablePartRows: obj.TablePartRows,
		Preflight: func(txCtx context.Context, saveObj *runtime.Object) error {
			if rowAccessErr = r.s.autoFillRowAccessFields(txCtx, refEntity, "write", saveObj.Fields); rowAccessErr != nil {
				return errCreateRowAccessDenied
			}
			if rowAccessErr = r.s.checkDSLRowAccess(txCtx, refEntity, "write", uuid.Nil, saveObj.Fields); rowAccessErr != nil {
				return errCreateRowAccessDenied
			}
			return nil
		},
	})
	if err != nil {
		if errors.Is(err, errCreateRowAccessDenied) && rowAccessErr != nil {
			return "", rowAccessErr
		}
		return "", err
	}
	if res.DSLError != "" {
		return "", errors.New(res.DSLError)
	}
	return obj.ID.String(), nil
}

func (r *ocrDraftResolver) resolveOrganization(f metadata.Field, party dococr.Counterparty) (any, bool) {
	name := strings.TrimSpace(party.Name)
	if !metadata.IsReference(f.Type) {
		return name, name != ""
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if inn := strings.TrimSpace(party.INN); inn != "" {
		if id := r.matchCatalog(refEntity, []string{"ИНН", "INN"}, inn); id != "" {
			return id, true
		}
	}
	if name != "" {
		if id := r.matchCatalog(refEntity, []string{"Наименование", "ПолноеНаименование", "Name"}, name); id != "" {
			return id, true
		}
	}
	// Если организация из документа не найдена по ИНН/имени, берём уже заведённую
	// организацию из базы (типовой случай загрузки стороннего или тестового скана).
	if id := r.firstCatalogID(refEntity); id != "" {
		return id, true
	}
	if name == "" {
		name = "ООО «Наша организация»"
	}
	id, err := r.createCatalogRecord(refEntity, map[string]any{
		"Наименование":     name,
		"ИНН":              strings.TrimSpace(party.INN),
		"КПП":              strings.TrimSpace(party.KPP),
		"ОГРН":             strings.TrimSpace(party.OGRN),
		"ЮридическийАдрес": strings.TrimSpace(party.Address),
		"Адрес":            strings.TrimSpace(party.Address),
		"РасчётныйСчёт":    strings.TrimSpace(party.Account),
		"Банк":             strings.TrimSpace(party.BankName),
		"БИК":              strings.TrimSpace(party.BIK),
	})
	if err == nil && id != "" {
		r.cache[refEntity.Name+"|__first__"] = id
		return id, true
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveCounterparty(f metadata.Field, party dococr.Counterparty, outgoing bool) (any, bool) {
	name := strings.TrimSpace(party.Name)
	inn := strings.TrimSpace(party.INN)
	if name == "" && inn == "" {
		return nil, false
	}
	if !metadata.IsReference(f.Type) {
		if name != "" {
			return name, true
		}
		return "ИНН " + inn, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if inn != "" {
		if id := r.matchCatalog(refEntity, []string{"ИНН", "INN"}, inn); id != "" {
			return id, true
		}
	}
	if name != "" {
		if id := r.matchCatalog(refEntity, []string{"Наименование", "ПолноеНаименование", "Name"}, name); id != "" {
			return id, true
		}
	}
	if name == "" {
		name = "Контрагент (ИНН " + inn + ")"
	}
	fields := map[string]any{
		"Наименование":       name,
		"ПолноеНаименование": name,
		"ИНН":                inn,
		"КПП":                strings.TrimSpace(party.KPP),
		"Адрес":              strings.TrimSpace(party.Address),
		"ЮридическийАдрес":   strings.TrimSpace(party.Address),
		"РасчётныйСчёт":      strings.TrimSpace(party.Account),
		"Банк":               strings.TrimSpace(party.BankName),
		"БИК":                strings.TrimSpace(party.BIK),
	}
	if видField := findOCRField(refEntity.Fields, "Вид", "Kind"); видField != nil && metadata.IsEnum(видField.Type) {
		enumName := видField.EnumName
		if enumName == "" {
			enumName = metadata.EnumTypeName(видField.Type)
		}
		if en := r.s.reg.GetEnum(enumName); en != nil {
			want := "Поставщик"
			if outgoing {
				want = "Покупатель"
			}
			for _, v := range en.Values {
				if strings.EqualFold(v, want) {
					fields[видField.Name] = v
					break
				}
			}
		}
	}
	id, err := r.createCatalogRecord(refEntity, fields)
	if err == nil && id != "" {
		if inn != "" {
			r.cache[refEntity.Name+"|ИНН,INN|"+ocrNormalizeMatchText(inn)] = id
		}
		r.cache[refEntity.Name+"|Наименование,ПолноеНаименование,Name|"+ocrNormalizeMatchText(name)] = id
		return id, true
	}
	return name, true
}

func (r *ocrDraftResolver) resolveWarehouse(f metadata.Field) (any, bool) {
	if !metadata.IsReference(f.Type) || f.Default != "" {
		return nil, false
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.firstCatalogID(refEntity); id != "" {
		return id, true
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveOptionalTextOrRef(f metadata.Field, val string) (any, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return nil, false
	}
	if !metadata.IsReference(f.Type) {
		return val, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.matchCatalog(refEntity, []string{"Наименование", "Номер", "Name"}, val); id != "" {
		return id, true
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveUnit(f metadata.Field, rawUnit string) (any, bool) {
	unit := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rawUnit), "."))
	if unit == "" {
		unit = "шт"
	}
	if !metadata.IsReference(f.Type) {
		return unit, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.matchCatalog(refEntity, []string{"Наименование", "Сокращение", "КодОКЕИ", "Name"}, unit); id != "" {
		return id, true
	}
	id, err := r.createCatalogRecord(refEntity, map[string]any{
		"Наименование": unit,
		"Сокращение":   unit,
	})
	if err == nil && id != "" {
		r.cache[refEntity.Name+"|Наименование,Сокращение,КодОКЕИ,Name|"+ocrNormalizeMatchText(unit)] = id
		return id, true
	}
	return nil, false
}

func normalizeOCRVATRateLabel(raw string) (string, float64) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	switch {
	case s == "", strings.Contains(low, "без"), low == "none", low == "-":
		return "Без НДС", 0
	case low == "20" || low == "20%" || strings.Contains(low, "20/120"):
		return "20%", 20
	case low == "18" || low == "18%":
		return "18%", 18
	case low == "10" || low == "10%" || strings.Contains(low, "10/110"):
		return "10%", 10
	case low == "7" || low == "7%":
		return "7%", 7
	case low == "5" || low == "5%":
		return "5%", 5
	case low == "0" || low == "0%":
		return "0%", 0
	default:
		numStr := strings.TrimSuffix(strings.ReplaceAll(s, ",", "."), "%")
		pct, err := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		if err == nil {
			if !strings.HasSuffix(s, "%") {
				s += "%"
			}
			return s, pct
		}
		return s, 0
	}
}

func (r *ocrDraftResolver) resolveVATRate(f metadata.Field, rawRate string) (any, bool) {
	label, pct := normalizeOCRVATRateLabel(rawRate)
	if metadata.IsEnum(f.Type) {
		enumName := f.EnumName
		if enumName == "" {
			enumName = metadata.EnumTypeName(f.Type)
		}
		en := r.s.reg.GetEnum(enumName)
		if en == nil {
			return nil, false
		}
		candidates := []string{strings.TrimSpace(rawRate), label}
		if label == "Без НДС" {
			candidates = append(candidates, "БезНДС")
		} else if pct > 0 || label == "0%" {
			candidates = append(candidates, fmt.Sprintf("НДС%.0f", pct))
		}
		for _, cand := range candidates {
			if cand == "" {
				continue
			}
			for _, v := range en.Values {
				if strings.EqualFold(v, cand) {
					return v, true
				}
			}
		}
		return nil, false
	}
	if !metadata.IsReference(f.Type) {
		return label, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.matchCatalog(refEntity, []string{"Наименование", "Name"}, label); id != "" {
		return id, true
	}
	id, err := r.createCatalogRecord(refEntity, map[string]any{
		"Наименование": label,
		"Процент":      pct,
	})
	if err == nil && id != "" {
		r.cache[refEntity.Name+"|Наименование,Name|"+ocrNormalizeMatchText(label)] = id
		return id, true
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveItem(f metadata.Field, it dococr.LineItem) (any, bool) {
	name := strings.TrimSpace(it.Name)
	sku := strings.TrimSpace(it.Article)
	if name == "" && sku == "" {
		name = "Товар / услуга (OCR)"
	}
	if !metadata.IsReference(f.Type) {
		if name != "" {
			return name, true
		}
		return sku, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if sku != "" {
		if id := r.matchCatalog(refEntity, []string{"Артикул", "SKU"}, sku); id != "" {
			return id, true
		}
	}
	if name != "" {
		if id := r.matchCatalog(refEntity, []string{"Наименование", "Name"}, name); id != "" {
			return id, true
		}
	}
	if name == "" {
		name = sku
	}
	fields := map[string]any{
		"Наименование": name,
		"Артикул":      sku,
	}
	if unitF := findOCRField(refEntity.Fields, "ЕдиницаИзмерения", "ЕдИзм", "Unit"); unitF != nil {
		if val, ok := r.resolveUnit(*unitF, it.Unit); ok {
			fields[unitF.Name] = val
		}
	}
	if vatF := findOCRField(refEntity.Fields, "СтавкаНДС", "VATRate"); vatF != nil {
		if val, ok := r.resolveVATRate(*vatF, it.VATRate); ok {
			fields[vatF.Name] = val
		}
	}
	if actF := findOCRField(refEntity.Fields, "Активный", "Active"); actF != nil && actF.Type == metadata.FieldTypeBool {
		fields[actF.Name] = true
	}
	id, err := r.createCatalogRecord(refEntity, fields)
	if err == nil && id != "" {
		if sku != "" {
			r.cache[refEntity.Name+"|Артикул,SKU|"+ocrNormalizeMatchText(sku)] = id
		}
		r.cache[refEntity.Name+"|Наименование,Name|"+ocrNormalizeMatchText(name)] = id
		return id, true
	}
	return name, true
}

func buildOCRConfigFromRequest(r *http.Request) (llm.Config, bool, bool, error) {
	ocrMode := strings.ToLower(strings.TrimSpace(r.FormValue("ocr_mode")))
	analysisMode := strings.ToLower(strings.TrimSpace(r.FormValue("analysis_mode")))
	if ocrMode == "" && analysisMode == "" {
		return llm.Config{}, false, false, nil
	}
	if ocrMode == "" {
		ocrMode = "local"
	}
	if analysisMode == "" {
		analysisMode = "algo"
	}

	ocrEP, ocrModel, err := resolveStageEndpoint(
		"ocr_ep",
		"Выписка текста (OCR)",
		ocrMode,
		r.FormValue("ocr_provider"),
		r.FormValue("ocr_base_url"),
		r.FormValue("ocr_api_key"),
		r.FormValue("ocr_model"),
		"glm-ocr",
		true,
	)
	if err != nil {
		return llm.Config{}, true, false, err
	}

	if analysisMode == "algo" {
		cfg := llm.Config{
			Enabled:        true,
			Endpoints:      []llm.Endpoint{ocrEP},
			Models:         []llm.Model{ocrModel},
			DefaultProfile: llm.TaskDocuments,
			Profiles: []llm.Profile{
				{Task: llm.TaskDocuments, Models: []string{ocrModel.Name}},
			},
		}
		return cfg, true, true, nil
	}

	anEP, anModel, err := resolveStageEndpoint(
		"analysis_ep",
		"Обработка данных",
		analysisMode,
		r.FormValue("analysis_provider"),
		r.FormValue("analysis_base_url"),
		r.FormValue("analysis_api_key"),
		r.FormValue("analysis_model"),
		"qwen/qwen3-4b-2507",
		false,
	)
	if err != nil {
		return llm.Config{}, true, false, err
	}

	models := []llm.Model{ocrModel}
	if !strings.EqualFold(anModel.Name, ocrModel.Name) || anModel.Endpoint != ocrModel.Endpoint {
		models = append(models, anModel)
	}

	cfg := llm.Config{
		Enabled:        true,
		Endpoints:      []llm.Endpoint{ocrEP, anEP},
		Models:         models,
		DefaultProfile: llm.TaskDocuments,
		Profiles: []llm.Profile{
			{Task: llm.TaskDocuments, Models: []string{ocrModel.Name}},
			{Task: llm.TaskAnalysis, Models: []string{anModel.Name}},
		},
	}
	return cfg, true, false, nil
}

func resolveStageEndpoint(epName, stageLabel, mode, provider, baseURL, apiKey, modelName, defaultLocalModel string, vision bool) (llm.Endpoint, llm.Model, error) {
	baseURL = strings.TrimSpace(baseURL)
	apiKey = strings.TrimSpace(apiKey)
	modelName = strings.TrimSpace(modelName)

	if mode == "local" {
		if baseURL == "" {
			baseURL = "http://127.0.0.1:1234/v1"
		}
		if apiKey == "" {
			apiKey = "lm-studio"
		}
		if modelName == "" {
			modelName = defaultLocalModel
		}
		return llm.Endpoint{
				Name:       epName,
				Kind:       llm.KindCompatible,
				BaseURL:    baseURL,
				APIKey:     apiKey,
				TimeoutSec: 600,
			}, llm.Model{
				Name:      modelName,
				Endpoint:  epName,
				Vision:    vision,
				MaxTokens: 0,
			}, nil
	}

	if mode != "api" {
		return llm.Endpoint{}, llm.Model{}, fmt.Errorf("неизвестный режим %q для раздела «%s»", mode, stageLabel)
	}
	if apiKey == "" {
		return llm.Endpoint{}, llm.Model{}, fmt.Errorf("укажите API-ключ для раздела «%s»", stageLabel)
	}

	kind := llm.Kind(strings.ToLower(strings.TrimSpace(provider)))
	switch kind {
	case llm.KindOpenAI, llm.KindGemini, llm.KindAnthropic, llm.KindCompatible:
	default:
		kind = llm.KindOpenAI
	}

	if modelName == "" {
		switch kind {
		case llm.KindGemini:
			modelName = "gemini-2.5-flash"
		case llm.KindAnthropic:
			modelName = "claude-3-5-sonnet-latest"
		default:
			modelName = "gpt-4o-mini"
		}
	}

	return llm.Endpoint{
			Name:       epName,
			Kind:       kind,
			BaseURL:    baseURL,
			APIKey:     apiKey,
			TimeoutSec: 180,
		}, llm.Model{
			Name:      modelName,
			Endpoint:  epName,
			Vision:    vision,
			MaxTokens: 0,
		}, nil
}

func (s *Server) collectOurOrgINNs(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	if s.reg == nil || s.store == nil {
		return out
	}
	for _, e := range s.reg.Entities() {
		if e.Kind != metadata.KindCatalog {
			continue
		}
		low := strings.ToLower(e.Name)
		if !strings.Contains(low, "организац") && !strings.Contains(low, "company") && !strings.Contains(low, "org") {
			continue
		}
		rows, err := s.store.List(ctx, e.Name, e, storage.ListParams{Limit: 50, RowFilterEvaluated: true})
		if err != nil {
			continue
		}
		for _, row := range rows {
			for k, v := range row {
				kl := strings.ToLower(k)
				if kl == "инн" || kl == "inn" {
					if str := strings.TrimSpace(fmt.Sprint(v)); str != "" && str != "<nil>" {
						out[str] = true
					}
				}
			}
		}
	}
	return out
}

type ocrAISuggestionUsage struct {
	UsedAI       bool
	Model        string
	InputTokens  int
	OutputTokens int
}

func resolveOCREntitySuggestion(
	ctx context.Context,
	mode string,
	manualEntity string,
	doc *dococr.Document,
	entities []string,
	ourOrgINNs map[string]bool,
	aiRunner *llm.Runner,
	aiTask string,
) (ocrEntitySuggestion, ocrAISuggestionUsage) {
	if len(entities) == 0 {
		return ocrEntitySuggestion{}, ocrAISuggestionUsage{}
	}
	hasEntity := func(name string) (string, bool) {
		for _, e := range entities {
			if strings.EqualFold(e, name) {
				return e, true
			}
		}
		return "", false
	}

	if mode == "manual" {
		if match, ok := hasEntity(manualEntity); ok {
			return ocrEntitySuggestion{Entity: match, Source: "manual", Reason: "выбрано вручную"}, ocrAISuggestionUsage{}
		}
		ent, reason := suggestDocumentEntityAlgo(doc, entities, ourOrgINNs)
		return ocrEntitySuggestion{Entity: ent, Source: "manual", Reason: reason}, ocrAISuggestionUsage{}
	}

	if mode == "ai" && aiRunner != nil {
		if ent, reason, usage, ok := suggestDocumentEntityAI(ctx, aiRunner, aiTask, doc, entities, ourOrgINNs); ok {
			return ocrEntitySuggestion{Entity: ent, Source: "ai", Reason: reason}, usage
		} else if usage.UsedAI {
			ent, reason := suggestDocumentEntityAlgo(doc, entities, ourOrgINNs)
			return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: "ИИ недоступен — " + reason}, usage
		}
		ent, reason := suggestDocumentEntityAlgo(doc, entities, ourOrgINNs)
		return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: "ИИ недоступен — " + reason}, ocrAISuggestionUsage{}
	}

	ent, reason := suggestDocumentEntityAlgo(doc, entities, ourOrgINNs)
	return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: reason}, ocrAISuggestionUsage{}
}

// suggestDocumentEntityAlgo определяет наиболее подходящий вид документа конфигурации
// на основе типа распознанного документа, ключевых слов и ИНН собственных организаций.
func suggestDocumentEntityAlgo(doc *dococr.Document, entities []string, ourOrgINNs map[string]bool) (string, string) {
	if len(entities) == 0 {
		return "", ""
	}
	findMatching := func(patterns ...string) string {
		for _, p := range patterns {
			for _, e := range entities {
				if strings.Contains(strings.ToLower(e), p) {
					return e
				}
			}
		}
		return ""
	}

	if doc == nil {
		if e := findMatching("поступлени", "приход", "накладн"); e != "" {
			return e, "вид документа по умолчанию"
		}
		return entities[0], "первый доступный документ"
	}

	var sb strings.Builder
	sb.WriteString(strings.ToLower(string(doc.Header.DocType)))
	sb.WriteByte(' ')
	sb.WriteString(strings.ToLower(doc.Header.PaymentPurpose))
	sb.WriteByte(' ')
	sb.WriteString(strings.ToLower(doc.Header.Contract))
	sb.WriteByte(' ')
	sb.WriteString(strings.ToLower(doc.Quality.SourceFile))
	sb.WriteByte(' ')
	raw := doc.Quality.RawNotes
	if len(raw) > 1500 {
		raw = raw[:1500]
	}
	sb.WriteString(strings.ToLower(raw))
	text := sb.String()

	isOutgoing := doc.Header.Seller.INN != "" && ourOrgINNs[doc.Header.Seller.INN] && !ourOrgINNs[doc.Header.Buyer.INN]

	// 1. Специализированные складские/торговые сценарии по ключевым словам.
	switch {
	case strings.Contains(text, "возврат от покупател") || strings.Contains(text, "возврат товар"):
		if e := findMatching("возврат"); e != "" {
			return e, "обнаружен возврат товаров"
		}
	case strings.Contains(text, "инвентаризац"):
		if e := findMatching("инвентаризац"); e != "" {
			return e, "обнаружена инвентаризация"
		}
	case strings.Contains(text, "акт списани") || strings.Contains(text, "списание товар"):
		if e := findMatching("списани"); e != "" {
			return e, "обнаружено списание товаров"
		}
	case strings.Contains(text, "перемещение товар") || strings.Contains(text, "накладная на внутреннее перемещени"):
		if e := findMatching("перемещени"); e != "" {
			return e, "обнаружено перемещение товаров"
		}
	case strings.Contains(text, "оприходовани"):
		if e := findMatching("оприходовани"); e != "" {
			return e, "обнаружено оприходование товаров"
		}
	case strings.Contains(text, "заказ поставщику"):
		if e := findMatching("заказпоставщику", "заказ_поставщику"); e != "" {
			return e, "обнаружен заказ поставщику"
		}
	case strings.Contains(text, "заказ покупател") || strings.Contains(text, "заказ клиента"):
		if e := findMatching("заказпокупател", "заказ_покупател", "заказклиент"); e != "" {
			return e, "обнаружен заказ покупателя"
		}
	}

	// 2. По распознанному бухгалтерскому типу документа и направлению (входящий/исходящий).
	switch doc.Header.DocType {
	case dococr.DocTypePaymentOrder:
		if isOutgoing {
			if e := findMatching("оплатапоставщику", "списаниесосчета", "платеж", "оплат", "поступлени"); e != "" {
				return e, "платёжное поручение (исходящее)"
			}
		}
		if e := findMatching("оплат", "платеж", "банк", "поступлени"); e != "" {
			return e, "платёжное поручение"
		}
	case dococr.DocTypeCashReceipt:
		if e := findMatching("чек", "касс", "авансов", "поступлени"); e != "" {
			return e, "кассовый чек"
		}
	case dococr.DocTypeInvoice:
		if isOutgoing {
			if e := findMatching("счетнаоплату", "заказпокупател", "реализац"); e != "" {
				return e, "исходящий счёт на оплату (наша организация — продавец)"
			}
		}
		if e := findMatching("поступлениетоваров", "поступлени", "заказпоставщику", "счет"); e != "" {
			return e, "входящий счёт на оплату → приходная накладная"
		}
	case dococr.DocTypeUPD, dococr.DocTypeTORG12, dococr.DocTypeInvoiceVAT, dococr.DocTypeAct:
		if isOutgoing {
			if e := findMatching("реализациятоваров", "реализац", "продаж", "отгрузк"); e != "" {
				return e, fmt.Sprintf("исходящий документ (%s, наша организация — продавец)", doc.Header.DocType)
			}
		}
		if e := findMatching("поступлениетоваров", "поступлени", "приход", "покупк"); e != "" {
			return e, fmt.Sprintf("входящий документ (%s)", doc.Header.DocType)
		}
	}

	// 3. Безопасный фолбэк — приходная/основная накладная, а не первый по алфавиту документ.
	if isOutgoing {
		if e := findMatching("реализац", "продаж"); e != "" {
			return e, "наша организация указана продавцом"
		}
	}
	if e := findMatching("поступлениетоваров", "поступлени", "приход", "накладн", "реализац"); e != "" {
		return e, "стандартный входящий документ"
	}
	return entities[0], "первый доступный документ конфигурации"
}

func suggestDocumentEntityAI(
	ctx context.Context,
	runner *llm.Runner,
	task string,
	doc *dococr.Document,
	entities []string,
	ourOrgINNs map[string]bool,
) (string, string, ocrAISuggestionUsage, bool) {
	if runner == nil || doc == nil || len(entities) == 0 {
		return "", "", ocrAISuggestionUsage{}, false
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Выбери ОДИН наиболее подходящий вид документа конфигурации из списка: %s.\n", strings.Join(entities, ", "))
	fmt.Fprintf(&sb, "Тип документа: %s, номер: %s, дата: %s.\n", doc.Header.DocType, doc.Header.Number, doc.Header.Date)
	fmt.Fprintf(&sb, "Продавец: %s (ИНН %s). Покупатель: %s (ИНН %s).\n", doc.Header.Seller.Name, doc.Header.Seller.INN, doc.Header.Buyer.Name, doc.Header.Buyer.INN)
	if len(ourOrgINNs) > 0 {
		var inns []string
		for inn := range ourOrgINNs {
			inns = append(inns, inn)
		}
		sort.Strings(inns)
		fmt.Fprintf(&sb, "ИНН наших организаций: %s.\n", strings.Join(inns, ", "))
	}
	if doc.Header.PaymentPurpose != "" {
		fmt.Fprintf(&sb, "Назначение платежа: %s.\n", doc.Header.PaymentPurpose)
	}
	sb.WriteString(`Верни ТОЛЬКО JSON: {"entity":"<точное имя из списка>","reason":"<краткая причина по-русски>"}.`)

	resp, err := runner.Run(ctx, task, llm.ChatRequest{
		System:      "Ты — классификатор первичных бухгалтерских документов для OneBase. Возвращай только валидный JSON.",
		Messages:    []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(sb.String())}}},
		Temperature: 0,
		MaxTokens:   200,
		JSON:        true,
	})
	if err != nil {
		return "", "", ocrAISuggestionUsage{}, false
	}
	usage := ocrAISuggestionUsage{
		UsedAI:       true,
		Model:        resp.Model,
		InputTokens:  resp.InputTokens,
		OutputTokens: resp.OutputTokens,
	}
	text := strings.TrimSpace(resp.Text)
	if start := strings.IndexByte(text, '{'); start >= 0 {
		if end := strings.LastIndexByte(text, '}'); end > start {
			text = text[start : end+1]
		}
	}
	var parsed struct {
		Entity string `json:"entity"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return "", "", usage, false
	}
	for _, e := range entities {
		if strings.EqualFold(e, strings.TrimSpace(parsed.Entity)) {
			reason := strings.TrimSpace(parsed.Reason)
			if reason == "" {
				reason = "выбрано ИИ"
			}
			return e, reason, usage, true
		}
	}
	return "", "", usage, false
}

func detectOCRVATMode(items []dococr.LineItem) string {
	votesTop, votesIncl := 0, 0
	tol := decimal.NewFromFloat(0.05)
	for _, it := range items {
		if !it.Quantity.IsPositive() || !it.Price.IsPositive() || !it.VATAmount.IsPositive() {
			continue
		}
		prod := it.Quantity.Mul(it.Price).Round(2)
		diffNoVAT := prod.Sub(it.AmountWithoutVAT).Abs()
		diffWithVAT := prod.Sub(it.AmountWithVAT).Abs()
		if it.AmountWithoutVAT.IsPositive() && diffNoVAT.LessThanOrEqual(tol) && diffWithVAT.GreaterThan(tol) {
			votesTop++
		} else if it.AmountWithVAT.IsPositive() && diffWithVAT.LessThanOrEqual(tol) {
			votesIncl++
		}
	}
	if votesTop > votesIncl {
		return "Сверху"
	}
	return "ВТомЧисле"
}

func (s *Server) findDuplicateOCRDraft(ctx context.Context, entity *metadata.Entity, fields map[string]any, doc *dococr.Document) (existingID, existingNumber string, found bool) {
	if s == nil || s.store == nil || entity == nil || doc == nil {
		return "", "", false
	}
	incomingNum := strings.TrimSpace(doc.Header.Number)
	if incomingNum == "" {
		return "", "", false
	}
	dateStr := ocrNormalizeDateString(doc.Header.Date)
	outgoing := s.isOCROutgoingEntity(ctx, entity, doc)
	counterparty := doc.Header.Seller
	if outgoing {
		counterparty = doc.Header.Buyer
	}
	cpINN := strings.TrimSpace(counterparty.INN)
	cpName := ocrNormalizeMatchText(counterparty.Name)

	orgField := findOCRField(entity.Fields, "Организация", "НашаОрганизация", "Organization")
	var orgID string
	if orgField != nil {
		if v, ok := fields[orgField.Name]; ok && v != nil {
			orgID = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	var cpCandidates []string
	if outgoing {
		cpCandidates = []string{"Покупатель", "Заказчик", "Клиент", "Контрагент", "Counterparty"}
	} else {
		cpCandidates = []string{"Поставщик", "Продавец", "Исполнитель", "Контрагент", "Counterparty"}
	}
	cpField := findOCRField(entity.Fields, cpCandidates...)
	var cpID string
	if cpField != nil {
		if v, ok := fields[cpField.Name]; ok && v != nil {
			cpID = strings.TrimSpace(fmt.Sprint(v))
		}
	}
	var cpRefEntity *metadata.Entity
	if cpField != nil && metadata.IsReference(cpField.Type) {
		cpRefEntity = s.reg.GetEntity(cpField.RefEntity)
	}

	inNumField := findOCRField(entity.Fields, "ВходящийНомер")
	if inNumField == nil && entity.Numerator == nil {
		inNumField = findOCRField(entity.Fields, "НомерДокумента", "Номер", "Number")
	}
	if inNumField == nil {
		return "", "", false
	}
	dateField := findOCRField(entity.Fields, "Дата", "ДатаДокумента", "Date")

	const pageSize = 500
	for offset := 0; ; offset += pageSize {
		params, err := s.rowFilterFor(ctx, entity, "read", storage.ListParams{Limit: pageSize, Offset: offset})
		if err != nil {
			break
		}
		rows, err := s.store.List(ctx, entity.Name, entity, params)
		if err != nil || len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if del, _ := row["ПометкаУдаления"].(bool); del {
				continue
			}
			if del, _ := row["deletion_mark"].(bool); del {
				continue
			}
			rowInNum := strings.TrimSpace(fmt.Sprint(row[inNumField.Name]))
			if rowInNum == "" || rowInNum == "<nil>" || !strings.EqualFold(rowInNum, incomingNum) {
				continue
			}
			if dateField != nil && dateStr != "" {
				var rowDate string
				switch dv := row[dateField.Name].(type) {
				case time.Time:
					rowDate = dv.Format("2006-01-02")
				default:
					rowDate = ocrNormalizeDateString(fmt.Sprint(dv))
				}
				if rowDate != dateStr {
					continue
				}
			}
			if orgField != nil && orgID != "" {
				rowOrg := strings.TrimSpace(fmt.Sprint(row[orgField.Name]))
				if rowOrg != "" && rowOrg != "<nil>" && !strings.EqualFold(rowOrg, orgID) {
					continue
				}
			}
			if cpField != nil {
				rowCP := strings.TrimSpace(fmt.Sprint(row[cpField.Name]))
				matchedCP := false
				if cpID != "" && strings.EqualFold(rowCP, cpID) {
					matchedCP = true
				} else if cpRefEntity != nil && rowCP != "" && rowCP != "<nil>" {
					if uid, uerr := uuid.Parse(rowCP); uerr == nil {
						if cpRow, gerr := s.store.GetByID(ctx, cpRefEntity.Name, uid, cpRefEntity); gerr == nil {
							rowINN := strings.TrimSpace(fmt.Sprint(cpRow["ИНН"]))
							if rowINN == "" || rowINN == "<nil>" {
								rowINN = strings.TrimSpace(fmt.Sprint(cpRow["INN"]))
							}
							rowName := ocrNormalizeMatchText(fmt.Sprint(cpRow["Наименование"]))
							if cpINN != "" && rowINN != "" && rowINN != "<nil>" && cpINN == rowINN {
								matchedCP = true
							} else if cpName != "" && rowName == cpName {
								matchedCP = true
							}
						}
					}
				} else if cpName != "" && ocrNormalizeMatchText(rowCP) == cpName {
					matchedCP = true
				}
				if !matchedCP {
					continue
				}
			}
			id := strings.TrimSpace(fmt.Sprint(row["id"]))
			s.maskRecord(ctx, entity, row)
			var num string
			if v, ok := row["Номер"]; ok && v != nil {
				num = strings.TrimSpace(fmt.Sprint(v))
			}
			return id, num, true
		}
		if len(rows) < pageSize {
			break
		}
	}
	return "", "", false
}

func safeOCRError(err error) string {
	if err == nil {
		return ""
	}
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("ошибка внешнего сервиса (%s, HTTP %d)", apiErr.Provider, apiErr.StatusCode)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Sprintf("ошибка сетевого подключения при обращении к сервису OCR (%s)", urlErr.Op)
	}
	return llm.SafeErr(err)
}

func hasCustomOCREndpointParams(r *http.Request) bool {
	if r == nil {
		return false
	}
	if strings.TrimSpace(r.FormValue("ocr_base_url")) != "" ||
		strings.TrimSpace(r.FormValue("analysis_base_url")) != "" ||
		strings.TrimSpace(r.FormValue("ocr_api_key")) != "" ||
		strings.TrimSpace(r.FormValue("analysis_api_key")) != "" ||
		strings.TrimSpace(r.FormValue("ocr_provider")) != "" ||
		strings.TrimSpace(r.FormValue("analysis_provider")) != "" {
		return true
	}
	ocrMode := strings.ToLower(strings.TrimSpace(r.FormValue("ocr_mode")))
	anMode := strings.ToLower(strings.TrimSpace(r.FormValue("analysis_mode")))
	return ocrMode == "api" || ocrMode == "local" || anMode == "api" || anMode == "local"
}

var ocrBlockedIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("168.63.129.16/32"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

func isPublicOCRAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, p := range ocrBlockedIPPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// validateOCRAdminURL защищает от небезопасных схем и cloud metadata SSRF при настройке URL администратором,
// сохраняя возможность подключения к локальному серверу (127.0.0.1 / localhost).
func validateOCRAdminURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return fmt.Errorf("некорректный URL сервиса OCR")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("допускаются только схемы http и https")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "metadata.google.internal" || host == "metadata" || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("запрещённый metadata-хост %q", host)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsLinkLocalUnicast() || ip == netip.MustParseAddr("168.63.129.16") {
			return fmt.Errorf("запрещённый link-local/metadata IP-адрес %s", ip)
		}
	}
	return nil
}

// validateOCRBaseURL проверяет пользовательский URL сервиса OCR на защиту от SSRF:
// разрешены только http/https и публично маршрутизируемые адреса.
func validateOCRBaseURL(ctx context.Context, raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !u.IsAbs() || u.Host == "" || u.User != nil {
		return fmt.Errorf("некорректный URL сервиса OCR")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("допускаются только схемы http и https")
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "metadata.google.internal" || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("запрещённый внутренний хост %q", host)
	}
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = strings.TrimSuffix(strings.ToLower(ascii), ".")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !isPublicOCRAddr(ip) {
			return fmt.Errorf("запрещённый непубличный IP-адрес %s", ip)
		}
		return nil
	}
	resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(resolved) == 0 {
		return fmt.Errorf("не удалось разрешить хост %q", host)
	}
	for _, r := range resolved {
		if addr, ok := netip.AddrFromSlice(r.IP); !ok || !isPublicOCRAddr(addr) {
			return fmt.Errorf("хост %q указывает на внутренний IP-адрес", host)
		}
	}
	return nil
}
