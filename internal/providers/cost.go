package providers

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// flexCost decodes a provider-reported USD cost given as a JSON number or a
// numeric string ("0.000123"). null, empty, negative or unparseable values are 0
// (= not reported).
type flexCost float64

func (c *flexCost) UnmarshalJSON(b []byte) error {
	*c = 0
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	s := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return nil
		}
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v < 0 || v != v {
		return nil
	}
	*c = flexCost(v)
	return nil
}

// parsePrice reads a listing price that may be a JSON number or a numeric string.
func parsePrice(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, x >= 0
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil && f >= 0
	}
	return 0, false
}

// observeResponseFields logs, once per upstream host and kind, the NAMES of the
// top-level fields of a provider response and of its usage object (never
// values, never content). It documents what each provider actually reports,
// e.g. whether it sends a cost.
var observed sync.Map

func observeResponseFields(host, kind string, raw []byte) {
	if _, done := observed.LoadOrStore(host+"|"+kind, true); done {
		return
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return
	}
	var usage map[string]json.RawMessage
	_ = json.Unmarshal(top["usage"], &usage)
	slog.Info("provider_response_fields", "host", host, "kind", kind, "fields", keysOf(top), "usage_fields", keysOf(usage))
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
