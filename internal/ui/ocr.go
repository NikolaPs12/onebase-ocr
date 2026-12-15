package ui

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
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
	ID      string `json:"id"`
	Source  string `json:"source"`
	BaseURL string `json:"base_url,omitempty"`
	Live    bool   `json:"live"`
	Managed bool   `json:"managed,omitempty"`
	IsOCR   bool   `json:"is_ocr,omitempty"`
}

func isOCRSpecializedModelID(id string) bool {
	low := strings.ToLower(strings.TrimSpace(id))
	return strings.Contains(low, "ocr") || strings.Contains(low, "paddle")
}

// discoverLocalModels опрашивает локальные серверы моделей (LM Studio, llama.cpp, Ollama)
// и объединяет найденные модели с уже известными локальными моделями ПК.
func (s *Server) discoverLocalModels(ctx context.Context, stored llm.Config, probeLocal bool) []localModelOption {
	seen := make(map[string]int)
	var out []localModelOption
	add := func(id, source, baseURL string, live bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		key := strings.ToLower(id)
		if strings.Contains(key, "embed") {
			return
		}
		isOCR := isOCRSpecializedModelID(id)
		if idx, exists := seen[key]; exists {
			if live && !out[idx].Live {
				out[idx].Live = true
				out[idx].Source = source
				out[idx].BaseURL = baseURL
			}
			return
		}
		seen[key] = len(out)
		out = append(out, localModelOption{
			ID:      id,
			Source:  source,
			BaseURL: baseURL,
			Live:    live,
			IsOCR:   isOCR,
		})
	}

	if probeLocal {
		probeCtx, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		defer cancel()
		client := &http.Client{Timeout: 800 * time.Millisecond}

		type probeTarget struct {
			baseURL string
			source  string
		}
		targets := []probeTarget{
			{baseURL: "http://127.0.0.1:1234/v1", source: "LM Studio"},
			{baseURL: "http://127.0.0.1:1235/v1", source: "llama.cpp"},
			{baseURL: "http://127.0.0.1:1236/v1", source: "llama.cpp"},
			{baseURL: "http://127.0.0.1:8081/v1", source: "llama.cpp"},
		}
		if extra := strings.TrimSpace(os.Getenv("ONEBASE_LOCAL_LLM_URLS")); extra != "" {
			for _, u := range strings.Split(extra, ",") {
				u = strings.TrimRight(strings.TrimSpace(u), "/")
				if u != "" {
					targets = append(targets, probeTarget{baseURL: u, source: "Local API"})
				}
			}
		}
		for _, tgt := range targets {
			if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(tgt.baseURL, "/")+"/models", nil); err == nil {
				if resp, err := client.Do(req); err == nil {
					var payload struct {
						Data []struct {
							ID string `json:"id"`
						} `json:"data"`
					}
					if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&payload) == nil {
						for _, m := range payload.Data {
							add(m.ID, tgt.source, tgt.baseURL, true)
						}
					}
					_ = resp.Body.Close()
				}
			}
		}

		// Ollama (/api/tags)
		if req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1:11434/api/tags", nil); err == nil {
			if resp, err := client.Do(req); err == nil {
				var payload struct {
					Models []struct {
						Name string `json:"name"`
					} `json:"models"`
				}
				if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&payload) == nil {
					for _, m := range payload.Models {
						add(m.Name, "Ollama", "http://127.0.0.1:11434/v1", true)
					}
				}
				_ = resp.Body.Close()
			}
		}

		// Управляемые локальные модели ПК (автозапуск по очереди — одна активная нейронка за раз).
		for _, spec := range llm.LocalManagedSpecs() {
			key := strings.ToLower(strings.TrimSpace(spec.Alias))
			if idx, exists := seen[key]; exists {
				out[idx].Managed = true
				if strings.TrimSpace(out[idx].BaseURL) == "" {
					out[idx].BaseURL = spec.BaseURL
				}
			} else {
				add(spec.Alias, "llama.cpp", spec.BaseURL, false)
				if idx, ok := seen[key]; ok {
					out[idx].Managed = true
				}
			}
		}
	}

	// Локальные модели из настроек базы (KindCompatible)
	epKinds := make(map[string]llm.Kind, len(stored.Endpoints))
	epURLs := make(map[string]string, len(stored.Endpoints))
	for _, ep := range stored.Endpoints {
		epKinds[ep.Name] = ep.Kind
		epURLs[ep.Name] = ep.BaseURL
	}
	for _, m := range stored.Models {
		if epKinds[m.Endpoint] == llm.KindCompatible {
			add(m.Name, "настройки базы", epURLs[m.Endpoint], false)
		}
	}

	// Сортируем: сначала активные, среди них LFM3 — в приоритете для 2-го этапа анализа,
	// а специализированные OCR-only модели (PaddleOCR-VL, GLM-OCR) опускаем ниже.
	modelPriority := func(id string) int {
		low := strings.ToLower(id)
		if strings.Contains(low, "lfm3") {
			return 0
		}
		if isOCRSpecializedModelID(low) {
			return 9
		}
		return 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		availI := out[i].Live || out[i].Managed
		availJ := out[j].Live || out[j].Managed
		if availI != availJ {
			return availI
		}
		if out[i].Live != out[j].Live {
			return out[i].Live
		}
		pi, pj := modelPriority(out[i].ID), modelPriority(out[j].ID)
		if pi != pj {
			return pi < pj
		}
		return false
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

// ocrLocalModelsControl запускает или останавливает управляемые локальные нейросети
// прямо из раздела «Распознавание» (строго одна активная модель одновременно).
func (s *Server) ocrLocalModelsControl(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) || !s.isAdmin(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Управление локальными моделями доступно только администратору"})
		return
	}
	var req struct {
		Action string `json:"action"` // start | stop | stop_all
		Model  string `json:"model"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Некорректный JSON-запрос"})
		return
	}
	act := strings.ToLower(strings.TrimSpace(req.Action))
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()

	switch act {
	case "start":
		if strings.TrimSpace(req.Model) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Не указана модель для запуска"})
			return
		}
		if _, err := llm.StartLocalModelExclusive(ctx, req.Model); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": safeOCRError(err)})
			return
		}
	case "stop":
		if err := llm.StopLocalModel(ctx, req.Model); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": safeOCRError(err)})
			return
		}
	case "stop_all":
		if err := llm.ShutdownLocalModels(ctx); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": safeOCRError(err)})
			return
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Неизвестное действие (допустимы start, stop, stop_all)"})
		return
	}

	cfg, _ := s.store.GetLLMConfig(r.Context())
	models := s.discoverLocalModels(r.Context(), cfg, true)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"models": models,
	})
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
	SavedJSONFile string                `json:"saved_json_file,omitempty"`
	SavedXLSXFile string                `json:"saved_xlsx_file,omitempty"`
}

type ocrPreparedFile struct {
	Filename string
	Data     []byte
}

type ocrPreparedRequest struct {
	user         *auth.User
	dailyCap     int
	rec          *dococr.Recognizer
	files        []ocrPreparedFile
	initErrors   []dococr.FileError
	totalFiles   int
	docEntities  []string
	entityMode   string
	manualEntity string
	ourOrgINNs   map[string]bool
	ourOrgInfo   ocrOurOrgInfo
	aiRunner     *llm.Runner
	aiTask       string
}

type ocrAsyncJob struct {
	mu          sync.Mutex
	ID          string                `json:"id"`
	OwnerID     string                `json:"-"`
	Status      string                `json:"status"` // running | done | error
	Total       int                   `json:"total"`
	Completed   int                   `json:"completed"`
	CurrentFile string                `json:"current_file,omitempty"`
	Error       string                `json:"error,omitempty"`
	Result      *ocrRecognizeResponse `json:"result,omitempty"`
	CreatedAt   time.Time             `json:"-"`
	UpdatedAt   time.Time             `json:"-"`
}

func (s *Server) prepareOCRRequest(w http.ResponseWriter, r *http.Request) (*ocrPreparedRequest, bool) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Распознавание документов (OCR) вам недоступно"})
		return nil, false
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
		return nil, false
	}

	dailyCap := s.store.GetAIDailyTokenCap(r.Context())
	if s.isOCRDailyCapExceeded(r.Context(), dailyCap) {
		writeJSON(w, http.StatusOK, map[string]any{
			"error": "Суточный лимит токенов ИИ исчерпан — попробуйте завтра или увеличьте ai.daily_token_cap.",
		})
		return nil, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, int64(dococr.MaxFileSize)*4)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Не удалось разобрать загруженные файлы: " + err.Error()})
		return nil, false
	}

	isAdmin := s.isAdmin(r)
	if !isAdmin {
		if rawOCRURL := strings.TrimSpace(r.FormValue("ocr_base_url")); rawOCRURL != "" {
			if err := validateOCRBaseURL(r.Context(), rawOCRURL); err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
				return nil, false
			}
		}
		if rawAnURL := strings.TrimSpace(r.FormValue("analysis_base_url")); rawAnURL != "" {
			if err := validateOCRBaseURL(r.Context(), rawAnURL); err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
				return nil, false
			}
		}
		if hasCustomOCREndpointParams(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error": "Указание произвольных URL, провайдеров и API-ключей OCR разрешено только администратору",
			})
			return nil, false
		}
	} else {
		for _, field := range []string{"ocr_base_url", "analysis_base_url"} {
			if rawURL := strings.TrimSpace(r.FormValue(field)); rawURL != "" {
				if err := validateOCRAdminURL(rawURL); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
					return nil, false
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
			return nil, false
		}
	} else {
		anMode := strings.ToLower(strings.TrimSpace(r.FormValue("analysis_mode")))
		algoParse = anMode == "algo"
	}

	if !customPipeline {
		storedCfg, err := s.store.GetLLMConfig(r.Context())
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{"error": "Конфиг ИИ повреждён: " + err.Error()})
			return nil, false
		}
		if !storedCfg.Enabled || len(storedCfg.Models) == 0 {
			writeJSON(w, http.StatusOK, map[string]any{
				"error": "ИИ-помощник не настроен — укажите провайдера, модель (vision) и профиль «документы» в настройках.",
			})
			return nil, false
		}
		cfg = storedCfg
	}

	rawFiles := r.MultipartForm.File["file"]
	if len(rawFiles) == 0 {
		rawFiles = r.MultipartForm.File["document"]
	}
	if len(rawFiles) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Выберите хотя бы один файл для обработки"})
		return nil, false
	}

	forceVision := r.FormValue("force_vision") == "1" || strings.EqualFold(r.FormValue("force_vision"), "true")
	hybridPDF := r.FormValue("hybrid_pdf") == "1" || strings.EqualFold(r.FormValue("hybrid_pdf"), "true")
	twoStageOCR := r.FormValue("two_stage_ocr") == "1" || strings.EqualFold(r.FormValue("two_stage_ocr"), "true")
	verifyOCR := r.FormValue("verify_ocr") == "1" || strings.EqualFold(r.FormValue("verify_ocr"), "true")
	ocrQuality := strings.ToLower(strings.TrimSpace(r.FormValue("ocr_quality")))
	profile := strings.ToLower(strings.TrimSpace(r.FormValue("profile")))

	runner := llm.New(cfg, nil)
	rec := dococr.NewRecognizer(runner, dococr.Options{
		Profile:         profile,
		TwoStageOCR:     twoStageOCR,
		AlgoParse:       algoParse,
		VerifyWithOCR:   verifyOCR,
		OCRQuality:      ocrQuality,
		ForceVision:     forceVision,
		HybridPDFVision: hybridPDF,
	})

	prepFiles := make([]ocrPreparedFile, 0, len(rawFiles))
	var initErrors []dococr.FileError
	for _, fh := range rawFiles {
		if fh.Size > dococr.MaxFileSize {
			initErrors = append(initErrors, dococr.FileError{
				File:  fh.Filename,
				Error: "файл превышает лимит 25 МБ",
			})
			continue
		}
		f, err := fh.Open()
		if err != nil {
			initErrors = append(initErrors, dococr.FileError{
				File:  fh.Filename,
				Error: "не удалось открыть файл: " + err.Error(),
			})
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, dococr.MaxFileSize+1))
		_ = f.Close()
		if readErr != nil {
			initErrors = append(initErrors, dococr.FileError{
				File:  fh.Filename,
				Error: "ошибка чтения файла: " + readErr.Error(),
			})
			continue
		}
		if len(data) > dococr.MaxFileSize {
			initErrors = append(initErrors, dococr.FileError{
				File:  fh.Filename,
				Error: "файл превышает лимит 25 МБ",
			})
			continue
		}
		prepFiles = append(prepFiles, ocrPreparedFile{Filename: fh.Filename, Data: data})
	}

	docEntities := s.writableDocEntities(r)
	entityMode := strings.ToLower(strings.TrimSpace(r.FormValue("entity_mode")))
	if entityMode == "" {
		entityMode = "algo"
	}
	manualEntity := strings.TrimSpace(r.FormValue("manual_entity"))
	ourOrgInfo := s.collectOurOrgInfo(r.Context())
	ourOrgINNs := ourOrgInfo.inns

	var aiRunner *llm.Runner
	aiTask := llm.TaskAnalysis
	if len(docEntities) > 0 && entityMode == "ai" {
		if !algoParse && len(cfg.Models) > 0 {
			aiRunner = runner
		} else if storedCfg, err := s.store.GetLLMConfig(r.Context()); err == nil && storedCfg.Enabled && len(storedCfg.Models) > 0 {
			aiRunner = llm.New(storedCfg, nil)
		} else if len(cfg.Models) > 0 {
			aiRunner = runner
			aiTask = llm.TaskDocuments
		}
	}

	return &ocrPreparedRequest{
		user:         user,
		dailyCap:     dailyCap,
		rec:          rec,
		files:        prepFiles,
		initErrors:   initErrors,
		totalFiles:   len(rawFiles),
		docEntities:  docEntities,
		entityMode:   entityMode,
		manualEntity: manualEntity,
		ourOrgINNs:   ourOrgINNs,
		ourOrgInfo:   ourOrgInfo,
		aiRunner:     aiRunner,
		aiTask:       aiTask,
	}, true
}

func (s *Server) isOCRDailyCapExceeded(ctx context.Context, dailyCap int) bool {
	if dailyCap <= 0 || s.store == nil {
		return false
	}
	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	used, err := s.store.AITokensUsedSince(ctx, midnight)
	return err == nil && used >= dailyCap
}

func (s *Server) executePreparedOCR(ctx context.Context, prep *ocrPreparedRequest, onProgress func(done int, file string)) ocrRecognizeResponse {
	result := &dococr.BatchResult{
		Documents: make([]*dococr.Document, 0, len(prep.files)),
		Errors:    append([]dococr.FileError(nil), prep.initErrors...),
	}
	completed := len(prep.initErrors)

	var runnable []dococr.BatchInputFile
	for _, pf := range prep.files {
		if ctx.Err() != nil {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  pf.Filename,
				Error: "обработка прервана по таймауту или завершению сервера",
			})
			completed++
			continue
		}
		if s.isOCRDailyCapExceeded(ctx, prep.dailyCap) {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  pf.Filename,
				Error: "суточный лимит токенов ИИ исчерпан",
			})
			completed++
			continue
		}
		runnable = append(runnable, dococr.BatchInputFile{
			Filename: pf.Filename,
			Data:     pf.Data,
		})
	}

	baseCompleted := completed
	batchRes := prep.rec.RecognizeBatchBytes(ctx, runnable, func(stage, current, total int, filename string) {
		if onProgress == nil {
			return
		}
		if stage == 1 {
			onProgress(baseCompleted, fmt.Sprintf("Этап 1/2 (OCR): %s (%d/%d)", filename, current+1, total))
		} else {
			onProgress(baseCompleted+current, fmt.Sprintf("Этап 2/2 (анализ): %s (%d/%d)", filename, current+1, total))
		}
	})

	for idx, res := range batchRes {
		if res.Error != nil {
			result.Errors = append(result.Errors, dococr.FileError{
				File:  res.Filename,
				Error: safeOCRError(res.Error),
			})
		} else if res.Document != nil {
			result.Documents = append(result.Documents, res.Document)
			entry := storage.AIAuditEntry{
				Task:         llm.TaskDocuments,
				Model:        res.Document.Quality.Model,
				Query:        "ocr:" + res.Filename,
				Rows:         len(res.Document.Items),
				InputTokens:  res.Document.Quality.InputTokens,
				OutputTokens: res.Document.Quality.OutputTokens,
			}
			if prep.user != nil {
				entry.UserID, entry.UserLogin = prep.user.ID, prep.user.Login
			}
			s.store.LogAIQuery(ctx, entry)
		}
		completed = baseCompleted + idx + 1
		if onProgress != nil {
			onProgress(completed, res.Filename)
		}
	}

	resp := ocrRecognizeResponse{BatchResult: result}
	if len(prep.docEntities) > 0 && len(result.Documents) > 0 {
		resp.Suggestions = make([]ocrEntitySuggestion, len(result.Documents))
		for i, doc := range result.Documents {
			docRunner := prep.aiRunner
			if docRunner != nil && s.isOCRDailyCapExceeded(ctx, prep.dailyCap) {
				docRunner = nil
			}
			sug, usage := resolveOCREntitySuggestionWithOrg(ctx, prep.entityMode, prep.manualEntity, doc, prep.docEntities, prep.ourOrgInfo, docRunner, prep.aiTask)
			resp.Suggestions[i] = sug
			if usage.UsedAI {
				aiEntry := storage.AIAuditEntry{
					Task:         prep.aiTask,
					Model:        usage.Model,
					Query:        "ocr-classify:" + doc.Quality.SourceFile,
					Rows:         1,
					InputTokens:  usage.InputTokens,
					OutputTokens: usage.OutputTokens,
				}
				if prep.user != nil {
					aiEntry.UserID, aiEntry.UserLogin = prep.user.ID, prep.user.Login
				}
				s.store.LogAIQuery(ctx, aiEntry)
			}
		}
	}

	s.saveOCRArchiveFiles(&resp)
	return resp
}

// ocrRecognize принимает один или несколько файлов (PNG/JPEG/WEBP/PDF) через
// multipart/form-data, распознаёт их через dococr.Recognizer и возвращает JSON.
func (s *Server) ocrRecognize(w http.ResponseWriter, r *http.Request) {
	prep, ok := s.prepareOCRRequest(w, r)
	if !ok {
		return
	}
	resp := s.executePreparedOCR(r.Context(), prep, nil)
	writeJSON(w, http.StatusOK, resp)
}

// ocrStartJob запускает пакетное распознавание в фоне с отслеживанием прогресса.
func (s *Server) ocrStartJob(w http.ResponseWriter, r *http.Request) {
	prep, ok := s.prepareOCRRequest(w, r)
	if !ok {
		return
	}
	jobID := ocrRandHex(12)
	ownerID := ""
	if prep.user != nil {
		ownerID = prep.user.ID
	}
	now := time.Now()
	job := &ocrAsyncJob{
		ID:        jobID,
		OwnerID:   ownerID,
		Status:    "running",
		Total:     prep.totalFiles,
		Completed: len(prep.initErrors),
		CreatedAt: now,
		UpdatedAt: now,
	}

	s.ocrJobsMu.Lock()
	if s.ocrJobs == nil {
		s.ocrJobs = make(map[string]*ocrAsyncJob)
	}
	for k, existing := range s.ocrJobs {
		if existing.Status != "running" && now.Sub(existing.UpdatedAt) > 30*time.Minute {
			delete(s.ocrJobs, k)
		}
	}
	s.ocrJobs[jobID] = job
	s.ocrJobsMu.Unlock()

	baseCtx := s.backgroundCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	hasBG := s.backgroundCtx != nil
	if hasBG {
		s.backgroundWG.Add(1)
	}
	go func() {
		if hasBG {
			defer s.backgroundWG.Done()
		}
		ctx, cancel := context.WithTimeout(baseCtx, 30*time.Minute)
		defer cancel()

		resp := s.executePreparedOCR(ctx, prep, func(done int, file string) {
			job.mu.Lock()
			job.Completed = done
			job.CurrentFile = file
			job.UpdatedAt = time.Now()
			job.mu.Unlock()
		})

		job.mu.Lock()
		job.Completed = prep.totalFiles
		job.CurrentFile = ""
		job.Result = &resp
		if ctx.Err() != nil {
			job.Status = "error"
			job.Error = "обработка прервана по таймауту или завершению сервера"
		} else {
			job.Status = "done"
		}
		job.UpdatedAt = time.Now()
		job.mu.Unlock()
	}()

	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id": jobID,
		"total":  prep.totalFiles,
	})
}

func (s *Server) ocrJobStatus(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Доступ к OCR ограничен"})
		return
	}
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "" {
		id = strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/ui/ocr/jobs/"))
	}
	s.ocrJobsMu.Lock()
	job := s.ocrJobs[id]
	s.ocrJobsMu.Unlock()
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Задача распознавания не найдена"})
		return
	}
	user := auth.UserFromContext(r.Context())
	if !s.isAdmin(r) && job.OwnerID != "" && (user == nil || user.ID != job.OwnerID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Доступ к чужой задаче OCR запрещён"})
		return
	}
	job.mu.Lock()
	snap := map[string]any{
		"id":           job.ID,
		"status":       job.Status,
		"total":        job.Total,
		"completed":    job.Completed,
		"current_file": job.CurrentFile,
		"error":        job.Error,
		"result":       job.Result,
	}
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func ocrRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) ocrDownloadArchive(w http.ResponseWriter, r *http.Request) {
	if !s.aiDataAllowed(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Доступ к результатам OCR ограничен"})
		return
	}
	name := strings.TrimSpace(chi.URLParam(r, "file"))
	if name == "" {
		name = strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/ui/ocr/archive/"))
	}
	if name == "" || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || filepath.Base(name) != name {
		http.Error(w, "invalid file name", http.StatusBadRequest)
		return
	}
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".json" && ext != ".xlsx" {
		http.Error(w, "unsupported file type", http.StatusBadRequest)
		return
	}
	dir := s.ocrArchiveDir()
	if dir == "" {
		http.NotFound(w, r)
		return
	}
	fullPath := filepath.Join(dir, name)
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}
	if ext == ".json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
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
	prefix := fmt.Sprintf("%s_%s_%s", time.Now().Format("20060102_150405"), ocrRandHex(4), stem)

	jsonName := prefix + ".json"
	jsonPath := filepath.Join(dir, jsonName)
	if raw, err := json.MarshalIndent(resp, "", "  "); err == nil {
		if err := os.WriteFile(jsonPath, raw, 0o600); err == nil {
			resp.SavedJSONFile = jsonName
		}
	}

	xlsxName := prefix + ".xlsx"
	xlsxPath := filepath.Join(dir, xlsxName)
	if xlsxBytes, err := dococr.ExportExcel(resp.BatchResult); err == nil {
		if err := os.WriteFile(xlsxPath, xlsxBytes, 0o600); err == nil {
			resp.SavedXLSXFile = xlsxName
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
		Post     bool            `json:"post,omitempty"`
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

	fields, tpRows, resolveWarnings := s.prepareOCRDraftFieldsWithWarnings(r.Context(), entity, &req.Document)
	if dupID, dupNum, ok := s.findDuplicateOCRDraft(r.Context(), entity, fields, &req.Document); ok {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":       fmt.Sprintf("Дубликат документа: %s с входящим номером %q от %s уже загружен (№%s)", entity.Name, req.Document.Header.Number, ocrNormalizeDateString(req.Document.Header.Date), dupNum),
			"duplicate":   true,
			"existing_id": dupID,
		})
		return
	}
	status, body := s.executeAIDraftResult(r, metadata.KindDocument, entity.Name, fields, tpRows)
	if len(resolveWarnings) > 0 && body != nil {
		body["warnings"] = resolveWarnings
	}
	if req.Post && status == http.StatusOK && body != nil {
		if okFlag, _ := body["ok"].(bool); okFlag {
			s.tryPostCreatedOCRDraft(r, entity, &req.Document, body)
		}
	}
	writeJSON(w, status, body)
}

func ocrDocumentHasValidationErrors(doc *dococr.Document) bool {
	if doc == nil {
		return false
	}
	if doc.ValidationStatus == dococr.StatusErrors {
		return true
	}
	for _, w := range doc.Warnings {
		if w.Severity == dococr.SeverityError {
			return true
		}
	}
	return false
}

func (s *Server) tryPostCreatedOCRDraft(r *http.Request, entity *metadata.Entity, doc *dococr.Document, body map[string]any) {
	if entity == nil || !entity.Posting {
		return
	}
	if ocrDocumentHasValidationErrors(doc) {
		body["posted"] = false
		body["post_error"] = "Документ сохранён как черновик: обнаружены ошибки сверки OCR"
		return
	}
	if !s.can(r, string(metadata.KindDocument), entity.Name, "post") {
		body["posted"] = false
		body["post_error"] = "Документ сохранён как черновик: нет прав на проведение"
		return
	}
	objID, err := uuid.Parse(fmt.Sprint(body["id"]))
	if err != nil || objID == uuid.Nil {
		return
	}
	ctx := r.Context()
	row, err := s.store.GetByID(ctx, entity.Name, objID, entity)
	if err != nil {
		body["posted"] = false
		body["post_error"] = "Сохранён как черновик (ошибка чтения перед проведением: " + err.Error() + ")"
		return
	}
	loadedTPs := make(map[string][]map[string]any, len(entity.TableParts))
	for _, tp := range entity.TableParts {
		if rows, tpErr := s.store.GetTablePartRows(ctx, entity.Name, tp.Name, objID, tp); tpErr == nil {
			loadedTPs[tp.Name] = rows
		}
	}
	res, err := s.entityService().Save(ctx, entityservice.SaveRequest{
		Entity:        entity,
		ID:            objID,
		IsNew:         false,
		Action:        "post",
		Fields:        row,
		TablePartRows: loadedTPs,
	})
	if err != nil {
		body["posted"] = false
		body["post_error"] = "Сохранён как черновик: " + err.Error()
		return
	}
	if res.DSLError != "" {
		body["posted"] = false
		body["post_error"] = "Сохранён как черновик: " + res.DSLError
		return
	}
	body["posted"] = true
}

type ocrDraftResolver struct {
	s         *Server
	ctx       context.Context
	cache     map[string]string
	rowsCache map[string][]map[string]any
	warnings  []string
}

func newOCRDraftResolver(s *Server, ctx context.Context) *ocrDraftResolver {
	return &ocrDraftResolver{
		s:         s,
		ctx:       ctx,
		cache:     make(map[string]string),
		rowsCache: make(map[string][]map[string]any),
	}
}

func (r *ocrDraftResolver) addWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	for _, existing := range r.warnings {
		if existing == msg {
			return
		}
	}
	r.warnings = append(r.warnings, msg)
}

func (s *Server) prepareOCRDraftFields(ctx context.Context, entity *metadata.Entity, doc *dococr.Document) (map[string]any, map[string][]map[string]any) {
	fields, tpRows, _ := s.prepareOCRDraftFieldsWithWarnings(ctx, entity, doc)
	return fields, tpRows
}

// prepareOCRDraftFieldsWithWarnings сопоставляет распознанные реквизиты документа с полями
// конфигурации, разделяя роли Контрагента и нашей Организации, и при необходимости
// находит или создаёт недостающие элементы справочников (с соблюдением RBAC и RLS).
func (s *Server) prepareOCRDraftFieldsWithWarnings(ctx context.Context, entity *metadata.Entity, doc *dococr.Document) (map[string]any, map[string][]map[string]any, []string) {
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
	// если есть отдельное поле ВходящийНомер / НомерНакладной / НомерСчета.
	if doc.Header.Number != "" {
		if f := findOCRField(entity.Fields, "ВходящийНомер", "НомерНакладной", "НомерСчета"); f != nil {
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
	var resolvedCounterpartyID string
	if f := findOCRField(entity.Fields, cpCandidates...); f != nil {
		if _, already := fields[f.Name]; !already {
			if val, ok := resolver.resolveCounterparty(*f, counterparty, outgoing); ok {
				fields[f.Name] = val
				resolvedCounterpartyID = strings.TrimSpace(fmt.Sprint(val))
			}
		}
	}

	if f := findOCRField(entity.Fields, "Склад", "СкладНазначения", "Warehouse"); f != nil {
		if val, ok := resolver.resolveWarehouseForDoc(*f, doc); ok {
			fields[f.Name] = val
		}
	}

	var resolvedDeptID string
	if doc.Header.Department != "" {
		if f := findOCRField(entity.Fields, "Подразделение", "Отделение", "Department"); f != nil {
			if val, ok := resolver.resolveDepartment(*f, doc.Header.Department); ok {
				fields[f.Name] = val
				resolvedDeptID = strings.TrimSpace(fmt.Sprint(val))
			}
		}
	}
	if doc.Header.MOL != "" {
		if f := findOCRField(entity.Fields, "МОЛ", "Заявитель", "Получатель"); f != nil {
			if _, exists := fields[f.Name]; !exists {
				if val, ok := resolver.resolveMOL(*f, doc.Header.MOL, doc.Header.Phone, resolvedDeptID); ok {
					fields[f.Name] = val
				}
			}
		}
	}
	if purposeVal := firstNonEmptyTrimmed(doc.Header.PaymentPurpose, doc.Header.Contract); purposeVal != "" {
		if f := findOCRField(entity.Fields, "Цель", "Назначение"); f != nil {
			fields[f.Name] = purposeVal
		}
	}

	if f := findOCRField(entity.Fields, "СчетОснование"); f != nil {
		if val, ok := resolver.resolveLinkedInvoiceDoc(*f, doc, resolvedCounterpartyID); ok {
			fields[f.Name] = val
		}
	}
	if f := findOCRField(entity.Fields, "ДокументОснование"); f != nil {
		if val, ok := resolver.resolveLinkedBaseDocument(*f, doc); ok {
			fields[f.Name] = val
		}
	}

	setNumIfKnown := func(val float64, origin dococr.ValueOrigin, candidates ...string) {
		if origin == dococr.OriginMissing || (val == 0 && origin != dococr.OriginParsed) {
			return
		}
		if f := findOCRField(entity.Fields, candidates...); f != nil {
			if _, exists := fields[f.Name]; !exists {
				fields[f.Name] = val
			}
		}
	}
	if doc.Header.Totals.Origin(dococr.FieldTotalWithVAT) == dococr.OriginMissing {
		resolver.addWarning("Не распознана итоговая сумма документа «Всего с НДС» — проверьте сумму перед проведением")
	}
	setNumIfKnown(doc.Header.Totals.TotalWithVAT.InexactFloat64(), doc.Header.Totals.Origin(dococr.FieldTotalWithVAT), "Сумма", "СуммаДокумента", "Всего", "Итого", "Amount")
	setNumIfKnown(doc.Header.Totals.AmountWithoutVAT.InexactFloat64(), doc.Header.Totals.Origin(dococr.FieldAmountWithoutVAT), "СуммаБезНДС", "AmountWithoutVAT")
	setNumIfKnown(doc.Header.Totals.VATAmount.InexactFloat64(), doc.Header.Totals.Origin(dococr.FieldVATAmount), "СуммаНДС", "НДС", "VATAmount")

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

	if baseText := firstNonEmptyTrimmed(doc.Header.BaseDocument, doc.Header.Contract); baseText != "" {
		if f := findOCRField(entity.Fields, "Основание"); f != nil {
			if val, ok := resolver.resolveOptionalTextOrRef(*f, baseText); ok {
				fields[f.Name] = val
			}
		}
	}
	if contractText := firstNonEmptyTrimmed(doc.Header.Contract, doc.Header.BaseDocument); contractText != "" {
		if f := findOCRField(entity.Fields, "Договор", "Contract"); f != nil {
			if val, ok := resolver.resolveOptionalTextOrRef(*f, contractText); ok {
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
	} else if doc.Header.MOL != "" {
		commentParts = append(commentParts, "МОЛ: "+doc.Header.MOL)
	}
	if counterparty.INN != "" {
		commentParts = append(commentParts, "ф.к./ИНН "+counterparty.INN)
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
			if it.Origin(dococr.FieldQuantity) == dococr.OriginMissing ||
				it.Origin(dococr.FieldPrice) == dococr.OriginMissing ||
				(it.Origin(dococr.FieldAmountWithVAT) == dococr.OriginMissing && it.Origin(dococr.FieldAmountWithoutVAT) == dococr.OriginMissing) {
				resolver.addWarning(fmt.Sprintf("Строка %d (%s): не распознаны обязательные числовые поля — проверьте количество, цену и сумму", it.LineNo, it.Name))
			}
			setRowNum := func(val float64, origin dococr.ValueOrigin, candidates ...string) {
				if origin == dococr.OriginMissing || (val == 0 && origin != dococr.OriginParsed) {
					return
				}
				if f := findOCRField(tp.Fields, candidates...); f != nil {
					if _, exists := row[f.Name]; !exists {
						row[f.Name] = val
					}
				}
			}
			setRowNum(it.Quantity.InexactFloat64(), it.Origin(dococr.FieldQuantity), "Количество", "КолВо", "Quantity")
			setRowNum(it.Price.InexactFloat64(), it.Origin(dococr.FieldPrice), "Цена", "ЗакупочнаяЦенаЗаЕдиницу", "Price")
			setRowNum(it.AmountWithoutVAT.InexactFloat64(), it.Origin(dococr.FieldAmountWithoutVAT), "СуммаБезНДС", "AmountWithoutVAT")
			setRowNum(it.VATAmount.InexactFloat64(), it.Origin(dococr.FieldVATAmount), "СуммаНДС", "НДС", "VATAmount")
			rowTotal := it.AmountWithVAT.InexactFloat64()
			rowTotalOrigin := it.Origin(dococr.FieldAmountWithVAT)
			if rowTotalOrigin == dococr.OriginMissing || (rowTotal == 0 && rowTotalOrigin != dococr.OriginParsed) {
				rowTotal = it.AmountWithoutVAT.InexactFloat64()
				rowTotalOrigin = it.Origin(dococr.FieldAmountWithoutVAT)
			}
			setRowNum(rowTotal, rowTotalOrigin, "Сумма", "Всего", "СуммаСНДС", "ЗакупочнаяЦенаОбщая", "Amount")
			if len(row) > 0 {
				rows = append(rows, row)
			}
		}
		if len(rows) > 0 {
			tpRows[tp.Name] = rows
		}
	}

	return fields, tpRows, resolver.warnings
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
	for _, p := range []string{"реализац", "продаж", "отгрузк", "заказпокупател", "счетнаоплату", "возвратотпокупател", "расходнаянакладная"} {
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
	if s == "" || s == "<nil>" {
		return ""
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05 -0700 MST",
		"2006-01-02 15:04:05Z07:00",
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
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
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

func (r *ocrDraftResolver) loadCatalogRows(refEntity *metadata.Entity) []map[string]any {
	if refEntity == nil {
		return nil
	}
	if cached, ok := r.rowsCache[refEntity.Name]; ok {
		return cached
	}
	const pageSize = 500
	var all []map[string]any
	for offset := 0; ; offset += pageSize {
		params, err := r.s.rowFilterFor(r.ctx, refEntity, "read", storage.ListParams{Limit: pageSize, Offset: offset})
		if err != nil {
			break
		}
		rows, err := r.s.store.List(r.ctx, refEntity.Name, refEntity, params)
		if err != nil || len(rows) == 0 {
			break
		}
		all = append(all, rows...)
		if len(rows) < pageSize {
			break
		}
	}
	r.s.maskRecords(r.ctx, refEntity, all)
	r.rowsCache[refEntity.Name] = all
	return all
}

func (r *ocrDraftResolver) matchCatalogRows(refEntity *metadata.Entity, fieldCandidates []string, value string) []map[string]any {
	val := strings.TrimSpace(value)
	if refEntity == nil || val == "" || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return nil
	}
	normTarget := ocrNormalizeMatchText(val)
	rows := r.loadCatalogRows(refEntity)
	var matched []map[string]any
	seenID := make(map[string]bool)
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
				if id != "" && id != "<nil>" && !seenID[id] {
					seenID[id] = true
					matched = append(matched, row)
				}
			}
		}
	}
	return matched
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

	if matched := r.matchCatalogRows(refEntity, fieldCandidates, val); len(matched) > 0 {
		id := strings.TrimSpace(fmt.Sprint(matched[0]["id"]))
		if id != "" && id != "<nil>" {
			r.cache[cacheKey] = id
			return id
		}
	}
	return ""
}

func (r *ocrDraftResolver) singleCatalogID(refEntity *metadata.Entity) (id string, total int) {
	if refEntity == nil || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return "", 0
	}
	params, err := r.s.rowFilterFor(r.ctx, refEntity, "read", storage.ListParams{Limit: 2})
	if err != nil {
		return "", 0
	}
	rows, err := r.s.store.List(r.ctx, refEntity.Name, refEntity, params)
	if err != nil || len(rows) == 0 {
		return "", 0
	}
	if len(rows) > 1 {
		return "", len(rows)
	}
	found := strings.TrimSpace(fmt.Sprint(rows[0]["id"]))
	if found != "" && found != "<nil>" {
		return found, 1
	}
	return "", 0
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
	delete(r.rowsCache, refEntity.Name)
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
	// Берём единственную организацию по умолчанию только если в базе ровно 1 запись;
	// при нескольких организациях не выбираем наугад, чтобы не исказить юрлицо в учёте.
	singleID, total := r.singleCatalogID(refEntity)
	if total == 1 && singleID != "" {
		return singleID, true
	}
	if total > 1 {
		r.addWarning("Организация из документа не найдена по ИНН/наименованию, а в базе более одной организации — выберите Организацию в документе вручную")
		return nil, false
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
		return id, true
	}
	if err != nil {
		r.addWarning(fmt.Sprintf("Не удалось создать организацию %q (%v) — выберите Организацию вручную", name, err))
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
		if id := r.matchCatalog(refEntity, []string{"ИНН", "ФискальныйКод", "INN", "IDNO"}, inn); id != "" {
			return id, true
		}
	}
	if name != "" {
		if id := r.matchCatalog(refEntity, []string{"Наименование", "ПолноеНаименование", "Name"}, name); id != "" {
			return id, true
		}
	}
	if name == "" {
		name = "Контрагент (ф.к. " + inn + ")"
	}
	fields := map[string]any{
		"Наименование":       name,
		"ПолноеНаименование": name,
		"ИНН":                inn,
		"ФискальныйКод":      inn,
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
			r.cache[refEntity.Name+"|ИНН,ФискальныйКод,INN,IDNO|"+ocrNormalizeMatchText(inn)] = id
		}
		r.cache[refEntity.Name+"|Наименование,ПолноеНаименование,Name|"+ocrNormalizeMatchText(name)] = id
		return id, true
	}
	r.addWarning(fmt.Sprintf("Не удалось создать контрагента %q (%v) — выберите Контрагента вручную", name, err))
	return nil, false
}

func firstNonEmptyTrimmed(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (r *ocrDraftResolver) resolveWarehouse(f metadata.Field) (any, bool) {
	return r.resolveWarehouseForDoc(f, nil)
}

func (r *ocrDraftResolver) resolveWarehouseForDoc(f metadata.Field, doc *dococr.Document) (any, bool) {
	if !metadata.IsReference(f.Type) || f.Default != "" {
		return nil, false
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if singleID, total := r.singleCatalogID(refEntity); total == 1 && singleID != "" {
		return singleID, true
	} else if total > 1 {
		for _, constName := range []string{"ОсновнойСкладУмолчание", "СкладПоУмолчанию"} {
			if raw, err := r.s.store.GetConstant(r.ctx, constName); err == nil {
				if id := strings.TrimSpace(fmt.Sprint(raw)); id != "" && id != "<nil>" {
					return id, true
				}
			}
		}
		if doc != nil {
			hintText := strings.ToLower(doc.Header.Department + " " + doc.Quality.RawNotes)
			if strings.Contains(hintText, "основной") {
				for _, row := range r.loadCatalogRows(refEntity) {
					if del, _ := row["deletion_mark"].(bool); del {
						continue
					}
					name := strings.ToLower(strings.TrimSpace(fmt.Sprint(row["Наименование"])))
					if strings.Contains(name, "основн") {
						if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
							return id, true
						}
					}
				}
			}
		}
		r.addWarning("В базе более одного склада — выберите Склад в документе вручную")
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveDepartment(f metadata.Field, rawDept string) (any, bool) {
	dept := strings.TrimSpace(rawDept)
	if dept == "" {
		return nil, false
	}
	if !metadata.IsReference(f.Type) {
		return dept, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.matchCatalog(refEntity, []string{"Наименование", "СокращенноеНаименование", "Name"}, dept); id != "" {
		return id, true
	}
	normTarget := ocrNormalizeCompactKey(dept)
	for _, row := range r.loadCatalogRows(refEntity) {
		name := fmt.Sprint(row["Наименование"])
		if normTarget != "" && ocrNormalizeCompactKey(name) == normTarget {
			if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
				return id, true
			}
		}
	}
	id, err := r.createCatalogRecord(refEntity, map[string]any{
		"Наименование":            dept,
		"СокращенноеНаименование": dept,
	})
	if err == nil && id != "" {
		return id, true
	}
	return nil, false
}

func ocrPersonNamesCompatible(a, b string) bool {
	pa := strings.Fields(ocrNormalizeMatchText(strings.ReplaceAll(a, ".", " ")))
	pb := strings.Fields(ocrNormalizeMatchText(strings.ReplaceAll(b, ".", " ")))
	if len(pa) == 0 || len(pb) == 0 {
		return false
	}
	if pa[0] != pb[0] {
		return false
	}
	if len(pa) == len(pb) && strings.Join(pa, " ") == strings.Join(pb, " ") {
		return true
	}
	for i := 1; i < len(pa) && i < len(pb); i++ {
		ra := []rune(pa[i])
		rb := []rune(pb[i])
		if len(ra) == 0 || len(rb) == 0 || ra[0] != rb[0] {
			return false
		}
	}
	return len(pa) >= 2 && len(pb) >= 2
}

func (r *ocrDraftResolver) resolveMOL(f metadata.Field, rawMOL, phone, deptID string) (any, bool) {
	mol := strings.TrimSpace(rawMOL)
	if mol == "" {
		return nil, false
	}
	if !metadata.IsReference(f.Type) {
		return mol, true
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil {
		return nil, false
	}
	if id := r.matchCatalog(refEntity, []string{"Наименование", "Name"}, mol); id != "" {
		return id, true
	}
	for _, row := range r.loadCatalogRows(refEntity) {
		name := strings.TrimSpace(fmt.Sprint(row["Наименование"]))
		if ocrPersonNamesCompatible(name, mol) {
			if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
				return id, true
			}
		}
	}
	fields := map[string]any{
		"Наименование":      mol,
		"КонтактныйТелефон": strings.TrimSpace(phone),
		"МОЛ":               true,
	}
	if deptID != "" && deptID != "<nil>" {
		fields["Подразделение"] = deptID
	}
	id, err := r.createCatalogRecord(refEntity, fields)
	if err == nil && id != "" {
		return id, true
	}
	return nil, false
}

func extractOCRBaseDocNumber(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if idx := strings.Index(strings.ToLower(s), " от "); idx > 0 {
		s = strings.TrimSpace(s[:idx])
	}
	for _, pfx := range []string{"Приходная накладная", "Приходная", "Счет на оплату", "Счет", "Счёт"} {
		if strings.HasPrefix(strings.ToLower(s), strings.ToLower(pfx)) {
			s = strings.TrimSpace(s[len(pfx):])
		}
	}
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(s, "№"), "#"))
	return strings.TrimSpace(s)
}

func splitOCRDocPrefixAndTrailingDigits(s string) (prefix, tailDigits string) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	return strings.TrimSpace(s[:i]), s[i:]
}

func docNumberMatchesRef(candidate, target string) bool {
	a := strings.ToLower(strings.TrimSpace(candidate))
	b := strings.ToLower(strings.TrimSpace(target))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	// Ссылка "700047" в требовании соответствует поставщицкому "М700047".
	if len(b) >= 4 && strings.HasSuffix(a, b) {
		return true
	}
	if len(a) >= 4 && strings.HasSuffix(b, a) {
		return true
	}
	// Допуск на 1 искажённую кириллическую букву серии (напр. "ЦЕТ00028378" vs "ЦБТ00028378")
	// при точном совпадении длинной цифровой части (>= 6 цифр) и длины буквенного префикса.
	pfxA, tailA := splitOCRDocPrefixAndTrailingDigits(a)
	pfxB, tailB := splitOCRDocPrefixAndTrailingDigits(b)
	return len(tailA) >= 6 && tailA == tailB && len([]rune(pfxA)) == len([]rune(pfxB))
}

func (r *ocrDraftResolver) resolveLinkedBaseDocument(f metadata.Field, doc *dococr.Document) (any, bool) {
	if doc == nil || !metadata.IsReference(f.Type) {
		return nil, false
	}
	targetNum := extractOCRBaseDocNumber(firstNonEmptyTrimmed(doc.Header.BaseDocument, doc.Header.Contract))
	if targetNum == "" {
		return nil, false
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return nil, false
	}
	for _, row := range r.loadCatalogRows(refEntity) {
		if del, _ := row["deletion_mark"].(bool); del {
			continue
		}
		for _, col := range []string{"НомерНакладной", "ВходящийНомер", "Номер"} {
			val := strings.TrimSpace(fmt.Sprint(row[col]))
			if val != "" && val != "<nil>" && docNumberMatchesRef(val, targetNum) {
				if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
					return id, true
				}
			}
		}
	}
	return nil, false
}

func (r *ocrDraftResolver) resolveLinkedInvoiceDoc(f metadata.Field, doc *dococr.Document, supplierID string) (any, bool) {
	if doc == nil || !metadata.IsReference(f.Type) {
		return nil, false
	}
	refEntity := r.s.reg.GetEntity(f.RefEntity)
	if refEntity == nil || !r.s.canCtx(r.ctx, string(refEntity.Kind), refEntity.Name, "read") {
		return nil, false
	}
	rows := r.loadCatalogRows(refEntity)
	targetNum := extractOCRBaseDocNumber(firstNonEmptyTrimmed(doc.Header.BaseDocument, doc.Header.Contract))
	if targetNum != "" {
		for _, row := range rows {
			if del, _ := row["deletion_mark"].(bool); del {
				continue
			}
			for _, col := range []string{"НомерСчета", "Номер"} {
				val := strings.TrimSpace(fmt.Sprint(row[col]))
				if val != "" && val != "<nil>" && docNumberMatchesRef(val, targetNum) {
					if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
						return id, true
					}
				}
			}
		}
	}
	// Автоподбор счёта того же поставщика на совпадающую сумму, если документ-основание явно не указан в накладной.
	docTotal := doc.Header.Totals.TotalWithVAT.InexactFloat64()
	if supplierID == "" && docTotal <= 0 {
		return nil, false
	}
	var bestID string
	matches := 0
	for _, row := range rows {
		if del, _ := row["deletion_mark"].(bool); del {
			continue
		}
		if supplierID != "" {
			rowSup := strings.TrimSpace(fmt.Sprint(row["Поставщик"]))
			if !strings.EqualFold(rowSup, supplierID) {
				continue
			}
		}
		if docTotal > 0 {
			var rowSum float64
			switch sv := row["Сумма"].(type) {
			case float64:
				rowSum = sv
			case string:
				rowSum, _ = strconv.ParseFloat(sv, 64)
			default:
				rowSum, _ = strconv.ParseFloat(fmt.Sprint(sv), 64)
			}
			diff := rowSum - docTotal
			if diff < 0 {
				diff = -diff
			}
			if diff > 0.05 {
				continue
			}
		}
		if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
			bestID = id
			matches++
		}
	}
	if matches == 1 && bestID != "" {
		return bestID, true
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

func normalizeOCRUnit(rawUnit string) string {
	u := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(rawUnit), "."))
	switch strings.ToLower(u) {
	case "", "шт", "штук", "штука", "штуки":
		return "шт"
	case "кг", "килограмм", "килограммов":
		return "кг"
	case "г", "гр", "грамм", "граммов":
		return "г"
	case "л", "литр", "литров":
		return "л"
	case "м", "метр", "метров":
		return "м"
	case "уп", "упак", "упаковка", "упаковок":
		return "уп"
	case "пач", "пачка", "пачек":
		return "пач"
	case "кор", "коробка", "коробок":
		return "кор"
	case "компл", "комплект", "комплектов":
		return "компл"
	}
	return u
}

func (r *ocrDraftResolver) resolveUnit(f metadata.Field, rawUnit string) (any, bool) {
	unit := normalizeOCRUnit(rawUnit)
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
	if err != nil {
		r.addWarning(fmt.Sprintf("Не удалось создать единицу измерения %q (%v)", unit, err))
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

func ocrItemNamesCompatible(catalogName, docName string) bool {
	a := ocrNormalizeMatchText(catalogName)
	b := ocrNormalizeMatchText(docName)
	if a == "" || b == "" {
		return true
	}
	if a == b || strings.Contains(a, b) || strings.Contains(b, a) {
		return true
	}
	for _, w := range strings.Fields(b) {
		if len([]rune(w)) >= 3 && strings.Contains(a, w) {
			return true
		}
	}
	return false
}

func ocrNormalizeCompactKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || r == 'ё' || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ocrSplitLeadingCodePrefix отделяет ведущий числовой артикул (3-6 цифр, например "5450"/"5452" в счёте),
// чтобы не плодить дубли номенклатуры между счетами с кодом и накладными без него.
func ocrSplitLeadingCodePrefix(compactKey string) (core, prefix string) {
	i := 0
	for i < len(compactKey) && compactKey[i] >= '0' && compactKey[i] <= '9' {
		i++
	}
	if i >= 3 && i <= 6 && i < len(compactKey) {
		return compactKey[i:], compactKey[:i]
	}
	return compactKey, ""
}

func extractParentheticalCode(name string) string {
	end := strings.LastIndexByte(name, ')')
	if end < 0 {
		return ""
	}
	start := strings.LastIndexByte(name[:end], '(')
	if start < 0 || end-start < 5 || end-start > 32 {
		return ""
	}
	code := strings.TrimSpace(name[start+1 : end])
	hasDigit := false
	for _, r := range code {
		if r >= '0' && r <= '9' {
			hasDigit = true
			break
		}
	}
	if !hasDigit || strings.Contains(code, " ") {
		return ""
	}
	return code
}

func (r *ocrDraftResolver) resolveItem(f metadata.Field, it dococr.LineItem) (any, bool) {
	name := strings.TrimSpace(it.Name)
	sku := strings.TrimSpace(it.Article)
	if sku == "" {
		sku = extractParentheticalCode(name)
	}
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
		for _, row := range r.matchCatalogRows(refEntity, []string{"Артикул", "SKU"}, sku) {
			rowName := ""
			if nf := findOCRField(refEntity.Fields, "Наименование", "Name"); nf != nil {
				rowName = strings.TrimSpace(fmt.Sprint(row[nf.Name]))
				if rowName == "<nil>" {
					rowName = ""
				}
			}
			if ocrItemNamesCompatible(rowName, name) {
				id := strings.TrimSpace(fmt.Sprint(row["id"]))
				if id != "" && id != "<nil>" {
					return id, true
				}
			} else if rowName != "" {
				r.addWarning(fmt.Sprintf("Артикул %q найден у другой номенклатуры (%q вместо %q) — сопоставлено по наименованию", sku, rowName, name))
			}
		}
	}
	if name != "" {
		if id := r.matchCatalog(refEntity, []string{"Наименование", "Name"}, name); id != "" {
			return id, true
		}
		targetKey := ocrNormalizeCompactKey(name)
		targetKeyNoM := strings.TrimSuffix(targetKey, "m")
		targetCore, targetPrefix := ocrSplitLeadingCodePrefix(targetKeyNoM)
		for _, row := range r.loadCatalogRows(refEntity) {
			rowName := strings.TrimSpace(fmt.Sprint(row["Наименование"]))
			if rowName == "" || rowName == "<nil>" {
				continue
			}
			candKey := ocrNormalizeCompactKey(rowName)
			candKeyNoM := strings.TrimSuffix(candKey, "m")
			candCore, candPrefix := ocrSplitLeadingCodePrefix(candKeyNoM)
			prefixCompatible := candPrefix == targetPrefix || candPrefix == "" || targetPrefix == ""
			if targetKey != "" && (candKey == targetKey || candKeyNoM == targetKeyNoM ||
				(prefixCompatible && len([]rune(targetCore)) >= 8 && candCore == targetCore) ||
				(sku != "" && strings.Contains(candKey, ocrNormalizeCompactKey(sku)))) {
				if id := strings.TrimSpace(fmt.Sprint(row["id"])); id != "" && id != "<nil>" {
					return id, true
				}
			}
		}
	}
	if name == "" {
		name = sku
	}
	fields := map[string]any{
		"Наименование": name,
		"Артикул":      sku,
	}
	if it.Price.IsPositive() {
		fields["Цена"] = it.Price.InexactFloat64()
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
	r.addWarning(fmt.Sprintf("Не удалось создать номенклатуру %q (%v) — выберите Номенклатуру вручную", name, err))
	return nil, false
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
		"paddleocr-vl-1.6",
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
				TimeoutSec: 300,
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

type ocrOurOrgInfo struct {
	inns  map[string]bool
	names []string
}

func (info ocrOurOrgInfo) matchesParty(p dococr.Counterparty) bool {
	if inn := strings.TrimSpace(p.INN); inn != "" && info.inns[inn] {
		return true
	}
	pName := strings.ToLower(strings.TrimSpace(p.Name))
	if pName == "" {
		return false
	}
	for _, n := range info.names {
		if n != "" && (strings.Contains(pName, n) || strings.Contains(n, pName)) {
			return true
		}
	}
	return false
}

func (s *Server) collectOurOrgINNs(ctx context.Context) map[string]bool {
	return s.collectOurOrgInfo(ctx).inns
}

func (s *Server) collectOurOrgInfo(ctx context.Context) ocrOurOrgInfo {
	info := ocrOurOrgInfo{inns: make(map[string]bool)}
	if s.reg == nil || s.store == nil {
		return info
	}
	addName := func(raw string) {
		low := strings.ToLower(strings.TrimSpace(raw))
		if low != "" && low != "<nil>" && len([]rune(low)) >= 4 {
			info.names = append(info.names, low)
		}
	}
	for _, c := range s.reg.Constants() {
		cl := strings.ToLower(c.Name)
		if strings.Contains(cl, "инн") && strings.Contains(cl, "орг") {
			if raw, err := s.store.GetConstant(ctx, c.Name); err == nil {
				if str := strings.TrimSpace(fmt.Sprint(raw)); str != "" && str != "<nil>" {
					info.inns[str] = true
				}
			}
		} else if strings.Contains(cl, "организац") || strings.Contains(cl, "company") {
			if raw, err := s.store.GetConstant(ctx, c.Name); err == nil {
				addName(fmt.Sprint(raw))
			}
		}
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
				switch kl {
				case "инн", "inn", "фискальныйкод":
					if str := strings.TrimSpace(fmt.Sprint(v)); str != "" && str != "<nil>" {
						info.inns[str] = true
					}
				case "наименование", "полноенаименование", "name":
					addName(fmt.Sprint(v))
				}
			}
		}
	}
	return info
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
	return resolveOCREntitySuggestionWithOrg(ctx, mode, manualEntity, doc, entities, ocrOurOrgInfo{inns: ourOrgINNs}, aiRunner, aiTask)
}

func resolveOCREntitySuggestionWithOrg(
	ctx context.Context,
	mode string,
	manualEntity string,
	doc *dococr.Document,
	entities []string,
	ourOrg ocrOurOrgInfo,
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
		ent, reason := suggestDocumentEntityAlgoWithOrg(doc, entities, ourOrg)
		return ocrEntitySuggestion{Entity: ent, Source: "manual", Reason: reason}, ocrAISuggestionUsage{}
	}

	if mode == "ai" && aiRunner != nil {
		if ent, reason, usage, ok := suggestDocumentEntityAI(ctx, aiRunner, aiTask, doc, entities, ourOrg.inns); ok {
			return ocrEntitySuggestion{Entity: ent, Source: "ai", Reason: reason}, usage
		} else if usage.UsedAI {
			ent, reason := suggestDocumentEntityAlgoWithOrg(doc, entities, ourOrg)
			return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: "ИИ недоступен — " + reason}, usage
		}
		ent, reason := suggestDocumentEntityAlgoWithOrg(doc, entities, ourOrg)
		return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: "ИИ недоступен — " + reason}, ocrAISuggestionUsage{}
	}

	ent, reason := suggestDocumentEntityAlgoWithOrg(doc, entities, ourOrg)
	return ocrEntitySuggestion{Entity: ent, Source: "algo", Reason: reason}, ocrAISuggestionUsage{}
}

// suggestDocumentEntityAlgo определяет наиболее подходящий вид документа конфигурации
// на основе типа распознанного документа, ключевых слов и ИНН собственных организаций.
func suggestDocumentEntityAlgo(doc *dococr.Document, entities []string, ourOrgINNs map[string]bool) (string, string) {
	return suggestDocumentEntityAlgoWithOrg(doc, entities, ocrOurOrgInfo{inns: ourOrgINNs})
}

func suggestDocumentEntityAlgoWithOrg(doc *dococr.Document, entities []string, ourOrg ocrOurOrgInfo) (string, string) {
	if len(entities) == 0 {
		return "", ""
	}
	findExact := func(names ...string) string {
		for _, n := range names {
			for _, e := range entities {
				if strings.EqualFold(e, n) {
					return e
				}
			}
		}
		return ""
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
		if e := findMatching("приходнаянакладная", "поступлени", "приход", "накладн"); e != "" {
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

	sellerIsOurs := ourOrg.matchesParty(doc.Header.Seller)
	buyerIsOurs := ourOrg.matchesParty(doc.Header.Buyer)
	isOutgoing := sellerIsOurs && !buyerIsOurs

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
	case dococr.DocTypeRequisition:
		if e := findExact("расходнаянакладная"); e != "" {
			return e, "накладная (требование) на отпуск со склада → РасходнаяНакладная"
		}
		if e := findMatching("расходнаянакладная", "требование", "расход", "перемещениетоваров", "списание"); e != "" {
			return e, "накладная (требование) на отпуск со склада"
		}
	case dococr.DocTypeOutgoingWaybill:
		if isOutgoing {
			if e := findMatching("расходнаянакладная", "реализациятоваров", "реализац", "продаж", "отгрузк"); e != "" {
				return e, "исходящая расходная накладная (наша организация — продавец)"
			}
		}
		if e := findMatching("приходнаянакладная", "поступлениетоваров", "поступлени", "приход"); e != "" {
			return e, "расходная накладная от внешнего поставщика → ПриходнаяНакладная"
		}
	case dococr.DocTypeIncomingWaybill:
		if e := findMatching("приходнаянакладная", "поступлениетоваров", "приход", "поступлени"); e != "" {
			return e, "приходная накладная"
		}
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
		if e := findExact("Счет", "СчетНаОплату", "СчетОтПоставщика"); e != "" {
			return e, "счёт на оплату от поставщика → Счет"
		}
		if e := findMatching("поступлениетоваров", "приходнаянакладная", "поступлени", "заказпоставщику", "счет"); e != "" {
			return e, "входящий счёт на оплату → приходная накладная"
		}
	case dococr.DocTypeUPD, dococr.DocTypeTORG12, dococr.DocTypeInvoiceVAT, dococr.DocTypeFiscalInvoice, dococr.DocTypeAct:
		if isOutgoing {
			if e := findMatching("расходнаянакладная", "реализациятоваров", "реализац", "продаж", "отгрузк"); e != "" {
				return e, fmt.Sprintf("исходящий документ (%s, наша организация — продавец)", doc.Header.DocType)
			}
		}
		if e := findMatching("приходнаянакладная", "поступлениетоваров", "поступлени", "приход", "покупк"); e != "" {
			return e, fmt.Sprintf("входящий документ (%s)", doc.Header.DocType)
		}
	}

	// 3. Безопасный фолбэк — приходная/основная накладная, а не первый по алфавиту документ.
	if isOutgoing {
		if e := findMatching("расходнаянакладная", "реализац", "продаж"); e != "" {
			return e, "наша организация указана продавцом"
		}
	}
	if e := findMatching("приходнаянакладная", "поступлениетоваров", "поступлени", "приход", "накладн", "реализац"); e != "" {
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
		System:         "Ты — классификатор первичных бухгалтерских документов для OneBase. Возвращай только валидный JSON.",
		Messages:       []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(sb.String())}}},
		Temperature:    0,
		HasTemperature: true,
		MaxTokens:      200,
		JSON:           true,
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

	inNumField := findOCRField(entity.Fields, "ВходящийНомер", "НомерНакладной", "НомерСчета")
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
				var rowDate, rowDateUTC string
				switch dv := row[dateField.Name].(type) {
				case time.Time:
					rowDate = dv.In(time.Local).Format("2006-01-02")
					rowDateUTC = dv.UTC().Format("2006-01-02")
				default:
					rawStr := fmt.Sprint(dv)
					if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(rawStr)); err == nil {
						rowDate = t.In(time.Local).Format("2006-01-02")
						rowDateUTC = t.UTC().Format("2006-01-02")
					} else {
						rowDate = ocrNormalizeDateString(rawStr)
					}
				}
				if rowDate != dateStr && rowDateUTC != dateStr {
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
								rowINN = strings.TrimSpace(fmt.Sprint(cpRow["ФискальныйКод"]))
							}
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
