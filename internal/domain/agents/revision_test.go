package agents

import (
	"context"
	"strings"
	"testing"
)

func TestValidateRevisionRequest(t *testing.T) {
	for _, test := range []struct {
		name    string
		req     RevisionRequest
		wantErr bool
	}{
		{name: "selection only", req: RevisionRequest{Selection: "片段"}, wantErr: false},
		{name: "continuation with instruction", req: RevisionRequest{Instruction: "继续写"}, wantErr: false},
		{name: "empty selection and instruction", req: RevisionRequest{ContextBefore: "前文"}, wantErr: true},
		{name: "selection too long", req: RevisionRequest{Selection: strings.Repeat("字", maxRevisionSelectionRunes+1)}, wantErr: true},
		{name: "context too long", req: RevisionRequest{ContextBefore: strings.Repeat("字", maxRevisionContextRunes+1), Selection: "片段"}, wantErr: true},
		{name: "instruction too long", req: RevisionRequest{Selection: "片段", Instruction: strings.Repeat("字", maxRevisionInstruction+1)}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateRevisionRequest(&test.req)
			if (err != nil) != test.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, test.wantErr)
			}
		})
	}
}

func TestWriterRunRevisionStreamsReplacementAndBuildsPrompt(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"新的", "片段"}}
	var got strings.Builder
	err := NewWriterAgent(llm).RunRevision(context.Background(), RevisionRequest{
		ContextBefore: "前文",
		Selection:     "旧片段",
		ContextAfter:  "后文",
		Instruction:   "更紧凑",
	}, func(chunk string) error {
		got.WriteString(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("RunRevision returned error: %v", err)
	}
	if got.String() != "新的片段" {
		t.Fatalf("streamed = %q", got.String())
	}
	for _, want := range []string{"【前文】\n前文", "【选中片段】\n旧片段", "【后文】\n后文", "【修改指令】\n更紧凑"} {
		if !strings.Contains(llm.userPrompt, want) {
			t.Fatalf("revision prompt missing %q: %s", want, llm.userPrompt)
		}
	}
}

func TestWriterRunRevisionContinuationPrompt(t *testing.T) {
	llm := &writerTestLLM{chunks: []string{"续写"}}
	err := NewWriterAgent(llm).RunRevision(context.Background(), RevisionRequest{
		ContextBefore: "光标之前",
		Instruction:   "继续写",
	}, func(string) error { return nil })
	if err != nil {
		t.Fatalf("RunRevision returned error: %v", err)
	}
	if !strings.Contains(llm.userPrompt, "【选中片段】\n（空，请在光标处续写）") {
		t.Fatalf("continuation prompt missing empty-selection marker: %s", llm.userPrompt)
	}
}
