package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LocalModelSpec описывает локальный llama-server на ПК, управляемый по принципу
// «строго одна активная нейронка одновременно» (последовательный автозапуск и выгрузка).
type LocalModelSpec struct {
	Alias   string
	BaseURL string
	Host    string
	Port    int
	ExePath string
	WorkDir string
	Args    []string
	Script  string
}

type managedLocalProc struct {
	spec    LocalModelSpec
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
	logFile *os.File
}

// LocalModelManager координирует поочерёдный запуск локальных серверов моделей:
// на время вызова активна только одна модель, предыдущая выгружается из памяти/VRAM.
type LocalModelManager struct {
	sem            chan struct{}
	stateMu        sync.Mutex
	specs          []LocalModelSpec
	specsLoaded    bool
	running        map[int]*managedLocalProc
	dir            string
	allowAutoDir   bool
	startupTimeout time.Duration
	pollInterval   time.Duration

	probeReady func(ctx context.Context, baseURL string) bool
	isPortOpen func(host string, port int) bool
	startProc  func(spec LocalModelSpec) (*managedLocalProc, error)
	stopProc   func(port int, proc *managedLocalProc) error
}

var (
	defaultLocalMgrMu sync.RWMutex
	defaultLocalMgr   = newDefaultLocalModelManager()
)

func newDefaultLocalModelManager() *LocalModelManager {
	m := &LocalModelManager{
		sem:            make(chan struct{}, 1),
		running:        make(map[int]*managedLocalProc),
		allowAutoDir:   !isTestProcess(),
		startupTimeout: 90 * time.Second,
		pollInterval:   250 * time.Millisecond,
	}
	m.probeReady = defaultProbeOpenAIModelsReady
	m.isPortOpen = defaultIsTCPPortOpen
	m.startProc = defaultStartLlamaProcess
	m.stopProc = defaultStopLlamaProcess
	return m
}

func isTestProcess() bool {
	if len(os.Args) == 0 {
		return false
	}
	exe := strings.ToLower(filepath.Base(os.Args[0]))
	if strings.HasSuffix(exe, ".test.exe") || strings.HasSuffix(exe, ".test") {
		return true
	}
	for _, a := range os.Args[1:] {
		if strings.HasPrefix(a, "-test.") {
			return true
		}
	}
	return false
}

func getDefaultLocalManager() *LocalModelManager {
	defaultLocalMgrMu.RLock()
	m := defaultLocalMgr
	defaultLocalMgrMu.RUnlock()
	return m
}

// LocalManagedSpecs возвращает список управляемых локальных моделей, обнаруженных на ПК.
func LocalManagedSpecs() []LocalModelSpec {
	m := getDefaultLocalManager()
	if m == nil {
		return nil
	}
	return m.Specs()
}

// ShutdownLocalModels завершает все управляемые процессы локальных моделей при остановке сервера.
func ShutdownLocalModels(ctx context.Context) error {
	m := getDefaultLocalManager()
	if m == nil {
		return nil
	}
	return m.Shutdown(ctx)
}

// StartLocalModelExclusive запускает выбранную управляемую локальную модель,
// предварительно выгружая все остальные локальные модели из памяти/VRAM.
func StartLocalModelExclusive(ctx context.Context, modelOrURL string) (LocalModelSpec, error) {
	m := getDefaultLocalManager()
	if m == nil {
		return LocalModelSpec{}, fmt.Errorf("локальный менеджер моделей не инициализирован")
	}
	return m.StartExclusive(ctx, modelOrURL)
}

// StopLocalModel останавливает выбранную управляемую локальную модель (или все, если строка пуста).
func StopLocalModel(ctx context.Context, modelOrURL string) error {
	m := getDefaultLocalManager()
	if m == nil {
		return nil
	}
	return m.StopByNameOrURL(ctx, modelOrURL)
}

func acquireLocalModel(ctx context.Context, rm ResolvedModel, logf Logf) (func(), error) {
	m := getDefaultLocalManager()
	if m == nil {
		return func() {}, nil
	}
	return m.AcquireForRequest(ctx, rm, logf)
}

func (m *LocalModelManager) ensureSpecsLoaded() []LocalModelSpec {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	if m.specsLoaded {
		out := make([]LocalModelSpec, len(m.specs))
		copy(out, m.specs)
		return out
	}
	m.specsLoaded = true
	dir := strings.TrimSpace(m.dir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("ONEBASE_LOCAL_LLM_DIR"))
	}
	if dir == "" && m.allowAutoDir {
		if info, err := os.Stat(`D:\local-llm`); err == nil && info.IsDir() {
			dir = `D:\local-llm`
		}
	}
	if dir != "" && isSequentialLocalModelsEnabled() {
		m.specs = DiscoverLocalModelSpecs(dir)
	}
	out := make([]LocalModelSpec, len(m.specs))
	copy(out, m.specs)
	return out
}

func isSequentialLocalModelsEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ONEBASE_SEQUENTIAL_LOCAL_MODELS")))
	return v != "0" && v != "false" && v != "off" && v != "no"
}

// Specs возвращает копию списка доступных локальных моделей для поочерёдного запуска.
func (m *LocalModelManager) Specs() []LocalModelSpec {
	return m.ensureSpecsLoaded()
}

func (m *LocalModelManager) findSpecByNameOrURL(modelOrURL string) (LocalModelSpec, bool) {
	key := strings.TrimSpace(modelOrURL)
	if key == "" {
		return LocalModelSpec{}, false
	}
	specs := m.ensureSpecsLoaded()
	for _, s := range specs {
		if strings.EqualFold(s.Alias, key) || strings.EqualFold(strings.TrimRight(s.BaseURL, "/"), strings.TrimRight(key, "/")) {
			return s, true
		}
	}
	host, port := parseURLHostPort(key)
	if port > 0 && isLocalLoopbackHost(host) {
		for _, s := range specs {
			if s.Port == port {
				return s, true
			}
		}
	}
	return LocalModelSpec{}, false
}

// StartExclusive останавливает все остальные управляемые модели и запускает целевую.
func (m *LocalModelManager) StartExclusive(ctx context.Context, modelOrURL string) (LocalModelSpec, error) {
	spec, ok := m.findSpecByNameOrURL(modelOrURL)
	if !ok {
		return LocalModelSpec{}, fmt.Errorf("управляемая локальная модель %q не найдена", modelOrURL)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return LocalModelSpec{}, ctx.Err()
	}
	defer func() { <-m.sem }()

	for _, other := range m.ensureSpecsLoaded() {
		if other.Port == spec.Port {
			continue
		}
		if err := m.ensurePortStopped(ctx, other, nil); err != nil {
			return LocalModelSpec{}, err
		}
	}
	if !m.probeReady(ctx, spec.BaseURL) {
		if err := m.startAndWait(ctx, spec, nil); err != nil {
			return LocalModelSpec{}, err
		}
	}
	return spec, nil
}

// StopByNameOrURL останавливает указанную модель или все управляемые модели (если строка пуста).
func (m *LocalModelManager) StopByNameOrURL(ctx context.Context, modelOrURL string) error {
	if strings.TrimSpace(modelOrURL) == "" {
		return m.Shutdown(ctx)
	}
	spec, ok := m.findSpecByNameOrURL(modelOrURL)
	if !ok {
		return fmt.Errorf("управляемая локальная модель %q не найдена", modelOrURL)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.sem }()

	return m.ensurePortStopped(ctx, spec, nil)
}

func (m *LocalModelManager) matchSpec(rm ResolvedModel) (LocalModelSpec, bool) {
	if rm.Endpoint.Kind != KindCompatible {
		return LocalModelSpec{}, false
	}
	specs := m.ensureSpecsLoaded()
	if len(specs) == 0 {
		return LocalModelSpec{}, false
	}
	host, port := parseURLHostPort(rm.Endpoint.BaseURL)
	for _, s := range specs {
		if port > 0 && port == s.Port && isLocalLoopbackHost(host) {
			return s, true
		}
	}
	if rm.Endpoint.BaseURL == "" || isLocalLoopbackHost(host) {
		for _, s := range specs {
			if strings.EqualFold(strings.TrimSpace(rm.Model.Name), s.Alias) {
				return s, true
			}
		}
	}
	return LocalModelSpec{}, false
}

// AcquireForRequest гарантирует, что на время запроса запущена только целевая локальная модель:
// если активна другая модель, она предварительно выгружается из памяти/VRAM.
func (m *LocalModelManager) AcquireForRequest(ctx context.Context, rm ResolvedModel, logf Logf) (func(), error) {
	spec, ok := m.matchSpec(rm)
	if !ok {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case m.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-m.sem }

	specs := m.ensureSpecsLoaded()
	for _, other := range specs {
		if other.Port == spec.Port {
			continue
		}
		if err := m.ensurePortStopped(ctx, other, logf); err != nil {
			release()
			return nil, err
		}
	}

	if !m.probeReady(ctx, spec.BaseURL) {
		if err := m.startAndWait(ctx, spec, logf); err != nil {
			release()
			return nil, err
		}
	}
	return release, nil
}

