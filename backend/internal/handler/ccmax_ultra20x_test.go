package handler

import "testing"

func TestCCMAXUltra20xMapping(t *testing.T) {
	for _, plan := range []string{"Ultra 20x", "Claude Ultra 20x", "ultra_20x", "ultra20x", "  ULTRA 20X  "} {
		t.Run(plan, func(t *testing.T) {
			a := sanitizeTraceAccount(traceAccount{No: 842, Status: "active", Plan: plan})
			if a.Plan != "Claude Ultra 20x" || a.Platform != "anthropic" || a.Type != "" {
				t.Fatalf("plan=%q platform=%q type=%q", a.Plan, a.Platform, a.Type)
			}
			// Snapshot reads sanitize again; the canonical label must survive.
			if b := sanitizeTraceAccount(a); b.Plan != a.Plan || b.Platform != a.Platform {
				t.Fatal("canonical label was lost during snapshot read")
			}
		})
	}
	for _, plan := range []string{"Ultra 200x", "Ultra 20x private-label", "private.invalid", ""} {
		a := sanitizeTraceAccount(traceAccount{Plan: plan})
		if a.Plan != "" || a.Platform != "" {
			t.Fatalf("unapproved label retained: %q", plan)
		}
	}
	if a := sanitizeTraceAccount(traceAccount{Plan: "Max 20x"}); a.Plan != "Claude Max 20x" {
		t.Fatal("Max 20x must not be changed to Ultra 20x")
	}
	if a := sanitizeTraceAccount(traceAccount{Platform: "openai", Plan: "Ultra 20x"}); a.Plan != "" {
		t.Fatal("Claude label must not be attached to another platform")
	}
}
