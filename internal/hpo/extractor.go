package hpo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pzweuj/sepilens/internal/llm"
	"github.com/pzweuj/sepilens/internal/outputlocale"
)

const (
	hpoInitialMaxTokens = 4096
	hpoRetryMaxTokens   = 8192
)

var (
	ErrEmptyInput          = errors.New("clinical text input cannot be empty")
	ErrIndexNotSet         = errors.New("hpo index is not loaded")
	ErrProviderUnavailable = errors.New("HPO model provider unavailable")
)

// ExtractionError carries only privacy-safe failure diagnostics, never clinical text or model values.
type ExtractionError struct {
	Stage           string
	Reason          string
	FinishReason    string
	Repairs         int
	UnanchoredCount int
	Err             error
}

func (e *ExtractionError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("HPO %s (%s): %v", e.Stage, e.Reason, e.Err)
	}
	return fmt.Sprintf("HPO %s: %v", e.Stage, e.Err)
}

func (e *ExtractionError) Unwrap() error { return e.Err }

func safeFinishReason(raw string) string {
	switch raw {
	case "", "stop", "completed", "length", "incomplete", "tool_calls", "content_filter":
		return raw
	default:
		return "unknown"
	}
}

func safeValidationReason(err error) string {
	var detail *llm.SchemaValidationError
	if errors.As(err, &detail) {
		return detail.Error()
	}
	if errors.Is(err, llm.ErrOutputLimit) {
		return "output_token_limit"
	}
	return "structured_output_invalid"
}

type Extractor struct {
	index           *Index
	defaultProvider llm.Provider
}

func NewExtractor(index *Index, defaultProvider llm.Provider) *Extractor {
	return &Extractor{
		index:           index,
		defaultProvider: defaultProvider,
	}
}

type ExtractOptions struct {
	Locale             string
	AllowLocalFallback bool
	Provider           llm.Provider
	Model              string
	MaxCandidates      int
	OnStage            func(stage string, payload any)
}

// Preserve only safe failure categories. Provider errors may contain private
// data, and some providers validate the schema before returning from Generate.
func generateStructured(ctx context.Context, provider llm.Provider, stage string, req llm.GenerateRequest, allowRepair bool) (string, int, error) {
	basePrompt := req.Prompt
	maxTokens := hpoInitialMaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > maxTokens {
		maxTokens = *req.MaxTokens
	}
	req.MaxTokens = &maxTokens
	maxAttempts := 1
	if allowRepair {
		maxAttempts = 2
	}
	repairs := 0
	for attempt := 0; attempt < maxAttempts; attempt++ {
		result, err := provider.Generate(ctx, req)
		finish := safeFinishReason(result.FinishReason)
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.Is(err, llm.ErrRequestTimeout):
			return "", repairs, &ExtractionError{Stage: stage, Reason: "request_timed_out", FinishReason: finish, Repairs: repairs, Err: llm.ErrRequestTimeout}
		case errors.Is(err, llm.ErrOutputLimit):
			if attempt+1 < maxAttempts {
				repairs++
				retryTokens := hpoRetryMaxTokens
				req.MaxTokens = &retryTokens
				req.Prompt = basePrompt + "\nThe previous generation exceeded its output token limit. Return concise valid JSON matching the schema exactly; omit commentary and markdown fences."
				continue
			}
			return "", repairs, &ExtractionError{Stage: stage, Reason: "output_token_limit", FinishReason: finish, Repairs: repairs, Err: llm.ErrInvalidOutput}
		case errors.Is(err, llm.ErrInvalidOutput):
			reason := safeValidationReason(err)
			if attempt+1 < maxAttempts {
				repairs++
				req.Prompt = basePrompt + "\nThe previous JSON failed structural validation (" + reason + "). Return corrected JSON only, matching the schema exactly with all required fields, valid enum values, no extra properties, and no markdown fences."
				continue
			}
			return "", repairs, &ExtractionError{Stage: stage, Reason: reason, FinishReason: finish, Repairs: repairs, Err: llm.ErrInvalidOutput}
		case err != nil:
			return "", repairs, &ExtractionError{Stage: stage, Reason: "provider_request_failed", FinishReason: finish, Repairs: repairs, Err: ErrProviderUnavailable}
		}
		content := llm.UnwrapJSONFence(result.Content)
		if valErr := llm.ValidateJSON(content, req.JSONSchema); valErr != nil {
			reason := safeValidationReason(valErr)
			if attempt+1 < maxAttempts {
				repairs++
				req.Prompt = basePrompt + "\nThe previous JSON failed structural validation (" + reason + "). Return corrected JSON only, matching the schema exactly with all required fields, valid enum values, no extra properties, and no markdown fences."
				continue
			}
			return "", repairs, &ExtractionError{Stage: stage, Reason: reason, FinishReason: finish, Repairs: repairs, Err: llm.ErrInvalidOutput}
		}
		return content, repairs, nil
	}
	return "", repairs, &ExtractionError{Stage: stage, Reason: "structured_output_invalid", Repairs: repairs, Err: llm.ErrInvalidOutput}
}

