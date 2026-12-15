package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
)

const (
	defaultConfigName  = "ocr-config.json"
	defaultConcurrency = 2
	defaultPollSec     = 10

	modePerFile = "per_file"
	modeBatch   = "batch"
)

// Config описывает JSON-конфигурацию автономного сервиса onebase-ocr.
type Config struct {
	Paths         PathsConfig  `json:"paths"`
	Scan          ScanConfig   `json:"scan"`
	OCR           OCRConfig    `json:"ocr"`
	Export        ExportConfig `json:"export"`
	LLMConfigFile string       `json:"llm_config_file,omitempty"`
	LLM           *llm.Config  `json:"llm,omitempty"`
}

// PathsConfig задаёт каталоги входящих, готовых, архивных и ошибочных файлов.
type PathsConfig struct {
	InputDir   string `json:"input_dir"`
	OutputDir  string `json:"output_dir"`
	ArchiveDir string `json:"archive_dir,omitempty"`
	ErrorDir   string `json:"error_dir,omitempty"`
	StateFile  string `json:"state_file,omitempty"`
}

// ScanConfig управляет обходом каталога, параллелизмом и режимом мониторинга.
type ScanConfig struct {
	Recursive       bool `json:"recursive"`
	Concurrency     int  `json:"concurrency"`
	Watch           bool `json:"watch"`
	PollIntervalSec int  `json:"poll_interval_sec"`
}

// OCRConfig управляет параметрами распознавания документов.
type OCRConfig struct {
	Profile     string `json:"profile,omitempty"`
	ForceVision bool   `json:"force_vision"`
	HybridPDF   bool   `json:"hybrid_pdf"`
	TwoStageOCR bool   `json:"two_stage_ocr,omitempty"`
	VerifyOCR   bool   `json:"verify_ocr,omitempty"`
	AlgoParse   bool   `json:"algo_parse,omitempty"`
	Quality     string `json:"quality,omitempty"`
}

// ExportConfig задаёт режим формирования отчётов и строгость сверки.
type ExportConfig struct {
	Mode      string `json:"mode"`
	WriteJSON bool   `json:"write_json"`
	Strict    bool   `json:"strict"`
}

// CLIOverrides хранит флаги командной строки, явно заданные пользователем.
type CLIOverrides struct {
	ConfigPath      string
	InputDir        *string
	OutputDir       *string
	ArchiveDir      *string
	ErrorDir        *string
	LLMConfigFile   *string
	Watch           *bool
	Once            *bool
	Recursive       *bool
	Concurrency     *int
	PollIntervalSec *int
	Mode            *string
	WriteJSON       *bool
	Strict          *bool
	Profile         *string
	ForceVision     *bool
	HybridPDF       *bool
	TwoStageOCR     *bool
	VerifyOCR       *bool
	AlgoParse       *bool
	OCRQuality      *string
}

// ResolvedConfig содержит готовую к запуску конфигурацию с абсолютными путями.
type ResolvedConfig struct {
	Config       Config
	LLM          llm.Config
	ConfigPath   string
	ConfigDir    string
	LLMSource    string
	StateFile    string
	UseStateFile bool
	InputIsFile  bool
}

