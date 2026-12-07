package model

import (
	"encoding/json"
	"strings"
	"testing"
)

// A system job has no sources; the UI spreads job.sources, so the field must be [] and
// never null (issue #6: "job.sources is not iterable" on Edit). Pointer and value both.
func TestJobWithoutSourcesMarshalsAnEmptyList(t *testing.T) {
	j := Job{ID: "x", Kind: KindSystem}
	for name, v := range map[string]any{"value": j, "pointer": &j, "slice": []Job{j}} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"sources":[]`) {
			t.Errorf("%s: %s", name, raw)
		}
	}
	j.Sources = []string{"/DATA/a"}
	raw, _ := json.Marshal(j)
	if !strings.Contains(string(raw), `"sources":["/DATA/a"]`) || !strings.Contains(string(raw), `"kind":"system"`) {
		t.Errorf("with sources: %s", raw)
	}
}