func (e *Extractor) Extract(ctx context.Context, text string, opts ExtractOptions) (ExtractionResult, error) {
	if e.index == nil {
		return ExtractionResult{}, ErrIndexNotSet
	}
	trimmed := text // Preserve offsets into the caller's original Unicode text.
	if strings.TrimSpace(trimmed) == "" {
		return ExtractionResult{}, ErrEmptyInput
	}

	start := time.Now()
	provider := opts.Provider
	if provider == nil {
		provider = e.defaultProvider
	}
	maxCandidates := opts.MaxCandidates
	if maxCandidates <= 0 {
		maxCandidates = 50
	}

	// If no LLM provider is available, use rule-based fallback
	if provider == nil {
		if !opts.AllowLocalFallback {
			return ExtractionResult{}, errors.New("model provider unavailable; explicit local fallback required")
		}
		return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
	}

	// 1. Stage 1: LLM Preprocessing
	if opts.OnStage != nil {
		opts.OnStage("preprocessing", map[string]string{
			"message": "正在使用大语言模型提取症状与否定实体...",
		})
	}

	genReq := llm.GenerateRequest{
		Model:      opts.Model,
		System:     PreprocessSystemPrompt + outputlocale.Instruction(opts.Locale),
		Prompt:     trimmed,
		JSONSchema: preprocessSchema(),
	}

	prepJSON, prepRepairs, err := generateStructured(ctx, provider, "preprocess", genReq, true)
	prepResult := PreprocessResult{}
	if err == nil {
		prepResult, err = ParsePreprocessJSON(prepJSON)
		if err != nil {
			err = &ExtractionError{Stage: "preprocess", Reason: "parse_failed", Repairs: prepRepairs, Err: llm.ErrInvalidOutput}
		}
	}
	if err != nil {
		if !opts.AllowLocalFallback {
			return ExtractionResult{}, err
		}
		return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
	}
	prepResult.DurationMS = time.Since(start).Milliseconds()

	if opts.OnStage != nil {
		opts.OnStage("preprocess_done", prepResult)
	}

	// 2. Stage 2: Local Search & Synonym Expansion
	if opts.OnStage != nil {
		opts.OnStage("searching", map[string]string{
			"message": "正在本地知识库检索候选 HPO 术语与同义词...",
		})
	}

	keywords := ExtractQueryKeywords(prepResult)
	if len(keywords) == 0 {
		posWords, _ := parseRuleBasedClauses(trimmed)
		keywords = posWords
	}

	candidates := e.index.SearchCandidates(keywords, maxCandidates)
	if opts.OnStage != nil {
		opts.OnStage("candidates_found", map[string]int{
			"count": len(candidates),
		})
	}

	if len(candidates) == 0 {
		return ExtractionResult{
			ExecutionMode:  "model",
			Terms:          []ExtractionItem{},
			Preprocess:     prepResult,
			CandidateCount: 0,
			DurationMS:     time.Since(start).Milliseconds(),
			Repairs:        prepRepairs,
		}, nil
	}

	// 3. Stage 3: LLM Candidate Matching
	if opts.OnStage != nil {
		opts.OnStage("matching", map[string]string{
			"message": "正在候选术语集中精确匹配最佳 HPO 术语...",
		})
	}

	candidateTable := FormatCandidateTable(candidates)
	matchSystem := BuildMatchSystemPrompt(candidateTable) + outputlocale.Instruction(opts.Locale)
	matchPrompt := fmt.Sprintf("# 原始病历文本\n%s\n\n# 候选检索词（包含否定及家族史等，须核对原文）\n%s", trimmed, strings.Join(keywords, "、"))

	matchReq := llm.GenerateRequest{
		Model:      opts.Model,
		System:     matchSystem,
		Prompt:     matchPrompt,
		JSONSchema: matchSchema(candidates),
	}

	matchJSON, matchRepairs, err := generateStructured(ctx, provider, "match", matchReq, true)
	totalRepairs := prepRepairs + matchRepairs
	var items []ExtractionItem
	if err == nil {
		items, err = ParseMatchResponse(matchJSON, e.index)
		if err != nil {
			err = &ExtractionError{Stage: "match", Reason: "parse_failed", Repairs: totalRepairs, Err: llm.ErrInvalidOutput}
		}
	}
	if err != nil || len(items) == 0 {
		if !opts.AllowLocalFallback {
			if err != nil {
				return ExtractionResult{}, err
			}
			return ExtractionResult{
				ExecutionMode:  "model",
				Terms:          []ExtractionItem{},
				Preprocess:     prepResult,
				CandidateCount: len(candidates),
				DurationMS:     time.Since(start).Milliseconds(),
				Repairs:        totalRepairs,
			}, nil
		}
		return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
	}

	filtered, unanchored := filterAndAnchorMatches(items, trimmed, prepResult, candidates)
	if len(filtered) == 0 && unanchored > 0 {
		// If every returned term lacked verbatim support, allow one bounded repair
		// when Stage 3 has not already spent its repair budget.
		if matchRepairs == 0 {
			retryReq := matchReq
			retryReq.Prompt = matchPrompt + "\nEvery returned term had an original_symptom that does not appear verbatim in the original clinical text. Return corrected JSON matching the schema where each original_symptom is an exact contiguous verbatim substring of the original text, or {\"terms\":[]} if no candidate is supported."
			retryJSON, _, retryErr := generateStructured(ctx, provider, "match", retryReq, false)
			totalRepairs++
			if retryErr != nil {
				if !opts.AllowLocalFallback {
					return ExtractionResult{}, retryErr
				}
				return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
			}
			retryItems, parseErr := ParseMatchResponse(retryJSON, e.index)
			if parseErr != nil {
				if !opts.AllowLocalFallback {
					return ExtractionResult{}, &ExtractionError{Stage: "match", Reason: "parse_failed", Repairs: totalRepairs, Err: llm.ErrInvalidOutput}
				}
				return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
			}
			items = retryItems
			filtered, unanchored = filterAndAnchorMatches(items, trimmed, prepResult, candidates)
		}
		if len(items) > 0 && len(filtered) == 0 && unanchored > 0 {
			if opts.AllowLocalFallback {
				return e.ruleBasedExtract(trimmed, maxCandidates, start, opts.OnStage)
			}
			return ExtractionResult{}, &ExtractionError{
				Stage:           "anchor",
				Reason:          "no_anchored_terms",
				Repairs:         totalRepairs,
				UnanchoredCount: unanchored,
				Err:             llm.ErrInvalidOutput,
			}
		}
	}

	if opts.OnStage != nil {
		opts.OnStage("completed", map[string]int{
			"matched_count": len(filtered),
		})
	}

	return ExtractionResult{
		ExecutionMode:     "model",
		Terms:             filtered,
		Preprocess:        prepResult,
		CandidateCount:    len(candidates),
		DurationMS:        time.Since(start).Milliseconds(),
		Repairs:           totalRepairs,
		UnanchoredDropped: unanchored,
	}, nil
}

