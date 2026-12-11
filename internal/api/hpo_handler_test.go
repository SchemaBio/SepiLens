package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/pzweuj/sepilens/internal/hpo"
	"github.com/pzweuj/sepilens/internal/llm"
	"github.com/pzweuj/sepilens/internal/llm/responses"
)

func TestHPOV2AIExtractionBothProtocolsAndNoPersistence(t *testing.T) {
	for _, protocol := range []llm.Protocol{llm.ProtocolOpenAIChat, llm.ProtocolOpenAIResponses} {
		t.Run(string(protocol), func(t *testing.T) {
			s := newV2Server(t)
			s.hpoExtractor = hpo.NewExtractor(hpo.NewIndex(map[string]hpo.Term{
				"HP:0002321": {ID: "HP:0002321", Name: "Vertigo", NameCN: "眩晕"},
				"HP:0002315": {ID: "HP:0002315", Name: "Headache", NameCN: "头痛"},
			}), nil)
			var calls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var body struct {
					Instructions string                     `json:"instructions"`
					Messages     []struct{ Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				system := body.Instructions
				if len(body.Messages) > 0 {
					system = body.Messages[0].Content
				}
				if n == 1 && !strings.Contains(system, `"inferred_symptoms"`) {
					t.Error("preprocessing prompt omits required inferred_symptoms")
				}
				if n == 2 {
					for _, field := range []string{`"terms"`, `"original_symptom"`, `"polarity"`, `"high"`, `"medium"`, `"low"`} {
						if !strings.Contains(system, field) {
							t.Errorf("matching prompt omits %s", field)
						}
					}
					if strings.Contains(system, `"remark"`) || strings.Contains(system, "返回严格的 JSON 数组") {
						t.Error("matching prompt requests legacy array format")
					}
				}
				content := `{"symptoms":["眩晕"],"negated_symptoms":["头痛"],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`
				if n > 1 {
					content = `{"terms":[{"hpo_id":"HP:0002321","confidence":"high","original_symptom":"眩晕","polarity":"present"},{"hpo_id":"HP:0002315","confidence":"high","original_symptom":"头痛","polarity":"present"}]}`
				}
				if protocol == llm.ProtocolOpenAIChat {
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{"content": []any{map[string]any{"type": "output_text", "text": content}}}}})
				}
			}))
			defer model.Close()
			if _, err := s.profiles.Save(context.Background(), "T", "hpo", responses.Config{BaseURL: model.URL, APIKey: "synthetic", Model: "synthetic", Protocol: protocol}); err != nil {
				t.Fatal(err)
			}
			req := HPOExtractRequest{Text: "患者眩晕，无头痛", Options: HPOExtractOptions{ProviderProfileID: "hpo"}}
			w := callV2(s, "POST", "/v2/hpo/extract", req, "key", "")
			if w.Code != 200 {
				t.Fatal(w.Code, w.Body.String())
			}
			var result hpo.ExtractionResult
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.ExecutionMode != "model" || result.Degraded || calls.Load() != 2 || len(result.Terms) != 2 {
				t.Fatal(result, calls.Load())
			}
			for _, term := range result.Terms {
				if term.HPO == "HP:0002315" && term.Polarity != hpo.PolarityAbsent {
					t.Fatal("negation lost")
				}
			}
			var count int
			if err := s.db.QueryRow("SELECT COUNT(*) FROM jobs").Scan(&count); err != nil || count != 0 {
				t.Fatal("HPO original persisted in jobs", count, err)
			}
			if w := callV2(s, "POST", "/v2/hpo/extract", req, "other", ""); w.Code != 422 {
				t.Fatal("cross-tenant profile exposed", w.Code)
			}
			req.Options.AllowLocalFallback = true
			if w := callV2(s, "POST", "/v2/hpo/extract", req, "key", ""); w.Code != 422 {
				t.Fatal("local fallback allowed", w.Code)
			}
		})
	}
}

func TestHPOV2ProviderFailureNeverReturnsLocalExtraction(t *testing.T) {
	s := newV2Server(t)
	s.hpoExtractor = hpo.NewExtractor(hpo.NewIndex(map[string]hpo.Term{"HP:0002315": {ID: "HP:0002315", NameCN: "头痛"}}), nil)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, "sensitive provider failure")
	}))
	defer model.Close()
	_, err := s.profiles.Save(context.Background(), "T", "fail", responses.Config{BaseURL: model.URL, APIKey: "synthetic", Model: "synthetic", Protocol: llm.ProtocolOpenAIChat})
	if err != nil {
		t.Fatal(err)
	}
	w := callV2(s, "POST", "/v2/hpo/extract", HPOExtractRequest{Text: "头痛", Options: HPOExtractOptions{ProviderProfileID: "fail"}}, "key", "")
	var failure ErrorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || w.Code != 503 || failure.Error.Code != "AI_PROVIDER_UNAVAILABLE" || strings.Contains(w.Body.String(), "sensitive") {
		t.Fatal(w.Code, w.Body.String())
	}
	var result hpo.ExtractionResult
	_ = json.Unmarshal(w.Body.Bytes(), &result)
	if len(result.Terms) > 0 {
		t.Fatal("local result returned after model failure")
	}
}

