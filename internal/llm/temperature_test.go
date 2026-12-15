package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExplicitZeroTemperatureSerialized(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{"finish_reason": "stop", "message": map[string]any{"content": "{}"}}},
			})
		}))
		defer srv.Close()

		rm := ResolvedModel{
			Endpoint: Endpoint{Name: "ep", Kind: KindOpenAI, BaseURL: srv.URL, APIKey: "k"},
			Model:    Model{Name: "gpt-4o"},
		}
		_, err := completeOpenAI(context.Background(), srv.Client(), rm, ChatRequest{
			Messages:       []Message{UserText("hi")},
			Temperature:    0,
			HasTemperature: true,
		})
		require.NoError(t, err)
		v, ok := captured["temperature"]
		require.True(t, ok, "explicit temperature=0 must be serialized")
		require.Equal(t, float64(0), v)

		captured = nil
		_, err = completeOpenAI(context.Background(), srv.Client(), rm, ChatRequest{
			Messages: []Message{UserText("hi")},
		})
		require.NoError(t, err)
		_, ok = captured["temperature"]
		require.False(t, ok, "unset temperature should remain omitted")
	})

	t.Run("gemini", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&captured))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []map[string]any{{"finishReason": "STOP", "content": map[string]any{"parts": []map[string]any{{"text": "{}"}}}}},
			})
		}))
		defer srv.Close()

		rm := ResolvedModel{
			Endpoint: Endpoint{Name: "ep", Kind: KindGemini, BaseURL: srv.URL, APIKey: "k"},
			Model:    Model{Name: "gemini-2.5-flash"},
		}
		_, err := completeGemini(context.Background(), srv.Client(), rm, ChatRequest{
			Messages:       []Message{UserText("hi")},
			Temperature:    0,
			HasTemperature: true,
		})
		require.NoError(t, err)
		genCfg, ok := captured["generationConfig"].(map[string]any)
		require.True(t, ok)
		v, hasT := genCfg["temperature"]
		require.True(t, hasT, "explicit temperature=0 must be serialized for gemini")
		require.Equal(t, float64(0), v)
	})
}
