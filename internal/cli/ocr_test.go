package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestOCRCommand_Registered(t *testing.T) {
	cmd, _, err := rootCmd.Find([]string{"ocr"})
	require.NoError(t, err)
	require.Equal(t, "ocr", cmd.Name())
}

func TestOCRCommand_EndToEndWithMockLLM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := `{
			"header": {
				"doc_type": "УПД",
				"number": "777",
				"date": "2026-06-01",
				"currency": "RUB",
				"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
				"buyer": {"name": "ООО Покупатель", "inn": "500100732259"},
				"totals": {"amount_without_vat": "100.00", "vat_amount": "20.00", "total_with_vat": "120.00"}
			},
			"items": [
				{
					"line_no": 1,
					"name": "Услуга доставки",
					"unit": "усл",
					"quantity": "1",
					"price": "100.00",
					"vat_rate": "20%",
					"amount_without_vat": "100.00",
					"vat_amount": "20.00",
					"amount_with_vat": "120.00"
				}
			]
		}`
		resp := map[string]any{
			"content": []map[string]any{{"type": "text", "text": reply}},
			"usage":   map[string]any{},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "scan.png")
	require.NoError(t, os.WriteFile(imgPath, []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, 0o600))

	cfgPath := filepath.Join(dir, "llm.json")
	cfg := llm.Config{
		Enabled:   true,
		Endpoints: []llm.Endpoint{{Name: "mock", Kind: llm.KindAnthropic, BaseURL: srv.URL, APIKey: "test-key"}},
		Models:    []llm.Model{{Name: "claude-mock", Endpoint: "mock", Vision: true}},
		Profiles:  []llm.Profile{{Task: llm.TaskDocuments, Models: []string{"claude-mock"}}},
	}
	cfgJSON, err := cfg.JSON()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgJSON), 0o600))

	outXLSX := filepath.Join(dir, "out.xlsx")
	outJSON := filepath.Join(dir, "out.json")

	prevCtx := rootCmd.Context()
	prevSilence := rootCmd.SilenceUsage
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetContext(prevCtx)
		rootCmd.SilenceUsage = prevSilence
		_ = ocrCmd.Flags().Set("out", "ocr_result.xlsx")
		_ = ocrCmd.Flags().Set("json", "")
		_ = ocrCmd.Flags().Set("llm-config", "")
		_ = ocrCmd.Flags().Set("quiet", "false")
	})

	rootCmd.SetContext(context.Background())
	rootCmd.SetArgs([]string{
		"ocr", imgPath,
		"--llm-config", cfgPath,
		"-o", outXLSX,
		"--json", outJSON,
		"--quiet",
	})
	require.NoError(t, rootCmd.Execute())

	f, err := excelize.OpenFile(outXLSX)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	docType, err := f.GetCellValue("Реестр документов", "E2")
	require.NoError(t, err)
	require.Equal(t, "УПД", docType)

	itemName, err := f.GetCellValue("Позиции", "H2")
	require.NoError(t, err)
	require.Equal(t, "Услуга доставки", itemName)

	rawJSON, err := os.ReadFile(outJSON)
	require.NoError(t, err)
	require.Contains(t, string(rawJSON), `"number": "777"`)
}
