package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// completeOpenAI вызывает OpenAI-совместимый chat/completions. Покрывает сам
// OpenAI, а также локальные/прокси-серверы (Ollama, LM Studio) сменой base_url.
func completeOpenAI(ctx context.Context, hc *http.Client, rm ResolvedModel, req ChatRequest) (ChatResponse, error) {
	base := rm.Endpoint.BaseURL
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	url := strings.TrimRight(base, "/") + "/chat/completions"

	// content у OpenAI — либо строка, либо массив частей (для мультимодальности).
	msgs := make([]map[string]any, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, m := range req.Messages {
		role := "user"
		if m.Role == RoleAssistant {
			role = "assistant"
		}
		if len(m.Parts) == 1 && !m.Parts[0].isImage() {
			msgs = append(msgs, map[string]any{"role": role, "content": m.Parts[0].Text})
			continue
		}
		parts := make([]map[string]any, 0, len(m.Parts))
		for _, p := range m.Parts {
			if p.isImage() {
				parts = append(parts, map[string]any{
					"type":      "image_url",
					"image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", p.MimeType, p.ImageB64)},
				})
			} else {
				parts = append(parts, map[string]any{"type": "text", "text": p.Text})
			}
		}
		msgs = append(msgs, map[string]any{"role": role, "content": parts})
	}

	body := map[string]any{
		"model":      rm.Model.Name,
		"messages":   msgs,
		"max_tokens": maxTokens(rm.Model, req),
	}
	if req.HasTemperature || req.Temperature > 0 {
		body["temperature"] = req.Temperature
	}
	if req.JSON {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
	applyLocalModelRequestDefaults(rm, req, body)

	headers := map[string]string{"Authorization": "Bearer " + rm.Endpoint.APIKey}
	data, err := postJSON(ctx, hc, "openai", url, body, headers, rm.Endpoint.Headers)
	if err != nil && rm.Endpoint.Kind == KindCompatible {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest {
			if stripRejectedCompatibleParams(apiErr.Body, body, req.JSON) {
				data, err = postJSON(ctx, hc, "openai", url, body, headers, rm.Endpoint.Headers)
			}
		}
	}
	if err != nil {
		return ChatResponse{}, err
	}

	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return ChatResponse{}, fmt.Errorf("openai: разбор ответа: %w", err)
	}
	var text, finishReason string
	if len(out.Choices) > 0 {
		ch := out.Choices[0]
		text = extractVisibleContent(ch.Message.Content, ch.Message.ReasoningContent, req.JSON)
		finishReason = ch.FinishReason
	}
	return ChatResponse{
		Text:         text,
		Model:        rm.Model.Name,
		FinishReason: finishReason,
		Truncated:    strings.EqualFold(strings.TrimSpace(finishReason), "length"),
		InputTokens:  out.Usage.PromptTokens,
		OutputTokens: out.Usage.CompletionTokens,
	}, nil
}

func isLFM3Model(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(low, "lfm3")
}

func isPaddleOCRModel(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return strings.Contains(low, "paddleocr")
}

func applyLocalModelRequestDefaults(rm ResolvedModel, req ChatRequest, body map[string]any) {
	if rm.Endpoint.Kind != KindCompatible {
		return
	}
	if isLFM3Model(rm.Model.Name) {
		// Базовый чекпоинт LFM3-1.7B-Looped в chat-шаблоне по умолчанию включает <think>
		// и может уходить в длинный цикл рассуждений с пустым content — отключаем его.
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		body["repeat_penalty"] = 1.1
		if !req.HasTemperature && req.Temperature == 0 {
			body["temperature"] = 0.1
		}
		return
	}
	if isPaddleOCRModel(rm.Model.Name) {
		// На пустых строках таблиц и подписях PaddleOCR-VL может зацикливаться на кавычках/пробелах;
		// DRY-сэмплинг прерывает n-граммные повторы (4+ токенов), сохраняя законно повторяющиеся цены/суммы,
		// а лимит 2048 токенов на страницу гарантирует быстрое завершение даже при шуме на штампах.
		body["dry_multiplier"] = 0.8
		body["dry_base"] = 1.75
		body["dry_allowed_length"] = 4
		body["dry_penalty_last_n"] = 512
		if mt, ok := body["max_tokens"].(int); !ok || mt <= 0 || mt > 2048 {
			body["max_tokens"] = 2048
		}
		if _, hasStop := body["stop"]; !hasStop {
			body["stop"] = []string{`" " " "`, `""""`}
		}
		if !req.HasTemperature && req.Temperature == 0 {
			body["temperature"] = 0.0
		}
	}
}

