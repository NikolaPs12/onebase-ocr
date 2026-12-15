package llm

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestParsePS1ServerSpec_PaddleAndLFM3(t *testing.T) {
	paddlePS1 := `$ErrorActionPreference = "Stop"
$dir = "D:\local-llm"
$exe = Join-Path $dir "llama-cpp\llama-server.exe"
$model = Join-Path $dir "models\PaddlePaddle\PaddleOCR-VL-1.6-GGUF\PaddleOCR-VL-1.6-GGUF.gguf"
$mmproj = Join-Path $dir "models\PaddlePaddle\PaddleOCR-VL-1.6-GGUF\PaddleOCR-VL-1.6-GGUF-mmproj.gguf"

$args = @(
    "-m", $model,
    "--mmproj", $mmproj,
    "--alias", "paddleocr-vl-1.6",
    "--host", "127.0.0.1",
    "--port", "1236",
    "-ngl", "99",
    "--jinja",
    "--temp", "0"
)`
	specP, ok := parsePS1ServerSpec(`D:\local-llm\start-paddleocr-server.ps1`, paddlePS1, func(string) bool { return true })
	if !ok {
		t.Fatal("expected PaddleOCR spec to parse")
	}
	if specP.Alias != "paddleocr-vl-1.6" || specP.Port != 1236 || specP.BaseURL != "http://127.0.0.1:1236/v1" {
		t.Fatalf("unexpected spec: %+v", specP)
	}
	if filepath.ToSlash(specP.ExePath) != "D:/local-llm/llama-cpp/llama-server.exe" {
		t.Fatalf("unexpected exe: %q", specP.ExePath)
	}

	lfmPS1 := `$dir = "D:\local-llm"
$exe = Join-Path $dir "llama-cpp\llama-server.exe"
$model = Join-Path $dir "models\vaultpls\LFM3-1.7B-Looped\LFM3-1.7B-loop-8-11-Q8_0.gguf"
$draft = Join-Path $dir "models\vaultpls\LFM3-1.7B-Looped\LFM3-1.7B-DSpark-loop-taps-Q8_0.gguf"
$args = @(
    "-m", $model,
    "--alias", "lfm3-1.7b-looped",
    "--host", "127.0.0.1",
    "--port", "1235"
)
if (Test-Path $draft) {
    $args += @("-md", $draft, "--spec-type", "draft-dspark", "--spec-draft-n-max", "4")
}`
	specL, ok := parsePS1ServerSpec(`D:\local-llm\start-lfm3-server.ps1`, lfmPS1, func(string) bool { return true })
	if !ok {
		t.Fatal("expected LFM3 spec to parse")
	}
	if specL.Alias != "lfm3-1.7b-looped" || specL.Port != 1235 || len(specL.Args) != 14 {
		t.Fatalf("unexpected LFM3 spec: %+v (args=%v)", specL, specL.Args)
	}
}

