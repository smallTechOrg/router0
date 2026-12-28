package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// TavilyResultText is in the title, snippet and page text of every search result.
const TavilyResultText = "SENTINEL-RESULT-5d0c"

// tavilyFields are the request fields of POST /search in Tavily's API reference.
var tavilyFields = []string{
	"query", "search_depth", "chunks_per_source", "max_results", "topic", "time_range", "start_date", "end_date",
	"include_published_date", "filter_by_published_date", "max_age_hours", "include_answer", "include_raw_content",
	"include_images", "include_image_descriptions", "include_favicon", "include_domains", "exclude_domains",
	"include_domains_mode", "country", "language", "filter_by_language", "auto_parameters", "exact_match",
	"include_usage", "safe_search",
}

// TavilyCountries are all values of "country" in Tavily's API reference.
var TavilyCountries = []string{
	"afghanistan", "albania", "algeria", "andorra", "angola", "argentina", "armenia", "australia", "austria",
	"azerbaijan", "bahamas", "bahrain", "bangladesh", "barbados", "belarus", "belgium", "belize", "benin", "bhutan",
	"bolivia", "bosnia and herzegovina", "botswana", "brazil", "brunei", "bulgaria", "burkina faso", "burundi",
	"cambodia", "cameroon", "canada", "cape verde", "central african republic", "chad", "chile", "china", "colombia",
	"comoros", "congo", "costa rica", "croatia", "cuba", "cyprus", "czech republic", "denmark", "djibouti",
	"dominican republic", "ecuador", "egypt", "el salvador", "equatorial guinea", "eritrea", "estonia", "ethiopia",
	"fiji", "finland", "france", "gabon", "gambia", "georgia", "germany", "ghana", "greece", "guatemala", "guinea",
	"haiti", "honduras", "hungary", "iceland", "india", "indonesia", "iran", "iraq", "ireland", "israel", "italy",
	"jamaica", "japan", "jordan", "kazakhstan", "kenya", "kuwait", "kyrgyzstan", "latvia", "lebanon", "lesotho",
	"liberia", "libya", "liechtenstein", "lithuania", "luxembourg", "madagascar", "malawi", "malaysia", "maldives",
	"mali", "malta", "mauritania", "mauritius", "mexico", "moldova", "monaco", "mongolia", "montenegro", "morocco",
	"mozambique", "myanmar", "namibia", "nepal", "netherlands", "new zealand", "nicaragua", "niger", "nigeria",
	"north korea", "north macedonia", "norway", "oman", "pakistan", "panama", "papua new guinea", "paraguay", "peru",
	"philippines", "poland", "portugal", "qatar", "romania", "russia", "rwanda", "saudi arabia", "senegal", "serbia",
	"singapore", "slovakia", "slovenia", "somalia", "south africa", "south korea", "south sudan", "spain", "sri lanka",
	"sudan", "sweden", "switzerland", "syria", "taiwan", "tajikistan", "tanzania", "thailand", "togo",
	"trinidad and tobago", "tunisia", "turkey", "turkmenistan", "uganda", "ukraine", "united arab emirates",
	"united kingdom", "united states", "uruguay", "uzbekistan", "venezuela", "vietnam", "yemen", "zambia", "zimbabwe",
}

// tavilyHandler serves Tavily's POST /search and GET /usage with the shapes of
// its API reference; a field or country that is not in the reference is a 400.
// Keys: tvly-mock-ok-*, -429-<secs>-*, -401-*, -500-*, and only here -400-*
// (echoes the query and domains), -422-* (echoes the query as "input"),
// -432-*, -433-* and -empty-* (no results).
func (m *Mock) tavilyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /search", m.tavilySearch)
	mux.HandleFunc("GET /usage", m.tavilyUsage)
	return mux
}

// SearchCalls is the number of searches received with exactly this key ("" = any).
func (m *Mock) SearchCalls(key string) int { return m.count(key, "/search") }

// UsageCalls is the number of GET /usage requests with exactly this key ("" = any).
func (m *Mock) UsageCalls(key string) int { return m.count(key, "/usage") }

func tavilyError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"detail": map[string]any{"error": msg + " " + SentinelBody}})
}

