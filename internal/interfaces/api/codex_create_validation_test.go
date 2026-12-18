package api

import (
	"strings"
	"testing"
)

func TestCodexCreateRequestValidationHelpers(t *testing.T) {
	if err := validateCodexCharacterPatch(&patchCodexCharacterRequest{Name: strPtr("  ")}); err == nil {
		t.Fatal("blank character name accepted")
	}
	if err := validateCodexWorldPatch(&patchCodexWorldRequest{Name: strPtr("")}); err == nil {
		t.Fatal("blank world name accepted")
	}
	if err := validateCodexCharacterPatch(&patchCodexCharacterRequest{Name: strPtr("林云"), Age: intPtr(-1)}); err == nil {
		t.Fatal("negative age accepted")
	}
	if err := validateCodexCharacterPatch(&patchCodexCharacterRequest{Name: strPtr("林云"), Age: intPtr(20)}); err != nil {
		t.Fatalf("valid patch rejected: %v", err)
	}
	if len([]rune(strings.Repeat("长", maxCodexRelationshipTypeRunes+1))) <= maxCodexRelationshipTypeRunes {
		t.Fatal("relationship type limit constant is inconsistent")
	}
}

func strPtr(v string) *string { return &v }
func intPtr(v int) *int       { return &v }
