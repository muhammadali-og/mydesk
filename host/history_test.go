package main

import (
	"fmt"
	"testing"
)

func TestParseFromID(t *testing.T) {
	for in, want := range map[string]string{
		"1234567890": "1234567890", "": "", "0123456789": "", "123456789": "",
		"12345678901": "", "12345678a0": "", " 1234567890": "", "1234567890\n": "",
	} {
		if got := parseFromID(in); got != want {
			t.Errorf("parseFromID(%q)=%q want %q", in, got, want)
		}
	}
}

func TestAddHistory(t *testing.T) {
	var h []historyEntry
	h = addHistory(h, historyEntry{ID: "1111111111", Name: "A", TS: 1})
	h = addHistory(h, historyEntry{Name: "Browser", TS: 2})
	h = addHistory(h, historyEntry{ID: "2222222222", Name: "B", TS: 3})
	if len(h) != 3 || h[0].Name != "B" || h[2].Name != "A" {
		t.Fatalf("order: %+v", h)
	}
	// same id, new name: moved to front and updated
	h = addHistory(h, historyEntry{ID: "1111111111", Name: "A2", TS: 4, Mode: "password"})
	if len(h) != 3 || h[0].Name != "A2" || h[0].TS != 4 {
		t.Fatalf("dedupe by id: %+v", h)
	}
	// no id: dedupe by name, but not against entries that have an id
	h = addHistory(h, historyEntry{Name: "Browser", TS: 5})
	if len(h) != 3 || h[0].Name != "Browser" || h[0].TS != 5 {
		t.Fatalf("dedupe by name: %+v", h)
	}
	h = addHistory(h, historyEntry{Name: "B", TS: 6})
	if len(h) != 4 {
		t.Fatalf("name-only entry must not replace an id entry: %+v", h)
	}
}

func TestAddHistoryCapAndImmutable(t *testing.T) {
	var h []historyEntry
	for i := 0; i < 50; i++ {
		h = addHistory(h, historyEntry{ID: fmt.Sprintf("%010d", 1000000000+i), Name: "n", TS: int64(i)})
	}
	if len(h) != maxHistory || h[0].TS != 49 || h[maxHistory-1].TS != int64(50-maxHistory) {
		t.Fatalf("cap: len=%d first=%d last=%d", len(h), h[0].TS, h[len(h)-1].TS)
	}
	before := append([]historyEntry(nil), h...)
	_ = addHistory(h, historyEntry{ID: h[5].ID, Name: "x", TS: 99})
	for i := range h {
		if h[i] != before[i] {
			t.Fatal("addHistory mutated its input")
		}
	}
}

func TestValidateProfile(t *testing.T) {
	for in, ok := range map[string]bool{"": true, "a": true, "test-1_B": true, "bad name": false, "a/b": false, "..": false,
		"0123456789012345678901234567890123": false} {
		if (validateProfile(in) == nil) != ok {
			t.Errorf("validateProfile(%q) ok=%v", in, !ok)
		}
	}
}