func filterAndAnchorMatches(items []ExtractionItem, trimmed string, prepResult PreprocessResult, candidates []CandidateTerm) ([]ExtractionItem, int) {
	negatedSet := make(map[string]bool)
	for _, neg := range prepResult.NegatedSymptoms {
		negatedSet[strings.ToLower(strings.TrimSpace(neg))] = true
	}

	candidateSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		candidateSet[c.Term.ID] = true
	}

	var filtered []ExtractionItem
	unanchored := 0
	for _, it := range items {
		if !candidateSet[it.HPO] {
			continue
		}
		itName := strings.ToLower(it.Name)
		itCn := strings.ToLower(it.NameCN)
		origSym := strings.ToLower(strings.TrimSpace(it.OriginalSymptom))
		if negatedSet[itName] || negatedSet[itCn] || (origSym != "" && negatedSet[origSym]) {
			it.Polarity = PolarityAbsent
		}
		if strings.TrimSpace(it.OriginalSymptom) == "" {
			if it.NameCN != "" && strings.Contains(trimmed, it.NameCN) {
				it.OriginalSymptom = it.NameCN
			} else if itName != "" && literalIndex(trimmed, it.Name) >= 0 {
				it.OriginalSymptom = it.Name
			} else {
				unanchored++
				continue
			}
		}
		for _, x := range prepResult.FamilyHistory {
			if strings.Contains(x, it.OriginalSymptom) {
				it.Polarity = PolarityFamilyHistory
			}
		}
		for _, x := range prepResult.InferredSymptoms {
			if strings.Contains(x, it.OriginalSymptom) {
				it.Polarity = PolarityInferred
			}
		}
		if !anchor(&it, trimmed, "model") {
			unanchored++
			continue
		}
		filtered = append(filtered, it)
	}
	return filtered, unanchored
}