func (m *LocalModelManager) ensurePortStopped(ctx context.Context, spec LocalModelSpec, logf Logf) error {
	m.stateMu.Lock()
	proc := m.running[spec.Port]
	delete(m.running, spec.Port)
	m.stateMu.Unlock()

	portOpen := m.isPortOpen(spec.Host, spec.Port)
	if proc == nil && !portOpen {
		return nil
	}
	if logf != nil {
		logf("llm: выгружаю %s (порт %d) перед запуском следующей нейронки", spec.Alias, spec.Port)
	}
	if err := m.stopProc(spec.Port, proc); err != nil {
		return fmt.Errorf("остановка локальной модели %s (%d): %w", spec.Alias, spec.Port, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for m.isPortOpen(spec.Host, spec.Port) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("порт %d модели %s не освободился вовремя", spec.Port, spec.Alias)
		}
		time.Sleep(150 * time.Millisecond)
	}
	// Короткая пауза, чтобы GPU-драйвер (Vulkan/CUDA) успел освободить VRAM после выхода процесса.
	time.Sleep(200 * time.Millisecond)
	return nil
}

func (m *LocalModelManager) startAndWait(ctx context.Context, spec LocalModelSpec, logf Logf) error {
	m.stateMu.Lock()
	existing := m.running[spec.Port]
	if existing != nil {
		select {
		case <-existing.done:
			delete(m.running, spec.Port)
			existing = nil
		default:
		}
	}
	var proc *managedLocalProc
	if existing == nil && !m.isPortOpen(spec.Host, spec.Port) {
		if logf != nil {
			logf("llm: запускаю локальную модель %s (порт %d)", spec.Alias, spec.Port)
		}
		started, err := m.startProc(spec)
		if err != nil {
			m.stateMu.Unlock()
			return fmt.Errorf("запуск локальной модели %s: %w", spec.Alias, err)
		}
		m.running[spec.Port] = started
		proc = started
	} else {
		proc = existing
	}
	m.stateMu.Unlock()

	timeout := m.startupTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	poll := m.pollInterval
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)

	for {
		if m.probeReady(ctx, spec.BaseURL) {
			if logf != nil {
				logf("llm: модель %s готова к работе (порт %d)", spec.Alias, spec.Port)
			}
			return nil
		}
		if proc != nil {
			select {
			case <-proc.done:
				m.stateMu.Lock()
				if m.running[spec.Port] == proc {
					delete(m.running, spec.Port)
				}
				m.stateMu.Unlock()
				return fmt.Errorf("локальная модель %s завершилась при старте: %v", spec.Alias, proc.waitErr)
			default:
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("таймаут ожидания готовности модели %s (порт %d)", spec.Alias, spec.Port)
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Shutdown останавливает все процессы, запущенные менеджером.
func (m *LocalModelManager) Shutdown(ctx context.Context) error {
	m.stateMu.Lock()
	procs := make(map[int]*managedLocalProc, len(m.running))
	for p, pr := range m.running {
		procs[p] = pr
		delete(m.running, p)
	}
	m.stateMu.Unlock()

	var firstErr error
	for port, proc := range procs {
		if err := m.stopProc(port, proc); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// DiscoverLocalModelSpecs сканирует каталог локальных скриптов (start-*.ps1)
// и собирает спецификации запуска серверов llama-server.
func DiscoverLocalModelSpecs(dir string) []LocalModelSpec {
	matches, err := filepath.Glob(filepath.Join(dir, "start-*.ps1"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	fileExists := func(p string) bool {
		if strings.TrimSpace(p) == "" {
			return false
		}
		info, statErr := os.Stat(p)
		return statErr == nil && !info.IsDir()
	}
	var out []LocalModelSpec
	for _, script := range matches {
		raw, readErr := os.ReadFile(script)
		if readErr != nil {
			continue
		}
		spec, ok := parsePS1ServerSpec(script, string(raw), fileExists)
		if ok {
			out = append(out, spec)
		}
	}
	return out
}

var (
	rePSVarAssign   = regexp.MustCompile(`(?m)^\s*(\$[A-Za-z_][A-Za-z0-9_]*)\s*=\s*"([^"]+)"\s*$`)
	rePSJoinPath    = regexp.MustCompile(`(?m)^\s*(\$[A-Za-z_][A-Za-z0-9_]*)\s*=\s*Join-Path\s+(\$[A-Za-z_][A-Za-z0-9_]*)\s+"([^"]+)"\s*$`)
	rePSArgsBlock   = regexp.MustCompile(`(?s)\$args\s*=\s*@\((.*?)\)`)
	rePSExtraIfBlk  = regexp.MustCompile(`(?s)if\s*\(\s*Test-Path\s+(\$[A-Za-z_][A-Za-z0-9_]*)\s*\)\s*\{\s*\$args\s*\+=\s*@\((.*?)\)\s*\}`)
	rePSArrayTokens = regexp.MustCompile(`"([^"]+)"|(\$[A-Za-z_][A-Za-z0-9_]*)`)
)

func parsePS1ServerSpec(scriptPath, content string, fileExists func(string) bool) (LocalModelSpec, bool) {
	vars := map[string]string{}
	for _, m := range rePSVarAssign.FindAllStringSubmatch(content, -1) {
		vars[m[1]] = m[2]
	}
	for _, m := range rePSJoinPath.FindAllStringSubmatch(content, -1) {
		if base, ok := vars[m[2]]; ok {
			vars[m[1]] = filepath.Join(base, m[3])
		}
	}
	exePath := vars["$exe"]
	if exePath == "" || (fileExists != nil && !fileExists(exePath)) {
		return LocalModelSpec{}, false
	}

	resolveTokens := func(block string) []string {
		var tokens []string
		for _, m := range rePSArrayTokens.FindAllStringSubmatch(block, -1) {
			if m[1] != "" {
				tokens = append(tokens, m[1])
			} else if m[2] != "" {
				if val, ok := vars[m[2]]; ok {
					tokens = append(tokens, val)
				}
			}
		}
		return tokens
	}

	mainMatch := rePSArgsBlock.FindStringSubmatch(content)
	if len(mainMatch) < 2 {
		return LocalModelSpec{}, false
	}
	args := resolveTokens(mainMatch[1])
	for _, m := range rePSExtraIfBlk.FindAllStringSubmatch(content, -1) {
		condPath := vars[m[1]]
		if condPath != "" && fileExists != nil && fileExists(condPath) {
			args = append(args, resolveTokens(m[2])...)
		}
	}

	var alias, host, modelPath string
	var port int
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--alias":
			alias = args[i+1]
		case "--host":
			host = args[i+1]
		case "--port":
			port, _ = strconv.Atoi(args[i+1])
		case "-m", "--model":
			modelPath = args[i+1]
		}
	}
	if port <= 0 || alias == "" {
		return LocalModelSpec{}, false
	}
	if modelPath != "" && fileExists != nil && !fileExists(modelPath) {
		return LocalModelSpec{}, false
	}
	if host == "" {
		host = "127.0.0.1"
	}
	workDir := vars["$dir"]
	if workDir == "" {
		workDir = filepath.Dir(scriptPath)
	}
	return LocalModelSpec{
		Alias:   alias,
		BaseURL: fmt.Sprintf("http://%s:%d/v1", host, port),
		Host:    host,
		Port:    port,
		ExePath: exePath,
		WorkDir: workDir,
		Args:    args,
		Script:  scriptPath,
	}, true
}

func parseURLHostPort(raw string) (string, int) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", 0
	}
	host := u.Hostname()
	portStr := u.Port()
	if portStr == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			return host, 443
		case "http":
			return host, 80
		}
		return host, 0
	}
	p, _ := strconv.Atoi(portStr)
	return host, p
}

func isLocalLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "" || h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func defaultProbeOpenAIModelsReady(ctx context.Context, baseURL string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return false
	}
	hc := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return false
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	return len(payload.Data) > 0
}

