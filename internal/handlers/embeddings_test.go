package handlers

import (
	"encoding/json"
	"testing"
)

func TestCountInputs(t *testing.T) {
	ok := map[string]int{
		`"hello"`:       1,
		`["a","b","c"]`: 3,
		`[1,2,3]`:       1,
		`[[1,2],[3]]`:   2,
		` [ "x" ] `:     1,
	}
	for in, want := range ok {
		if n, err := countInputs(json.RawMessage(in)); err != nil || n != want {
			t.Errorf("%s: %d %v, want %d", in, n, err, want)
		}
	}
	for _, in := range []string{``, `null`, `""`, `[]`, `["a",""]`, `["a",1]`, `[[1],[]]`, `[1.5]`, `{"a":1}`, `3`, `[true]`} {
		if _, err := countInputs(json.RawMessage(in)); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
	big := make([]string, MaxEmbeddingInputs+1)
	for i := range big {
		big[i] = "x"
	}
	b, _ := json.Marshal(big)
	if _, err := countInputs(b); err == nil {
		t.Error("too many inputs accepted")
	}
}
