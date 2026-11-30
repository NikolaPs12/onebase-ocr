package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAICompatible_ResponseFormatFallback(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		if calls == 1 {
			require.NotNil(t, body["response_format"])
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"'response_format.type' must be 'json_schema' or 'text'"}`))
			return
		}
		require.Nil(t, body["response_format"])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	defer srv.Close()

	cfg := Config{
		Enabled:   true,
		Endpoints: []Endpoint{{Name: "local", Kind: KindCompatible, BaseURL: srv.URL, APIKey: "lm-studio"}},
		Models:    []Model{{Name: "glm-ocr", Endpoint: "local", Vision: true}},
		Profiles:  []Profile{{Task: TaskDocuments, Models: []string{"glm-ocr"}}},
	}

	resp, err := New(cfg, nil).Run(context.Background(), TaskDocuments, ChatRequest{
		Messages: []Message{{Role: RoleUser, Parts: []Part{TextPart("test"), ImagePart("QUJD", "image/png")}}},
		JSON:     true,
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, `{"ok":true}`, resp.Text)
}
