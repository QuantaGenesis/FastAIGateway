package proxy

import (
	"bytes"
	"encoding/json"
	"testing"
)

func findModel(body []byte) (string, int, int, bool) {
	f, ok := parseRouting(body)
	return f.model, f.start, f.end, ok
}
func TestFindModelTopLevelOnly(t *testing.T) {
	body := []byte(`{"messages":[{"role":"user","content":"use model gpt-4o please"}],"model":"gpt-4o-mini","stream":true,"other":{"model":"nested"}}`)
	val, _, _, ok := findModel(body)
	if !ok || val != "gpt-4o-mini" {
		t.Fatalf("expected gpt-4o-mini, got %q ok=%v", val, ok)
	}
	if f, ok := parseRouting(body); !ok || !f.stream {
		t.Fatal("expected stream=true")
	}
}

func TestFindModelEscapes(t *testing.T) {
	body := []byte(`{"model":"a\"b\\c","x":1}`)
	val, _, _, ok := findModel(body)
	if !ok || val != `a"b\c` {
		t.Fatalf("escape handling broken: %q", val)
	}
}

func TestFindModelWithUnicodeEscape(t *testing.T) {
	body := []byte(`{"model":"é","x":1}`)
	val, _, _, ok := findModel(body)
	if !ok || val != "é" {
		t.Fatalf("unicode escape broken: %q", val)
	}
}

func TestFindModelMissing(t *testing.T) {
	if _, _, _, ok := findModel([]byte(`{"messages":[]}`)); ok {
		t.Fatal("missing model should return ok=false")
	}
	if _, _, _, ok := findModel([]byte(`not json`)); ok {
		t.Fatal("invalid json should return ok=false")
	}
}

func TestPatchModel(t *testing.T) {
	body := []byte(`{"model":"old-name","messages":[{"role":"user","content":"hi"}]}`)
	_, vStart, vEnd, ok := findModel(body)
	if !ok {
		t.Fatal("model not found")
	}
	patched := patchModel(body, vStart, vEnd, "new-name")
	var v struct {
		Model    string `json:"model"`
		Messages []any  `json:"messages"`
	}
	if err := json.Unmarshal(patched, &v); err != nil {
		t.Fatalf("patched body invalid: %v", err)
	}
	if v.Model != "new-name" {
		t.Fatalf("expected new-name, got %s", v.Model)
	}
	if len(v.Messages) != 1 {
		t.Fatal("rest of body must be preserved")
	}
}

func TestScanPreservesLongBodies(t *testing.T) {
	// 300KB body like a coding-agent payload; scan must stay correct
	var buf bytes.Buffer
	buf.WriteString(`{"model":"x","messages":[{"role":"user","content":"`)
	buf.Write(bytes.Repeat([]byte("x"), 300_000))
	buf.WriteString(`"}]}`)
	val, _, _, ok := findModel(buf.Bytes())
	if !ok || val != "x" {
		t.Fatalf("scan failed on large body: %q ok=%v", val, ok)
	}
}
