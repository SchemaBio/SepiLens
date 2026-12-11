package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pzweuj/sepilens/internal/hpo"
	"github.com/pzweuj/sepilens/internal/llm"
	"github.com/pzweuj/sepilens/internal/llm/responses"
	"github.com/pzweuj/sepilens/internal/outputlocale"
)

type HPOExtractOptions struct {
	Locale             string `json:"locale,omitempty"`
	ProviderProfileID  string `json:"provider_profile_id"`
	MaxCandidates      int    `json:"max_candidates,omitempty"`
	AllowLocalFallback bool   `json:"allow_local_fallback,omitempty"`
}
type HPOExtractRequest struct {
	Text    string            `json:"text"`
	Options HPOExtractOptions `json:"options"`
}

// Text is processed synchronously and never persisted in jobs, snapshots or logs.
func (s *Server) handleHPOExtract(w http.ResponseWriter, r *http.Request) {
	if !requireRole(w, r, "admin", "submitter") {
		return
	}
	var req HPOExtractRequest
	if !decode(w, r, &req) {
		return
	}
	if !outputlocale.Valid(req.Options.Locale) || strings.TrimSpace(req.Text) == "" || utf8.RuneCountInString(req.Text) > 10000 || req.Options.MaxCandidates < 0 || req.Options.MaxCandidates > 100 || req.Options.AllowLocalFallback {
		WriteError(w, r, 422, ErrCodeBadRequest, "text must contain 1–10000 characters; AI-only extraction, at most 100 candidates", false)
		return
	}
	if s.cfg.AIMode != "enabled" {
		WriteError(w, r, 409, ErrCodeProviderUnavailable, "AI extraction is disabled", false)
		return
	}
	if s.hpoExtractor == nil {
		WriteError(w, r, 503, ErrCodeKnowledgeNotLoaded, "HPO terminology unavailable", false)
		return
	}
	if s.profiles == nil || req.Options.ProviderProfileID == "" {
		WriteError(w, r, 422, ErrCodeProviderUnavailable, "provider profile required", false)
		return
	}
	profile, err := s.profiles.Get(r.Context(), GetTenantID(r.Context()), req.Options.ProviderProfileID, 0)
	if err != nil {
		WriteError(w, r, 422, ErrCodeProviderUnavailable, "provider profile unavailable", false)
		return
	}
	provider, err := responses.NewClient(profile.Config)
	if err != nil {
		WriteError(w, r, 422, ErrCodeProviderUnavailable, "provider configuration invalid", false)
		return
	}
	// Two sequential model calls can each take 120s. Leave time for local
	// matching while remaining below the Octopus client's 330s deadline.
	ctx, cancel := context.WithTimeout(r.Context(), 270*time.Second)
	defer cancel()
	result, err := s.hpoExtractor.Extract(ctx, req.Text, hpo.ExtractOptions{Locale: req.Options.Locale, Provider: provider, Model: profile.Config.Model, MaxCandidates: req.Options.MaxCandidates, AllowLocalFallback: false})
	if err != nil {
		status, errCode, errMsg := 503, ErrCodeAIProviderUnavailable, "HPO model request failed"
		switch {
		case errors.Is(err, llm.ErrRequestTimeout):
			status, errCode, errMsg = 504, ErrCodeAIProviderTimeout, "HPO model request timed out"
		case errors.Is(err, llm.ErrInvalidOutput):
			status, errCode, errMsg = 503, ErrCodeAIOutputInvalid, "HPO model output failed validation"
		}
		if s.logger != nil {
			attrs := []any{
				"request_id", GetRequestID(r.Context()),
				"idempotency_key", safeIdempotencyKey(r.Header.Get("Idempotency-Key")),
				"tenant_id", GetTenantID(r.Context()),
				"protocol", string(profile.Config.Protocol),
				"model", profile.Config.Model,
				"error_code", string(errCode),
			}
			var extErr *hpo.ExtractionError
			if errors.As(err, &extErr) {
				attrs = append(attrs,
					"stage", extErr.Stage,
					"reason", extErr.Reason,
					"finish_reason", extErr.FinishReason,
					"repairs", extErr.Repairs,
					"unanchored_count", extErr.UnanchoredCount,
				)
			}
			s.logger.Warn("hpo extraction failed", attrs...)
		}
		WriteError(w, r, status, errCode, errMsg, true)
		return
	}
	if result.ExecutionMode != "model" || result.Degraded {
		if s.logger != nil {
			s.logger.Warn("hpo extraction degraded",
				"request_id", GetRequestID(r.Context()),
				"idempotency_key", safeIdempotencyKey(r.Header.Get("Idempotency-Key")),
				"tenant_id", GetTenantID(r.Context()),
				"execution_mode", result.ExecutionMode,
				"degraded", result.Degraded,
			)
		}
		WriteError(w, r, 503, ErrCodeAIOutputInvalid, "AI HPO result unavailable", false)
		return
	}
	if s.logger != nil && (result.Repairs > 0 || result.UnanchoredDropped > 0) {
		s.logger.Info("hpo extraction completed with recovery",
			"request_id", GetRequestID(r.Context()),
			"idempotency_key", safeIdempotencyKey(r.Header.Get("Idempotency-Key")),
			"tenant_id", GetTenantID(r.Context()),
			"repairs", result.Repairs,
			"unanchored_dropped", result.UnanchoredDropped,
			"matched_count", len(result.Terms),
		)
	}
	writeJSON(w, 200, result)
}

func safeIdempotencyKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 128 {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':') {
			return ""
		}
	}
	return raw
}
