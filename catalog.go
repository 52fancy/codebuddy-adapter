package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultModel = "hy4.1-flash"

type catalogModel struct {
	ID         string
	Name       string
	Credits    string
	Promotions []catalogPromotion
}

type catalogPromotion struct {
	ID         string                   `json:"id"`
	Label      string                   `json:"label,omitempty"`
	Discount   string                   `json:"discount,omitempty"`
	Factor     *float64                 `json:"factor,omitempty"`
	Note       string                   `json:"note,omitempty"`
	ValidFrom  string                   `json:"valid_from,omitempty"`
	ValidUntil string                   `json:"valid_until,omitempty"`
	Daily      []catalogPromotionWindow `json:"daily,omitempty"`
	Timezone   string                   `json:"timezone,omitempty"`
}

type catalogPromotionWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type modelListEntry struct {
	ID          string             `json:"id"`
	Type        string             `json:"type"`
	DisplayName string             `json:"display_name"`
	CreatedAt   string             `json:"created_at"`
	Credits     string             `json:"credits,omitempty"`
	Promotions  []catalogPromotion `json:"promotions,omitempty"`
}

type modelListResponse struct {
	Data    []modelListEntry `json:"data"`
	HasMore bool             `json:"has_more"`
	FirstID string           `json:"first_id"`
	LastID  string           `json:"last_id"`
}

// upstreamConfigResponse is the model catalog returned by GET /v3/config.
type upstreamConfigResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		Models          []upstreamCatalogModel `json:"models"`
		AvailableModels []string               `json:"availableModels"`
		Agents          []upstreamCatalogAgent `json:"agents"`
		Agent           json.RawMessage        `json:"agent"`
		Promotions      []upstreamCatalogPromo `json:"modelPromotions"`
	} `json:"data"`
}

type upstreamCatalogModel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Credits  string `json:"credits"`
	Disabled bool   `json:"disabled"`
}

type upstreamCatalogAgent struct {
	Name   string   `json:"name"`
	Models []string `json:"models"`
}

type upstreamCatalogPromo struct {
	ID       string   `json:"id"`
	Enabled  bool     `json:"enabled"`
	ModelIDs []string `json:"modelIds"`
	Discount *struct {
		DiscountedCredits string   `json:"discountedCredits"`
		Factor            *float64 `json:"factor"`
	} `json:"discount"`
	Badge *struct {
		Label string `json:"label"`
	} `json:"badge"`
	Hover *struct {
		TextZh string `json:"textZh"`
		TextEn string `json:"textEn"`
	} `json:"hover"`
	Schedule *upstreamCatalogSchedule `json:"schedule"`
}

type upstreamCatalogSchedule struct {
	ValidFrom  string `json:"validFrom"`
	ValidUntil string `json:"validUntil"`
	Timezone   string `json:"timezone"`
	Daily      []struct {
		Start string `json:"start"`
		End   string `json:"end"`
	} `json:"daily"`
}

// handleModels returns the models available to the current account.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	auth, ok := s.requireUpstreamAuth(w, r)
	if !ok {
		return
	}
	models, err := s.fetchUpstreamModels(r.Context(), auth)
	if err != nil {
		writeAnthropicError(w, http.StatusBadGateway, "api_error", "CodeBuddy model catalog request failed: "+err.Error())
		return
	}
	entries := make([]modelListEntry, 0, len(models))
	for _, model := range models {
		entries = append(entries, modelListEntry{
			ID:          model.ID,
			Type:        "model",
			DisplayName: catalogModelDisplayName(model),
			CreatedAt:   "2026-01-01T00:00:00Z",
			Credits:     model.Credits,
			Promotions:  model.Promotions,
		})
	}
	writeJSON(w, http.StatusOK, modelListResponse{
		Data:    entries,
		HasMore: false,
		FirstID: models[0].ID,
		LastID:  models[len(models)-1].ID,
	})
}

func resolveUpstreamModel(requestedModel string, cfg Config) string {
	if strings.EqualFold(cfg.Model, "Null") {
		if requestedModel != "" {
			return requestedModel
		}
		return defaultModel
	}
	if cfg.Model != "" {
		return cfg.Model
	}
	return defaultModel
}