func stripRejectedCompatibleParams(errBody string, body map[string]any, isJSON bool) bool {
	lowBody := strings.ToLower(errBody)
	retry := false
	if isJSON && strings.Contains(lowBody, "response_format") {
		// Локальные серверы (например LM Studio / llama.cpp) принимают только
		// json_schema или text и отклоняют json_object; повторяем без него.
		delete(body, "response_format")
		retry = true
	}
	if strings.Contains(lowBody, "context") || strings.Contains(lowBody, "n_ctx") {
		// Сначала снижаем max_tokens до безопасного порога, а удаляем его лишь если
		// даже 1024 токена не помещаются в окно контекста.
		if mt, ok := body["max_tokens"].(int); ok && mt > 2048 {
			body["max_tokens"] = 2048
			retry = true
		} else if ok && mt > 1024 {
			body["max_tokens"] = 1024
			retry = true
		} else if _, has := body["max_tokens"]; has {
			delete(body, "max_tokens")
			retry = true
		}
	}
	if _, hasT := body["temperature"]; hasT && strings.Contains(lowBody, "temperature") {
		delete(body, "temperature")
		retry = true
	}
	if _, hasK := body["chat_template_kwargs"]; hasK && (strings.Contains(lowBody, "chat_template_kwargs") || strings.Contains(lowBody, "unknown") || strings.Contains(lowBody, "unrecognized")) {
		delete(body, "chat_template_kwargs")
		retry = true
	}
	if _, hasR := body["repeat_penalty"]; hasR && (strings.Contains(lowBody, "repeat_penalty") || strings.Contains(lowBody, "unknown") || strings.Contains(lowBody, "unrecognized")) {
		delete(body, "repeat_penalty")
		retry = true
	}
	if _, hasRL := body["repeat_last_n"]; hasRL && (strings.Contains(lowBody, "repeat_last_n") || strings.Contains(lowBody, "unknown") || strings.Contains(lowBody, "unrecognized")) {
		delete(body, "repeat_last_n")
		retry = true
	}
	for _, dryKey := range []string{"dry_multiplier", "dry_base", "dry_allowed_length", "dry_penalty_last_n"} {
		if _, ok := body[dryKey]; ok && (strings.Contains(lowBody, "dry_") || strings.Contains(lowBody, dryKey) || strings.Contains(lowBody, "unknown") || strings.Contains(lowBody, "unrecognized")) {
			delete(body, dryKey)
			retry = true
		}
	}
	return retry
}

func stripThinkTags(s string) string {
	for {
		low := strings.ToLower(s)
		start := strings.Index(low, "<think>")
		if start < 0 {
			break
		}
		endRel := strings.Index(low[start:], "</think>")
		if endRel >= 0 {
			s = s[:start] + s[start+endRel+len("</think>"):]
			continue
		}
		// Незакрытый <think>... при обрыве по max_tokens не содержит полезного ответа.
		s = s[:start]
		break
	}
	return strings.TrimSpace(s)
}

func extractVisibleContent(content, reasoning string, wantJSON bool) string {
	clean := stripThinkTags(content)
	if clean != "" {
		return clean
	}
	cleanReason := stripThinkTags(reasoning)
	if cleanReason == "" {
		return ""
	}
	if wantJSON {
		if start := strings.IndexByte(cleanReason, '{'); start >= 0 {
			if end := strings.LastIndexByte(cleanReason, '}'); end > start {
				return strings.TrimSpace(cleanReason[start : end+1])
			}
		}
		return ""
	}
	return cleanReason
}
