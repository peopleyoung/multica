package service

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestNormalizeAnnotationLabels(t *testing.T) {
	labels, raw, err := normalizeAnnotationLabels(AnnotationLabelSchema{Labels: []AnnotationLabel{
		{ID: " object ", Name: " Object ", Color: "#4285F4"},
	}})
	if err != nil {
		t.Fatalf("normalize labels: %v", err)
	}
	if labels.Labels[0] != (AnnotationLabel{ID: "object", Name: "Object", Color: "#4285f4"}) {
		t.Fatalf("unexpected normalized label: %+v", labels.Labels[0])
	}
	var decoded AnnotationLabelSchema
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.Labels[0] != labels.Labels[0] {
		t.Fatalf("normalized schema did not round-trip: %+v, %v", decoded, err)
	}

	for _, invalid := range []AnnotationLabelSchema{
		{},
		{Labels: []AnnotationLabel{{ID: "same", Name: "One", Color: "#4285f4"}, {ID: "same", Name: "Two", Color: "#4285f4"}}},
		{Labels: []AnnotationLabel{{ID: "one", Name: "Object", Color: "#4285f4"}, {ID: "two", Name: " object ", Color: "#4285f4"}}},
		{Labels: []AnnotationLabel{{ID: "one", Name: "Object", Color: "blue"}}},
	} {
		if _, _, err := normalizeAnnotationLabels(invalid); !errors.Is(err, ErrAnnotationTaskInvalid) {
			t.Errorf("normalizeAnnotationLabels(%+v) error = %v, want invalid input", invalid, err)
		}
	}
}

func TestDecodeAnnotationShapes(t *testing.T) {
	valid := json.RawMessage(`[
		{"id":"box","labelId":"object","type":"rectangle","points":[{"x":1,"y":2},{"x":10,"y":20}]},
		{"id":"polygon","labelId":"object","type":"polygon","points":[{"x":1,"y":1},{"x":12,"y":1},{"x":8,"y":10}]}
	]`)
	shapes, err := decodeAnnotationShapes(valid)
	if err != nil || len(shapes) != 2 {
		t.Fatalf("decode valid shapes = %d, %v", len(shapes), err)
	}

	for _, invalid := range []string{
		`{"id":"box"}`,
		`[{"id":"box","labelId":"object","type":"rectangle","points":[{"x":10,"y":2},{"x":1,"y":20}]}]`,
		`[{"id":"poly","labelId":"object","type":"polygon","points":[{"x":1,"y":1},{"x":2,"y":2}]}]`,
		`[{"id":"box","labelId":"object","type":"rectangle","points":[{"x":0,"y":0},{"x":50001,"y":2}]}]`,
		`[{"id":"box","labelId":"object","type":"rectangle","points":[{"x":1,"y":2},{"x":10,"y":20}],"private":true}]`,
		`[] {}`,
	} {
		if _, err := decodeAnnotationShapes([]byte(invalid)); !errors.Is(err, ErrAnnotationTaskInvalid) {
			t.Errorf("decodeAnnotationShapes(%s) error = %v, want invalid input", invalid, err)
		}
	}
}

func TestValidateAnnotationLabels(t *testing.T) {
	labels := AnnotationLabelSchema{Labels: []AnnotationLabel{{ID: "object"}}}
	if err := validateAnnotationLabels([]AnnotationShape{{LabelID: "object"}}, labels); err != nil {
		t.Fatalf("known label rejected: %v", err)
	}
	if err := validateAnnotationLabels([]AnnotationShape{{LabelID: "missing"}}, labels); !errors.Is(err, ErrAnnotationTaskInvalid) {
		t.Fatalf("unknown label error = %v, want invalid input", err)
	}
}