func defaultIsTCPPortOpen(host string, port int) bool {
	if port <= 0 {
		return false
	}
	if host == "" {
		host = "127.0.0.1"
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 350*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func defaultStartLlamaProcess(spec LocalModelSpec) (*managedLocalProc, error) {
	cmd := exec.Command(spec.ExePath, spec.Args...)
	if spec.WorkDir != "" {
		cmd.Dir = spec.WorkDir
	}
	configureDetachedLlamaCmd(cmd)

	var logFile *os.File
	if spec.WorkDir != "" {
		logPath := filepath.Join(spec.WorkDir, fmt.Sprintf("llama-%d.log", spec.Port))
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); err == nil {
			logFile = f
			cmd.Stdout = f
			cmd.Stderr = f
		}
	}
	var tailBuf bytes.Buffer
	if logFile == nil {
		cmd.Stdout = &tailBuf
		cmd.Stderr = &tailBuf
	}

	if err := cmd.Start(); err != nil {
		if logFile != nil {
			_ = logFile.Close()
		}
		return nil, err
	}
	proc := &managedLocalProc{
		spec:    spec,
		cmd:     cmd,
		done:    make(chan struct{}),
		logFile: logFile,
	}
	go func() {
		err := cmd.Wait()
		if err != nil && logFile == nil && tailBuf.Len() > 0 {
			err = fmt.Errorf("%w (%s)", err, strings.TrimSpace(tailBuf.String()))
		}
		proc.waitErr = err
		if logFile != nil {
			_ = logFile.Close()
		}
		close(proc.done)
	}()
	return proc, nil
}

func defaultStopLlamaProcess(port int, proc *managedLocalProc) error {
	if proc != nil && proc.cmd != nil && proc.cmd.Process != nil {
		_ = proc.cmd.Process.Kill()
		select {
		case <-proc.done:
		case <-time.After(5 * time.Second):
		}
	}
	if err := killExternalLlamaOnPort(port); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}