// LoadAndResolveConfig загружает JSON-конфигурацию (из --config или ocr-config.json
// рядом с исполняемым файлом), применяет переопределения CLI и валидирует LLM.
func LoadAndResolveConfig(exeDir string, ov CLIOverrides) (ResolvedConfig, error) {
	if ov.Watch != nil && *ov.Watch && ov.Once != nil && *ov.Once {
		return ResolvedConfig{}, errors.New("флаги --watch и --once нельзя указывать одновременно")
	}

	var cfg Config
	var cfgPath string
	var cfgDir string

	if strings.TrimSpace(ov.ConfigPath) != "" {
		abs, err := filepath.Abs(strings.TrimSpace(ov.ConfigPath))
		if err != nil {
			return ResolvedConfig{}, fmt.Errorf("некорректный путь --config %q: %w", ov.ConfigPath, err)
		}
		cfgPath = abs
		cfgDir = filepath.Dir(cfgPath)
		loaded, err := readConfigFile(cfgPath)
		if err != nil {
			return ResolvedConfig{}, err
		}
		cfg = loaded
	} else {
		candidate := filepath.Join(exeDir, defaultConfigName)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			cfgPath = candidate
			cfgDir = exeDir
			loaded, err := readConfigFile(cfgPath)
			if err != nil {
				return ResolvedConfig{}, err
			}
			cfg = loaded
		}
	}

	if cfgDir != "" {
		cfg.Paths.InputDir = resolveRelativePath(cfgDir, cfg.Paths.InputDir)
		cfg.Paths.OutputDir = resolveRelativePath(cfgDir, cfg.Paths.OutputDir)
		cfg.Paths.ArchiveDir = resolveRelativePath(cfgDir, cfg.Paths.ArchiveDir)
		cfg.Paths.ErrorDir = resolveRelativePath(cfgDir, cfg.Paths.ErrorDir)
		cfg.Paths.StateFile = resolveRelativePath(cfgDir, cfg.Paths.StateFile)
		cfg.LLMConfigFile = resolveRelativePath(cfgDir, cfg.LLMConfigFile)
		if cfg.LLM != nil {
			resolveLLMFileRefs(cfgDir, cfg.LLM)
		}
	}

	if err := applyCLIOverrides(&cfg, ov); err != nil {
		return ResolvedConfig{}, err
	}

	if strings.TrimSpace(cfg.Paths.InputDir) == "" {
		if cfgPath == "" {
			return ResolvedConfig{}, fmt.Errorf(
				"не найден %s рядом с программой (%s) и не задан флаг --in",
				defaultConfigName, filepath.Join(exeDir, defaultConfigName),
			)
		}
		return ResolvedConfig{}, errors.New("не задан каталог входящих файлов (paths.input_dir или --in)")
	}

	if strings.TrimSpace(cfg.Paths.OutputDir) == "" {
		base := cfgDir
		if base == "" {
			wd, err := os.Getwd()
			if err != nil {
				base = exeDir
			} else {
				base = wd
			}
		}
		cfg.Paths.OutputDir = filepath.Join(base, "out")
	}

	if cfg.Scan.Concurrency <= 0 {
		cfg.Scan.Concurrency = defaultConcurrency
	}
	if cfg.Scan.PollIntervalSec <= 0 {
		cfg.Scan.PollIntervalSec = defaultPollSec
	}
	cfg.Export.Mode = strings.TrimSpace(cfg.Export.Mode)
	if cfg.Export.Mode == "" {
		cfg.Export.Mode = modePerFile
	}
	if cfg.Export.Mode != modePerFile && cfg.Export.Mode != modeBatch {
		return ResolvedConfig{}, fmt.Errorf("неизвестный режим export.mode %q (ожидается %q или %q)", cfg.Export.Mode, modePerFile, modeBatch)
	}
	cfg.OCR.Quality = strings.ToLower(strings.TrimSpace(cfg.OCR.Quality))
	switch cfg.OCR.Quality {
	case "", "fast", "medium", "slow":
	default:
		return ResolvedConfig{}, fmt.Errorf("неизвестный режим качества ocr.quality %q (допустимо: fast, medium, slow)", cfg.OCR.Quality)
	}
	normProfile, profErr := dococr.NormalizeProfile(cfg.OCR.Profile)
	if profErr != nil {
		return ResolvedConfig{}, fmt.Errorf("некорректный профиль ocr.profile: %w", profErr)
	}
	cfg.OCR.Profile = normProfile

	inputIsFile := false
	if info, err := os.Stat(cfg.Paths.InputDir); err == nil && !info.IsDir() {
		inputIsFile = true
		if cfg.Scan.Watch {
			return ResolvedConfig{}, errors.New("режим watch поддерживает только каталог, а не одиночный файл")
		}
	}

	llmCfg, llmSource, err := resolveLLMConfig(cfg, ov)
	if err != nil {
		return ResolvedConfig{}, err
	}
	if err := validateLLMConfig(llmCfg, cfg.OCR.TwoStageOCR && !cfg.OCR.AlgoParse); err != nil {
		return ResolvedConfig{}, err
	}

	useState := !inputIsFile
	stateFile := cfg.Paths.StateFile
	if useState && stateFile == "" {
		stateFile = filepath.Join(cfg.Paths.OutputDir, "processed.json")
	}

	return ResolvedConfig{
		Config:       cfg,
		LLM:          llmCfg,
		ConfigPath:   cfgPath,
		ConfigDir:    cfgDir,
		LLMSource:    llmSource,
		StateFile:    stateFile,
		UseStateFile: useState,
		InputIsFile:  inputIsFile,
	}, nil
}