func (m *Mock) tavilySearch(w http.ResponseWriter, r *http.Request) {
	key := bearerKey(r)
	raw := readBody(r)
	m.record(Call{Key: key, Path: "/search", Body: raw})
	var req struct {
		Query                string   `json:"query"`
		MaxResults           int      `json:"max_results"`
		IncludePublishedDate bool     `json:"include_published_date"`
		IncludeUsage         bool     `json:"include_usage"`
		IncludeRawContent    any      `json:"include_raw_content"` // bool, "markdown" or "text"
		IncludeDomains       []string `json:"include_domains"`
		ExcludeDomains       []string `json:"exclude_domains"`
	}
	req.MaxResults = 10
	if err := json.Unmarshal(raw, &req); err != nil {
		tavilyError(w, http.StatusBadRequest, "Invalid request body.")
		return
	}

	var fields map[string]any
	_ = json.Unmarshal(raw, &fields) // decoded above
	for name := range fields {
		if !slices.Contains(tavilyFields, name) {
			tavilyError(w, http.StatusBadRequest, "Unknown field: "+name+".")
			return
		}
	}
	if c := fields["country"]; c != nil && !slices.Contains(TavilyCountries, fmt.Sprint(c)) {
		tavilyError(w, http.StatusBadRequest, "Invalid country.")
		return
	}

	key = m.behaviourKey(key)
	empty := strings.HasPrefix(key, "mock-empty")
	switch {
	case strings.HasPrefix(key, "mock-432"):
		tavilyError(w, 432, "This request exceeds your plan's set usage limit. Please upgrade your plan or contact support@tavily.com")
		return
	case strings.HasPrefix(key, "mock-433"):
		tavilyError(w, 433, "This request exceeds the pay-as-you-go limit. You can increase your limit on the Tavily dashboard.")
		return
	case strings.HasPrefix(key, "mock-422"):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": []map[string]any{{
			"type": "string_type", "loc": []any{"body", "query"}, "msg": "Input should be a valid string " + SentinelBody, "input": req.Query}}})
		return
	case !empty:
		name, secs := behaviour(key)
		switch name {
		case "ok":
		case "429":
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			tavilyError(w, http.StatusTooManyRequests, "Your request has been blocked due to excessive requests. Please reduce the rate of requests.")
			return
		case "500":
			tavilyError(w, http.StatusInternalServerError, "Internal Server Error")
			return
		case "400":
			tavilyError(w, http.StatusBadRequest, "Invalid request: '"+req.Query+"' on ["+
				strings.Join(append(req.IncludeDomains, req.ExcludeDomains...), ", ")+"].")
			return
		default:
			tavilyError(w, http.StatusUnauthorized, "Unauthorized: missing or invalid API key.")
			return
		}
	}

	results := []map[string]any{}
	for i, date := range []any{"Tue, 11 Mar 2025 17:00:00 GMT", nil, "Mon, 10 Mar 2025 08:30:00 GMT"} {
		if empty || i >= req.MaxResults {
			break
		}
		n := strconv.Itoa(i + 1)
		res := map[string]any{"id": "a3f9c2-0" + n, "url": "https://example.com/news/" + n,
			"title": "Title " + n + " " + TavilyResultText, "content": "Snippet " + n + " " + TavilyResultText, "score": 0.9 - float64(i)/10}
		if req.IncludePublishedDate {
			res["published_date"] = date
		}
		if v := req.IncludeRawContent; v != nil && v != false {
			res["raw_content"] = "# Page " + n + " " + TavilyResultText
			if i == 1 {
				res["raw_content"] = nil // the page could not be read
			}
		}
		results = append(results, res)
	}
	out := map[string]any{"query": req.Query, "answer": nil, "images": []any{}, "results": results,
		"response_time": 1.67, "request_id": "123e4567-e89b-12d3-a456-426614174111"}
	if req.IncludeUsage {
		out["usage"] = map[string]any{"credits": 1}
	}
	writeJSON(w, http.StatusOK, out)
}

// tavilyUsage is the key check: only an invalid key fails.
func (m *Mock) tavilyUsage(w http.ResponseWriter, r *http.Request) {
	key := bearerKey(r)
	m.record(Call{Key: key, Path: "/usage"})
	key = m.behaviourKey(key)
	if !strings.HasPrefix(key, "mock-") || strings.HasPrefix(key, "mock-401") {
		tavilyError(w, http.StatusUnauthorized, "Unauthorized: missing or invalid API key.")
		return
	}
	usage := func(kv map[string]any) map[string]any {
		for k, v := range map[string]int{"search_usage": 100, "extract_usage": 25, "crawl_usage": 15, "map_usage": 7, "research_usage": 3} {
			kv[k] = v
		}
		return kv
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"key": usage(map[string]any{"usage": 150, "limit": 1000}),
		"account": usage(map[string]any{"current_plan": "Bootstrap", "plan_usage": 500, "plan_limit": 15000,
			"paygo_usage": 25, "paygo_limit": 100}),
	})
}