// resolveDefaultModel picks the currently free model from the upstream catalog.
// When several models are free, the one whose free promotion started latest
// wins; ties keep the upstream catalog order.
func (s *Server) resolveDefaultModel(ctx context.Context) (string, error) {
	auth := s.resolveUpstreamAuth(ctx, nil)
	if auth.token == "" {
		return "", errors.New("no CodeBuddy credentials")
	}
	models, err := s.fetchUpstreamModels(ctx, auth)
	if err != nil {
		return "", err
	}
	selectedID := ""
	var latestStart time.Time
	for _, model := range models {
		start, free := freeModelStart(model)
		if !free {
			continue
		}
		if selectedID == "" || start.After(latestStart) {
			selectedID = model.ID
			latestStart = start
		}
	}
	if selectedID == "" {
		return "", errors.New("no free model found in upstream catalog")
	}
	return selectedID, nil
}

// freeModelStart reports whether the model is currently free and, if it has a
// dated free promotion, the latest start time among those promotions.
func freeModelStart(model catalogModel) (time.Time, bool) {
	free := model.Credits != "" && isZeroCredits(model.Credits)
	var latestStart time.Time
	for _, promo := range model.Promotions {
		if !((promo.Factor != nil && *promo.Factor == 0) || isZeroCredits(promo.Discount)) {
			continue
		}
		free = true
		if promo.ValidFrom != "" {
			if start, err := time.Parse(time.RFC3339, promo.ValidFrom); err == nil && start.After(latestStart) {
				latestStart = start
			}
		}
	}
	return latestStart, free
}

func isZeroCredits(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.TrimSuffix(normalized, "credits")
	normalized = strings.ReplaceAll(normalized, "x", "")
	normalized = strings.TrimSpace(normalized)
	if normalized == "" {
		return false
	}
	credits, err := strconv.ParseFloat(normalized, 64)
	return err == nil && credits == 0
}

// upstreamConfigURL derives the model catalog endpoint from -base-url, turning
// its trailing /v2 into /v3/config (e.g. https://copilot.tencent.com/v3/config).
func upstreamConfigURL(baseURL string) string {
	parsed, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || parsed.Host == "" {
		return strings.TrimRight(baseURL, "/") + "/v3/config"
	}
	path := strings.TrimRight(parsed.Path, "/")
	if strings.HasSuffix(path, "/v2") {
		parsed.Path = strings.TrimSuffix(path, "/v2") + "/v3/config"
	} else {
		parsed.Path = path + "/v3/config"
	}
	return parsed.String()
}

// fetchUpstreamModels asks CodeBuddy's model catalog for the models available
// to the current account.
func (s *Server) fetchUpstreamModels(ctx context.Context, auth upstreamAuth) ([]catalogModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, upstreamConfigURL(s.cfg.UpstreamBaseURL), nil)
	if err != nil {
		return nil, err
	}
	headers := req.Header
	headers.Set("Authorization", "Bearer "+auth.token)
	headers.Set("Accept", "application/json, text/plain, */*")
	headers.Set("User-Agent", "VSCode/1.119.0 CodeBuddy/4.9.29177644")
	headers.Set("X-IDE-Type", "VSCode")
	headers.Set("X-IDE-Name", "VSCode")
	headers.Set("X-IDE-Version", "1.119.0")
	headers.Set("X-Product", "SaaS")
	headers.Set("X-Product-Version", "4.9.29177644")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-Env-ID", "production")
	headers.Set("X-Agent-Intent", "craft")
	headers.Set("X-Request-Trace-Id", randomUUID())
	s.setUpstreamIdentityHeaders(headers, auth)
	response, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream returned %s: %s", response.Status, readUpstreamError(response.Body))
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	models, err := parseUpstreamModels(body)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("upstream returned no models")
	}
	return models, nil
}