var reNegPatterns = regexp.MustCompile(`(?:非|无|未见|未出现|否认|不伴|未查见)([\p{Han}A-Za-z0-9]{2,12})`)

func parseRuleBasedClauses(text string) (posWords []string, negWords []string) {
	// 1. Scan for all negated entities
	for _, match := range reNegPatterns.FindAllStringSubmatch(text, -1) {
		if len(match) > 1 {
			negCore := strings.TrimSpace(match[1])
			// Trim suffix like "型" if from "非ST段抬高型"
			negCore = strings.TrimSuffix(negCore, "型")
			if len([]rune(negCore)) >= 2 {
				negWords = append(negWords, negCore)
			}
		}
	}

	// 2. Scan clauses for positive entities
	clauses := rePunct.Split(text, -1)
	negPrefixes := []string{"无", "未见", "否认", "未出现", "不伴", "排除", "未查见"}

	for _, c := range clauses {
		c = strings.TrimSpace(c)
		if len([]rune(c)) < 2 {
			continue
		}

		isPureNeg := false
		for _, pref := range negPrefixes {
			if strings.HasPrefix(c, pref) {
				isPureNeg = true
				break
			}
		}
		if isPureNeg {
			continue
		}

		// Handle embedded negations like 非ST段抬高型心肌梗死 -> 心肌梗死
		if strings.Contains(c, "非") {
			parts := strings.Split(c, "非")
			if len(parts) > 1 {
				after := parts[1]
				// if contains "型心肌梗死", split "型"
				if idx := strings.Index(after, "型"); idx != -1 && idx+len("型") < len(after) {
					posWords = append(posWords, after[idx+len("型"):])
				}
			}
		}

		posWords = append(posWords, c)
	}
	return deduplicateStrings(posWords), deduplicateStrings(negWords)
}

func (e *Extractor) ruleBasedExtract(text string, maxCandidates int, start time.Time, onStage func(string, any)) (ExtractionResult, error) {
	if onStage != nil {
		onStage("searching", map[string]string{"message": "正在执行纯本地索引规则抽取..."})
	}

	posWords, negWords := parseRuleBasedClauses(text)
	prep := PreprocessResult{
		Symptoms:        posWords,
		NegatedSymptoms: negWords,
		DurationMS:      time.Since(start).Milliseconds(),
	}

	candidates := e.index.LiteralCandidates(text, maxCandidates)
	res, err := e.heuristicMatchCandidates(candidates, prep, start)
	var anchored []ExtractionItem
	for _, it := range res.Terms {
		if anchor(&it, text, "local") {
			anchored = append(anchored, it)
		}
	}
	res.Terms = anchored
	res.ExecutionMode = "local_fallback"
	res.Degraded = true
	return res, err
}

