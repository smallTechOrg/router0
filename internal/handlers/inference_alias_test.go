package handlers

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestRequestNeeds(t *testing.T) {
	cases := []struct {
		body string
		want []string
	}{
		{`{"model":"m","messages":[{"role":"user","content":"hi"}]}`, nil},
		{`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"}]}]}`, nil},
		{`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"https://x.test/a.png"}}]}]}`, []string{"vision"}},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`, []string{"tools"}},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"functions":[{"name":"f"}]}`, []string{"tools"}},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"functions":[]}`, nil},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_object"}}`, []string{"json"}},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"json_schema","json_schema":{}}}`, []string{"json"}},
		{`{"model":"m","messages":[{"role":"user","content":"hi"}],"response_format":{"type":"text"}}`, nil},
		{`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.test/a.png"}}]}],
		   "tools":[{"type":"function","function":{"name":"f"}}],"response_format":{"type":"json_object"}}`, []string{"vision", "tools", "json"}},
	}
	for _, c := range cases {
		var cr chatRequest
		if err := json.Unmarshal([]byte(c.body), &cr); err != nil {
			t.Fatal(err)
		}
		base, err := cr.toProvider()
		if err != nil {
			t.Fatal(err)
		}
		if got := requestNeeds(&cr, base); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.body, got, c.want)
		}
	}
}
