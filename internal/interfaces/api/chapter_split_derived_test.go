package api

import (
	"strconv"
	"testing"
)

func TestSplitDerivedChapterStateUsesPerChapterOrderAndDraft(t *testing.T) {
	segments := []string{"第一章分段正文", "第二章分段正文", "第三章分段正文"}
	orders := []int{4, 5, 6}
	ids := []int{101, 102, 103}

	for index := range segments {
		state := splitDerivedChapterState("7", "gen-1", ids[index], orders[index], segments[index])
		if state.ChapterIndex != orders[index] {
			t.Fatalf("segment %d ChapterIndex = %d, want %d", index, state.ChapterIndex, orders[index])
		}
		if state.Draft != segments[index] {
			t.Fatalf("segment %d Draft = %q, want %q", index, state.Draft, segments[index])
		}
		if wantID := strconv.Itoa(ids[index]); state.ChapterID != wantID {
			t.Fatalf("segment %d ChapterID = %q, want %q", index, state.ChapterID, wantID)
		}
		if state.NovelID != "7" || state.GenerationID != "gen-1" {
			t.Fatalf("segment %d identity = novel %q gen %q", index, state.NovelID, state.GenerationID)
		}
		if !state.ContinuityExtractionFailed {
			t.Fatalf("segment %d should mark continuity extraction failed", index)
		}
	}
}
