package main

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCanonicalAddress(t *testing.T) {
	cases := map[string]string{
		"192.168.1.5":             "192.168.1.5",
		"192.168.1.5:3456":        "192.168.1.5",
		"[::ffff:192.168.0.1]:80": "192.168.0.1",
		"2001:db8:1:2:3:4:5:6":    "2001:db8:1:2::",
		"[2001:db8::1]:5555":      "2001:db8::",
		"unknown":                 "",
		"":                        "",
		"2001:db8::1":             "2001:db8::",
	}
	for in, want := range cases {
		if got := canonicalAddress(in); got != want {
			t.Errorf("canonicalAddress(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVisitors(t *testing.T) {
	dir := t.TempDir()
	logger := log.New(io.Discard, "", 0)
	v := newVisitors(dir, logger)
	if !v.Add("10.0.0.1") {
		t.Fatal("first visitor was not counted")
	}
	if v.Add("10.0.0.1") {
		t.Fatal("the same visitor was counted twice")
	}
	if !v.Add("10.0.0.2") || !v.Add("2001:db8::1") {
		t.Fatal("new visitors were not counted")
	}
	if v.Add("2001:db8::2") {
		t.Fatal("a second address in the same /64 was counted separately")
	}
	if v.Unique() != 3 {
		t.Fatalf("unique = %d, want 3", v.Unique())
	}

	raw, err := os.ReadFile(filepath.Join(dir, visitorName))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"10.0.0.1", "10.0.0.2", "2001:db8"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("visitors.json contains the raw address %q", leak)
		}
	}

	again := newVisitors(dir, logger)
	if again.Unique() != 3 {
		t.Fatalf("after reload unique = %d, want 3", again.Unique())
	}
	if again.Add("10.0.0.1") {
		t.Fatal("a known visitor was counted again after reload")
	}
	if !again.Add("10.0.0.3") || again.Unique() != 4 {
		t.Fatalf("after a new visitor unique = %d, want 4", again.Unique())
	}
}