func (e *Extractor) heuristicMatchCandidates(candidates []CandidateTerm, prep PreprocessResult, start time.Time) (ExtractionResult, error) {
	negatedSet := make(map[string]bool)
	for _, neg := range prep.NegatedSymptoms {
		neg = strings.ToLower(strings.TrimSpace(neg))
		if neg != "" {
			negatedSet[neg] = true
			if strings.Contains(neg, "型") {
				parts := strings.Split(neg, "型")
				if len([]rune(parts[0])) >= 2 {
					negatedSet[parts[0]] = true
				}
			}
		}
	}

	var items []ExtractionItem
	for _, c := range candidates {

		itName := strings.ToLower(c.Term.Name)
		itCn := strings.ToLower(c.Term.NameCN)

		isNegated := false
		if negatedSet[itName] || negatedSet[itCn] {
			isNegated = true
		}
		if !isNegated {
			for neg := range negatedSet {
				if itCn != "" && strings.Contains(neg, itCn) {
					isNegated = true
					break
				}
				if itName != "" && strings.Contains(neg, itName) {
					isNegated = true
					break
				}
			}
		}

		// Check if any matched word is in negatedSet
		if !isNegated {
			for _, mw := range c.MatchedWords {
				mwLower := strings.ToLower(mw)
				if negatedSet[mwLower] {
					isNegated = true
					break
				}
				for neg := range negatedSet {
					if mwLower != "" && strings.Contains(neg, mwLower) {
						isNegated = true
						break
					}
				}
				if isNegated {
					break
				}
			}
		}

		polarity := PolarityPresent
		if isNegated {
			polarity = PolarityAbsent
		}

		conf := ConfidenceMedium
		if c.Score >= 20.0 {
			conf = ConfidenceHigh
		} else if c.Score < 2.0 {
			conf = ConfidenceLow
		}

		matchedWord := ""
		if len(c.MatchedWords) > 0 {
			matchedWord = c.MatchedWords[0]
		}

		items = append(items, ExtractionItem{
			HPO:             c.Term.ID,
			Name:            c.Term.Name,
			NameCN:          c.Term.NameCN,
			Definition:      c.Term.Definition,
			DefinitionCN:    c.Term.DefinitionCN,
			Confidence:      conf,
			Remark:          fmt.Sprintf("【%s】→ 本地索引召回匹配", matchedWord),
			OriginalSymptom: matchedWord,
			Polarity:        polarity,
			ReviewRequired:  true,
		})
	}

	return ExtractionResult{
		Terms:          items,
		Preprocess:     prep,
		CandidateCount: len(candidates),
		DurationMS:     time.Since(start).Milliseconds(),
	}, nil
}

func trimAnchorSymptom(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("，。；;、：:,.!?！？()（）[]【】<>《》\"'“”‘’", r)
	})
}

func anchor(it *ExtractionItem, text, source string) bool {
	symptom := it.OriginalSymptom
	pos := literalIndex(text, symptom)
	if symptom == "" || pos < 0 {
		if trimmed := trimAnchorSymptom(it.OriginalSymptom); trimmed != "" && trimmed != symptom {
			symptom = trimmed
			pos = literalIndex(text, symptom)
		}
	}
	if symptom == "" || pos < 0 {
		symptom = it.NameCN
		pos = literalIndex(text, symptom)
	}
	if symptom == "" || pos < 0 {
		symptom = it.Name
		pos = literalIndex(text, symptom)
	}
	if symptom == "" || pos < 0 {
		return false
	}
	it.OriginalSymptom = text[pos : pos+len(symptom)]
	it.SpanStart = utf8.RuneCountInString(text[:pos])
	it.SpanEnd = it.SpanStart + utf8.RuneCountInString(symptom)
	it.Source = source
	start := strings.LastIndexAny(text[:pos], "，。；;\n")
	if start < 0 {
		start = 0
	} else {
		_, width := utf8.DecodeRuneInString(text[start:])
		start += width
	}
	context := text[start:pos]
	for _, p := range []string{"家族", "父亲", "母亲", "姐姐", "哥哥"} {
		if strings.Contains(context, p) {
			it.Polarity = PolarityFamilyHistory
			return true
		}
	}
	for _, p := range []string{"疑似", "可能", "待排"} {
		if strings.Contains(context, p) {
			it.Polarity = PolarityUncertain
			return true
		}
	}
	for _, p := range []string{"无", "否认", "不伴", "未见"} {
		if strings.Contains(context, p) {
			it.Polarity = PolarityAbsent
			return true
		}
	}
	return true
}

// ASCII folding preserves byte offsets in the original clinical text.
func literalIndex(text, symptom string) int {
	fold := func(s string) string {
		b := []byte(s)
		for i, v := range b {
			if v >= 'A' && v <= 'Z' {
				b[i] = v + ('a' - 'A')
			}
		}
		return string(b)
	}
	return strings.Index(fold(text), fold(symptom))
}
