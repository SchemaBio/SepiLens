package hpo_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pzweuj/sepilens/internal/hpo"
	"github.com/pzweuj/sepilens/internal/llm"
)

type mockLLM struct {
	calls []string
}

func (m *mockLLM) Capabilities(ctx context.Context) (llm.ModelCapabilities, error) {
	return llm.ModelCapabilities{StructuredOutput: true}, nil
}

func (m *mockLLM) Generate(ctx context.Context, req llm.GenerateRequest) (llm.GenerateResult, error) {
	m.calls = append(m.calls, req.Prompt)
	if len(m.calls) == 1 {
		return llm.GenerateResult{Content: `{"symptoms":["眩晕"],"negated_symptoms":["头痛"],"medical_history":["高血压"],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`}, nil
	}
	return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0002321","confidence":"high","original_symptom":"眩晕","polarity":"present"},{"hpo_id":"HP:0002315","confidence":"high","original_symptom":"头痛","polarity":"present"}]}`}, nil
}

func (m *mockLLM) Stream(ctx context.Context, req llm.GenerateRequest) (<-chan llm.ModelEvent, error) {
	ch := make(chan llm.ModelEvent)
	close(ch)
	return ch, nil
}

func TestExtractor_FullPipelineAndNegationFilter(t *testing.T) {
	kDir := filepath.Join("..", "..", "tests", "fixtures", "hpo", "reference")
	idx, err := hpo.LoadDefaultIndex(kDir)
	if err != nil {
		t.Fatalf("failed to load default index: %v", err)
	}

	mock := &mockLLM{}
	extractor := hpo.NewExtractor(idx, mock)

	var stages []string
	res, err := extractor.Extract(context.Background(), "患者眩晕，无头痛，既往高血压", hpo.ExtractOptions{
		OnStage: func(st string, payload any) {
			stages = append(stages, st)
		},
	})
	if err != nil {
		t.Fatalf("extract failed: %v", err)
	}

	// Verify stage progression
	if len(stages) < 3 {
		t.Fatalf("expected multiple stage events, got %+v", stages)
	}

	// Verify matched terms: HP:0002321 Vertigo must be present
	foundVertigo := false
	for _, term := range res.Terms {
		if term.HPO == "HP:0002321" {
			foundVertigo = true
		}
		// Negation filter: Headache HP:0002315 must have been filtered out!
		if (term.HPO == "HP:0002315" || term.NameCN == "头痛") && term.Polarity != hpo.PolarityAbsent {
			t.Fatalf("CRITICAL: negated symptom Headache (HP:0002315) was not filtered out!")
		}
	}

	if !foundVertigo {
		t.Fatalf("expected HP:0002321 Vertigo in extraction results, got: %+v", res.Terms)
	}
}

func TestExtractor_RuleBasedFallback(t *testing.T) {
	kDir := filepath.Join("..", "..", "tests", "fixtures", "hpo", "reference")
	idx, err := hpo.LoadDefaultIndex(kDir)
	if err != nil {
		t.Fatalf("failed to load default index: %v", err)
	}

	extractor := hpo.NewExtractor(idx, nil) // no LLM provider

	res, err := extractor.Extract(context.Background(), "多囊性肾发育不良", hpo.ExtractOptions{AllowLocalFallback: true})
	if err != nil {
		t.Fatalf("fallback extraction failed: %v", err)
	}

	if len(res.Terms) == 0 {
		t.Fatalf("expected fallback extraction to find terms, got 0")
	}
	if res.Terms[0].HPO != "HP:0000003" {
		t.Fatalf("expected HP:0000003 for 多囊性肾发育不良, got %s", res.Terms[0].HPO)
	}
}

type scriptedLLM struct {
	fn func(call int, req llm.GenerateRequest) (llm.GenerateResult, error)
	n  int
}

func (s *scriptedLLM) Capabilities(context.Context) (llm.ModelCapabilities, error) {
	return llm.ModelCapabilities{StructuredOutput: true}, nil
}

