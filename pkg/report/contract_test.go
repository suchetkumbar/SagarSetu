package report

import (
	"os"
	"sort"
	"testing"

	"go.yaml.in/yaml/v3"
)

// TestOpenAPIContractMatchesValidation fails if the published contract
// (contracts/openapi) and the server's validation rules drift apart. The
// Android app is built against the spec, so drift would mean phones send
// reports the server rejects.
func TestOpenAPIContractMatchesValidation(t *testing.T) {
	raw, err := os.ReadFile("../../contracts/openapi/sagarsetu-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum      []string `yaml:"enum"`
					Minimum   *float64 `yaml:"minimum"`
					Maximum   *float64 `yaml:"maximum"`
					MaxLength *int     `yaml:"maxLength"`
					MaxItems  *int     `yaml:"maxItems"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	rep := spec.Components.Schemas["Report"].Properties
	media := spec.Components.Schemas["MediaRef"].Properties

	if got, want := sorted(rep["hazard"].Enum), keys(Hazards); !equal(got, want) {
		t.Errorf("hazard enum: spec %v, code %v", got, want)
	}
	if got, want := sorted(media["kind"].Enum), keys(MediaKinds); !equal(got, want) {
		t.Errorf("media kind enum: spec %v, code %v", got, want)
	}
	if v := rep["severity"]; v.Minimum == nil || *v.Minimum != 1 || v.Maximum == nil || *v.Maximum != 4 {
		t.Error("severity range must be 1..4 in spec")
	}
	if v := rep["note"].MaxLength; v == nil || *v != MaxNoteRunes {
		t.Errorf("note maxLength must be %d", MaxNoteRunes)
	}
	if v := rep["media"].MaxItems; v == nil || *v != MaxMediaItems {
		t.Errorf("media maxItems must be %d", MaxMediaItems)
	}
	if v := rep["accuracy_m"].Maximum; v == nil || *v != MaxAccuracyM {
		t.Errorf("accuracy_m maximum must be %d", MaxAccuracyM)
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	sort.Strings(out)
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
