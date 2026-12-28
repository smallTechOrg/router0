package handlers

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zer0-router/zer0/internal/analytics"
	"github.com/zer0-router/zer0/internal/auth"
)

// AnalyticsHandler serves the dashboard's Analytics page (any org member).
type AnalyticsHandler struct {
	db  *pgxpool.Pool
	now func() time.Time
}

func NewAnalyticsHandler(db *pgxpool.Pool) *AnalyticsHandler {
	return &AnalyticsHandler{db: db, now: func() time.Time { return time.Now().UTC() }}
}

const maxAnalyticsSpan = 92 * 24 * time.Hour

// analyticsWindow reads range (24h | 7d | 30d, default 7d) or a custom
// from/to (RFC 3339 or YYYY-MM-DD; a date-only `to` includes that day).
func analyticsWindow(r *http.Request, now time.Time) (from, to time.Time, label string, err error) {
	q := r.URL.Query()
	parse := func(name, v string) (time.Time, bool, error) {
		if t, e := time.Parse("2006-01-02", v); e == nil {
			return t, true, nil
		}
		if t, e := time.Parse(time.RFC3339, v); e == nil {
			return t.UTC(), false, nil
		}
		return time.Time{}, false, errors.New(name + " must be RFC 3339 or YYYY-MM-DD")
	}
	if v := q.Get("from"); v != "" {
		f, _, e := parse("from", v)
		if e != nil {
			return from, to, "", e
		}
		t := now
		if v := q.Get("to"); v != "" {
			tt, dateOnly, e := parse("to", v)
			if e != nil {
				return from, to, "", e
			}
			if dateOnly {
				tt = tt.AddDate(0, 0, 1)
			}
			if tt.Before(t) {
				t = tt
			}
		}
		if !f.Before(t) {
			return from, to, "", errors.New("from must be before to and in the past")
		}
		if t.Sub(f) > maxAnalyticsSpan {
			return from, to, "", errors.New("range too long: at most 92 days")
		}
		return f, t, "custom", nil
	}
	switch v := q.Get("range"); v {
	case "24h":
		return now.Add(-24 * time.Hour), now, v, nil
	case "", "7d":
		return now.AddDate(0, 0, -7), now, "7d", nil
	case "30d":
		return now.AddDate(0, 0, -30), now, v, nil
	}
	return from, to, "", errors.New("range must be 24h, 7d or 30d (or use from/to)")
}

func bucketFor(span time.Duration) string {
	if span <= 48*time.Hour {
		return "hour"
	}
	return "day"
}

func (h *AnalyticsHandler) filter(w http.ResponseWriter, r *http.Request) (analytics.Filter, string, bool) {
	orgID := auth.OrgIDFromCtx(r.Context())
	if orgID == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_token", "Missing organization context")
		return analytics.Filter{}, "", false
	}
	from, to, label, err := analyticsWindow(r, h.now())
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", err.Error())
		return analytics.Filter{}, "", false
	}
	q := r.URL.Query()
	f := analytics.Filter{OrgID: orgID, From: from, To: to, TokenID: q.Get("token_id"),
		Model: q.Get("model"), Provider: q.Get("provider"), Alias: q.Get("alias"), Kind: q.Get("kind")}
	if f.Kind != "" && f.Kind != "chat" && f.Kind != "embedding" && f.Kind != "search" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", "kind must be chat, embedding or search")
		return analytics.Filter{}, "", false
	}
	if f.TokenID != "" && !isUUID(f.TokenID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", "token_id must be a UUID")
		return analytics.Filter{}, "", false
	}
	for _, v := range []string{f.Model, f.Provider, f.Alias} {
		if len(v) > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", "filters are at most 200 characters")
			return analytics.Filter{}, "", false
		}
	}
	return f, label, true
}

func filterEcho(f analytics.Filter) map[string]string {
	m := map[string]string{}
	for k, v := range map[string]string{"token_id": f.TokenID, "model": f.Model, "provider": f.Provider, "alias": f.Alias, "kind": f.Kind} {
		if v != "" {
			m[k] = v
		}
	}
	return m
}