func readConfigFile(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("не удалось прочитать конфиг %q: %w", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("ошибка разбора JSON-конфига %q: %w", path, err)
	}
	return cfg, nil
}

func resolveRelativePath(baseDir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func resolveCLIPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func applyCLIOverrides(cfg *Config, ov CLIOverrides) error {
	if ov.InputDir != nil {
		p, err := resolveCLIPath(*ov.InputDir)
		if err != nil {
			return fmt.Errorf("некорректный путь --in: %w", err)
		}
		cfg.Paths.InputDir = p
	}
	if ov.OutputDir != nil {
		p, err := resolveCLIPath(*ov.OutputDir)
		if err != nil {
			return fmt.Errorf("некорректный путь --out: %w", err)
		}
		cfg.Paths.OutputDir = p
	}
	if ov.ArchiveDir != nil {
		p, err := resolveCLIPath(*ov.ArchiveDir)
		if err != nil {
			return fmt.Errorf("некорректный путь --archive: %w", err)
		}
		cfg.Paths.ArchiveDir = p
	}
	if ov.ErrorDir != nil {
		p, err := resolveCLIPath(*ov.ErrorDir)
		if err != nil {
			return fmt.Errorf("некорректный путь --errors: %w", err)
		}
		cfg.Paths.ErrorDir = p
	}
	if ov.Watch != nil && *ov.Watch {
		cfg.Scan.Watch = true
	}
	if ov.Once != nil && *ov.Once {
		cfg.Scan.Watch = false
	}
	if ov.Recursive != nil {
		cfg.Scan.Recursive = *ov.Recursive
	}
	if ov.Concurrency != nil {
		cfg.Scan.Concurrency = *ov.Concurrency
	}
	if ov.PollIntervalSec != nil {
		cfg.Scan.PollIntervalSec = *ov.PollIntervalSec
	}
	if ov.Mode != nil {
		cfg.Export.Mode = *ov.Mode
	}
	if ov.WriteJSON != nil {
		cfg.Export.WriteJSON = *ov.WriteJSON
	}
	if ov.Strict != nil {
		cfg.Export.Strict = *ov.Strict
	}
	if ov.ForceVision != nil {
		cfg.OCR.ForceVision = *ov.ForceVision
	}
	if ov.HybridPDF != nil {
		cfg.OCR.HybridPDF = *ov.HybridPDF
	}
	if ov.TwoStageOCR != nil {
		cfg.OCR.TwoStageOCR = *ov.TwoStageOCR
	}
	if ov.VerifyOCR != nil {
		cfg.OCR.VerifyOCR = *ov.VerifyOCR
	}
	if ov.AlgoParse != nil {
		cfg.OCR.AlgoParse = *ov.AlgoParse
	}
	if ov.OCRQuality != nil {
		cfg.OCR.Quality = *ov.OCRQuality
	}
	if ov.Profile != nil {
		cfg.OCR.Profile = *ov.Profile
	}
	return nil
}

// resolveLLMConfig выбирает источник LLM-конфигурации по приоритету:
// 1) CLI-флаг --llm-config; 2) встроенный блок llm в ocr-config.json;
// 3) файл llm_config_file из ocr-config.json.
func resolveLLMConfig(cfg Config, ov CLIOverrides) (llm.Config, string, error) {
	if ov.LLMConfigFile != nil && strings.TrimSpace(*ov.LLMConfigFile) != "" {
		p, err := resolveCLIPath(*ov.LLMConfigFile)
		if err != nil {
			return llm.Config{}, "", fmt.Errorf("некорректный путь --llm-config: %w", err)
		}
		loaded, err := loadLLMFile(p)
		if err != nil {
			return llm.Config{}, "", err
		}
		return loaded, p, nil
	}
	if cfg.LLM != nil {
		return *cfg.LLM, "inline(ocr-config.json)", nil
	}
	if strings.TrimSpace(cfg.LLMConfigFile) != "" {
		loaded, err := loadLLMFile(cfg.LLMConfigFile)
		if err != nil {
			return llm.Config{}, "", err
		}
		return loaded, cfg.LLMConfigFile, nil
	}
	return llm.Config{}, "", errors.New("не настроена конфигурация LLM: укажите llm_config_file, секцию llm в конфиге или флаг --llm-config")
}

func loadLLMFile(path string) (llm.Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return llm.Config{}, fmt.Errorf("не удалось прочитать LLM-конфиг %q: %w", path, err)
	}
	parsed, err := llm.ParseConfig(string(raw))
	if err != nil {
		return llm.Config{}, fmt.Errorf("ошибка разбора LLM-конфига %q: %w", path, err)
	}
	resolveLLMFileRefs(filepath.Dir(path), &parsed)
	return parsed, nil
}