func (s *scriptedLLM) Stream(context.Context, llm.GenerateRequest) (<-chan llm.ModelEvent, error) {
	ch := make(chan llm.ModelEvent)
	close(ch)
	return ch, nil
}

func (s *scriptedLLM) Generate(_ context.Context, req llm.GenerateRequest) (llm.GenerateResult, error) {
	s.n++
	return s.fn(s.n, req)
}

func TestExtractor_DropsUnanchoredTermWithoutFailingAnchoredTerms(t *testing.T) {
	idx := hpo.NewIndex(map[string]hpo.Term{
		"HP:0002321": {ID: "HP:0002321", Name: "Vertigo", NameCN: "眩晕"},
		"HP:0000369": {ID: "HP:0000369", Name: "Low-set ears", NameCN: "低位耳", Synonyms: []string{"低耳位"}},
	})
	provider := &scriptedLLM{fn: func(call int, _ llm.GenerateRequest) (llm.GenerateResult, error) {
		if call == 1 {
			return llm.GenerateResult{Content: `{"symptoms":["眩晕","低耳位"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`, FinishReason: "stop"}, nil
		}
		return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0002321","confidence":"high","original_symptom":" 眩晕，","polarity":"present"},{"hpo_id":"HP:0000369","confidence":"high","original_symptom":"耳位偏低","polarity":"present"}]}`, FinishReason: "stop"}, nil
	}}
	res, err := hpo.NewExtractor(idx, provider).Extract(context.Background(), "患者眩晕，低耳位", hpo.ExtractOptions{AllowLocalFallback: false})
	if err != nil {
		t.Fatalf("partial unanchored item should be dropped, not fail whole request: %v", err)
	}
	if len(res.Terms) != 1 || res.Terms[0].HPO != "HP:0002321" || res.Terms[0].OriginalSymptom != "眩晕" {
		t.Fatalf("unexpected terms: %+v", res.Terms)
	}
	if res.UnanchoredDropped != 1 {
		t.Fatalf("expected UnanchoredDropped=1, got %d", res.UnanchoredDropped)
	}
}