// Overview handles GET /api/analytics: spend and tokens over time, month to
// date, reliability, latency and the filter options, for one window and filter.
// group_by (token | model | provider | alias | kind, default model) splits the series.
func (h *AnalyticsHandler) Overview(w http.ResponseWriter, r *http.Request) {
	f, label, ok := h.filter(w, r)
	if !ok {
		return
	}
	group := r.URL.Query().Get("group_by")
	if group == "" {
		group = "model"
	}
	if group != "model" && group != "token" && group != "provider" && group != "alias" && group != "kind" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", "group_by must be token, model, provider, alias or kind")
		return
	}
	ctx := r.Context()
	bucket := bucketFor(f.To.Sub(f.From))
	fail := func(err error) {
		writeError(w, http.StatusInternalServerError, "server_error", "db_error", "Failed to load analytics")
	}
	totals, err := analytics.Totals(ctx, h.db, f)
	if err != nil {
		fail(err)
		return
	}
	month, err := analytics.MonthToDate(ctx, h.db, f, h.now())
	if err != nil {
		fail(err)
		return
	}
	all, err := analytics.Series(ctx, h.db, f, bucket, "")
	if err != nil {
		fail(err)
		return
	}
	grouped, err := analytics.Series(ctx, h.db, f, bucket, group)
	if err != nil {
		fail(err)
		return
	}
	breakdowns := map[string][]analytics.Stats{}
	for _, g := range []string{"token", "model", "provider", "alias", "kind"} {
		rows, _, err := analytics.Breakdown(ctx, h.db, f, g, 50)
		if err != nil {
			fail(err)
			return
		}
		breakdowns[g] = rows
	}
	latency, _, err := analytics.Breakdown(ctx, h.db, f, "model_provider", 50)
	if err != nil {
		fail(err)
		return
	}
	failures, _, err := analytics.Failures(ctx, h.db, f, 50)
	if err != nil {
		fail(err)
		return
	}
	finalErrs, _, err := analytics.FinalErrors(ctx, h.db, f, 20)
	if err != nil {
		fail(err)
		return
	}
	causes, causeSeries, err := analytics.ErrorCauses(ctx, h.db, f, bucket, 8, totals.Requests)
	if err != nil {
		fail(err)
		return
	}
	failovers, err := h.requests(ctx, f, requestFilter{FailoverOnly: true, Limit: 10})
	if err != nil {
		fail(err)
		return
	}
	opts, err := analytics.FilterOptions(ctx, h.db, f.OrgID, f.From, f.To)
	if err != nil {
		fail(err)
		return
	}
	if grouped == nil {
		grouped = []analytics.Point{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range": label, "from": f.From.Format(time.RFC3339), "to": f.To.Format(time.RFC3339), "bucket": bucket,
		"filters": filterEcho(f), "group_by": group,
		"totals": totals, "month": month,
		"series": analytics.Fill(all, f.From, f.To, bucket), "series_by_group": grouped,
		"breakdown": breakdowns, "latency": latency,
		"failures": failures, "final_errors": finalErrs, "recent_failovers": failovers,
		"error_causes": causes, "error_series_by_cause": causeSeries,
		"options": opts,
	})
}

// requests lists request-log rows of the analytics filter (with trails).
func (h *AnalyticsHandler) requests(ctx context.Context, f analytics.Filter, rf requestFilter) ([]requestItem, error) {
	rf.Model, rf.Alias, rf.Provider, rf.TokenID, rf.Kind = f.Model, f.Alias, f.Provider, f.TokenID, f.Kind
	from, to := f.From, f.To
	rf.Since, rf.Until = &from, &to
	items, _, err := listRequests(ctx, h.db, f.OrgID, rf)
	return items, err
}

// Agent handles GET /api/analytics/agents/{token_id}: one service token's
// models, spend trend, budget, errors, slowest and most recent failed requests.
func (h *AnalyticsHandler) Agent(w http.ResponseWriter, r *http.Request) {
	f, label, ok := h.filter(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "token_id")
	if !isUUID(id) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_parameter", "token_id must be a UUID")
		return
	}
	f.TokenID = id
	ctx := r.Context()
	var tok struct {
		ID               string   `json:"id"`
		Name             string   `json:"name"`
		Revoked          bool     `json:"revoked"`
		MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
		MonthSpendUSD    float64  `json:"month_spend_usd"`
	}
	err := h.db.QueryRow(ctx, `
SELECT t.id::text, t.name, t.revoked_at IS NOT NULL, t.monthly_budget_usd::float8,
       COALESCE((SELECT sp.spend_micro_usd FROM service_token_spend sp
                  WHERE sp.service_token_id = t.id AND sp.month = date_trunc('month', NOW() AT TIME ZONE 'UTC')::date), 0) / 1e6
  FROM service_tokens t WHERE t.id = $1::uuid AND t.org_id = $2::uuid`, id, f.OrgID).
		Scan(&tok.ID, &tok.Name, &tok.Revoked, &tok.MonthlyBudgetUSD, &tok.MonthSpendUSD)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Service token not found")
		return
	}
	fail := func() {
		writeError(w, http.StatusInternalServerError, "server_error", "db_error", "Failed to load analytics")
	}
	if err != nil {
		fail()
		return
	}
	bucket := bucketFor(f.To.Sub(f.From))
	totals, err := analytics.Totals(ctx, h.db, f)
	if err != nil {
		fail()
		return
	}
	month, err := analytics.MonthToDate(ctx, h.db, f, h.now())
	if err != nil {
		fail()
		return
	}
	series, err := analytics.Series(ctx, h.db, f, bucket, "")
	if err != nil {
		fail()
		return
	}
	byModel, err := analytics.Series(ctx, h.db, f, bucket, "model")
	if err != nil {
		fail()
		return
	}
	models, _, err := analytics.Breakdown(ctx, h.db, f, "model_provider", 50)
	if err != nil {
		fail()
		return
	}
	finalErrs, _, err := analytics.FinalErrors(ctx, h.db, f, 20)
	if err != nil {
		fail()
		return
	}
	failures, _, err := analytics.Failures(ctx, h.db, f, 20)
	if err != nil {
		fail()
		return
	}
	slowest, err := h.requests(ctx, f, requestFilter{Status: "success", SlowestFirst: true, Limit: 10})
	if err != nil {
		fail()
		return
	}
	failed, err := h.requests(ctx, f, requestFilter{Status: "error", Limit: 10})
	if err != nil {
		fail()
		return
	}
	if byModel == nil {
		byModel = []analytics.Point{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range": label, "from": f.From.Format(time.RFC3339), "to": f.To.Format(time.RFC3339), "bucket": bucket,
		"filters": filterEcho(f), "token": tok, "totals": totals, "month": month,
		"series": analytics.Fill(series, f.From, f.To, bucket), "series_by_model": byModel,
		"models": models, "final_errors": finalErrs, "failures": failures,
		"slowest": slowest, "recent_failed": failed,
	})
}