func TestHPOV2FailureCategories(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stage      int32
		status     int
		content    string
		wantStatus int
		wantCode   ErrorCode
		wantCalls  int32
		wantStage  string
		wantReason string
	}{
		{"preprocess_timeout", 1, 408, "", 504, ErrCodeAIProviderTimeout, 1, "preprocess", "request_timed_out"},
		{"matching_timeout", 2, 504, "", 504, ErrCodeAIProviderTimeout, 2, "match", "request_timed_out"},
		{"missing_required_field", 1, 200, `{"symptoms":["头痛"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[]}`, 503, ErrCodeAIOutputInvalid, 2, "preprocess", "$.inferred_symptoms: required property missing"},
		{"legacy_array", 2, 200, `[{"hpo_id":"HP:0002315","confidence":"高","remark":"sensitive"}]`, 503, ErrCodeAIOutputInvalid, 3, "match", "$: object required"},
		{"outside_candidates", 2, 200, `{"terms":[{"hpo_id":"HP:9999999","confidence":"high","original_symptom":"头痛","polarity":"present"}]}`, 503, ErrCodeAIOutputInvalid, 3, "match", "$.terms[0].hpo_id: invalid enum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newV2Server(t)
			var logBuf bytes.Buffer
			s.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
			s.hpoExtractor = hpo.NewExtractor(hpo.NewIndex(map[string]hpo.Term{"HP:0002315": {ID: "HP:0002315", NameCN: "头痛"}}), nil)
			var calls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				content := `{"symptoms":["头痛"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`
				if calls.Add(1) >= tc.stage {
					w.WriteHeader(tc.status)
					content = tc.content
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
			}))
			defer model.Close()
			if _, err := s.profiles.Save(context.Background(), "T", "hpo", responses.Config{BaseURL: model.URL, APIKey: "synthetic", Model: "synthetic", Protocol: llm.ProtocolOpenAIChat}); err != nil {
				t.Fatal(err)
			}
			req := HPOExtractRequest{Text: "头痛", Options: HPOExtractOptions{ProviderProfileID: "hpo"}}
			w := callV2(s, "POST", "/v2/hpo/extract", req, "key", "req-hpo-audit-123")
			var failure ErrorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &failure); err != nil || w.Code != tc.wantStatus || failure.Error.Code != tc.wantCode || calls.Load() != tc.wantCalls {
				t.Fatalf("status=%d code=%s calls=%d wantCalls=%d err=%v", w.Code, failure.Error.Code, calls.Load(), tc.wantCalls, err)
			}
			if strings.Contains(w.Body.String(), "头痛") || strings.Contains(w.Body.String(), "sensitive") {
				t.Fatal("private input or provider output leaked in response")
			}
			logs := logBuf.String()
			if strings.Contains(logs, "头痛") || strings.Contains(logs, "sensitive") {
				t.Fatalf("private input or provider output leaked in logs: %s", logs)
			}
			for _, want := range []string{`"idempotency_key":"req-hpo-audit-123"`, `"stage":"` + tc.wantStage + `"`, `"reason":"` + tc.wantReason + `"`, `"error_code":"` + string(tc.wantCode) + `"`} {
				if !strings.Contains(logs, want) {
					t.Fatalf("expected %s in diagnostic log: %s", want, logs)
				}
			}
		})
	}
}

func TestHPOV2RepairsInvalidOutputOnSecondAttempt(t *testing.T) {
	s := newV2Server(t)
	var logBuf bytes.Buffer
	s.logger = slog.New(slog.NewJSONHandler(&logBuf, nil))
	s.hpoExtractor = hpo.NewExtractor(hpo.NewIndex(map[string]hpo.Term{"HP:0002315": {ID: "HP:0002315", NameCN: "头痛"}}), nil)
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		content := `{"symptoms":["头痛"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`
		switch n {
		case 1:
			// Missing required inferred_symptoms on first preprocess attempt.
			content = `{"symptoms":["头痛"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[]}`
		case 3:
			// Markdown fence + valid match JSON.
			content = "```json\n{\"terms\":[{\"hpo_id\":\"HP:0002315\",\"confidence\":\"high\",\"original_symptom\":\"头痛\",\"polarity\":\"present\"}]}\n```"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
	}))
	defer model.Close()
	if _, err := s.profiles.Save(context.Background(), "T", "hpo", responses.Config{BaseURL: model.URL, APIKey: "synthetic", Model: "synthetic", Protocol: llm.ProtocolOpenAIChat}); err != nil {
		t.Fatal(err)
	}
	w := callV2(s, "POST", "/v2/hpo/extract", HPOExtractRequest{Text: "头痛", Options: HPOExtractOptions{ProviderProfileID: "hpo"}}, "key", "req-hpo-recover-1")
	if w.Code != 200 || calls.Load() != 3 {
		t.Fatalf("expected repaired 200 in 3 calls, got status=%d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
	}
	var result hpo.ExtractionResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || len(result.Terms) != 1 || result.Terms[0].HPO != "HP:0002315" {
		t.Fatalf("unexpected result: %+v err=%v", result, err)
	}
	if !strings.Contains(logBuf.String(), `"repairs":1`) {
		t.Fatalf("expected recovery log with repairs=1, got %s", logBuf.String())
	}
}