func TestExtractor_RepairsAllUnanchoredAndEnglishFallback(t *testing.T) {
	idx := hpo.NewIndex(map[string]hpo.Term{
		"HP:0002315": {ID: "HP:0002315", Name: "Headache", NameCN: "头痛"},
		"HP:0001250": {ID: "HP:0001250", Name: "Seizure", NameCN: "癫痫发作"},
	})
	t.Run("english_name_fallback_anchors", func(t *testing.T) {
		provider := &scriptedLLM{fn: func(call int, _ llm.GenerateRequest) (llm.GenerateResult, error) {
			if call == 1 {
				return llm.GenerateResult{Content: `{"symptoms":["seizure"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`, FinishReason: "stop"}, nil
			}
			return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0001250","confidence":"high","original_symptom":"seizures","polarity":"present"}]}`, FinishReason: "stop"}, nil
		}}
		res, err := hpo.NewExtractor(idx, provider).Extract(context.Background(), "Patient has recurrent seizure.", hpo.ExtractOptions{Locale: "en", AllowLocalFallback: false})
		if err != nil || len(res.Terms) != 1 || res.Terms[0].OriginalSymptom != "seizure" {
			t.Fatalf("expected English fallback anchor, got res=%+v err=%v", res, err)
		}
	})
	t.Run("all_unanchored_repaired_or_rejected", func(t *testing.T) {
		idx2 := hpo.NewIndex(map[string]hpo.Term{
			"HP:0001250": {ID: "HP:0001250", Name: "Seizure", NameCN: "癫痫发作"},
		})
		for _, fixOnRetry := range []bool{true, false} {
			provider := &scriptedLLM{fn: func(call int, req llm.GenerateRequest) (llm.GenerateResult, error) {
				switch call {
				case 1:
					return llm.GenerateResult{Content: `{"symptoms":["癫痫发作"],"negated_symptoms":[],"medical_history":[],"diagnosis":[],"family_history":[],"inferred_symptoms":[]}`, FinishReason: "stop"}, nil
				case 2:
					return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0001250","confidence":"high","original_symptom":"反复惊厥","polarity":"present"}]}`, FinishReason: "stop"}, nil
				default:
					if !strings.Contains(req.Prompt, "verbatim") {
						t.Errorf("expected verbatim repair hint in prompt")
					}
					if fixOnRetry {
						return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0001250","confidence":"high","original_symptom":"抽风","polarity":"present"}]}`, FinishReason: "stop"}, nil
					}
					return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0001250","confidence":"high","original_symptom":"反复惊厥","polarity":"present"}]}`, FinishReason: "stop"}, nil
				}
			}}
			res, err := hpo.NewExtractor(idx2, provider).Extract(context.Background(), "患儿偶发抽风", hpo.ExtractOptions{AllowLocalFallback: false})
			if fixOnRetry {
				if err != nil || len(res.Terms) != 1 || res.Terms[0].OriginalSymptom != "抽风" || res.Repairs != 1 || provider.n != 3 {
					t.Fatalf("expected repaired anchor, got res=%+v err=%v calls=%d", res, err, provider.n)
				}
			} else {
				var extErr *hpo.ExtractionError
				if !errors.Is(err, llm.ErrInvalidOutput) || !errors.As(err, &extErr) || extErr.Stage != "anchor" || extErr.Reason != "no_anchored_terms" || provider.n != 3 {
					t.Fatalf("expected anchor ExtractionError after 1 repair, got err=%v calls=%d", err, provider.n)
				}
			}
		}
	})
}

func TestExtractor_RepairsSchemaAndTokenLimit(t *testing.T) {
	idx := hpo.NewIndex(map[string]hpo.Term{
		"HP:0002315": {ID: "HP:0002315", Name: "Headache", NameCN: "头痛"},
	})
	provider := &scriptedLLM{fn: func(call int, req llm.GenerateRequest) (llm.GenerateResult, error) {
		switch call {
		case 1:
			if req.MaxTokens == nil || *req.MaxTokens != 4096 {
				t.Errorf("expected initial max tokens 4096, got %v", req.MaxTokens)
			}
			return llm.GenerateResult{FinishReason: "length"}, llm.ErrOutputLimit
		case 2:
			if req.MaxTokens == nil || *req.MaxTokens != 8192 {
				t.Errorf("expected retry max tokens 8192, got %v", req.MaxTokens)
			}
			return llm.GenerateResult{Content: "```json\n{\"symptoms\":[\"头痛\"],\"negated_symptoms\":[],\"medical_history\":[],\"diagnosis\":[],\"family_history\":[],\"inferred_symptoms\":[]}\n```", FinishReason: "stop"}, nil
		case 3:
			return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0002315","confidence":"高","original_symptom":"头痛","polarity":"present"}]}`, FinishReason: "stop"}, nil
		default:
			if !strings.Contains(req.Prompt, "$.terms[0].confidence: invalid enum") {
				t.Errorf("expected schema error path in repair prompt, got %s", req.Prompt)
			}
			return llm.GenerateResult{Content: `{"terms":[{"hpo_id":"HP:0002315","confidence":"high","original_symptom":"头痛","polarity":"present"}]}`, FinishReason: "stop"}, nil
		}
	}}
	res, err := hpo.NewExtractor(idx, provider).Extract(context.Background(), "患者头痛", hpo.ExtractOptions{AllowLocalFallback: false})
	if err != nil || len(res.Terms) != 1 || res.Repairs != 2 || provider.n != 4 {
		t.Fatalf("expected recovery after token-limit and schema repairs, got res=%+v err=%v calls=%d", res, err, provider.n)
	}
}