func resolveLLMFileRefs(baseDir string, cfg *llm.Config) {
	if cfg == nil || baseDir == "" {
		return
	}
	for i := range cfg.Endpoints {
		cfg.Endpoints[i].APIKey = resolveRelativeFileSecret(baseDir, cfg.Endpoints[i].APIKey)
		cfg.Endpoints[i].BaseURL = resolveRelativeFileSecret(baseDir, cfg.Endpoints[i].BaseURL)
	}
}

func resolveRelativeFileSecret(baseDir, val string) string {
	trimmed := strings.TrimSpace(val)
	if !strings.HasPrefix(trimmed, "file:") {
		return val
	}
	target := strings.TrimSpace(strings.TrimPrefix(trimmed, "file:"))
	if target == "" || filepath.IsAbs(target) {
		return val
	}
	return "file:" + filepath.Clean(filepath.Join(baseDir, target))
}

func validateLLMConfig(cfg llm.Config, twoStageOCR bool) error {
	if !cfg.Enabled {
		return errors.New("LLM выключен в конфигурации (enabled: false)")
	}
	if len(cfg.Endpoints) == 0 || len(cfg.Models) == 0 {
		return fmt.Errorf("в LLM-конфигурации не заданы провайдеры/модели (требуется профиль %q с vision-моделью)", llm.TaskDocuments)
	}

	hasDocProfile := false
	for _, p := range cfg.Profiles {
		if strings.EqualFold(p.Task, llm.TaskDocuments) {
			hasDocProfile = true
			break
		}
	}
	if !hasDocProfile {
		return fmt.Errorf("в LLM-конфигурации отсутствует профиль %q", llm.TaskDocuments)
	}

	chain, err := cfg.Resolve(llm.TaskDocuments)
	if err != nil {
		return fmt.Errorf("профиль %q: %w", llm.TaskDocuments, err)
	}
	hasVision := false
	for _, rm := range chain {
		if rm.Model.Vision {
			hasVision = true
			break
		}
	}
	if !hasVision {
		return fmt.Errorf("в профиле %q нет ни одной модели с vision: true", llm.TaskDocuments)
	}

	if twoStageOCR {
		if _, err := cfg.Resolve(llm.TaskAnalysis); err != nil {
			return fmt.Errorf("для two_stage_ocr требуется профиль %q (или default_profile): %w", llm.TaskAnalysis, err)
		}
	}
	return nil
}