func TestLocalModelManager_SequentialExclusiveHandoffAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	openPorts := map[int]bool{}
	var events []string

	m := &LocalModelManager{
		sem:            make(chan struct{}, 1),
		running:        make(map[int]*managedLocalProc),
		specsLoaded:    true,
		startupTimeout: 2 * time.Second,
		pollInterval:   10 * time.Millisecond,
		specs: []LocalModelSpec{
			{Alias: "paddleocr-vl-1.6", Host: "127.0.0.1", Port: 1236, BaseURL: "http://127.0.0.1:1236/v1"},
			{Alias: "lfm3-1.7b-looped", Host: "127.0.0.1", Port: 1235, BaseURL: "http://127.0.0.1:1235/v1"},
		},
		isPortOpen: func(_ string, port int) bool {
			mu.Lock()
			defer mu.Unlock()
			return openPorts[port]
		},
		probeReady: func(_ context.Context, baseURL string) bool {
			mu.Lock()
			defer mu.Unlock()
			_, port := parseURLHostPort(baseURL)
			return openPorts[port]
		},
		startProc: func(spec LocalModelSpec) (*managedLocalProc, error) {
			mu.Lock()
			defer mu.Unlock()
			if openPorts[1235] || openPorts[1236] {
				t.Fatalf("two models active simultaneously while starting %d (open=%v)", spec.Port, openPorts)
			}
			openPorts[spec.Port] = true
			events = append(events, "start:"+spec.Alias)
			return &managedLocalProc{spec: spec, done: make(chan struct{})}, nil
		},
		stopProc: func(port int, proc *managedLocalProc) error {
			mu.Lock()
			defer mu.Unlock()
			openPorts[port] = false
			events = append(events, "stop:"+proc.spec.Alias)
			close(proc.done)
			return nil
		},
	}

	rmPaddle := ResolvedModel{
		Endpoint: Endpoint{Kind: KindCompatible, BaseURL: "http://127.0.0.1:1236/v1"},
		Model:    Model{Name: "paddleocr-vl-1.6", Vision: true},
	}
	rmLFM3 := ResolvedModel{
		Endpoint: Endpoint{Kind: KindCompatible, BaseURL: "http://127.0.0.1:1235/v1"},
		Model:    Model{Name: "lfm3-1.7b-looped"},
	}
	rmRemote := ResolvedModel{
		Endpoint: Endpoint{Kind: KindCompatible, BaseURL: "https://api.example.com/v1"},
		Model:    Model{Name: "other"},
	}

	// 1. Внешний endpoint не трогает локальные модели.
	relRemote, err := m.AcquireForRequest(context.Background(), rmRemote, nil)
	if err != nil {
		t.Fatalf("remote acquire err: %v", err)
	}
	relRemote()
	if len(events) != 0 {
		t.Fatalf("expected no local events for remote, got %v", events)
	}

	// 2. Первый вызов PaddleOCR запускает только 1236; второй вызов переиспользует его без рестарта.
	rel1, err := m.AcquireForRequest(context.Background(), rmPaddle, nil)
	if err != nil {
		t.Fatalf("paddle acquire 1: %v", err)
	}

	// Запускаем конкурентный вызов LFM3 — он обязан дождаться освобождения PaddleOCR.
	lfmStarted := make(chan struct{})
	lfmDone := make(chan error, 1)
	go func() {
		relL, lErr := m.AcquireForRequest(context.Background(), rmLFM3, nil)
		if lErr == nil {
			close(lfmStarted)
			relL()
		}
		lfmDone <- lErr
	}()

	time.Sleep(35 * time.Millisecond)
	select {
	case <-lfmStarted:
		t.Fatal("LFM3 acquired before active PaddleOCR request released lock")
	default:
	}

	rel1()
	if lErr := <-lfmDone; lErr != nil {
		t.Fatalf("lfm3 acquire err: %v", lErr)
	}

	// Ещё раз PaddleOCR — переключится обратно после LFM3, и ещё раз PaddleOCR без рестарта.
	rel2, err := m.AcquireForRequest(context.Background(), rmPaddle, nil)
	if err != nil {
		t.Fatalf("paddle acquire 2: %v", err)
	}
	rel2()
	rel3, err := m.AcquireForRequest(context.Background(), rmPaddle, nil)
	if err != nil {
		t.Fatalf("paddle acquire 3: %v", err)
	}
	rel3()

	want := []string{
		"start:paddleocr-vl-1.6",
		"stop:paddleocr-vl-1.6",
		"start:lfm3-1.7b-looped",
		"stop:lfm3-1.7b-looped",
		"start:paddleocr-vl-1.6",
	}
	if len(events) != len(want) {
		t.Fatalf("events=%v, want %v", events, want)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("events[%d]=%q, want %q (all=%v)", i, events[i], want[i], events)
		}
	}

	if err := m.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown err: %v", err)
	}
}

func TestLocalModelManager_RealDiskSpecsAndSequentialSwap(t *testing.T) {
	if os.Getenv("ONEBASE_TEST_LIVE_LOCAL_LLM") != "1" {
		t.Skip("set ONEBASE_TEST_LIVE_LOCAL_LLM=1 to test live llama-server sequential switching")
	}
	specs := DiscoverLocalModelSpecs(`D:\local-llm`)
	if len(specs) != 2 {
		t.Fatalf("expected 2 specs in D:\\local-llm, got %+v", specs)
	}

	m := newDefaultLocalModelManager()
	m.dir = `D:\local-llm`
	defer func() { _ = m.Shutdown(context.Background()) }()

	rmPaddle := ResolvedModel{
		Endpoint: Endpoint{Kind: KindCompatible, BaseURL: "http://127.0.0.1:1236/v1"},
		Model:    Model{Name: "paddleocr-vl-1.6", Vision: true},
	}
	rmLFM3 := ResolvedModel{
		Endpoint: Endpoint{Kind: KindCompatible, BaseURL: "http://127.0.0.1:1235/v1"},
		Model:    Model{Name: "lfm3-1.7b-looped"},
	}

	rel1, err := m.AcquireForRequest(context.Background(), rmPaddle, t.Logf)
	if err != nil {
		t.Fatalf("acquire paddleocr failed: %v", err)
	}
	if !m.isPortOpen("127.0.0.1", 1236) || m.isPortOpen("127.0.0.1", 1235) {
		rel1()
		t.Fatalf("expected only port 1236 open (1236=%v, 1235=%v)", m.isPortOpen("127.0.0.1", 1236), m.isPortOpen("127.0.0.1", 1235))
	}
	rel1()

	rel2, err := m.AcquireForRequest(context.Background(), rmLFM3, t.Logf)
	if err != nil {
		t.Fatalf("acquire lfm3 failed: %v", err)
	}
	if !m.isPortOpen("127.0.0.1", 1235) || m.isPortOpen("127.0.0.1", 1236) {
		rel2()
		t.Fatalf("expected only port 1235 open after swap (1235=%v, 1236=%v)", m.isPortOpen("127.0.0.1", 1235), m.isPortOpen("127.0.0.1", 1236))
	}
	rel2()
}
