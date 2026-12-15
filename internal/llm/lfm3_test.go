package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAICompatible_LFM3ThinkingDisableAndFallback(t *testing.T) {
	t.Run("sets_enable_thinking_false_and_repeat_penalty_and_retries_400", func(t *testing.T) {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			var body map[string]any
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if calls == 1 {
				kwargs, ok := body["chat_template_kwargs"].(map[string]any)
				require.True(t, ok, "expected chat_template_kwargs on first LFM3 request")
				require.Equal(t, false, kwargs["enable_thinking"])
				require.Equal(t, 1.1, body["repeat_penalty"])
				require.Equal(t, 0.1, body["temperature"])
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"unknown parameter: chat_template_kwargs"}`))
				return
			}
			require.Nil(t, body["chat_template_kwargs"])
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>internal</think>{\"ok\":true}"}}]}`))
		}))
		defer srv.Close()

		cfg := Config{
			Enabled:   true,
			Endpoints: []Endpoint{{Name: "lfm3", Kind: KindCompatible, BaseURL: srv.URL, APIKey: "lm-studio"}},
			Models:    []Model{{Name: "lfm3-1.7b-looped", Endpoint: "lfm3"}},
			Profiles:  []Profile{{Task: TaskAnalysis, Models: []string{"lfm3-1.7b-looped"}}},
		}

		resp, err := New(cfg, nil).Run(context.Background(), TaskAnalysis, ChatRequest{
			Messages: []Message{UserText("extract")},
			JSON:     true,
		})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, `{"ok":true}`, resp.Text)
	})

	t.Run("recovers_json_from_reasoning_content_when_content_empty", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<think>unclosed","reasoning_content":"step 1\n{\"number\":\"700054\"}"}}]}`))
		}))
		defer srv.Close()

		cfg := Config{
			Enabled:   true,
			Endpoints: []Endpoint{{Name: "lfm3", Kind: KindCompatible, BaseURL: srv.URL, APIKey: "lm-studio"}},
			Models:    []Model{{Name: "vaultpls/LFM3-1.7B-Looped", Endpoint: "lfm3"}},
			Profiles:  []Profile{{Task: TaskAnalysis, Models: []string{"vaultpls/LFM3-1.7B-Looped"}}},
		}

		resp, err := New(cfg, nil).Run(context.Background(), TaskAnalysis, ChatRequest{
			Messages: []Message{UserText("extract")},
			JSON:     true,
		})
		require.NoError(t, err)
		require.Equal(t, `{"number":"700054"}`, resp.Text)
	})
}

func TestOpenAICompatible_PaddleOCRDryDefaultsAndFallback(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if calls == 1 {
			require.Equal(t, 0.8, body["dry_multiplier"])
			require.Equal(t, float64(4), body["dry_allowed_length"])
			require.Equal(t, float64(2048), body["max_tokens"])
			require.Nil(t, body["repeat_penalty"])
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unknown parameter: dry_multiplier"}`))
			return
		}
		require.Nil(t, body["dry_multiplier"])
		require.Nil(t, body["dry_allowed_length"])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Счет № ЦБТ00010301"}}]} `))
	}))
	defer srv.Close()

	cfg := Config{
		Enabled:   true,
		Endpoints: []Endpoint{{Name: "ocr", Kind: KindCompatible, BaseURL: srv.URL, APIKey: "lm-studio"}},
		Models:    []Model{{Name: "paddleocr-vl-1.6", Endpoint: "ocr", Vision: true}},
		Profiles:  []Profile{{Task: TaskDocuments, Models: []string{"paddleocr-vl-1.6"}}},
	}

	resp, err := New(cfg, nil).Run(context.Background(), TaskDocuments, ChatRequest{
		Messages: []Message{UserText("OCR:")},
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, "Счет № ЦБТ00010301", resp.Text)
}