func parseUpstreamModels(body []byte) ([]catalogModel, error) {
	var payload upstreamConfigResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode model catalog: %w", err)
	}
	if payload.Code != 0 {
		return nil, fmt.Errorf("model catalog code %d: %s", payload.Code, payload.Msg)
	}
	agents := payload.Data.Agents
	if len(agents) == 0 && len(payload.Data.Agent) > 0 {
		var nested struct {
			Agents []upstreamCatalogAgent `json:"agents"`
		}
		if json.Unmarshal(payload.Data.Agent, &nested) == nil {
			agents = nested.Agents
		}
	}
	allowed := visibleModelIDs(agents)
	allowedSet := makeStringSet(allowed)
	availableSet := makeStringSet(payload.Data.AvailableModels)
	promotions := promotionsByModel(payload.Data.Promotions)

	var models []catalogModel
	seen := make(map[string]bool)
	add := func(id, name, credits string) {
		if id == "" || seen[id] {
			return
		}
		if len(allowedSet) > 0 && !allowedSet[id] {
			return
		}
		seen[id] = true
		models = append(models, catalogModel{
			ID:         id,
			Name:       name,
			Credits:    credits,
			Promotions: promotions[id],
		})
	}
	switch {
	case len(payload.Data.Models) > 0:
		for _, model := range payload.Data.Models {
			if model.Disabled || (len(availableSet) > 0 && !availableSet[model.ID]) {
				continue
			}
			add(model.ID, model.Name, model.Credits)
		}
	case len(allowed) > 0:
		for _, id := range allowed {
			add(id, "", "")
		}
	default:
		for _, id := range payload.Data.AvailableModels {
			add(id, "", "")
		}
	}
	return models, nil
}

func promotionsByModel(promos []upstreamCatalogPromo) map[string][]catalogPromotion {
	now := time.Now()
	result := make(map[string][]catalogPromotion)
	for _, promo := range promos {
		if !promo.Enabled || promo.Discount == nil || !promotionInDateRange(promo.Schedule, now) {
			continue
		}
		converted := catalogPromotion{
			ID:       promo.ID,
			Discount: promo.Discount.DiscountedCredits,
			Factor:   promo.Discount.Factor,
		}
		if promo.Badge != nil {
			converted.Label = promo.Badge.Label
		}
		if promo.Hover != nil {
			converted.Note = promo.Hover.TextZh
			if converted.Note == "" {
				converted.Note = promo.Hover.TextEn
			}
		}
		if promo.Schedule != nil {
			converted.ValidFrom = promo.Schedule.ValidFrom
			converted.ValidUntil = promo.Schedule.ValidUntil
			converted.Timezone = promo.Schedule.Timezone
			for _, daily := range promo.Schedule.Daily {
				converted.Daily = append(converted.Daily, catalogPromotionWindow{
					Start: daily.Start,
					End:   daily.End,
				})
			}
		}
		for _, modelID := range promo.ModelIDs {
			result[modelID] = append(result[modelID], converted)
		}
	}
	return result
}

func promotionInDateRange(schedule *upstreamCatalogSchedule, now time.Time) bool {
	if schedule == nil {
		return true
	}
	if schedule.ValidFrom != "" {
		if validFrom, err := time.Parse(time.RFC3339, schedule.ValidFrom); err == nil && now.Before(validFrom) {
			return false
		}
	}
	if schedule.ValidUntil != "" {
		if validUntil, err := time.Parse(time.RFC3339, schedule.ValidUntil); err == nil && !now.Before(validUntil) {
			return false
		}
	}
	return true
}

func catalogModelDisplayName(model catalogModel) string {
	name := model.Name
	if name == "" {
		name = model.ID
	}
	var price []string
	if model.Credits != "" {
		price = append(price, model.Credits)
	}
	for _, promo := range model.Promotions {
		part := promo.Label
		if promo.Discount != "" {
			if part != "" {
				part += " " + promo.Discount
			} else {
				part = promo.Discount
			}
		}
		if part != "" {
			price = append(price, part)
		}
	}
	if len(price) == 0 {
		return name
	}
	return fmt.Sprintf("%s (%s)", name, strings.Join(price, ", "))
}

// visibleModelIDs picks the model ID list of the agent this adapter imitates.
func visibleModelIDs(agents []upstreamCatalogAgent) []string {
	for _, preferred := range []string{"craft", "cli"} {
		for _, agent := range agents {
			if strings.EqualFold(agent.Name, preferred) && len(agent.Models) > 0 {
				return agent.Models
			}
		}
	}
	for _, agent := range agents {
		if len(agent.Models) > 0 {
			return agent.Models
		}
	}
	return nil
}

func makeStringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = true
		}
	}
	return set
}
